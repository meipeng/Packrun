package dbconsole

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSplitStatements(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    []string
		wantErr bool
	}{
		{name: "single", input: "SELECT 1", want: []string{"SELECT 1"}},
		{name: "single trailing semicolon", input: "SELECT 1;", want: []string{"SELECT 1"}},
		{name: "multiple with empty statements", input: "SELECT 1; ; SELECT 2;;", want: []string{"SELECT 1", "SELECT 2"}},
		{name: "only whitespace and semicolons", input: "  ; ; \n ; ", want: []string{}},
		{name: "empty", input: "", want: []string{}},
		{name: "comment only", input: "-- hello\n/* block */\n# hash", want: []string{}},
		{name: "semicolon in single quote", input: "SELECT ';' AS s; SELECT 2;", want: []string{"SELECT ';' AS s", "SELECT 2"}},
		{name: "semicolon in double quote", input: `SELECT "a;b" FROM t; SELECT 2`, want: []string{`SELECT "a;b" FROM t`, "SELECT 2"}},
		{name: "semicolon in backtick", input: "SELECT `a;b` FROM t; SELECT 2", want: []string{"SELECT `a;b` FROM t", "SELECT 2"}},
		{name: "escaped quote", input: `SELECT 'it\'s;ok' FROM t; SELECT 2`, want: []string{`SELECT 'it\'s;ok' FROM t`, "SELECT 2"}},
		{name: "doubled quote", input: "SELECT 'it''s;ok' FROM t; SELECT 2", want: []string{"SELECT 'it''s;ok' FROM t", "SELECT 2"}},
		{name: "doubled backtick", input: "SELECT `a``b;c` FROM t", want: []string{"SELECT `a``b;c` FROM t"}},
		{name: "line comment dash with semicolon", input: "SELECT 1 -- ; comment\n; SELECT 2", want: []string{"SELECT 1 -- ; comment", "SELECT 2"}},
		{name: "line comment hash with semicolon", input: "SELECT 1 # ; comment\n; SELECT 2", want: []string{"SELECT 1 # ; comment", "SELECT 2"}},
		{name: "block comment with semicolon", input: "SELECT 1 /* ; */; SELECT 2", want: []string{"SELECT 1 /* ; */", "SELECT 2"}},
		{name: "comment only statements ignored", input: "SELECT 1; /* nothing */; -- x\n; SELECT 2;", want: []string{"SELECT 1", "SELECT 2"}},
		{name: "leading comment preserved", input: "/* lead */ SELECT 1;", want: []string{"/* lead */ SELECT 1"}},
		{name: "trailing comment after last semicolon ignored", input: "SELECT 1; -- done", want: []string{"SELECT 1"}},
		{name: "multiline statement", input: "SELECT *\nFROM users\nWHERE id = 1;", want: []string{"SELECT *\nFROM users\nWHERE id = 1"}},
		{name: "crlf", input: "SELECT 1;\r\nSELECT 2;\r\n", want: []string{"SELECT 1", "SELECT 2"}},
		{name: "unterminated single quote", input: "SELECT 'abc", wantErr: true},
		{name: "unterminated backtick", input: "SELECT `abc", wantErr: true},
		{name: "unterminated block comment", input: "SELECT /* abc", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SplitStatements(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SplitStatements(%q) 期望报错，实际得到 %#v", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SplitStatements(%q) 报错: %v", tc.input, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SplitStatements(%q) = %#v，期望 %#v", tc.input, got, tc.want)
			}
		})
	}
}

func TestRunBatchEmptyOrInvalidInput(t *testing.T) {
	cfg := ConnConfig{Host: "127.0.0.1", Port: 1, Username: "root"}
	if _, err := RunBatch(context.Background(), cfg, "app", " ; /* c */ ; -- x\n", 200, ""); !errors.Is(err, ErrNoStatements) {
		t.Fatalf("仅空语句应返回 ErrNoStatements，实际 %v", err)
	}
	if _, err := RunBatch(context.Background(), cfg, "app", "SELECT 'unterminated", 200, ""); err == nil {
		t.Fatal("未闭合引号应返回解析错误")
	}
}

func TestRunStatementsParallelKeepsOrderAndRunsConcurrently(t *testing.T) {
	stmts := []string{"s1", "s2", "s3"}
	started := make(chan string, len(stmts))
	release := make(chan struct{})
	done := make(chan []BatchStatementResult, 1)

	go func() {
		done <- runStatementsParallel(context.Background(), DialectMySQL, stmts, func(_ context.Context, stmt string) (*QueryResult, error) {
			started <- stmt
			<-release
			switch stmt {
			case "s1":
				time.Sleep(30 * time.Millisecond)
			case "s2":
				time.Sleep(10 * time.Millisecond)
				return nil, errors.New("boom s2")
			case "s3":
				time.Sleep(20 * time.Millisecond)
			}
			return &QueryResult{StatementType: "query", RowCount: int64(len(stmt))}, nil
		})
	}()

	// 所有语句都应在任意一条返回前启动，证明并行执行而非串行。
	for i := 0; i < len(stmts); i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("语句未并行启动")
		}
	}
	close(release)

	var results []BatchStatementResult
	select {
	case results = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("并行执行超时")
	}
	if len(results) != 3 {
		t.Fatalf("结果数量 = %d，期望 3", len(results))
	}
	for i, want := range stmts {
		if results[i].SQL != want {
			t.Fatalf("results[%d].SQL = %q，期望 %q（应保持输入顺序）", i, results[i].SQL, want)
		}
	}
	if results[0].Status != "success" || results[0].Result == nil || results[0].Result.RowCount != 2 {
		t.Fatalf("results[0] 异常: %+v", results[0])
	}
	if results[1].Status != "error" || !strings.Contains(results[1].Error, "boom s2") || results[1].Result != nil {
		t.Fatalf("results[1] 异常: %+v", results[1])
	}
	if results[2].Status != "success" || results[2].Result == nil || results[2].Result.RowCount != 2 {
		t.Fatalf("results[2] 异常: %+v", results[2])
	}
}

func TestRunBatchInvalidMode(t *testing.T) {
	cfg := ConnConfig{Host: "127.0.0.1", Port: 1, Username: "root"}
	if _, err := RunBatch(context.Background(), cfg, "app", "SELECT 1", 200, "serial"); err == nil {
		t.Fatal("未知执行模式应报错")
	}
}

package dbconsole

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStripSQL(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "trim whitespace", input: "  SELECT * FROM users  ", want: "SELECT * FROM users"},
		{name: "trailing semicolon", input: "SELECT 1;", want: "SELECT 1"},
		{name: "multiple trailing semicolons", input: "SELECT 1 ; ; ", want: "SELECT 1"},
		{name: "line comment dash", input: "-- comment\nSELECT 1", want: "SELECT 1"},
		{name: "line comment hash", input: "# comment\nSELECT 1;", want: "SELECT 1"},
		{name: "block comment", input: "/* c1 */ SELECT /* c2 */ 1", want: "SELECT 1", wantErr: false},
		{name: "semicolon in single quote", input: "SELECT 'a;b' FROM t", want: "SELECT 'a;b' FROM t"},
		{name: "semicolon in double quote", input: `SELECT "a;b" FROM t`, want: `SELECT "a;b" FROM t`},
		{name: "semicolon in backtick", input: "SELECT `a;b` FROM t", want: "SELECT `a;b` FROM t"},
		{name: "escaped quote", input: `SELECT 'it\'s;ok' FROM t;`, want: `SELECT 'it\'s;ok' FROM t`},
		{name: "doubled quote", input: "SELECT 'it''s;ok' FROM t", want: "SELECT 'it''s;ok' FROM t"},
		{name: "doubled backtick", input: "SELECT `a``b` FROM t", want: "SELECT `a``b` FROM t"},
		{name: "trailing comment after semicolon", input: "SELECT 1; -- done", want: "SELECT 1"},
		{name: "block comment with semicolon", input: "SELECT 1 /* ; */", want: "SELECT 1"},
		{name: "empty", input: "   ", want: ""},
		{name: "comment only", input: "-- nothing\n", want: ""},
		{name: "multiple statements", input: "SELECT 1; SELECT 2", wantErr: true},
		{name: "multiple statements with comment", input: "SELECT 1; -- c\nSELECT 2", wantErr: true},
		{name: "multiple statements after trailing semicolon", input: "SELECT 1;;DROP TABLE t", wantErr: true},
		{name: "unterminated single quote", input: "SELECT 'abc", wantErr: true},
		{name: "unterminated backtick", input: "SELECT `abc", wantErr: true},
		{name: "unterminated block comment", input: "SELECT /* abc", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := stripSQL(DialectMySQL, tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("stripSQL(%q) 期望报错，实际得到 %q", tc.input, got)
				}
				if tc.input == "SELECT 1; SELECT 2" && !errors.Is(err, errMultipleStatements) {
					t.Fatalf("期望多语句错误，实际 %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("stripSQL(%q) 报错: %v", tc.input, err)
			}
			if tc.name == "block comment" {
				if strings.Join(strings.Fields(got), " ") != tc.want {
					t.Fatalf("stripSQL(%q) = %q，期望等价于 %q", tc.input, got, tc.want)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("stripSQL(%q) = %q，期望 %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestNormalizeValue(t *testing.T) {
	ts := time.Date(2026, 12, 23, 9, 30, 5, 0, time.UTC)
	cases := []struct {
		name   string
		v      any
		binary bool
		want   any
	}{
		{"nil", nil, false, nil},
		{"text bytes", []byte("hello"), false, "hello"},
		{"binary bytes", []byte{1, 2, 3}, true, "<BLOB 3 bytes>"},
		{"safe int64", int64(9007199254740991), false, int64(9007199254740991)},
		{"unsafe positive int64", int64(9007199254740992), false, "9007199254740992"},
		{"unsafe negative int64", int64(-9007199254740992), false, "-9007199254740992"},
		{"safe uint64", uint64(100), false, uint64(100)},
		{"unsafe uint64", uint64(9007199254740992), false, "9007199254740992"},
		{"time", ts, false, "2026-12-23 09:30:05"},
		{"bool", true, false, true},
		{"float", 3.25, false, 3.25},
		{"string", "x", false, "x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeValue(tc.v, tc.binary)
			if got != tc.want {
				t.Fatalf("normalizeValue(%#v, %v) = %#v，期望 %#v", tc.v, tc.binary, got, tc.want)
			}
		})
	}
}

func TestFirstKeyword(t *testing.T) {
	cases := map[string]string{
		"SELECT * FROM t":                      "select",
		"  insert into t":                      "insert",
		"WITH x AS (SELECT 1) SELECT * FROM x": "with",
		"DESC users":                           "desc",
		"(SELECT 1)":                           "",
		"":                                     "",
	}
	for input, want := range cases {
		if got := firstKeyword(input); got != want {
			t.Fatalf("firstKeyword(%q) = %q，期望 %q", input, got, want)
		}
	}
}

func TestClampLimit(t *testing.T) {
	cases := map[int]int{-1: DefaultQueryLimit, 0: DefaultQueryLimit, 100: 100, 1000: MaxQueryLimit, 5000: MaxQueryLimit}
	for input, want := range cases {
		if got := clampLimit(input); got != want {
			t.Fatalf("clampLimit(%d) = %d，期望 %d", input, got, want)
		}
	}
}

func TestIsBinaryType(t *testing.T) {
	for _, dt := range []string{"blob", "LONGBLOB", "varbinary", "bit", "geometry", "point"} {
		if !isBinaryType(DialectMySQL, dt) {
			t.Fatalf("isBinaryType(%q) 应为 true", dt)
		}
	}
	for _, dt := range []string{"varchar", "int", "bigint", "text", "json", "decimal", ""} {
		if isBinaryType(DialectMySQL, dt) {
			t.Fatalf("isBinaryType(%q) 应为 false", dt)
		}
	}
}

// ---------- Apply 事务测试（内存桩驱动，不依赖真实 MySQL） ----------

type stubResult struct{ lastID, affected int64 }

func (r stubResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r stubResult) RowsAffected() (int64, error) { return r.affected, nil }

type stubDriver struct {
	mu         sync.Mutex
	executed   []string
	failSubstr string
	commits    int
	rollbacks  int
}

func (d *stubDriver) Open(string) (driver.Conn, error) { return &stubConn{drv: d}, nil }

type stubConn struct{ drv *stubDriver }

func (c *stubConn) Prepare(query string) (driver.Stmt, error) {
	return &stubStmt{drv: c.drv, query: query}, nil
}
func (c *stubConn) Close() error              { return nil }
func (c *stubConn) Begin() (driver.Tx, error) { return &stubTx{drv: c.drv}, nil }

type stubTx struct{ drv *stubDriver }

func (t *stubTx) Commit() error {
	t.drv.mu.Lock()
	defer t.drv.mu.Unlock()
	t.drv.commits++
	return nil
}
func (t *stubTx) Rollback() error {
	t.drv.mu.Lock()
	defer t.drv.mu.Unlock()
	t.drv.rollbacks++
	return nil
}

type stubStmt struct {
	drv   *stubDriver
	query string
}

func (s *stubStmt) Close() error  { return nil }
func (s *stubStmt) NumInput() int { return -1 }
func (s *stubStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.exec(s.query)
}
func (s *stubStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.exec(s.query)
}
func (s *stubStmt) Query(args []driver.Value) (driver.Rows, error) {
	return nil, errors.New("not supported")
}
func (s *stubStmt) exec(query string) (driver.Result, error) {
	s.drv.mu.Lock()
	defer s.drv.mu.Unlock()
	s.drv.executed = append(s.drv.executed, query)
	if s.drv.failSubstr != "" && strings.Contains(query, s.drv.failSubstr) {
		return nil, fmt.Errorf("simulated failure on %s", query)
	}
	return stubResult{lastID: 1, affected: 1}, nil
}

var (
	stubDriverOnce sync.Once
	stubDriverName string
)

func openStubDB(drv *stubDriver) *sql.DB {
	stubDriverOnce.Do(func() {
		stubDriverName = fmt.Sprintf("dbconsole-stub-%d", time.Now().UnixNano())
		sql.Register(stubDriverName, &stubDriver{})
	})
	// 重新注册以绑定本次测试的 drv：通过包装一层固定名称不可行，直接注册唯一名称。
	name := fmt.Sprintf("%s-%d", stubDriverName, time.Now().UnixNano())
	sql.Register(name, drv)
	db, err := sql.Open(name, "")
	if err != nil {
		panic(err)
	}
	return db
}

func TestApplyCommitsAllStatements(t *testing.T) {
	drv := &stubDriver{}
	db := openStubDB(drv)
	defer db.Close()

	stmts := []BuiltStatement{
		{Kind: "UPDATE", SQL: "UPDATE t SET a = ? WHERE id = ?", Args: []any{"x", "1"}},
		{Kind: "INSERT", SQL: "INSERT INTO t (a) VALUES (?)", Args: []any{"y"}},
		{Kind: "DELETE", SQL: "DELETE FROM t WHERE id = ?", Args: []any{"2"}},
	}
	updated, inserted, deleted, err := Apply(context.Background(), db, stmts)
	if err != nil {
		t.Fatalf("Apply 失败: %v", err)
	}
	if updated != 1 || inserted != 1 || deleted != 1 {
		t.Fatalf("计数 = (%d,%d,%d)，期望 (1,1,1)", updated, inserted, deleted)
	}
	if len(drv.executed) != 3 {
		t.Fatalf("执行语句数 = %d，期望 3", len(drv.executed))
	}
	if drv.commits != 1 || drv.rollbacks != 0 {
		t.Fatalf("commits=%d rollbacks=%d，期望 1/0", drv.commits, drv.rollbacks)
	}
}

func TestApplyRollsBackOnFailure(t *testing.T) {
	drv := &stubDriver{failSubstr: "FAIL"}
	db := openStubDB(drv)
	defer db.Close()

	stmts := []BuiltStatement{
		{Kind: "UPDATE", SQL: "UPDATE t SET a = ? WHERE id = ?", Args: []any{"x", "1"}},
		{Kind: "INSERT", SQL: "INSERT FAIL INTO t (a) VALUES (?)", Args: []any{"y"}},
		{Kind: "DELETE", SQL: "DELETE FROM t WHERE id = ?", Args: []any{"2"}},
	}
	updated, inserted, deleted, err := Apply(context.Background(), db, stmts)
	if err == nil {
		t.Fatal("期望 Apply 报错")
	}
	if !strings.Contains(err.Error(), "INSERT 执行失败") {
		t.Fatalf("错误 = %q，期望包含 INSERT 执行失败", err.Error())
	}
	if updated != 0 || inserted != 0 || deleted != 0 {
		t.Fatalf("失败时计数 = (%d,%d,%d)，期望全 0", updated, inserted, deleted)
	}
	if len(drv.executed) != 2 {
		t.Fatalf("执行语句数 = %d，期望 2（第三条不应执行）", len(drv.executed))
	}
	if drv.commits != 0 || drv.rollbacks != 1 {
		t.Fatalf("commits=%d rollbacks=%d，期望 0/1", drv.commits, drv.rollbacks)
	}
}

func TestApplyEmptyStatementsIsNoop(t *testing.T) {
	drv := &stubDriver{}
	db := openStubDB(drv)
	defer db.Close()
	u, i, d, err := Apply(context.Background(), db, nil)
	if err != nil || u != 0 || i != 0 || d != 0 {
		t.Fatalf("空语句 Apply = (%d,%d,%d,%v)", u, i, d, err)
	}
	if drv.commits != 0 || drv.rollbacks != 0 {
		t.Fatalf("空语句不应开启事务")
	}
}

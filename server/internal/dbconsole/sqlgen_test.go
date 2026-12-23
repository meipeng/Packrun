package dbconsole

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestExtractSingleTable(t *testing.T) {
	cases := []struct {
		name   string
		sql    string
		schema string
		table  string
		ok     bool
	}{
		{"simple", "SELECT * FROM users", "", "users", true},
		{"qualified", "select id, name from `app_db`.`users` where id = 1 order by id limit 10", "app_db", "users", true},
		{"bare qualified", "SELECT * FROM app_db.users LIMIT 5", "app_db", "users", true},
		{"alias bare", "SELECT * FROM users u WHERE u.id > 5", "", "users", true},
		{"alias as", "SELECT * FROM users AS u ORDER BY u.id", "", "users", true},
		{"for update", "SELECT * FROM users FOR UPDATE", "", "users", true},
		{"trailing semicolon", "SELECT * FROM users;", "", "users", true},
		{"spaces in ident", "SELECT * FROM `my db`.`user table`", "my db", "user table", true},
		{"from in string literal", "SELECT 'from' AS x FROM users", "", "users", true},
		{"join rejected", "SELECT * FROM a JOIN b ON a.id = b.id", "", "", false},
		{"multi table rejected", "SELECT * FROM a, b", "", "", false},
		{"multi table alias rejected", "SELECT * FROM a x, b y", "", "", false},
		{"with rejected", "WITH x AS (SELECT 1) SELECT * FROM x", "", "", false},
		{"union rejected", "SELECT * FROM a UNION SELECT * FROM b", "", "", false},
		{"distinct rejected", "SELECT DISTINCT name FROM users", "", "", false},
		{"group by rejected", "SELECT * FROM users GROUP BY id", "", "", false},
		{"having rejected", "SELECT * FROM users HAVING count(*) > 1", "", "", false},
		{"update rejected", "UPDATE users SET name = 'x'", "", "", false},
		{"insert rejected", "INSERT INTO users (name) VALUES ('x')", "", "", false},
		{"subquery in from rejected", "SELECT * FROM (SELECT * FROM users) x", "", "", false},
		{"multiple statements rejected", "SELECT * FROM a; DROP TABLE b", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema, table, ok := ExtractSingleTable(tc.sql)
			if ok != tc.ok || schema != tc.schema || table != tc.table {
				t.Fatalf("ExtractSingleTable(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.sql, schema, table, ok, tc.schema, tc.table, tc.ok)
			}
		})
	}
}

func TestQuoteIdentAndQualifiedTable(t *testing.T) {
	if got := QuoteIdent(DialectMySQL, "users"); got != "`users`" {
		t.Fatalf("QuoteIdent(users) = %q", got)
	}
	if got := QuoteIdent(DialectMySQL, "a`b"); got != "`a``b`" {
		t.Fatalf("QuoteIdent(a`b) = %q", got)
	}
	if got := QualifiedTable(DialectMySQL, "app", "users"); got != "`app`.`users`" {
		t.Fatalf("QualifiedTable = %q", got)
	}
	if got := QualifiedTable(DialectMySQL, "", "users"); got != "`users`" {
		t.Fatalf("QualifiedTable empty schema = %q", got)
	}
}

func TestSQLLiteral(t *testing.T) {
	intCol := ColumnMeta{Name: "id", DataType: "bigint"}
	strCol := ColumnMeta{Name: "name", DataType: "varchar"}
	decCol := ColumnMeta{Name: "amount", DataType: "decimal"}
	cases := []struct {
		name string
		v    any
		col  ColumnMeta
		want string
	}{
		{"nil", nil, intCol, "NULL"},
		{"bool true", true, strCol, "TRUE"},
		{"bool false", false, intCol, "FALSE"},
		{"json number int col", json.Number("123"), intCol, "123"},
		{"json number big int col", json.Number("9007199254740993"), intCol, "9007199254740993"},
		{"json number varchar col", json.Number("123"), strCol, "'123'"},
		{"json number decimal col", json.Number("12.50"), decCol, "12.50"},
		{"json number non numeric", json.Number("12abc"), intCol, "'12abc'"},
		{"int64 int col", int64(42), intCol, "42"},
		{"int64 varchar col", int64(42), strCol, "'42'"},
		{"float decimal col", 1.5, decCol, "1.5"},
		{"float varchar col", 1.5, strCol, "'1.5'"},
		{"negative number", json.Number("-7"), intCol, "-7"},
		{"string on int col", "12", intCol, "'12'"},
		{"string escape", "O'Reilly\\n\n\r\x00\x1a", strCol, `'O\'Reilly\\n\n\r\0\Z'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sqlLiteral(DialectMySQL, tc.v, tc.col); got != tc.want {
				t.Fatalf("sqlLiteral(%#v) = %q, want %q", tc.v, got, tc.want)
			}
		})
	}
}

func buildTestMeta() *TableMeta {
	return &TableMeta{
		Schema: "app",
		Table:  "users",
		Columns: []ColumnMeta{
			{Name: "id", DataType: "bigint", PrimaryKey: true, AutoIncrement: true},
			{Name: "name", DataType: "varchar", Nullable: true},
			{Name: "age", DataType: "int", Nullable: true},
			{Name: "bio", DataType: "text", Nullable: true, Generated: true, ReadOnly: true},
			{Name: "avatar", DataType: "blob", Nullable: true, Binary: true, ReadOnly: true},
		},
		PrimaryKeys: []string{"id"},
	}
}

func TestBuildChangesUpdateInsertDelete(t *testing.T) {
	meta := buildTestMeta()
	req := ChangesRequest{
		Database: "app",
		Table:    "users",
		Updates: []RowUpdate{{
			Keys:    map[string]any{"id": json.Number("7")},
			Changes: map[string]any{"name": "O'Reilly", "age": nil},
		}},
		Inserts: []map[string]any{
			{"name": "Alice", "age": json.Number("30")},
		},
		Deletes: []RowDelete{
			{Keys: map[string]any{"id": json.Number("9")}},
		},
	}

	stmts, err := BuildChanges(DialectMySQL, meta, req)
	if err != nil {
		t.Fatalf("BuildChanges 失败: %v", err)
	}
	if len(stmts) != 3 {
		t.Fatalf("语句数 = %d，期望 3", len(stmts))
	}

	up := stmts[0]
	if up.Kind != "UPDATE" {
		t.Fatalf("stmts[0].Kind = %q", up.Kind)
	}
	wantUpSQL := "UPDATE `app`.`users` SET `name` = ?, `age` = ? WHERE `id` = ? LIMIT 1"
	if up.SQL != wantUpSQL {
		t.Fatalf("UPDATE SQL = %q, want %q", up.SQL, wantUpSQL)
	}
	wantUpArgs := []any{"O'Reilly", nil, "7"}
	if !reflect.DeepEqual(up.Args, wantUpArgs) {
		t.Fatalf("UPDATE Args = %#v, want %#v", up.Args, wantUpArgs)
	}
	wantUpPreview := "UPDATE `app`.`users` SET `name` = 'O\\'Reilly', `age` = NULL WHERE `id` = 7 LIMIT 1"
	if up.Preview != wantUpPreview {
		t.Fatalf("UPDATE Preview = %q, want %q", up.Preview, wantUpPreview)
	}

	ins := stmts[1]
	if ins.Kind != "INSERT" {
		t.Fatalf("stmts[1].Kind = %q", ins.Kind)
	}
	wantInsSQL := "INSERT INTO `app`.`users` (`name`, `age`) VALUES (?, ?)"
	if ins.SQL != wantInsSQL {
		t.Fatalf("INSERT SQL = %q, want %q", ins.SQL, wantInsSQL)
	}
	wantInsArgs := []any{"Alice", "30"}
	if !reflect.DeepEqual(ins.Args, wantInsArgs) {
		t.Fatalf("INSERT Args = %#v, want %#v", ins.Args, wantInsArgs)
	}
	wantInsPreview := "INSERT INTO `app`.`users` (`name`, `age`) VALUES ('Alice', 30)"
	if ins.Preview != wantInsPreview {
		t.Fatalf("INSERT Preview = %q, want %q", ins.Preview, wantInsPreview)
	}

	del := stmts[2]
	if del.Kind != "DELETE" {
		t.Fatalf("stmts[2].Kind = %q", del.Kind)
	}
	wantDelSQL := "DELETE FROM `app`.`users` WHERE `id` = ? LIMIT 1"
	if del.SQL != wantDelSQL {
		t.Fatalf("DELETE SQL = %q, want %q", del.SQL, wantDelSQL)
	}
	if !reflect.DeepEqual(del.Args, []any{"9"}) {
		t.Fatalf("DELETE Args = %#v", del.Args)
	}
	wantDelPreview := "DELETE FROM `app`.`users` WHERE `id` = 9 LIMIT 1"
	if del.Preview != wantDelPreview {
		t.Fatalf("DELETE Preview = %q, want %q", del.Preview, wantDelPreview)
	}

	set := SetFromStatements(stmts)
	if len(set.Updates) != 1 || len(set.Inserts) != 1 || len(set.Deletes) != 1 {
		t.Fatalf("SetFromStatements = %+v", set)
	}
	if set.Updates[0] != wantUpPreview || set.Inserts[0] != wantInsPreview || set.Deletes[0] != wantDelPreview {
		t.Fatalf("SetFromStatements 内容不匹配: %+v", set)
	}
}

func TestBuildChangesCompositePrimaryKeyOrder(t *testing.T) {
	meta := &TableMeta{
		Schema: "app",
		Table:  "members",
		Columns: []ColumnMeta{
			{Name: "b", DataType: "int", PrimaryKey: true},
			{Name: "a", DataType: "int", PrimaryKey: true},
			{Name: "note", DataType: "varchar"},
		},
		PrimaryKeys: []string{"a", "b"},
	}
	req := ChangesRequest{
		Database: "app",
		Table:    "members",
		Deletes:  []RowDelete{{Keys: map[string]any{"b": json.Number("2"), "a": json.Number("1")}}},
	}
	stmts, err := BuildChanges(DialectMySQL, meta, req)
	if err != nil {
		t.Fatalf("BuildChanges 失败: %v", err)
	}
	wantSQL := "DELETE FROM `app`.`members` WHERE `a` = ? AND `b` = ? LIMIT 1"
	if stmts[0].SQL != wantSQL {
		t.Fatalf("SQL = %q, want %q", stmts[0].SQL, wantSQL)
	}
	if !reflect.DeepEqual(stmts[0].Args, []any{"1", "2"}) {
		t.Fatalf("Args = %#v", stmts[0].Args)
	}
	wantPreview := "DELETE FROM `app`.`members` WHERE `a` = 1 AND `b` = 2 LIMIT 1"
	if stmts[0].Preview != wantPreview {
		t.Fatalf("Preview = %q, want %q", stmts[0].Preview, wantPreview)
	}
}

func TestBuildChangesValidationErrors(t *testing.T) {
	meta := buildTestMeta()
	cases := []struct {
		name string
		req  ChangesRequest
		want string
	}{
		{
			name: "no operations",
			req:  ChangesRequest{Database: "app", Table: "users"},
			want: "没有需要保存的更改",
		},
		{
			name: "unknown update field",
			req: ChangesRequest{Updates: []RowUpdate{{
				Keys: map[string]any{"id": 1}, Changes: map[string]any{"nope": "x"},
			}}},
			want: "未知字段：nope",
		},
		{
			name: "generated column update",
			req: ChangesRequest{Updates: []RowUpdate{{
				Keys: map[string]any{"id": 1}, Changes: map[string]any{"bio": "x"},
			}}},
			want: "字段 bio 为生成列，不能修改",
		},
		{
			name: "binary column update",
			req: ChangesRequest{Updates: []RowUpdate{{
				Keys: map[string]any{"id": 1}, Changes: map[string]any{"avatar": "x"},
			}}},
			want: "字段 avatar 为二进制只读字段，不能修改",
		},
		{
			name: "empty changes",
			req:  ChangesRequest{Updates: []RowUpdate{{Keys: map[string]any{"id": 1}}}},
			want: "更新语句缺少修改字段",
		},
		{
			name: "empty insert row",
			req:  ChangesRequest{Inserts: []map[string]any{{}}},
			want: "新增行缺少字段",
		},
		{
			name: "generated column insert",
			req:  ChangesRequest{Inserts: []map[string]any{{"bio": "x"}}},
			want: "字段 bio 为生成列，不能写入",
		},
		{
			name: "unknown insert field",
			req:  ChangesRequest{Inserts: []map[string]any{{"nope": "x"}}},
			want: "未知字段：nope",
		},
		{
			name: "update missing primary key",
			req: ChangesRequest{Updates: []RowUpdate{{
				Keys: map[string]any{}, Changes: map[string]any{"name": "x"},
			}}},
			want: "缺少主键条件",
		},
		{
			name: "update nil primary key",
			req: ChangesRequest{Updates: []RowUpdate{{
				Keys: map[string]any{"id": nil}, Changes: map[string]any{"name": "x"},
			}}},
			want: "缺少主键字段 id",
		},
		{
			name: "update unknown key field",
			req: ChangesRequest{Updates: []RowUpdate{{
				Keys: map[string]any{"id": 1, "nope": 2}, Changes: map[string]any{"name": "x"},
			}}},
			want: "未知字段：nope",
		},
		{
			name: "update non primary key field in keys",
			req: ChangesRequest{Updates: []RowUpdate{{
				Keys: map[string]any{"id": 1, "name": "x"}, Changes: map[string]any{"name": "y"},
			}}},
			want: "主键条件包含非主键字段：name",
		},
		{
			name: "delete missing primary key",
			req:  ChangesRequest{Deletes: []RowDelete{{Keys: map[string]any{}}}},
			want: "缺少主键条件",
		},
		{
			name: "delete missing primary key column",
			req:  ChangesRequest{Deletes: []RowDelete{{Keys: map[string]any{"name": "x"}}}},
			want: "主键条件包含非主键字段：name",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildChanges(DialectMySQL, meta, tc.req)
			if err == nil {
				t.Fatalf("期望报错 %q，实际成功", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误 = %q，期望包含 %q", err.Error(), tc.want)
			}
		})
	}
}

func TestSetFromStatementsEmptySlices(t *testing.T) {
	set := SetFromStatements(nil)
	if set.Updates == nil || set.Inserts == nil || set.Deletes == nil {
		t.Fatalf("空语句集应返回非 nil 空切片: %+v", set)
	}
	if len(set.Updates) != 0 || len(set.Inserts) != 0 || len(set.Deletes) != 0 {
		t.Fatalf("空语句集不应包含语句: %+v", set)
	}
}

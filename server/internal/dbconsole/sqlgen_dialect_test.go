package dbconsole

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestBuildChangesDialectQuotingAndPlaceholders(t *testing.T) {
	meta := &TableMeta{
		Schema: "APP",
		Table:  "USERS",
		Columns: []ColumnMeta{
			{Name: "ID", DataType: "NUMBER", PrimaryKey: true, AutoIncrement: true},
			{Name: "NAME", DataType: "VARCHAR2", Nullable: true},
			{Name: "CREATED_AT", DataType: "DATE", Nullable: true},
		},
		PrimaryKeys: []string{"ID"},
	}
	req := ChangesRequest{
		Updates: []RowUpdate{{
			Keys:    map[string]any{"ID": json.Number("7")},
			Changes: map[string]any{"NAME": "O'Reilly", "CREATED_AT": "2026-12-23 10:20:30"},
		}},
		Inserts: []map[string]any{
			{"ID": nil, "NAME": "Alice"},
		},
		Deletes: []RowDelete{{Keys: map[string]any{"ID": json.Number("9")}}},
	}

	// Oracle：双引号标识符、:N 占位符、无 LIMIT 后缀、日期参数转 time.Time。
	oracleStmts, err := BuildChanges(DialectOracle, meta, req)
	if err != nil {
		t.Fatalf("Oracle BuildChanges 失败: %v", err)
	}
	if got, want := oracleStmts[0].SQL, `UPDATE "APP"."USERS" SET "NAME" = :1, "CREATED_AT" = :2 WHERE "ID" = :3`; got != want {
		t.Fatalf("Oracle UPDATE SQL = %q, want %q", got, want)
	}
	if _, ok := oracleStmts[0].Args[1].(time.Time); !ok {
		t.Fatalf("Oracle 日期参数应绑定为 time.Time，实际 %T", oracleStmts[0].Args[1])
	}
	if got, want := oracleStmts[0].Preview, `UPDATE "APP"."USERS" SET "NAME" = 'O''Reilly', "CREATED_AT" = '2026-12-23 10:20:30' WHERE "ID" = 7`; got != want {
		t.Fatalf("Oracle UPDATE Preview = %q, want %q", got, want)
	}
	if got, want := oracleStmts[1].SQL, `INSERT INTO "APP"."USERS" ("NAME") VALUES (:1)`; got != want {
		t.Fatalf("Oracle INSERT SQL = %q, want %q（自增主键留空应省略）", got, want)
	}
	if got, want := oracleStmts[2].SQL, `DELETE FROM "APP"."USERS" WHERE "ID" = :1`; got != want {
		t.Fatalf("Oracle DELETE SQL = %q, want %q", got, want)
	}
	if !reflect.DeepEqual(oracleStmts[2].Args, []any{"9"}) {
		t.Fatalf("Oracle DELETE Args = %#v", oracleStmts[2].Args)
	}

	// 达梦：与 Oracle 类似但使用 ? 占位符。
	dmStmts, err := BuildChanges(DialectDM, meta, req)
	if err != nil {
		t.Fatalf("达梦 BuildChanges 失败: %v", err)
	}
	if got, want := dmStmts[2].SQL, `DELETE FROM "APP"."USERS" WHERE "ID" = ?`; got != want {
		t.Fatalf("达梦 DELETE SQL = %q, want %q", got, want)
	}

	// SQL Server：方括号标识符、@pN 占位符、三段式库名、日期按字符串参数绑定。
	ssMeta := &TableMeta{
		Schema:       "HR",
		ObjectSchema: "dbo",
		Table:        "USERS",
		Columns: []ColumnMeta{
			{Name: "id", DataType: "int", PrimaryKey: true, AutoIncrement: true},
			{Name: "name", DataType: "nvarchar", Nullable: true},
			{Name: "created_at", DataType: "datetime2", Nullable: true},
		},
		PrimaryKeys: []string{"id"},
	}
	ssReq := ChangesRequest{
		Updates: []RowUpdate{{
			Keys:    map[string]any{"id": json.Number("7")},
			Changes: map[string]any{"name": "O'Reilly", "created_at": "2026-12-23 10:20:30"},
		}},
	}
	ssStmts, err := BuildChanges(DialectSQLServer, ssMeta, ssReq)
	if err != nil {
		t.Fatalf("SQL Server BuildChanges 失败: %v", err)
	}
	get := ssStmts[0]
	if got, want := get.SQL, `UPDATE [HR].[dbo].[USERS] SET [name] = @p1, [created_at] = @p2 WHERE [id] = @p3`; got != want {
		t.Fatalf("SQL Server UPDATE SQL = %q, want %q", got, want)
	}
	if got, want := get.Preview, `UPDATE [HR].[dbo].[USERS] SET [name] = N'O''Reilly', [created_at] = N'2026-12-23 10:20:30' WHERE [id] = 7`; got != want {
		t.Fatalf("SQL Server UPDATE Preview = %q, want %q", got, want)
	}
	if _, ok := get.Args[1].(string); !ok {
		t.Fatalf("SQL Server 日期参数应保留字符串，实际 %T", get.Args[1])
	}
}

func TestBuildChangesOracleSequenceDefaultAndNullAutoIncrement(t *testing.T) {
	meta := &TableMeta{
		Schema: "APP",
		Table:  "ORDERS",
		Columns: []ColumnMeta{
			{Name: "ID", DataType: "NUMBER", PrimaryKey: true, AutoIncrement: true, Sequence: "SEQ_ORDERS"},
			{Name: "TITLE", DataType: "VARCHAR2"},
		},
		PrimaryKeys: []string{"ID"},
	}
	stmts, err := BuildChanges(DialectOracle, meta, ChangesRequest{
		Inserts: []map[string]any{{"ID": nil, "TITLE": "订单"}},
	})
	if err != nil {
		t.Fatalf("BuildChanges 失败: %v", err)
	}
	if got, want := stmts[0].SQL, `INSERT INTO "APP"."ORDERS" ("TITLE") VALUES (:1)`; got != want {
		t.Fatalf("INSERT SQL = %q, want %q", got, want)
	}
}

func TestBuildChangesDialectSelectTail(t *testing.T) {
	cases := []struct {
		d             Dialect
		sql           string
		schema, table string
		ok            bool
	}{
		{DialectOracle, `SELECT * FROM "APP"."USERS" WHERE ROWNUM <= 10`, "APP", "USERS", true},
		{DialectOracle, `SELECT * FROM "APP"."USERS" ORDER BY "ID" FETCH FIRST 10 ROWS ONLY`, "APP", "USERS", true},
		{DialectDM, `SELECT * FROM "APP"."USERS" LIMIT 10 OFFSET 0`, "APP", "USERS", true},
		{DialectSQLServer, `SELECT TOP (10) * FROM [dbo].[USERS] ORDER BY [id]`, "dbo", "USERS", true},
		{DialectSQLServer, `SELECT * FROM [HR].[dbo].[USERS] WHERE [id] = 1`, "HR", "USERS", true},
		{DialectSQLServer, `SELECT * FROM a JOIN b ON a.id = b.id`, "", "", false},
		{DialectOracle, `SELECT * FROM "APP"."USERS" OFFSET 10 ROWS FETCH NEXT 10 ROWS ONLY`, "APP", "USERS", true},
	}
	for _, tc := range cases {
		schema, table, ok := extractSingleTable(tc.d, tc.sql)
		if ok != tc.ok || schema != tc.schema || table != tc.table {
			t.Fatalf("extractSingleTable(%s, %q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.d, tc.sql, schema, table, ok, tc.schema, tc.table, tc.ok)
		}
	}
}

func TestBuildChangesSQLServerInsertTopLevel(t *testing.T) {
	meta := &TableMeta{
		Schema:       "HR",
		ObjectSchema: "sales",
		Table:        "ORDER ITEMS",
		Columns: []ColumnMeta{
			{Name: "id", DataType: "int", PrimaryKey: true, AutoIncrement: true},
			{Name: "qty", DataType: "int"},
		},
		PrimaryKeys: []string{"id"},
	}
	stmts, err := BuildChanges(DialectSQLServer, meta, ChangesRequest{
		Inserts: []map[string]any{{"id": nil, "qty": json.Number("3")}},
	})
	if err != nil {
		t.Fatalf("BuildChanges 失败: %v", err)
	}
	if got, want := stmts[0].SQL, `INSERT INTO [HR].[sales].[ORDER ITEMS] ([qty]) VALUES (@p1)`; got != want {
		t.Fatalf("INSERT SQL = %q, want %q", got, want)
	}
	if got, want := stmts[0].Preview, `INSERT INTO [HR].[sales].[ORDER ITEMS] ([qty]) VALUES (3)`; got != want {
		t.Fatalf("INSERT Preview = %q, want %q", got, want)
	}
}

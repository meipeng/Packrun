package dbconsole

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"

	dm "gitee.com/chunanyong/dm"
	"github.com/go-sql-driver/mysql"
	mssql "github.com/microsoft/go-mssqldb"
	network "github.com/sijms/go-ora/v2/network"
)

func TestNormalizeDialectAndCapabilities(t *testing.T) {
	cases := map[string]Dialect{
		"":           DialectMySQL,
		"mysql":      DialectMySQL,
		"MariaDB":    DialectMySQL,
		"postgres":   DialectPostgres,
		"postgresql": DialectPostgres,
		"pg":         DialectPostgres,
		"oracle":     DialectOracle,
		"ORA":        DialectOracle,
		"dm":         DialectDM,
		"DM8":        DialectDM,
		"dameng":     DialectDM,
		"达梦":         DialectDM,
		"sqlserver":  DialectSQLServer,
		"mssql":      DialectSQLServer,
		"sql_server": DialectSQLServer,
		"sql-server": DialectSQLServer,
		"SQLSRV":     DialectSQLServer,
		"unknown-db": Dialect("unknown-db"),
	}
	for raw, want := range cases {
		if got := NormalizeDialect(raw); got != want {
			t.Fatalf("NormalizeDialect(%q) = %q, want %q", raw, got, want)
		}
	}
	if IsSupportedDialect(Dialect("unknown-db")) {
		t.Fatal("未知类型不应判定为受支持")
	}
	if got := DialectLabel(DialectDM); got != "达梦" {
		t.Fatalf("DialectLabel(dm) = %q", got)
	}
	if got := DialectLabel(DialectSQLServer); got != "SQL Server" {
		t.Fatalf("DialectLabel(sqlserver) = %q", got)
	}
	ports := map[Dialect]int{
		DialectMySQL: 3306, DialectPostgres: 5432, DialectOracle: 1521, DialectDM: 5236, DialectSQLServer: 1433,
	}
	for d, want := range ports {
		if got := DefaultPort(d); got != want {
			t.Fatalf("DefaultPort(%s) = %d, want %d", d, got, want)
		}
	}
	if got := DefaultPort("nope"); got != 0 {
		t.Fatalf("未知类型默认端口应为 0，实际 %d", got)
	}
}

func TestBindPlaceholder(t *testing.T) {
	cases := []struct {
		d    Dialect
		want string
	}{
		{DialectMySQL, "?"},
		{DialectDM, "?"},
		{DialectPostgres, "$3"},
		{DialectOracle, ":3"},
		{DialectSQLServer, "@p3"},
	}
	for _, tc := range cases {
		if got := bindPlaceholder(tc.d, 3); got != tc.want {
			t.Fatalf("bindPlaceholder(%s, 3) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestQuoteIdentByDialect(t *testing.T) {
	cases := []struct {
		d    Dialect
		name string
		want string
		qual string
	}{
		{DialectMySQL, "user`x", "`user``x`", "`app`.`user``x`"},
		{DialectPostgres, `a"b`, `"a""b"`, `"app"."a""b"`},
		{DialectOracle, `emp`, `"emp"`, `"APP"."emp"`},
		{DialectDM, `emp`, `"emp"`, `"APP"."emp"`},
		{DialectSQLServer, "a]b", "[a]]b]", "[dbo].[a]]b]"},
	}
	for _, tc := range cases {
		if got := QuoteIdent(tc.d, tc.name); got != tc.want {
			t.Fatalf("QuoteIdent(%s, %q) = %q, want %q", tc.d, tc.name, got, tc.want)
		}
		if got := QualifiedTable(tc.d, "app", tc.name); tc.d != DialectSQLServer {
			want := QuoteIdent(tc.d, "app") + "." + tc.want
			if got != want {
				t.Fatalf("QualifiedTable(%s) = %q, want %q", tc.d, got, want)
			}
		}
	}
	if got := QualifiedTable(DialectOracle, "APP", "USERS"); got != `"APP"."USERS"` {
		t.Fatalf("QualifiedTable(Oracle) = %q", got)
	}
	if got := QualifiedTable(DialectSQLServer, "db", "users"); got != "[db].[users]" {
		t.Fatalf("QualifiedTable(SQLServer) = %q", got)
	}
	if got := QualifiedTable(DialectDM, "APP", "USERS"); got != `"APP"."USERS"` {
		t.Fatalf("QualifiedTable(DM) = %q", got)
	}
}

func TestCanonicalTypeMapping(t *testing.T) {
	cases := []struct {
		d    Dialect
		raw  string
		want string
	}{
		// Oracle
		{DialectOracle, "NUMBER", LogicalDecimal},
		{DialectOracle, "NUMBER(10,2)", LogicalDecimal},
		{DialectOracle, "VARCHAR2", LogicalString},
		{DialectOracle, "NVARCHAR2(100)", LogicalString},
		{DialectOracle, "CLOB", LogicalString},
		{DialectOracle, "BLOB", LogicalBinary},
		{DialectOracle, "RAW", LogicalBinary},
		{DialectOracle, "LONG RAW", LogicalBinary},
		{DialectOracle, "DATE", LogicalDateTime},
		{DialectOracle, "TIMESTAMP(6)", LogicalTimestamp},
		{DialectOracle, "TIMESTAMP(6) WITH TIME ZONE", LogicalTimestamp},
		{DialectOracle, "BINARY_FLOAT", LogicalFloat},
		// 达梦
		{DialectDM, "VARCHAR2", LogicalString},
		{DialectDM, "NUMBER(12)", LogicalDecimal},
		{DialectDM, "INT", LogicalInteger},
		{DialectDM, "BIGINT", LogicalInteger},
		{DialectDM, "DATETIME", LogicalDateTime},
		{DialectDM, "TIMESTAMP", LogicalTimestamp},
		{DialectDM, "BLOB", LogicalBinary},
		{DialectDM, "VARBINARY", LogicalBinary},
		{DialectDM, "BIT", LogicalBoolean},
		{DialectDM, "CLOB", LogicalString},
		// SQL Server
		{DialectSQLServer, "NVARCHAR", LogicalString},
		{DialectSQLServer, "TEXT", LogicalString},
		{DialectSQLServer, "INT", LogicalInteger},
		{DialectSQLServer, "DECIMAL", LogicalDecimal},
		{DialectSQLServer, "MONEY", LogicalDecimal},
		{DialectSQLServer, "BIT", LogicalBoolean},
		{DialectSQLServer, "DATETIME2", LogicalDateTime},
		{DialectSQLServer, "DATETIMEOFFSET", LogicalTimestamp},
		{DialectSQLServer, "UNIQUEIDENTIFIER", LogicalUUID},
		{DialectSQLServer, "VARBINARY", LogicalBinary},
		{DialectSQLServer, "IMAGE", LogicalBinary},
		{DialectSQLServer, "TIMESTAMP", LogicalBinary},
		{DialectSQLServer, "ROWVERSION", LogicalBinary},
		// MySQL / PostgreSQL 回归
		{DialectMySQL, "bit", LogicalBinary},
		{DialectMySQL, "datetime", LogicalDateTime},
		{DialectPostgres, "bytea", LogicalBinary},
		{DialectPostgres, "timestamp with time zone", LogicalTimestamp},
		{DialectPostgres, "uuid", LogicalUUID},
	}
	for _, tc := range cases {
		if got := CanonicalType(tc.d, tc.raw); got != tc.want {
			t.Fatalf("CanonicalType(%s, %q) = %q, want %q", tc.d, tc.raw, got, tc.want)
		}
	}
}

func TestTypePredicatesByDialect(t *testing.T) {
	if !isBinaryType(DialectSQLServer, "timestamp") || isBinaryType(DialectOracle, "timestamp") {
		t.Fatal("仅 SQL Server 的 timestamp 应按二进制处理")
	}
	if !isBinaryType(DialectMySQL, "bit") || isBinaryType(DialectSQLServer, "bit") {
		t.Fatal("MySQL bit 为二进制，SQL Server bit 为布尔类型")
	}
	if !isBinaryType(DialectOracle, "RAW") || !isBinaryType(DialectDM, "BLOB") {
		t.Fatal("Oracle RAW / 达梦 BLOB 应识别为二进制")
	}
	if !isNumericType(DialectOracle, "NUMBER(18,2)") || !isNumericType(DialectDM, "DECIMAL") ||
		!isNumericType(DialectSQLServer, "money") || isNumericType(DialectSQLServer, "nvarchar") {
		t.Fatal("数值类型判断不符合预期")
	}
	if !isDateTimeType(DialectOracle, "DATE") || !isDateTimeType(DialectDM, "DATETIME") ||
		!isDateTimeType(DialectSQLServer, "datetime2") || isDateTimeType(DialectSQLServer, "timestamp") {
		t.Fatal("日期时间类型判断不符合预期")
	}
}

func TestSQLLiteralByDialect(t *testing.T) {
	strCol := ColumnMeta{Name: "name", DataType: "varchar2"}
	numCol := ColumnMeta{Name: "amount", DataType: "NUMBER(10,2)"}
	if got := sqlLiteral(DialectOracle, "O'Reilly", strCol); got != "'O''Reilly'" {
		t.Fatalf("Oracle 字符串字面量 = %q", got)
	}
	if got := sqlLiteral(DialectDM, `a\b`, strCol); got != `'a\b'` {
		t.Fatalf("达梦字符串字面量 = %q", got)
	}
	if got := sqlLiteral(DialectSQLServer, "中文'x", strCol); got != "N'中文''x'" {
		t.Fatalf("SQL Server 字符串字面量 = %q", got)
	}
	for _, d := range []Dialect{DialectOracle, DialectDM, DialectSQLServer} {
		ncol := numCol
		if d == DialectSQLServer {
			ncol = ColumnMeta{Name: "amount", DataType: "decimal"}
		}
		if got := sqlLiteral(d, true, strCol); got != "1" {
			t.Fatalf("%s 布尔 true 字面量 = %q", d, got)
		}
		if got := sqlLiteral(d, false, strCol); got != "0" {
			t.Fatalf("%s 布尔 false 字面量 = %q", d, got)
		}
		if got := sqlLiteral(d, json.Number("12.50"), ncol); got != "12.50" {
			t.Fatalf("%s 数值字面量 = %q", d, got)
		}
		wantQuoted := "'12.50'"
		if d == DialectSQLServer {
			wantQuoted = "N'12.50'"
		}
		if got := sqlLiteral(d, "12.50", ncol); got != wantQuoted {
			t.Fatalf("%s 字符串值应带引号 = %q", d, got)
		}
	}
}

func TestPaginateSQL(t *testing.T) {
	cases := []struct {
		name    string
		d       Dialect
		sql     string
		limit   int
		offset  int
		want    string
		wantErr bool
	}{
		{"mysql first page", DialectMySQL, "SELECT * FROM users", 20, 0, "SELECT * FROM users LIMIT 20", false},
		{"mysql offset", DialectMySQL, "SELECT * FROM users ORDER BY id", 20, 40, "SELECT * FROM users ORDER BY id LIMIT 20 OFFSET 40", false},
		{"postgres offset", DialectPostgres, "SELECT * FROM users;", 10, 5, "SELECT * FROM users LIMIT 10 OFFSET 5", false},
		{"dm first page", DialectDM, `SELECT * FROM "APP"."USERS"`, 15, 0, `SELECT * FROM "APP"."USERS" LIMIT 15`, false},
		{"dm offset", DialectDM, "SELECT * FROM T", 15, 30, "SELECT * FROM T LIMIT 15 OFFSET 30", false},
		{"oracle first page", DialectOracle, `SELECT * FROM "APP"."USERS" ORDER BY "ID"`, 10, 0, `SELECT * FROM "APP"."USERS" ORDER BY "ID" FETCH FIRST 10 ROWS ONLY`, false},
		{"oracle offset", DialectOracle, `SELECT * FROM "APP"."USERS" ORDER BY "ID"`, 10, 20, `SELECT * FROM "APP"."USERS" ORDER BY "ID" OFFSET 20 ROWS FETCH NEXT 10 ROWS ONLY`, false},
		{"sqlserver top", DialectSQLServer, "SELECT * FROM [dbo].[users]", 10, 0, "SELECT TOP (10) * FROM (SELECT * FROM [dbo].[users]) AS _pg", false},
		{"sqlserver order offset", DialectSQLServer, "SELECT * FROM [dbo].[users] ORDER BY [id]", 10, 20, "SELECT * FROM [dbo].[users] ORDER BY [id] OFFSET 20 ROWS FETCH NEXT 10 ROWS ONLY", false},
		{"sqlserver no order offset", DialectSQLServer, "SELECT * FROM [dbo].[users]", 10, 20, "SELECT * FROM (SELECT * FROM [dbo].[users]) AS _pg ORDER BY (SELECT NULL) OFFSET 20 ROWS FETCH NEXT 10 ROWS ONLY", false},
		{"subquery order by not top-level", DialectSQLServer, "SELECT * FROM (SELECT TOP 5 * FROM t ORDER BY id) x", 10, 0, "SELECT TOP (10) * FROM (SELECT * FROM (SELECT TOP 5 * FROM t ORDER BY id) x) AS _pg", false},
		{"string order by ignored", DialectSQLServer, "SELECT 'order by' AS txt FROM t", 5, 0, "SELECT TOP (5) * FROM (SELECT 'order by' AS txt FROM t) AS _pg", false},
		{"limit zero", DialectOracle, "SELECT 1 FROM DUAL", 0, 0, "", true},
		{"negative offset", DialectOracle, "SELECT 1 FROM DUAL", 10, -1, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PaginateSQL(tc.d, tc.sql, tc.limit, tc.offset)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望报错，实际 %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("PaginateSQL 报错: %v", err)
			}
			if got != tc.want {
				t.Fatalf("PaginateSQL = %q, want %q", got, tc.want)
			}
		})
	}
	if _, err := PaginateSQL("unknown", "SELECT 1", 10, 0); err == nil {
		t.Fatal("未知方言应报错")
	}
}

func TestSequenceSQL(t *testing.T) {
	cases := []struct {
		d       Dialect
		schema  string
		seq     string
		want    string
		wantErr bool
	}{
		{DialectOracle, "APP", "SEQ_USER", `SELECT "APP"."SEQ_USER".NEXTVAL FROM DUAL`, false},
		{DialectOracle, "", "SEQ_USER", `SELECT "SEQ_USER".NEXTVAL FROM DUAL`, false},
		{DialectDM, "APP", "SEQ_USER", `SELECT "APP"."SEQ_USER".NEXTVAL FROM DUAL`, false},
		{DialectPostgres, "public", "seq_user", `SELECT nextval('public.seq_user')`, false},
		{DialectPostgres, "", "seq_user", `SELECT nextval('seq_user')`, false},
		{DialectSQLServer, "dbo", "SeqUser", `SELECT NEXT VALUE FOR [dbo].[SeqUser]`, false},
		{DialectMySQL, "", "SEQ_USER", "", true},
		{DialectOracle, "APP", "  ", "", true},
	}
	for _, tc := range cases {
		got, err := SequenceSQL(tc.d, tc.schema, tc.seq)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("SequenceSQL(%s) 期望报错，实际 %q", tc.d, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("SequenceSQL(%s) 报错: %v", tc.d, err)
		}
		if got != tc.want {
			t.Fatalf("SequenceSQL(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestParseSequenceDefaults(t *testing.T) {
	if got := parseSequenceDefault(`"APP"."SEQ_ID".NEXTVAL`); got != "SEQ_ID" {
		t.Fatalf("parseSequenceDefault = %q", got)
	}
	if got := parseSequenceDefault(`"SEQ_USER".nextval`); got != "SEQ_USER" {
		t.Fatalf("parseSequenceDefault lowercase = %q", got)
	}
	if got := parseSequenceDefault("SYSDATE"); got != "" {
		t.Fatalf("非序列默认值应返回空: %q", got)
	}
	if got := parseNextvalSequence("nextval('public.users_id_seq'::regclass)"); got != "users_id_seq" {
		t.Fatalf("parseNextvalSequence = %q", got)
	}
}

func TestFormatErrorClassification(t *testing.T) {
	cases := []struct {
		name string
		d    Dialect
		err  error
		want string
	}{
		{"oracle table not found", DialectOracle, &network.OracleError{ErrCode: 942, ErrMsg: "ORA-00942: table or view does not exist"}, "表或视图不存在"},
		{"oracle login", DialectOracle, errors.New("ORA-01017: invalid username/password; logon denied"), "用户名或密码错误"},
		{"oracle syntax", DialectOracle, errors.New("ORA-00933: SQL command not properly ended"), "SQL 语法错误"},
		{"oracle unique", DialectOracle, errors.New("ORA-00001: unique constraint (APP.UK) violated"), "违反唯一约束"},
		{"sqlserver login", DialectSQLServer, mssql.Error{Number: 18456, Message: "Login failed for user 'sa'."}, "用户名或密码错误"},
		{"sqlserver object", DialectSQLServer, mssql.Error{Number: 208, Message: "Invalid object name 'users'."}, "表或视图不存在"},
		{"sqlserver identity", DialectSQLServer, mssql.Error{Number: 544, Message: "Cannot insert explicit value for identity column"}, "自增列"},
		{"dm table", DialectDM, errors.New("Error -2106: 第1 行附近出现错误: 无效的表或视图名[USERS]"), "表或视图不存在"},
		{"dm unknown code", DialectDM, &dm.DmError{ErrCode: -2106, ErrText: "无效的表或视图名"}, "表或视图不存在"},
		{"mysql unique", DialectMySQL, &mysql.MySQLError{Number: 1062, Message: "Duplicate entry"}, "违反唯一约束"},
		{"pg table", DialectPostgres, errors.New(`ERROR: relation "users" does not exist (SQLSTATE 42P01)`), "表或视图不存在"},
		{"connection refused", DialectOracle, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}, "连接被拒绝"},
		{"no such host", DialectSQLServer, errors.New("dial tcp: lookup db.local: no such host"), "无法解析数据库主机地址"},
		{"timeout", DialectDM, errors.New("dial tcp 10.0.0.1:5236: i/o timeout"), "连接数据库超时"},
		{"canceled", DialectOracle, context.Canceled, "已取消执行"},
		{"deadline", DialectOracle, context.DeadlineExceeded, "执行超时"},
		{"unknown kept", DialectOracle, errors.New("some vendor specific failure"), "some vendor specific failure"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatError(tc.d, tc.err)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("FormatError(%s, %v) = %q, want contains %q", tc.d, tc.err, got, tc.want)
			}
		})
	}
	if got := FormatError(DialectOracle, nil); got != "" {
		t.Fatalf("nil 错误应返回空串，实际 %q", got)
	}
}

func TestBuildDSNPerDialect(t *testing.T) {
	oracleDSN, err := buildDSN(ConnConfig{
		Type: DialectOracle, Host: "10.0.0.10", Username: "scott", Password: "tiger", Database: "ORCL",
	})
	if err != nil {
		t.Fatalf("Oracle DSN 构造失败: %v", err)
	}
	if !strings.Contains(oracleDSN, "oracle://scott:tiger@10.0.0.10:1521/ORCL") || !strings.Contains(oracleDSN, "CONNECTION TIMEOUT=10") {
		t.Fatalf("Oracle DSN = %q", oracleDSN)
	}

	dmDSN, err := buildDSN(ConnConfig{
		Type: DialectDM, Host: "10.0.0.11", Username: "SYSDBA", Password: "SYSDBA001", Schema: "APP",
	})
	if err != nil {
		t.Fatalf("达梦 DSN 构造失败: %v", err)
	}
	if dmDSN != "dm://SYSDBA:SYSDBA001@10.0.0.11:5236?connectTimeout=10000&schema=APP" {
		t.Fatalf("达梦 DSN = %q", dmDSN)
	}
	if _, err := buildDSN(ConnConfig{Type: DialectDM, Host: "h", Username: "u", Schema: "A&B"}); err == nil {
		t.Fatal("达梦模式名含保留字符应报错")
	}

	ssDSN, err := buildDSN(ConnConfig{
		Type: DialectSQLServer, Host: "10.0.0.12", Username: "sa", Password: "P@ss:word", Database: "old", Schema: "HR",
	})
	if err != nil {
		t.Fatalf("SQL Server DSN 构造失败: %v", err)
	}
	for _, want := range []string{"sqlserver://sa:P%40ss%3Aword@10.0.0.12:1433", "database=HR", "encrypt=disable", "connection+timeout=10"} {
		if !strings.Contains(ssDSN, want) {
			t.Fatalf("SQL Server DSN = %q，缺少 %q", ssDSN, want)
		}
	}

	myDSN, err := buildDSN(ConnConfig{Type: DialectMySQL, Host: "127.0.0.1", Port: 3307, Username: "root", Database: "app"})
	if err != nil {
		t.Fatalf("MySQL DSN 构造失败: %v", err)
	}
	for _, want := range []string{"root@tcp(127.0.0.1:3307)/app", "charset=utf8mb4", "timeout=5s"} {
		if !strings.Contains(myDSN, want) {
			t.Fatalf("MySQL DSN = %q，缺少 %q", myDSN, want)
		}
	}

	pgDSN, err := buildDSN(ConnConfig{Type: DialectPostgres, Host: "127.0.0.1", Username: "pg", Database: "appdb", Schema: "sales"})
	if err != nil {
		t.Fatalf("PostgreSQL DSN 构造失败: %v", err)
	}
	if !strings.Contains(pgDSN, "postgres://pg") || !strings.Contains(pgDSN, "127.0.0.1:5432/appdb") || !strings.Contains(pgDSN, "search_path=sales") {
		t.Fatalf("PostgreSQL DSN = %q", pgDSN)
	}

	if _, err := buildDSN(ConnConfig{Type: "unknown", Host: "h"}); err == nil {
		t.Fatal("未知类型构造 DSN 应报错")
	}
}

func TestBuildDSNDefaultPorts(t *testing.T) {
	cases := map[Dialect]string{
		DialectOracle:    "10.0.0.1:1521/",
		DialectDM:        "10.0.0.1:5236?",
		DialectSQLServer: "10.0.0.1:1433",
		DialectPostgres:  "10.0.0.1:5432",
	}
	for d, addr := range cases {
		dsn, err := buildDSN(ConnConfig{Type: d, Host: "10.0.0.1", Username: "u"})
		if err != nil {
			t.Fatalf("buildDSN(%s): %v", d, err)
		}
		if !strings.Contains(dsn, addr) {
			t.Fatalf("buildDSN(%s) = %q，缺少默认端口 %q", d, dsn, addr)
		}
	}
}

func TestAnyToInt64(t *testing.T) {
	cases := []struct {
		v    any
		want int64
		ok   bool
	}{
		{int64(42), 42, true},
		{float64(7), 7, true},
		{[]byte("123"), 123, true},
		{"456.0", 456, true},
		{"abc", 0, false},
		{nil, 0, false},
	}
	for _, tc := range cases {
		got, ok := anyToInt64(tc.v)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("anyToInt64(%#v) = (%d,%v), want (%d,%v)", tc.v, got, ok, tc.want, tc.ok)
		}
	}
}

func TestStripSQLAndSplitStatementsPerDialect(t *testing.T) {
	// SQL Server 方括号标识符中的分号不拆分
	if got, err := splitStatements(DialectSQLServer, "SELECT [a;b] FROM t; SELECT 2"); err != nil {
		t.Fatalf("splitStatements sqlserver 报错: %v", err)
	} else if len(got) != 2 || got[0] != "SELECT [a;b] FROM t" {
		t.Fatalf("splitStatements sqlserver = %#v", got)
	}
	// Oracle / 达梦双引号标识符
	if got, err := splitStatements(DialectOracle, `SELECT "a;b" FROM "T"; SELECT 2 FROM DUAL`); err != nil {
		t.Fatalf("splitStatements oracle 报错: %v", err)
	} else if len(got) != 2 || got[0] != `SELECT "a;b" FROM "T"` {
		t.Fatalf("splitStatements oracle = %#v", got)
	}
	// Oracle 反斜杠不作为转义符（标准 SQL 单引号双写）
	if got, err := stripSQL(DialectOracle, `SELECT 'a\' FROM T`); err != nil {
		t.Fatalf("stripSQL oracle 报错: %v", err)
	} else if got != `SELECT 'a\' FROM T` {
		t.Fatalf("stripSQL oracle = %q", got)
	}
	// SQL Server 方括号包裹与单引号
	if got, err := stripSQL(DialectSQLServer, "SELECT [name] FROM [dbo].[users];"); err != nil || got != "SELECT [name] FROM [dbo].[users]" {
		t.Fatalf("stripSQL sqlserver = %q, err=%v", got, err)
	}
}

func TestFormatSQLServerType(t *testing.T) {
	cases := []struct {
		name                string
		maxLen, prec, scale int64
		want                string
	}{
		{"nvarchar", 100, 0, 0, "NVARCHAR(50)"},
		{"varchar", -1, 0, 0, "VARCHAR(max)"},
		{"decimal", 0, 18, 2, "DECIMAL(18,2)"},
		{"datetime2", 0, 0, 7, "DATETIME2(7)"},
		{"int", 4, 10, 0, "int"},
	}
	for _, tc := range cases {
		if got := formatSQLServerType(tc.name, tc.maxLen, tc.prec, tc.scale); got != tc.want {
			t.Fatalf("formatSQLServerType(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFormatOracleLikeType(t *testing.T) {
	f := func(v float64) sql.NullFloat64 { return sql.NullFloat64{Float64: v, Valid: true} }
	if got := formatOracleLikeType("VARCHAR2", f(100), sql.NullFloat64{}, sql.NullFloat64{}); got != "VARCHAR2(100)" {
		t.Fatalf("formatOracleLikeType varchar2 = %q", got)
	}
	if got := formatOracleLikeType("NUMBER", f(22), f(18), f(2)); got != "NUMBER(18,2)" {
		t.Fatalf("formatOracleLikeType number = %q", got)
	}
	if got := formatOracleLikeType("NUMBER", f(22), f(10), f(0)); got != "NUMBER(10)" {
		t.Fatalf("formatOracleLikeType number scale 0 = %q", got)
	}
	if got := formatOracleLikeType("CLOB", sql.NullFloat64{}, sql.NullFloat64{}, sql.NullFloat64{}); got != "CLOB" {
		t.Fatalf("formatOracleLikeType clob = %q", got)
	}
}

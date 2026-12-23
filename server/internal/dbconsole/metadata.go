package dbconsole

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrTableNotFound 目标表不存在（系统表查不到任何列）。
var ErrTableNotFound = errors.New("表不存在")

// ColumnMeta 数据表列元数据。
type ColumnMeta struct {
	Name          string `json:"name"`
	DataType      string `json:"dataType"`
	LogicalType   string `json:"logicalType,omitempty"`
	ColumnType    string `json:"columnType"`
	Nullable      bool   `json:"nullable"`
	PrimaryKey    bool   `json:"primaryKey"`
	AutoIncrement bool   `json:"autoIncrement"`
	Sequence      string `json:"sequence,omitempty"` // 列默认值/标识使用的序列名（Oracle/达梦/PG）
	Generated     bool   `json:"generated"`
	Binary        bool   `json:"binary"`
	ReadOnly      bool   `json:"readOnly"`
}

// TableMeta 数据表结构与主键信息。
type TableMeta struct {
	// Schema 逻辑库/模式名：与前端「库表」下拉选项一致（MySQL 库、PG/Oracle/达梦模式、SQL Server 数据库）。
	Schema       string       `json:"schema"`
	ObjectSchema string       `json:"-"` // SQL Server 表所属 schema（如 dbo），其它类型为空
	Table        string       `json:"table"`
	Columns      []ColumnMeta `json:"columns"`
	PrimaryKeys  []string     `json:"primaryKeys"`
}

// queryer 抽象 *sql.DB / *sql.Conn 的查询与执行能力，供单会话顺序执行复用同一连接。
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ListSchemas 列出实例上可选的库/模式。
func ListSchemas(ctx context.Context, cfg ConnConfig) ([]string, error) {
	db, err := Open(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return listSchemas(ctx, db, cfg.dialect())
}

func listSchemas(ctx context.Context, db *sql.DB, d Dialect) ([]string, error) {
	var query string
	switch NormalizeDialect(string(d)) {
	case DialectPostgres:
		query = "SELECT schema_name FROM information_schema.schemata " +
			"WHERE schema_name NOT LIKE 'pg\\_%' AND schema_name <> 'information_schema' " +
			"ORDER BY CASE WHEN schema_name = current_schema() THEN 0 ELSE 1 END, schema_name"
	case DialectOracle, DialectDM:
		query = "SELECT USERNAME FROM ALL_USERS " +
			"ORDER BY CASE WHEN USERNAME = USER THEN 0 ELSE 1 END, USERNAME"
	case DialectSQLServer:
		query = "SELECT name FROM sys.databases WHERE database_id > 4 ORDER BY name"
	default: // MySQL
		query = "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA ORDER BY SCHEMA_NAME"
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListTables 列出指定库/模式中的表；database 为空时回退连接默认库。
func ListTables(ctx context.Context, cfg ConnConfig, database string) ([]string, error) {
	database = strings.TrimSpace(database)
	if database == "" {
		database = firstNonEmpty(cfg.Schema, cfg.Database)
	}
	db, err := Open(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return listTables(ctx, db, cfg.dialect(), database)
}

func listTables(ctx context.Context, db *sql.DB, d Dialect, database string) ([]string, error) {
	var (
		query string
		args  []any
	)
	switch NormalizeDialect(string(d)) {
	case DialectPostgres:
		query = "SELECT table_name FROM information_schema.tables WHERE table_schema = $1 ORDER BY table_name"
		args = []any{database}
	case DialectOracle:
		query = "SELECT TABLE_NAME FROM ALL_TABLES WHERE UPPER(OWNER) = UPPER(:1) ORDER BY TABLE_NAME"
		args = []any{database}
	case DialectDM:
		query = "SELECT TABLE_NAME FROM ALL_TABLES WHERE UPPER(OWNER) = UPPER(?) ORDER BY TABLE_NAME"
		args = []any{database}
	case DialectSQLServer:
		if database == "" {
			return nil, errors.New("请先选择数据库")
		}
		query = "SELECT DISTINCT TABLE_NAME FROM " + QuoteIdent(DialectSQLServer, database) +
			".INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA NOT IN ('sys', 'INFORMATION_SCHEMA') ORDER BY TABLE_NAME"
	default: // MySQL
		query = "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME"
		args = []any{database}
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LoadTableMeta 读取系统表组装表结构；无列时返回 ErrTableNotFound。
// （Go 不允许类型与函数同名，读取函数命名为 LoadTableMeta，结构体保持 TableMeta。）
func LoadTableMeta(ctx context.Context, cfg ConnConfig, schema, table string) (*TableMeta, error) {
	db, err := Open(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return loadTableMeta(ctx, db, cfg.dialect(), schema, table)
}

func loadTableMeta(ctx context.Context, q queryer, d Dialect, schema, table string) (*TableMeta, error) {
	switch NormalizeDialect(string(d)) {
	case DialectPostgres:
		return loadTableMetaPostgres(ctx, q, schema, table)
	case DialectOracle, DialectDM:
		return loadTableMetaOracleLike(ctx, q, NormalizeDialect(string(d)), schema, table)
	case DialectSQLServer:
		return loadTableMetaSQLServer(ctx, q, schema, table)
	default:
		return loadTableMetaMySQL(ctx, q, schema, table)
	}
}

func loadTableMetaMySQL(ctx context.Context, q queryer, schema, table string) (*TableMeta, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, IS_NULLABLE, COLUMN_KEY, EXTRA "+
			"FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? "+
			"ORDER BY ORDINAL_POSITION", schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	meta := &TableMeta{
		Schema:      schema,
		Table:       table,
		Columns:     make([]ColumnMeta, 0),
		PrimaryKeys: make([]string, 0),
	}
	for rows.Next() {
		var name, dataType, columnType, isNullable, columnKey, extra string
		if err := rows.Scan(&name, &dataType, &columnType, &isNullable, &columnKey, &extra); err != nil {
			return nil, err
		}
		dt := strings.ToLower(dataType)
		binary := isBinaryType(DialectMySQL, dt)
		generated := strings.Contains(strings.ToUpper(extra), "GENERATED")
		col := ColumnMeta{
			Name:          name,
			DataType:      dt,
			LogicalType:   CanonicalType(DialectMySQL, dt),
			ColumnType:    columnType,
			Nullable:      strings.EqualFold(isNullable, "YES"),
			PrimaryKey:    strings.EqualFold(columnKey, "PRI"),
			AutoIncrement: strings.Contains(strings.ToLower(extra), "auto_increment"),
			Generated:     generated,
			Binary:        binary,
			ReadOnly:      generated || binary,
		}
		if col.PrimaryKey {
			meta.PrimaryKeys = append(meta.PrimaryKeys, name)
		}
		meta.Columns = append(meta.Columns, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(meta.Columns) == 0 {
		return nil, ErrTableNotFound
	}
	return meta, nil
}

func loadTableMetaPostgres(ctx context.Context, q queryer, schema, table string) (*TableMeta, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT column_name, data_type, udt_name, is_nullable, COALESCE(column_default, ''), is_identity, is_generated "+
			"FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 ORDER BY ordinal_position",
		schema, table)
	if err != nil {
		// PostgreSQL 12 之前没有 is_generated 列，回退到不含生成列标识的查询。
		rows, err = q.QueryContext(ctx,
			"SELECT column_name, data_type, udt_name, is_nullable, COALESCE(column_default, ''), 'NO', 'NEVER' "+
				"FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 ORDER BY ordinal_position",
			schema, table)
		if err != nil {
			return nil, err
		}
	}

	meta := &TableMeta{
		Schema:      schema,
		Table:       table,
		Columns:     make([]ColumnMeta, 0),
		PrimaryKeys: make([]string, 0),
	}
	for rows.Next() {
		var name, dataType, udtName, isNullable, colDefault, isIdentity, isGenerated string
		if err := rows.Scan(&name, &dataType, &udtName, &isNullable, &colDefault, &isIdentity, &isGenerated); err != nil {
			rows.Close()
			return nil, err
		}
		dt := strings.ToLower(strings.TrimSpace(dataType))
		if dt == "user-defined" && udtName != "" {
			dt = strings.ToLower(strings.TrimSpace(udtName))
		}
		binary := isBinaryType(DialectPostgres, dt)
		generated := isGenerated != "" && !strings.EqualFold(isGenerated, "NEVER")
		autoIncrement := strings.EqualFold(isIdentity, "YES") ||
			strings.HasPrefix(strings.ToLower(colDefault), "nextval(")
		meta.Columns = append(meta.Columns, ColumnMeta{
			Name:          name,
			DataType:      dt,
			LogicalType:   CanonicalType(DialectPostgres, dt),
			ColumnType:    dt,
			Nullable:      strings.EqualFold(isNullable, "YES"),
			AutoIncrement: autoIncrement,
			Sequence:      parseNextvalSequence(colDefault),
			Generated:     generated,
			Binary:        binary,
			ReadOnly:      generated || binary,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(meta.Columns) == 0 {
		return nil, ErrTableNotFound
	}

	pkRows, err := q.QueryContext(ctx,
		"SELECT kcu.column_name FROM information_schema.table_constraints tc "+
			"JOIN information_schema.key_column_usage kcu "+
			"ON kcu.constraint_name = tc.constraint_name AND kcu.table_schema = tc.table_schema AND kcu.table_name = tc.table_name "+
			"WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = $1 AND tc.table_name = $2 "+
			"ORDER BY kcu.ordinal_position", schema, table)
	if err != nil {
		return nil, err
	}
	defer pkRows.Close()
	for pkRows.Next() {
		var name string
		if err := pkRows.Scan(&name); err != nil {
			return nil, err
		}
		meta.PrimaryKeys = append(meta.PrimaryKeys, name)
		markPrimaryKey(meta.Columns, name)
	}
	if err := pkRows.Err(); err != nil {
		return nil, err
	}
	return meta, nil
}

func loadTableMetaOracleLike(ctx context.Context, q queryer, d Dialect, schema, table string) (*TableMeta, error) {
	p1 := bindPlaceholder(d, 1)
	p2 := bindPlaceholder(d, 2)
	// 标识符在 Oracle / 达梦中通常以大写入库，SQL 中可能按小写输入，元数据查询统一按大小写不敏感匹配。
	rows, err := q.QueryContext(ctx,
		"SELECT OWNER, TABLE_NAME, COLUMN_NAME, DATA_TYPE, DATA_LENGTH, DATA_PRECISION, DATA_SCALE, NULLABLE "+
			"FROM ALL_TAB_COLUMNS WHERE UPPER(OWNER) = UPPER("+p1+") AND UPPER(TABLE_NAME) = UPPER("+p2+") "+
			"ORDER BY COLUMN_ID",
		schema, table)
	if err != nil {
		return nil, err
	}
	meta := &TableMeta{
		Schema:      schema,
		Table:       table,
		Columns:     make([]ColumnMeta, 0),
		PrimaryKeys: make([]string, 0),
	}
	for rows.Next() {
		var (
			owner, tableName, name, dataType, nullable string
			length, precision, scale                   sql.NullFloat64
		)
		if err := rows.Scan(&owner, &tableName, &name, &dataType, &length, &precision, &scale, &nullable); err != nil {
			rows.Close()
			return nil, err
		}
		if meta.Schema == schema || meta.Schema == "" {
			meta.Schema = strings.TrimSpace(owner)
		}
		if meta.Table == table || meta.Table == "" {
			meta.Table = strings.TrimSpace(tableName)
		}
		dt := strings.ToLower(strings.TrimSpace(dataType))
		binary := isBinaryType(d, dt)
		meta.Columns = append(meta.Columns, ColumnMeta{
			Name:        name,
			DataType:    dt,
			LogicalType: CanonicalType(d, dt),
			ColumnType:  formatOracleLikeType(dataType, length, precision, scale),
			Nullable:    strings.EqualFold(nullable, "Y") || strings.EqualFold(nullable, "YES"),
			Binary:      binary,
			ReadOnly:    binary,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(meta.Columns) == 0 {
		return nil, ErrTableNotFound
	}
	if strings.TrimSpace(meta.Schema) == "" {
		meta.Schema = schema
	}
	if strings.TrimSpace(meta.Table) == "" {
		meta.Table = table
	}
	owner, tableName := meta.Schema, meta.Table

	// Oracle 12c+ 与达梦高版本支持自增标识视图；低版本或兼容视图缺失时忽略错误。
	markOracleIdentity(ctx, q, d, owner, tableName, meta.Columns)
	// 虚拟列（生成列）不可写：Oracle 11g 及更早版本没有 VIRTUAL_COLUMN 列，查询失败忽略。
	_ = markColumnFlags(ctx, q, d, "VIRTUAL_COLUMN", owner, tableName, func(name string) {
		if idx := columnIndex(meta.Columns, name); idx >= 0 {
			meta.Columns[idx].Generated = true
			meta.Columns[idx].ReadOnly = true
		}
	})
	// 列默认值引用序列（如 "SEQ_ID".NEXTVAL）视为服务端生成，插入时允许省略该列。
	markSequenceDefaults(ctx, q, d, owner, tableName, meta.Columns)

	pkRows, err := q.QueryContext(ctx,
		"SELECT cc.COLUMN_NAME FROM ALL_CONSTRAINTS c "+
			"JOIN ALL_CONS_COLUMNS cc ON cc.OWNER = c.OWNER AND cc.CONSTRAINT_NAME = c.CONSTRAINT_NAME AND cc.TABLE_NAME = c.TABLE_NAME "+
			"WHERE c.OWNER = "+p1+" AND c.TABLE_NAME = "+p2+" AND c.CONSTRAINT_TYPE = 'P' "+
			"ORDER BY cc.POSITION", owner, tableName)
	if err != nil {
		return nil, err
	}
	defer pkRows.Close()
	for pkRows.Next() {
		var name string
		if err := pkRows.Scan(&name); err != nil {
			return nil, err
		}
		meta.PrimaryKeys = append(meta.PrimaryKeys, name)
		markPrimaryKey(meta.Columns, name)
	}
	if err := pkRows.Err(); err != nil {
		return nil, err
	}
	return meta, nil
}

// markOracleIdentity 标记 Oracle / 达梦的自增（IDENTITY）列，兼容新旧版本视图。
func markOracleIdentity(ctx context.Context, q queryer, d Dialect, schema, table string, cols []ColumnMeta) {
	mark := func(name string) {
		if idx := columnIndex(cols, name); idx >= 0 {
			cols[idx].AutoIncrement = true
		}
	}
	p1 := bindPlaceholder(d, 1)
	p2 := bindPlaceholder(d, 2)
	rows, err := q.QueryContext(ctx,
		"SELECT COLUMN_NAME FROM ALL_TAB_IDENTITY_COLS WHERE OWNER = "+p1+" AND TABLE_NAME = "+p2,
		schema, table)
	if err == nil {
		for rows.Next() {
			var name string
			if scanErr := rows.Scan(&name); scanErr != nil {
				break
			}
			mark(name)
		}
		rows.Close()
	}
	// 兼容没有 ALL_TAB_IDENTITY_COLS 但 ALL_TAB_COLUMNS 带 IDENTITY_COLUMN 标识的版本。
	_ = markColumnFlags(ctx, q, d, "IDENTITY_COLUMN", schema, table, mark)
}

// markSequenceDefaults 识别列默认值里的序列引用（Oracle / 达梦），读取失败时静默忽略。
func markSequenceDefaults(ctx context.Context, q queryer, d Dialect, schema, table string, cols []ColumnMeta) {
	p1 := bindPlaceholder(d, 1)
	p2 := bindPlaceholder(d, 2)
	rows, err := q.QueryContext(ctx,
		"SELECT COLUMN_NAME, DATA_DEFAULT FROM ALL_TAB_COLUMNS WHERE OWNER = "+p1+" AND TABLE_NAME = "+p2,
		schema, table)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var def sql.NullString
		if err := rows.Scan(&name, &def); err != nil {
			return
		}
		if !def.Valid {
			continue
		}
		seq := parseSequenceDefault(def.String)
		if seq == "" {
			continue
		}
		if idx := columnIndex(cols, name); idx >= 0 {
			cols[idx].AutoIncrement = true
			cols[idx].Sequence = seq
		}
	}
}

// parseNextvalSequence 从 PostgreSQL 列默认值（nextval('schema.seq'::regclass)）中提取序列名。
func parseNextvalSequence(raw string) string {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "nextval(") {
		return ""
	}
	start := strings.Index(s, "'")
	if start < 0 {
		return ""
	}
	end := strings.LastIndex(s, "'")
	if end <= start {
		return ""
	}
	name := s[start+1 : end]
	name = strings.Trim(name, `"`)
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = strings.Trim(name[idx+1:], `"`)
	}
	return name
}

// parseSequenceDefault 从列默认值表达式（"SEQ".NEXTVAL / SEQ.NEXTVAL）中提取序列名。
func parseSequenceDefault(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	idx := strings.Index(strings.ToUpper(s), ".NEXTVAL")
	if idx < 0 {
		return ""
	}
	prefix := strings.TrimSpace(s[:idx])
	parts := strings.Split(prefix, ".")
	name := strings.TrimSpace(parts[len(parts)-1])
	name = strings.Trim(name, `"`)
	return name
}

// markColumnFlags 查询指定标识列（IDENTITY_COLUMN / VIRTUAL_COLUMN）并对每列名回调。
func markColumnFlags(ctx context.Context, q queryer, d Dialect, flagColumn, schema, table string, mark func(string)) error {
	p1 := bindPlaceholder(d, 1)
	p2 := bindPlaceholder(d, 2)
	rows, err := q.QueryContext(ctx,
		"SELECT COLUMN_NAME FROM ALL_TAB_COLUMNS WHERE OWNER = "+p1+" AND TABLE_NAME = "+p2+" AND "+flagColumn+" = 'YES'",
		schema, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		mark(name)
	}
	return rows.Err()
}

func loadTableMetaSQLServer(ctx context.Context, q queryer, database, table string) (*TableMeta, error) {
	if database == "" {
		return nil, ErrTableNotFound
	}
	quotedDB := QuoteIdent(DialectSQLServer, database)
	var objectSchema, actualTable string
	err := q.QueryRowContext(ctx,
		"SELECT TOP 1 TABLE_SCHEMA, TABLE_NAME FROM "+quotedDB+".INFORMATION_SCHEMA.TABLES "+
			"WHERE UPPER(TABLE_NAME) = UPPER(@p1) ORDER BY CASE WHEN TABLE_SCHEMA = 'dbo' THEN 0 ELSE 1 END, TABLE_SCHEMA",
		table).Scan(&objectSchema, &actualTable)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTableNotFound
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(actualTable) != "" {
		table = actualTable
	}

	rows, err := q.QueryContext(ctx,
		"SELECT c.name, t.name, c.is_nullable, c.is_identity, c.is_computed, c.max_length, c.precision, c.scale "+
			"FROM "+quotedDB+".sys.columns c "+
			"JOIN "+quotedDB+".sys.objects o ON o.object_id = c.object_id "+
			"JOIN "+quotedDB+".sys.schemas s ON s.schema_id = o.schema_id "+
			"JOIN "+quotedDB+".sys.types t ON t.user_type_id = c.user_type_id "+
			"WHERE s.name = @p1 AND UPPER(o.name) = UPPER(@p2) ORDER BY c.column_id", objectSchema, table)
	if err != nil {
		return nil, err
	}
	meta := &TableMeta{
		Schema:       database,
		ObjectSchema: objectSchema,
		Table:        table,
		Columns:      make([]ColumnMeta, 0),
		PrimaryKeys:  make([]string, 0),
	}
	for rows.Next() {
		var (
			name, typeName               string
			nullable, identity, computed bool
			maxLength, precision, scale  int64
		)
		if err := rows.Scan(&name, &typeName, &nullable, &identity, &computed, &maxLength, &precision, &scale); err != nil {
			rows.Close()
			return nil, err
		}
		dt := strings.ToLower(strings.TrimSpace(typeName))
		binary := isBinaryType(DialectSQLServer, dt)
		generated := computed
		meta.Columns = append(meta.Columns, ColumnMeta{
			Name:          name,
			DataType:      dt,
			LogicalType:   CanonicalType(DialectSQLServer, dt),
			ColumnType:    formatSQLServerType(typeName, maxLength, precision, scale),
			Nullable:      nullable,
			AutoIncrement: identity,
			Generated:     generated,
			Binary:        binary,
			ReadOnly:      generated || binary,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(meta.Columns) == 0 {
		return nil, ErrTableNotFound
	}

	pkRows, err := q.QueryContext(ctx,
		"SELECT col.name FROM "+quotedDB+".sys.indexes i "+
			"JOIN "+quotedDB+".sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id "+
			"JOIN "+quotedDB+".sys.columns col ON col.object_id = ic.object_id AND col.column_id = ic.column_id "+
			"JOIN "+quotedDB+".sys.objects o ON o.object_id = i.object_id "+
			"JOIN "+quotedDB+".sys.schemas s ON s.schema_id = o.schema_id "+
			"WHERE i.is_primary_key = 1 AND s.name = @p1 AND UPPER(o.name) = UPPER(@p2) ORDER BY ic.key_ordinal",
		objectSchema, table)
	if err != nil {
		return nil, err
	}
	defer pkRows.Close()
	for pkRows.Next() {
		var name string
		if err := pkRows.Scan(&name); err != nil {
			return nil, err
		}
		meta.PrimaryKeys = append(meta.PrimaryKeys, name)
		markPrimaryKey(meta.Columns, name)
	}
	if err := pkRows.Err(); err != nil {
		return nil, err
	}
	return meta, nil
}

func markPrimaryKey(cols []ColumnMeta, name string) {
	if idx := columnIndex(cols, name); idx >= 0 {
		cols[idx].PrimaryKey = true
	}
}

func columnIndex(cols []ColumnMeta, name string) int {
	for i := range cols {
		if cols[i].Name == name {
			return i
		}
	}
	for i := range cols {
		if strings.EqualFold(cols[i].Name, name) {
			return i
		}
	}
	return -1
}

func formatOracleLikeType(raw string, length, precision, scale sql.NullFloat64) string {
	name := strings.ToUpper(strings.TrimSpace(raw))
	switch name {
	case "CHAR", "VARCHAR", "VARCHAR2", "NCHAR", "NVARCHAR2", "RAW":
		if length.Valid {
			return name + "(" + strconv.FormatInt(int64(length.Float64), 10) + ")"
		}
	case "NUMBER", "NUMERIC", "DECIMAL", "DEC":
		if precision.Valid {
			if scale.Valid && int64(scale.Float64) != 0 {
				return fmt.Sprintf("%s(%d,%d)", name, int64(precision.Float64), int64(scale.Float64))
			}
			return fmt.Sprintf("%s(%d)", name, int64(precision.Float64))
		}
	}
	return raw
}

func formatSQLServerType(name string, maxLength, precision, scale int64) string {
	upper := strings.ToUpper(strings.TrimSpace(name))
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "char", "varchar", "binary", "varbinary":
		if maxLength == -1 {
			return upper + "(max)"
		}
		if maxLength > 0 {
			return fmt.Sprintf("%s(%d)", upper, maxLength)
		}
	case "nchar", "nvarchar":
		if maxLength == -1 {
			return upper + "(max)"
		}
		if maxLength > 0 {
			return fmt.Sprintf("%s(%d)", upper, maxLength/2)
		}
	case "decimal", "numeric":
		return fmt.Sprintf("%s(%d,%d)", upper, precision, scale)
	case "datetime2", "datetimeoffset", "time":
		return fmt.Sprintf("%s(%d)", upper, scale)
	}
	return name
}

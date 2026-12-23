package dbconsole

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// errMultipleStatements 一次只能执行一条 SQL 语句。
var errMultipleStatements = errors.New("一次只能执行一条 SQL 语句")

// QueryColumn 查询结果列元数据。
type QueryColumn struct {
	Name       string `json:"name"`
	DataType   string `json:"dataType"`
	Nullable   bool   `json:"nullable"`
	PrimaryKey bool   `json:"primaryKey"`
	ReadOnly   bool   `json:"readOnly"`
}

// QueryResult SQL 执行结果：查询语句返回列与行，写语句返回影响行数。
type QueryResult struct {
	Columns        []QueryColumn `json:"columns"`
	Rows           [][]any       `json:"rows"`
	RowCount       int64         `json:"rowCount"`
	AffectedRows   int64         `json:"affectedRows"`
	LastInsertID   int64         `json:"lastInsertId"`
	ElapsedMs      int64         `json:"elapsedMs"`
	Truncated      bool          `json:"truncated"`
	StatementType  string        `json:"statementType"`
	Editable       bool          `json:"editable"`
	EditableReason string        `json:"editableReason"`
	Table          string        `json:"table"`
	Database       string        `json:"database"`
	PrimaryKeys    []string      `json:"primaryKeys"`
}

var queryKeywords = map[string]bool{
	"select": true, "show": true, "describe": true, "desc": true,
	"explain": true, "with": true, "values": true, "table": true,
}

// Run 执行一条 SQL（独立连接）。查询类语句最多读取 limit+1 行以判断是否截断，
// 写语句返回影响行数与自增 ID。
func Run(ctx context.Context, cfg ConnConfig, sqlText string, limit int) (*QueryResult, error) {
	start := time.Now()
	db, err := Open(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	res, err := runOnQueryer(ctx, cfg.dialect(), db, sqlText, limit)
	if err != nil {
		return nil, err
	}
	res.ElapsedMs = time.Since(start).Milliseconds()
	return res, nil
}

// RunPage 执行一条查询语句并按数据库方言下发分页（offset 为跳过的行数，limit 为返回行数上限）。
// 多读取 1 行用于判断是否还有更多数据（结果中 Truncated 为 true）。
func RunPage(ctx context.Context, cfg ConnConfig, sqlText string, limit, offset int) (*QueryResult, error) {
	start := time.Now()
	d := cfg.dialect()
	cleaned, err := stripSQL(d, sqlText)
	if err != nil {
		return nil, err
	}
	if cleaned == "" {
		return nil, errors.New("SQL 不能为空")
	}
	if !queryKeywords[firstKeyword(cleaned)] {
		return nil, errors.New("仅查询语句支持分页")
	}
	if offset < 0 {
		return nil, errors.New("分页偏移量不能为负数")
	}
	limit = clampLimit(limit)
	paged, err := PaginateSQL(d, cleaned, limit+1, offset)
	if err != nil {
		return nil, err
	}
	db, err := Open(cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	res, err := runQuery(ctx, d, db, paged, limit)
	if err != nil {
		return nil, err
	}
	res.ElapsedMs = time.Since(start).Milliseconds()
	return res, nil
}

// runOnQueryer 在给定连接/连接池上执行一条 SQL，供独立执行与单会话顺序执行共用。
func runOnQueryer(ctx context.Context, d Dialect, q queryer, sqlText string, limit int) (*QueryResult, error) {
	cleaned, err := stripSQL(d, sqlText)
	if err != nil {
		return nil, err
	}
	if cleaned == "" {
		return nil, errors.New("SQL 不能为空")
	}
	limit = clampLimit(limit)

	start := time.Now()
	var res *QueryResult
	if queryKeywords[firstKeyword(cleaned)] {
		res, err = runQuery(ctx, d, q, cleaned, limit)
	} else {
		res, err = runExec(ctx, q, cleaned)
	}
	if err != nil {
		return nil, err
	}
	res.ElapsedMs = time.Since(start).Milliseconds()
	return res, nil
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return DefaultQueryLimit
	}
	if limit > MaxQueryLimit {
		return MaxQueryLimit
	}
	return limit
}

func firstKeyword(sqlText string) string {
	trimmed := strings.TrimSpace(sqlText)
	i := 0
	for i < len(trimmed) && isWordStart(trimmed[i]) {
		i++
	}
	return strings.ToLower(trimmed[:i])
}

func runQuery(ctx context.Context, d Dialect, q queryer, sqlText string, limit int) (*QueryResult, error) {
	rows, err := q.QueryContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}

	columns := make([]QueryColumn, len(names))
	binaryCols := make([]bool, len(names))
	for i, name := range names {
		dataType := ""
		nullable := false
		if i < len(colTypes) {
			dataType = strings.ToLower(colTypes[i].DatabaseTypeName())
			if ok, canNull := colTypes[i].Nullable(); ok {
				nullable = canNull
			}
		}
		binaryCols[i] = isBinaryType(d, dataType)
		columns[i] = QueryColumn{
			Name:     name,
			DataType: dataType,
			Nullable: nullable,
			ReadOnly: binaryCols[i],
		}
	}

	out := make([][]any, 0, limit)
	truncated := false
	for rows.Next() {
		if len(out) >= limit {
			truncated = true
			break
		}
		vals := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make([]any, len(names))
		for i, v := range vals {
			row[i] = normalizeValue(v, binaryCols[i])
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &QueryResult{
		Columns:       columns,
		Rows:          out,
		RowCount:      int64(len(out)),
		Truncated:     truncated,
		StatementType: "query",
		PrimaryKeys:   []string{},
	}, nil
}

func runExec(ctx context.Context, q queryer, sqlText string) (*QueryResult, error) {
	res, err := q.ExecContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	out := &QueryResult{
		Columns:       []QueryColumn{},
		Rows:          [][]any{},
		StatementType: "exec",
		PrimaryKeys:   []string{},
	}
	if affected, err := res.RowsAffected(); err == nil {
		out.AffectedRows = affected
	}
	if lastID, err := res.LastInsertId(); err == nil {
		out.LastInsertID = lastID
	}
	return out, nil
}

const (
	maxSafeInteger = 9007199254740991
	minSafeInteger = -9007199254740991
)

// normalizeValue 把数据库驱动返回值归一化为可 JSON 序列化的值：
// 文本列 []byte 转 string，二进制列转 "<BLOB n bytes>"，超出 JS 安全整数的整数转十进制字符串。
func normalizeValue(v any, binary bool) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []byte:
		if binary {
			return fmt.Sprintf("<BLOB %d bytes>", len(x))
		}
		return string(x)
	case int64:
		if x > maxSafeInteger || x < minSafeInteger {
			return strconv.FormatInt(x, 10)
		}
		return x
	case uint64:
		if x > uint64(maxSafeInteger) {
			return strconv.FormatUint(x, 10)
		}
		return x
	case time.Time:
		return x.Format("2006-01-02 15:04:05")
	default:
		return v
	}
}

// ResolveEditable 判定查询结果是否可安全生成表格编辑语句：
// 仅单表原始字段 SELECT、存在主键且结果包含全部主键列时可编辑。
func ResolveEditable(ctx context.Context, cfg ConnConfig, defaultDB, sqlText string, res *QueryResult) {
	if res == nil || res.StatementType != "query" {
		return
	}
	db, err := Open(cfg)
	if err != nil {
		res.Editable = false
		res.EditableReason = "读取表结构失败: " + FormatError(cfg.Type, err)
		return
	}
	defer db.Close()
	resolveEditableOn(ctx, db, cfg, defaultDB, sqlText, res)
}

// resolveEditableOn 在给定连接上读取表元数据并判定可编辑性。
func resolveEditableOn(ctx context.Context, q queryer, cfg ConnConfig, defaultDB, sqlText string, res *QueryResult) {
	if res == nil || res.StatementType != "query" {
		return
	}
	d := cfg.dialect()
	fail := func(reason string) {
		res.Editable = false
		res.EditableReason = reason
	}

	schema, table, okExtract := extractSingleTable(d, sqlText)
	if !okExtract {
		fail("仅单表原始字段查询支持编辑")
		return
	}
	if d == DialectSQLServer {
		// SQL Server 的 MYDB.dbo.TABLE 是「库.架构.表」，两段式 [dbo].[users] 的第一段是架构名而非库名，
		// 表结构读取始终以当前选择的数据库为准，架构由系统视图自动解析。
		schema = strings.TrimSpace(defaultDB)
	} else if schema == "" {
		schema = strings.TrimSpace(defaultDB)
	}
	if schema == "" {
		fail("请先选择数据库")
		return
	}

	meta, err := loadTableMeta(ctx, q, d, schema, table)
	if err != nil {
		if errors.Is(err, ErrTableNotFound) {
			fail(fmt.Sprintf("表 %s 不存在", table))
		} else {
			fail("读取表结构失败: " + FormatError(d, err))
		}
		return
	}
	if len(meta.PrimaryKeys) == 0 {
		fail(fmt.Sprintf("表 %s 没有主键，无法安全生成更新语句", table))
		return
	}

	colByName := make(map[string]ColumnMeta, len(meta.Columns))
	for _, col := range meta.Columns {
		colByName[strings.ToLower(col.Name)] = col
	}
	seen := make(map[string]bool, len(res.Columns))
	pkPresent := make(map[string]bool, len(meta.PrimaryKeys))
	for _, pk := range meta.PrimaryKeys {
		pkPresent[strings.ToLower(pk)] = false
	}
	for _, rc := range res.Columns {
		key := strings.ToLower(rc.Name)
		if _, exists := colByName[key]; !exists {
			fail("仅单表原始字段查询支持编辑，当前结果含表达式或别名列")
			return
		}
		if seen[key] {
			fail("查询结果包含重复列名，无法安全编辑")
			return
		}
		seen[key] = true
		if _, isPK := pkPresent[key]; isPK {
			pkPresent[key] = true
		}
	}
	for _, pk := range meta.PrimaryKeys {
		if !pkPresent[strings.ToLower(pk)] {
			fail(fmt.Sprintf("查询结果必须包含主键列 %s 才能编辑", pk))
			return
		}
	}

	res.Editable = true
	res.EditableReason = ""
	res.Table = meta.Table
	res.Database = meta.Schema
	res.PrimaryKeys = append([]string{}, meta.PrimaryKeys...)
	for i := range res.Columns {
		mc := colByName[strings.ToLower(res.Columns[i].Name)]
		res.Columns[i].PrimaryKey = mc.PrimaryKey
		res.Columns[i].ReadOnly = mc.Generated || mc.Binary
	}
}

func isSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return true
	}
	return false
}

// scanQuotedSection 从 start（指向起始引号）扫描到匹配的闭合引号之后，返回结束下标。
// 兼容单引号字符串、双引号标识符/字符串、反引号标识符与 SQL Server 方括号标识符；
// 仅 MySQL 的单/双引号字符串启用反斜杠转义，双写闭合符在各类型下均生效。
func scanQuotedSection(s string, start int, d Dialect) (int, error) {
	n := len(s)
	open := s[start]
	closer := open
	backslash := false
	switch open {
	case '\'':
		closer = '\''
		backslash = d == DialectMySQL
	case '"':
		closer = '"'
		backslash = d == DialectMySQL
	case '`':
		closer = '`'
	case '[':
		closer = ']'
	default:
		return start, fmt.Errorf("无效的引号：%q", open)
	}
	i := start + 1
	for i < n {
		ch := s[i]
		i++
		if backslash && ch == '\\' && i < n {
			i++
			continue
		}
		if ch == closer {
			if i < n && s[i] == closer {
				i++
				continue
			}
			return i, nil
		}
	}
	switch open {
	case '\'':
		return 0, errors.New("SQL 引号未闭合")
	case '"':
		return 0, errors.New("SQL 引号未闭合")
	case '`':
		return 0, errors.New("SQL 反引号未闭合")
	default:
		return 0, errors.New("SQL 方括号未闭合")
	}
}

// dollarTagAt 识别 PostgreSQL 美元引号起始标记（$$ 或 $tag$）。
func dollarTagAt(s string, i int) (string, bool) {
	if i >= len(s) || s[i] != '$' {
		return "", false
	}
	j := i + 1
	for j < len(s) {
		c := s[j]
		if c == '$' {
			return s[i : j+1], true
		}
		if !isWordStart(c) && !(c >= '0' && c <= '9') {
			return "", false
		}
		j++
	}
	return "", false
}

// matchDollarSection 扫描 PostgreSQL 美元引号段，返回结束下标与是否闭合。
func matchDollarSection(s string, start int) (int, string, bool) {
	tag, ok := dollarTagAt(s, start)
	if !ok {
		return start, "", false
	}
	rest := s[start+len(tag):]
	end := strings.Index(rest, tag)
	if end < 0 {
		return start, tag, false
	}
	return start + len(tag) + end + len(tag), tag, true
}

// stripSQL 去掉首尾空白、注释与结尾分号，并检测多条语句。
// 扫描器识别单/双引号、反引号、SQL Server 方括号、PostgreSQL 美元引号与各类注释。
func stripSQL(d Dialect, sqlText string) (string, error) {
	d = NormalizeDialect(string(d))
	var b strings.Builder
	n := len(sqlText)
	i := 0
	sawSemicolon := false
	for i < n {
		c := sqlText[i]

		if c == '\'' || c == '"' || c == '`' || (d == DialectSQLServer && c == '[') {
			if sawSemicolon {
				return "", errMultipleStatements
			}
			end, err := scanQuotedSection(sqlText, i, d)
			if err != nil {
				return "", err
			}
			b.WriteString(sqlText[i:end])
			i = end
			continue
		}

		if d == DialectPostgres && c == '$' {
			if end, _, okTag := matchDollarSection(sqlText, i); okTag {
				if sawSemicolon {
					return "", errMultipleStatements
				}
				b.WriteString(sqlText[i:end])
				i = end
				continue
			} else if _, isTag := dollarTagAt(sqlText, i); isTag {
				return "", errors.New("SQL 美元引号未闭合")
			}
		}

		if c == '-' && i+1 < n && sqlText[i+1] == '-' &&
			(d != DialectMySQL || i+2 >= n || isSpace(sqlText[i+2])) {
			for i < n && sqlText[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
			continue
		}
		if d == DialectMySQL && c == '#' {
			for i < n && sqlText[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
			continue
		}
		if c == '/' && i+1 < n && sqlText[i+1] == '*' {
			end := strings.Index(sqlText[i+2:], "*/")
			if end < 0 {
				return "", errors.New("SQL 块注释未闭合")
			}
			i = i + 2 + end + 2
			b.WriteByte(' ')
			continue
		}

		if c == ';' {
			sawSemicolon = true
			i++
			continue
		}
		if sawSemicolon {
			if isSpace(c) {
				i++
				continue
			}
			return "", errMultipleStatements
		}
		b.WriteByte(c)
		i++
	}
	return strings.TrimSpace(b.String()), nil
}

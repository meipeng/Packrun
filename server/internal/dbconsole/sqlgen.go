package dbconsole

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// RowUpdate 已有行更新：Keys 为主键值（来自原始行），Changes 为修改后的列值。
type RowUpdate struct {
	Keys    map[string]any `json:"keys"`
	Changes map[string]any `json:"changes"`
}

// RowDelete 已有行删除：Keys 为主键值。
type RowDelete struct {
	Keys map[string]any `json:"keys"`
}

// ChangesRequest 表格保存请求。
type ChangesRequest struct {
	Database string           `json:"database"`
	Table    string           `json:"table"`
	Updates  []RowUpdate      `json:"updates"`
	Inserts  []map[string]any `json:"inserts"`
	Deletes  []RowDelete      `json:"deletes"`
}

// StatementSet 按类型汇总的 SQL 文本（字面量版本，用于复制/展示）。
type StatementSet struct {
	Updates []string `json:"updates"`
	Inserts []string `json:"inserts"`
	Deletes []string `json:"deletes"`
}

// BuiltStatement 一条待执行语句：SQL 为占位符版本，Preview 为字面量版本。
type BuiltStatement struct {
	Kind    string // UPDATE | INSERT | DELETE
	SQL     string // 占位符版本，用于执行
	Args    []any
	Preview string // 字面量版本，用于复制/展示
}

var (
	selectPrefixRe = regexp.MustCompile(`(?i)^select\b`)
	nonEditableRe  = regexp.MustCompile(`(?i)\b(join|union|group\s+by|having|distinct)\b`)
	allowedTailRe  = regexp.MustCompile(`(?i)^(where\b|order\s+by\b|limit\b|for\s+update\b|fetch\b|offset\b)`)
	numericLitRe   = regexp.MustCompile(`^[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$`)
)

// ExtractSingleTable 尝试从单表 SELECT 语句中解析 schema 与表名（按 MySQL 语法解析）。
// WITH、JOIN、UNION、GROUP BY、HAVING、DISTINCT、多表 FROM 均视为不可编辑。
func ExtractSingleTable(sqlText string) (schema, table string, ok bool) {
	return extractSingleTable(DialectMySQL, sqlText)
}

func extractSingleTable(d Dialect, sqlText string) (schema, table string, ok bool) {
	cleaned, err := stripSQL(d, sqlText)
	if err != nil || cleaned == "" {
		return "", "", false
	}
	if !selectPrefixRe.MatchString(cleaned) {
		return "", "", false
	}
	if nonEditableRe.MatchString(cleaned) {
		return "", "", false
	}

	fromPos := findKeywordOutsideQuotes(cleaned, "from")
	if fromPos < 0 {
		return "", "", false
	}
	pos := skipSpaces(cleaned, fromPos+len("from"))

	ident1, next, okIdent := parseIdent(cleaned, pos)
	if !okIdent {
		return "", "", false
	}
	pos = skipSpaces(cleaned, next)

	if pos < len(cleaned) && cleaned[pos] == '.' {
		pos = skipSpaces(cleaned, pos+1)
		ident2, next2, okIdent2 := parseIdent(cleaned, pos)
		if !okIdent2 {
			return "", "", false
		}
		schema, table = ident1, ident2
		pos = skipSpaces(cleaned, next2)
		// SQL Server 支持 库.架构.表 三段式命名，第一段作为库名、第三段作为表名。
		if d == DialectSQLServer && pos < len(cleaned) && cleaned[pos] == '.' {
			pos = skipSpaces(cleaned, pos+1)
			ident3, next3, okIdent3 := parseIdent(cleaned, pos)
			if !okIdent3 {
				return "", "", false
			}
			table = ident3
			pos = skipSpaces(cleaned, next3)
		}
	} else {
		table = ident1
	}

	// 可选别名：AS x / x（反引号、双引号、方括号或裸标识符，且不能是子句关键字）
	if pos < len(cleaned) {
		if word, after := matchWord(cleaned, pos); word != "" {
			switch word {
			case "as":
				pos = skipSpaces(cleaned, after)
				_, nextAlias, okAlias := parseIdent(cleaned, pos)
				if !okAlias {
					return "", "", false
				}
				pos = skipSpaces(cleaned, nextAlias)
			default:
				if !isClauseWord(word) {
					pos = skipSpaces(cleaned, after)
				}
			}
		} else if cleaned[pos] == '`' || cleaned[pos] == '"' || cleaned[pos] == '[' {
			_, nextAlias, okAlias := parseIdent(cleaned, pos)
			if !okAlias {
				return "", "", false
			}
			pos = skipSpaces(cleaned, nextAlias)
		}
	}

	if pos >= len(cleaned) {
		return schema, table, true
	}
	if allowedTailRe.MatchString(cleaned[pos:]) {
		return schema, table, true
	}
	return "", "", false
}

// QuoteIdent 按数据库类型包裹标识符：MySQL 用反引号，PostgreSQL/Oracle/达梦用双引号，SQL Server 用方括号。
func QuoteIdent(d Dialect, name string) string {
	switch NormalizeDialect(string(d)) {
	case DialectPostgres, DialectOracle, DialectDM:
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	case DialectSQLServer:
		return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
	default:
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
}

// QualifiedTable 返回 schema.table 形式的限定表名；schema 为空时只返回表名。
func QualifiedTable(d Dialect, schema, table string) string {
	if strings.TrimSpace(schema) == "" {
		return QuoteIdent(d, table)
	}
	return QuoteIdent(d, schema) + "." + QuoteIdent(d, table)
}

// sqlLiteral 把值按列类型与数据库类型渲染为 SQL 字面量（用于复制与预览）。
func sqlLiteral(d Dialect, v any, col ColumnMeta) string {
	d = NormalizeDialect(string(d))
	switch x := v.(type) {
	case nil:
		return "NULL"
	case bool:
		if d == DialectOracle || d == DialectDM || d == DialectSQLServer {
			// Oracle / 达梦 / SQL Server 没有布尔字面量，使用 1/0。
			if x {
				return "1"
			}
			return "0"
		}
		if x {
			return "TRUE"
		}
		return "FALSE"
	case json.Number:
		return numericOrQuoted(d, x.String(), col)
	case string:
		return quoteSQLString(d, x)
	case []byte:
		return quoteSQLString(d, string(x))
	case int:
		return numericOrQuoted(d, strconv.Itoa(x), col)
	case int8:
		return numericOrQuoted(d, strconv.FormatInt(int64(x), 10), col)
	case int16:
		return numericOrQuoted(d, strconv.FormatInt(int64(x), 10), col)
	case int32:
		return numericOrQuoted(d, strconv.FormatInt(int64(x), 10), col)
	case int64:
		return numericOrQuoted(d, strconv.FormatInt(x, 10), col)
	case uint:
		return numericOrQuoted(d, strconv.FormatUint(uint64(x), 10), col)
	case uint8:
		return numericOrQuoted(d, strconv.FormatUint(uint64(x), 10), col)
	case uint16:
		return numericOrQuoted(d, strconv.FormatUint(uint64(x), 10), col)
	case uint32:
		return numericOrQuoted(d, strconv.FormatUint(uint64(x), 10), col)
	case uint64:
		return numericOrQuoted(d, strconv.FormatUint(x, 10), col)
	case float32:
		return numericOrQuoted(d, strconv.FormatFloat(float64(x), 'g', -1, 32), col)
	case float64:
		return numericOrQuoted(d, strconv.FormatFloat(x, 'g', -1, 64), col)
	default:
		return quoteSQLString(d, fmt.Sprint(v))
	}
}

func numericOrQuoted(d Dialect, text string, col ColumnMeta) string {
	if isNumericColumn(d, col) && numericLitRe.MatchString(text) {
		return text
	}
	return quoteSQLString(d, text)
}

// quoteSQLString 按数据库类型转义字符串字面量：
// MySQL 使用反斜杠转义；其余数据库使用标准 SQL 的单引号双写（SQL Server 加 N 前缀保留 Unicode）。
func quoteSQLString(d Dialect, s string) string {
	d = NormalizeDialect(string(d))
	var b strings.Builder
	b.Grow(len(s) + 2)
	if d == DialectMySQL {
		b.WriteByte('\'')
		for i := 0; i < len(s); i++ {
			switch c := s[i]; c {
			case '\\':
				b.WriteString(`\\`)
			case '\'':
				b.WriteString(`\'`)
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case 0:
				b.WriteString(`\0`)
			case 0x1a:
				b.WriteString(`\Z`)
			default:
				b.WriteByte(c)
			}
		}
		b.WriteByte('\'')
		return b.String()
	}
	if d == DialectSQLServer {
		b.WriteByte('N')
	}
	b.WriteByte('\'')
	b.WriteString(strings.ReplaceAll(s, "'", "''"))
	b.WriteByte('\'')
	return b.String()
}

var dateTimeLayouts = []string{
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02",
	"15:04:05",
	"15:04",
}

// toArg 把前端传入的 JSON 值转换为驱动绑定参数。
// Oracle / 达梦的时间列字符串参数会解析为 time.Time，避免依赖会话 NLS 日期格式导致写入失败。
func toArg(d Dialect, v any, col ColumnMeta) any {
	switch x := v.(type) {
	case nil:
		return nil
	case json.Number:
		return coerceDateTimeArg(d, col, x.String())
	case string:
		return coerceDateTimeArg(d, col, x)
	default:
		return v
	}
}

func coerceDateTimeArg(d Dialect, col ColumnMeta, text string) any {
	d = NormalizeDialect(string(d))
	if (d == DialectOracle || d == DialectDM) && isDateTimeType(d, col.DataType) {
		if parsed, ok := parseDateTimeText(text); ok {
			return parsed
		}
	}
	return text
}

func parseDateTimeText(text string) (time.Time, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return time.Time{}, false
	}
	for _, layout := range dateTimeLayouts {
		if t, err := time.ParseInLocation(layout, trimmed, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// BuildChanges 按表结构白名单校验并生成 UPDATE / INSERT / DELETE 语句。
func BuildChanges(d Dialect, meta *TableMeta, req ChangesRequest) ([]BuiltStatement, error) {
	d = NormalizeDialect(string(d))
	if meta == nil || len(meta.Columns) == 0 {
		return nil, errors.New("数据表不存在")
	}
	total := len(req.Updates) + len(req.Inserts) + len(req.Deletes)
	if total == 0 {
		return nil, errors.New("没有需要保存的更改")
	}

	schema := strings.TrimSpace(meta.Schema)
	if schema == "" {
		schema = strings.TrimSpace(req.Database)
	}
	tableName := strings.TrimSpace(meta.Table)
	if tableName == "" {
		tableName = strings.TrimSpace(req.Table)
	}
	if tableName == "" {
		return nil, errors.New("缺少数据表名")
	}
	qualified := QualifiedTable(d, schema, tableName)
	if d == DialectSQLServer && schema != "" {
		objectSchema := strings.TrimSpace(meta.ObjectSchema)
		if objectSchema == "" {
			objectSchema = "dbo"
		}
		qualified = QuoteIdent(d, schema) + "." + QuoteIdent(d, objectSchema) + "." + QuoteIdent(d, tableName)
	}
	// 仅 MySQL 支持 UPDATE/DELETE ... LIMIT 1；其它数据库按主键等值条件更新，天然只命中一行。
	limitSuffix := ""
	if d == DialectMySQL {
		limitSuffix = " LIMIT 1"
	}

	lookup := func(name string) (ColumnMeta, bool) {
		for _, col := range meta.Columns {
			if col.Name == name {
				return col, true
			}
		}
		lower := strings.ToLower(name)
		for _, col := range meta.Columns {
			if strings.ToLower(col.Name) == lower {
				return col, true
			}
		}
		return ColumnMeta{}, false
	}

	pkCols := make([]ColumnMeta, 0, len(meta.PrimaryKeys))
	pkLower := make(map[string]bool, len(meta.PrimaryKeys))
	for _, pk := range meta.PrimaryKeys {
		col, exists := lookup(pk)
		if !exists {
			return nil, fmt.Errorf("主键字段 %s 不在表结构中", pk)
		}
		pkCols = append(pkCols, col)
		pkLower[strings.ToLower(pk)] = true
	}
	if len(pkCols) == 0 {
		return nil, errors.New("数据表没有主键，无法安全生成变更语句")
	}

	placeholderSeq := 0
	nextPlaceholder := func() string {
		placeholderSeq++
		return bindPlaceholder(d, placeholderSeq)
	}

	buildWhere := func(keys map[string]any) (clause string, args []any, preview string, err error) {
		if len(keys) == 0 {
			return "", nil, "", errors.New("缺少主键条件")
		}
		for k := range keys {
			if _, exists := lookup(k); !exists {
				return "", nil, "", fmt.Errorf("未知字段：%s", k)
			}
			if !pkLower[strings.ToLower(k)] {
				return "", nil, "", fmt.Errorf("主键条件包含非主键字段：%s", k)
			}
		}
		clauses := make([]string, 0, len(pkCols))
		args = make([]any, 0, len(pkCols))
		previews := make([]string, 0, len(pkCols))
		for _, pk := range pkCols {
			val, present := lookupValueCI(keys, pk.Name)
			if !present || val == nil {
				return "", nil, "", fmt.Errorf("缺少主键字段 %s", pk.Name)
			}
			clauses = append(clauses, QuoteIdent(d, pk.Name)+" = "+nextPlaceholder())
			args = append(args, toArg(d, val, pk))
			previews = append(previews, QuoteIdent(d, pk.Name)+" = "+sqlLiteral(d, val, pk))
		}
		return strings.Join(clauses, " AND "), args, strings.Join(previews, " AND "), nil
	}

	stmts := make([]BuiltStatement, 0, total)

	for _, up := range req.Updates {
		if len(up.Changes) == 0 {
			return nil, errors.New("更新语句缺少修改字段")
		}
		for k := range up.Changes {
			if _, exists := lookup(k); !exists {
				return nil, fmt.Errorf("未知字段：%s", k)
			}
		}
		type changePair struct {
			col ColumnMeta
			val any
		}
		pairs := make([]changePair, 0, len(up.Changes))
		for _, col := range meta.Columns {
			val, present := lookupValueCI(up.Changes, col.Name)
			if !present {
				continue
			}
			if col.Generated {
				return nil, fmt.Errorf("字段 %s 为生成列，不能修改", col.Name)
			}
			if col.Binary {
				return nil, fmt.Errorf("字段 %s 为二进制只读字段，不能修改", col.Name)
			}
			pairs = append(pairs, changePair{col: col, val: val})
		}
		if len(pairs) == 0 {
			return nil, errors.New("更新语句缺少修改字段")
		}
		placeholderSeq = 0
		setPlaceholders := make([]string, len(pairs))
		setPreview := make([]string, len(pairs))
		args := make([]any, 0, len(pairs)+len(pkCols))
		for i, p := range pairs {
			setPlaceholders[i] = QuoteIdent(d, p.col.Name) + " = " + nextPlaceholder()
			setPreview[i] = QuoteIdent(d, p.col.Name) + " = " + sqlLiteral(d, p.val, p.col)
			args = append(args, toArg(d, p.val, p.col))
		}
		whereSQL, whereArgs, wherePreview, err := buildWhere(up.Keys)
		if err != nil {
			return nil, err
		}
		args = append(args, whereArgs...)
		stmts = append(stmts, BuiltStatement{
			Kind: "UPDATE",
			SQL: "UPDATE " + qualified + " SET " + strings.Join(setPlaceholders, ", ") +
				" WHERE " + whereSQL + limitSuffix,
			Args: args,
			Preview: "UPDATE " + qualified + " SET " + strings.Join(setPreview, ", ") +
				" WHERE " + wherePreview + limitSuffix,
		})
	}

	for _, row := range req.Inserts {
		if len(row) == 0 {
			return nil, errors.New("新增行缺少字段")
		}
		for k := range row {
			col, exists := lookup(k)
			if !exists {
				return nil, fmt.Errorf("未知字段：%s", k)
			}
			if col.Generated {
				return nil, fmt.Errorf("字段 %s 为生成列，不能写入", col.Name)
			}
			if col.Binary {
				return nil, fmt.Errorf("字段 %s 为二进制只读字段，不能写入", col.Name)
			}
		}
		cols := make([]ColumnMeta, 0, len(row))
		vals := make([]any, 0, len(row))
		for _, col := range meta.Columns {
			val, present := lookupValueCI(row, col.Name)
			if !present {
				continue
			}
			// 自增/序列列（IDENTITY / AUTO_INCREMENT / NEXTVAL）留空时交给数据库生成，不显式写入 NULL。
			if col.AutoIncrement && val == nil {
				continue
			}
			cols = append(cols, col)
			vals = append(vals, val)
		}
		if len(cols) == 0 {
			return nil, errors.New("新增行缺少字段")
		}
		placeholderSeq = 0
		colSQL := make([]string, len(cols))
		placeholders := make([]string, len(cols))
		previewVals := make([]string, len(cols))
		args := make([]any, 0, len(cols))
		for i, col := range cols {
			colSQL[i] = QuoteIdent(d, col.Name)
			placeholders[i] = nextPlaceholder()
			previewVals[i] = sqlLiteral(d, vals[i], col)
			args = append(args, toArg(d, vals[i], col))
		}
		stmts = append(stmts, BuiltStatement{
			Kind: "INSERT",
			SQL: "INSERT INTO " + qualified + " (" + strings.Join(colSQL, ", ") +
				") VALUES (" + strings.Join(placeholders, ", ") + ")",
			Args: args,
			Preview: "INSERT INTO " + qualified + " (" + strings.Join(colSQL, ", ") +
				") VALUES (" + strings.Join(previewVals, ", ") + ")",
		})
	}

	for _, del := range req.Deletes {
		placeholderSeq = 0
		whereSQL, whereArgs, wherePreview, err := buildWhere(del.Keys)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, BuiltStatement{
			Kind:    "DELETE",
			SQL:     "DELETE FROM " + qualified + " WHERE " + whereSQL + limitSuffix,
			Args:    whereArgs,
			Preview: "DELETE FROM " + qualified + " WHERE " + wherePreview + limitSuffix,
		})
	}

	return stmts, nil
}

// Apply 在单个事务内依次执行全部语句，任一条失败即回滚并返回该条错误。
func Apply(ctx context.Context, db *sql.DB, stmts []BuiltStatement) (updated, inserted, deleted int, err error) {
	if len(stmts) == 0 {
		return 0, 0, 0, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	for _, stmt := range stmts {
		if _, execErr := tx.ExecContext(ctx, stmt.SQL, stmt.Args...); execErr != nil {
			err = fmt.Errorf("%s 执行失败: %w", stmt.Kind, execErr)
			return 0, 0, 0, err
		}
		switch stmt.Kind {
		case "UPDATE":
			updated++
		case "INSERT":
			inserted++
		case "DELETE":
			deleted++
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, 0, err
	}
	return updated, inserted, deleted, nil
}

// SetFromStatements 按语句类型汇总字面量 SQL 文本。
func SetFromStatements(stmts []BuiltStatement) StatementSet {
	set := StatementSet{Updates: []string{}, Inserts: []string{}, Deletes: []string{}}
	for _, stmt := range stmts {
		switch stmt.Kind {
		case "UPDATE":
			set.Updates = append(set.Updates, stmt.Preview)
		case "INSERT":
			set.Inserts = append(set.Inserts, stmt.Preview)
		case "DELETE":
			set.Deletes = append(set.Deletes, stmt.Preview)
		}
	}
	return set
}

func lookupValueCI(m map[string]any, name string) (any, bool) {
	if v, ok := m[name]; ok {
		return v, true
	}
	lower := strings.ToLower(name)
	for k, v := range m {
		if strings.ToLower(k) == lower {
			return v, true
		}
	}
	return nil, false
}

func isIdentByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z':
		return true
	case c >= 'A' && c <= 'Z':
		return true
	case c >= '0' && c <= '9':
		return true
	case c == '_' || c == '$':
		return true
	case c >= 0x80:
		return true
	}
	return false
}

func isWordStart(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func skipSpaces(s string, pos int) int {
	for pos < len(s) && isSpace(s[pos]) {
		pos++
	}
	return pos
}

// parseIdent 解析标识符：支持反引号（MySQL/达梦）、双引号（标准 SQL）与方括号（SQL Server）。
func parseIdent(s string, pos int) (ident string, next int, ok bool) {
	if pos >= len(s) {
		return "", pos, false
	}
	var closer byte
	switch s[pos] {
	case '`':
		closer = '`'
	case '"':
		closer = '"'
	case '[':
		closer = ']'
	}
	if closer != 0 {
		var b strings.Builder
		i := pos + 1
		for i < len(s) {
			if s[i] == closer {
				if i+1 < len(s) && s[i+1] == closer {
					b.WriteByte(closer)
					i += 2
					continue
				}
				return b.String(), i + 1, b.Len() > 0
			}
			b.WriteByte(s[i])
			i++
		}
		return "", pos, false
	}
	i := pos
	for i < len(s) && isIdentByte(s[i]) {
		i++
	}
	if i == pos {
		return "", pos, false
	}
	return s[pos:i], i, true
}

func matchWord(s string, pos int) (word string, after int) {
	if pos >= len(s) || !isWordStart(s[pos]) {
		return "", pos
	}
	i := pos
	for i < len(s) && isIdentByte(s[i]) {
		i++
	}
	return strings.ToLower(s[pos:i]), i
}

func isClauseWord(word string) bool {
	switch word {
	case "where", "order", "limit", "for", "group", "having", "join", "union",
		"on", "using", "offset", "window", "lock", "into", "set", "values",
		"straight_join", "natural", "cross", "inner", "left", "right", "outer", "full",
		"procedure", "partition", "fetch", "connect", "start", "minus", "intersect", "except":
		return true
	}
	return false
}

// findKeywordOutsideQuotes 在引号之外查找完整关键字（小写匹配），找不到返回 -1。
func findKeywordOutsideQuotes(s, keyword string) int {
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if c == '\'' || c == '"' || c == '`' || c == '[' {
			closer := c
			if c == '[' {
				closer = ']'
			}
			i++
			for i < n {
				ch := s[i]
				i++
				if ch == '\\' && (c == '\'' || c == '"') && i < n {
					i++
					continue
				}
				if ch == closer {
					if i < n && s[i] == closer {
						i++
						continue
					}
					break
				}
			}
			continue
		}
		if isWordStart(c) {
			start := i
			for i < n && isIdentByte(s[i]) {
				i++
			}
			if strings.ToLower(s[start:i]) == keyword {
				return start
			}
			continue
		}
		i++
	}
	return -1
}

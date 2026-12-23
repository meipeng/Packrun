package dbconsole

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// SequenceSQL 按数据库类型生成读取序列下一个值的 SQL。
// MySQL 使用 AUTO_INCREMENT，没有独立序列对象，返回错误。
func SequenceSQL(d Dialect, schema, sequence string) (string, error) {
	d = NormalizeDialect(string(d))
	sequence = strings.TrimSpace(sequence)
	if sequence == "" {
		return "", errors.New("序列名不能为空")
	}
	schema = strings.TrimSpace(schema)
	switch d {
	case DialectOracle, DialectDM:
		// Oracle / 达梦：SELECT "SCHEMA"."SEQ".NEXTVAL FROM DUAL
		qualified := QuoteIdent(d, sequence)
		if schema != "" {
			qualified = QuoteIdent(d, schema) + "." + qualified
		}
		return "SELECT " + qualified + ".NEXTVAL FROM DUAL", nil
	case DialectPostgres:
		// PostgreSQL：SELECT nextval('schema.seq')
		name := sequence
		if schema != "" {
			name = schema + "." + sequence
		}
		return "SELECT nextval(" + quoteSQLString(d, name) + ")", nil
	case DialectSQLServer:
		qualified := QuoteIdent(d, sequence)
		if schema != "" {
			qualified = QuoteIdent(d, schema) + "." + qualified
		}
		return "SELECT NEXT VALUE FOR " + qualified, nil
	default:
		return "", errors.New("MySQL 使用 AUTO_INCREMENT 生成主键，不支持序列")
	}
}

// NextSequenceValue 读取指定序列的下一个值并转换为 int64。
func NextSequenceValue(ctx context.Context, cfg ConnConfig, schema, sequence string) (int64, error) {
	sqlText, err := SequenceSQL(cfg.dialect(), schema, sequence)
	if err != nil {
		return 0, err
	}
	db, err := Open(cfg)
	if err != nil {
		return 0, err
	}
	defer db.Close()

	var value any
	if err := db.QueryRowContext(ctx, sqlText).Scan(&value); err != nil {
		return 0, err
	}
	n, ok := anyToInt64(value)
	if !ok {
		return 0, fmt.Errorf("序列 %s 返回值无法转换为整数：%v", sequence, value)
	}
	return n, nil
}

func anyToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	case float32:
		return int64(x), true
	case []byte:
		return parseInt64Text(string(x))
	case string:
		return parseInt64Text(x)
	default:
		return 0, false
	}
}

func parseInt64Text(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '.'); idx >= 0 {
		s = s[:idx]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

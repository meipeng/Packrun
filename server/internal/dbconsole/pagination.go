package dbconsole

import (
	"errors"
	"strconv"
	"strings"
)

// PaginateSQL 按数据库方言为查询语句附加分页子句（limit 为本次返回行数，offset 为跳过的行数）。
// 传入语句应为单条查询（建议先经 stripSQL 处理）；各数据库生成方式：
//   - MySQL / PostgreSQL / 达梦：LIMIT n [OFFSET m]
//   - Oracle 12c+：OFFSET m ROWS FETCH NEXT n ROWS ONLY（m=0 时为 FETCH FIRST n ROWS ONLY）
//   - SQL Server：有 ORDER BY 时追加 OFFSET/FETCH；无 ORDER BY 时 offset=0 用 TOP 子查询，
//     offset>0 时包一层 ORDER BY (SELECT NULL) 再 OFFSET/FETCH。
func PaginateSQL(d Dialect, sqlText string, limit, offset int) (string, error) {
	d = NormalizeDialect(string(d))
	cleaned, err := stripSQL(d, sqlText)
	if err != nil {
		return "", err
	}
	if cleaned == "" {
		return "", errors.New("SQL 不能为空")
	}
	if limit <= 0 {
		return "", errors.New("分页行数必须大于 0")
	}
	if offset < 0 {
		return "", errors.New("分页偏移量不能为负数")
	}

	switch d {
	case DialectOracle:
		if offset == 0 {
			return cleaned + " FETCH FIRST " + strconv.Itoa(limit) + " ROWS ONLY", nil
		}
		return cleaned + " OFFSET " + strconv.Itoa(offset) + " ROWS FETCH NEXT " + strconv.Itoa(limit) + " ROWS ONLY", nil
	case DialectSQLServer:
		if hasTopLevelOrderBy(cleaned) {
			return cleaned + " OFFSET " + strconv.Itoa(offset) + " ROWS FETCH NEXT " + strconv.Itoa(limit) + " ROWS ONLY", nil
		}
		if offset == 0 {
			return "SELECT TOP (" + strconv.Itoa(limit) + ") * FROM (" + cleaned + ") AS _pg", nil
		}
		return "SELECT * FROM (" + cleaned + ") AS _pg ORDER BY (SELECT NULL) OFFSET " +
			strconv.Itoa(offset) + " ROWS FETCH NEXT " + strconv.Itoa(limit) + " ROWS ONLY", nil
	case DialectDM, DialectPostgres, DialectMySQL:
		if offset == 0 {
			return cleaned + " LIMIT " + strconv.Itoa(limit), nil
		}
		return cleaned + " LIMIT " + strconv.Itoa(limit) + " OFFSET " + strconv.Itoa(offset), nil
	default:
		return "", errors.New("不支持的数据库类型：无法生成分页语句")
	}
}

// hasTopLevelOrderBy 判断 SQL 顶层（括号之外）是否包含 ORDER BY 子句。
func hasTopLevelOrderBy(sqlText string) bool {
	n := len(sqlText)
	depth := 0
	i := 0
	for i < n {
		c := sqlText[i]
		if c == '\'' || c == '"' || c == '`' || c == '[' {
			closer := c
			if c == '[' {
				closer = ']'
			}
			i++
			for i < n {
				if sqlText[i] == closer {
					if i+1 < n && sqlText[i+1] == closer {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		switch c {
		case '(':
			depth++
			i++
			continue
		case ')':
			if depth > 0 {
				depth--
			}
			i++
			continue
		}
		if depth == 0 && isWordStart(c) {
			start := i
			for i < n && isIdentByte(sqlText[i]) {
				i++
			}
			if strings.EqualFold(sqlText[start:i], "order") {
				j := skipSpaces(sqlText, i)
				if word, _ := matchWord(sqlText, j); strings.EqualFold(word, "by") {
					return true
				}
			}
			continue
		}
		i++
	}
	return false
}

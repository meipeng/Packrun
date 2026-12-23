// Package dbconsole 提供外部数据库连接测试、元数据浏览、SQL 查询执行与表格数据变更语句生成。
// 支持的数据库类型：MySQL、PostgreSQL、Oracle、达梦（DM）、SQL Server。
package dbconsole

import (
	"strconv"
	"strings"
)

// Dialect 数据库类型标识（落库值使用小写英文）。
type Dialect string

const (
	DialectMySQL     Dialect = "mysql"
	DialectPostgres  Dialect = "postgres"
	DialectOracle    Dialect = "oracle"
	DialectDM        Dialect = "dm"
	DialectSQLServer Dialect = "sqlserver"
)

// supportedDialects 支持的数据库类型（展示顺序）。
var supportedDialects = []Dialect{
	DialectMySQL,
	DialectPostgres,
	DialectOracle,
	DialectDM,
	DialectSQLServer,
}

// NormalizeDialect 归一化数据库类型：空值回退 MySQL，常见别名映射到标准值；
// 未知值原样返回（小写），由 IsSupportedDialect 判定是否支持。
func NormalizeDialect(raw string) Dialect {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "mysql", "mariadb":
		return DialectMySQL
	case "postgres", "postgresql", "pg":
		return DialectPostgres
	case "oracle", "ora", "orcl":
		return DialectOracle
	case "dm", "dm7", "dm8", "dameng", "达梦":
		return DialectDM
	case "sqlserver", "mssql", "sql_server", "sql-server", "sqlsrv":
		return DialectSQLServer
	}
	return Dialect(s)
}

// IsSupportedDialect 判断是否为受支持的数据库类型。
func IsSupportedDialect(d Dialect) bool {
	for _, item := range supportedDialects {
		if item == d {
			return true
		}
	}
	return false
}

// SupportedDialects 返回全部受支持的数据库类型。
func SupportedDialects() []Dialect {
	out := make([]Dialect, len(supportedDialects))
	copy(out, supportedDialects)
	return out
}

// DialectLabel 返回数据库类型的展示名称。
func DialectLabel(d Dialect) string {
	switch NormalizeDialect(string(d)) {
	case DialectMySQL:
		return "MySQL"
	case DialectPostgres:
		return "PostgreSQL"
	case DialectOracle:
		return "Oracle"
	case DialectDM:
		return "达梦"
	case DialectSQLServer:
		return "SQL Server"
	}
	return string(d)
}

// DefaultPort 返回数据库类型的默认端口；未知类型返回 0。
func DefaultPort(d Dialect) int {
	switch NormalizeDialect(string(d)) {
	case DialectMySQL:
		return 3306
	case DialectPostgres:
		return 5432
	case DialectOracle:
		return 1521
	case DialectDM:
		return 5236
	case DialectSQLServer:
		return 1433
	}
	return 0
}

// effectiveDialect 返回 ConnConfig 的归一化类型。
func (c ConnConfig) dialect() Dialect {
	return NormalizeDialect(string(c.Type))
}

// bindPlaceholder 返回指定序号（从 1 开始）的占位符：
// MySQL / 达梦使用 ?；PostgreSQL 使用 $N；Oracle 使用 :N；SQL Server 使用 @pN。
func bindPlaceholder(d Dialect, index int) string {
	switch NormalizeDialect(string(d)) {
	case DialectPostgres:
		return "$" + strconv.Itoa(index)
	case DialectOracle:
		return ":" + strconv.Itoa(index)
	case DialectSQLServer:
		return "@p" + strconv.Itoa(index)
	default:
		return "?"
	}
}

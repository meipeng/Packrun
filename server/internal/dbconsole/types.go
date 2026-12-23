package dbconsole

import (
	"regexp"
	"strings"
)

// 统一逻辑数据类型（跨数据库映射结果）。
const (
	LogicalInteger   = "integer"
	LogicalDecimal   = "decimal"
	LogicalFloat     = "float"
	LogicalBoolean   = "boolean"
	LogicalString    = "string"
	LogicalBinary    = "binary"
	LogicalDate      = "date"
	LogicalTime      = "time"
	LogicalDateTime  = "datetime"
	LogicalTimestamp = "timestamp"
	LogicalJSON      = "json"
	LogicalUUID      = "uuid"
	LogicalOther     = "other"
)

var typeParamRe = regexp.MustCompile(`\([^)]*\)`)

// baseTypeName 去掉类型参数（长度/精度/时区修饰保留）并归一化空白与小写。
func baseTypeName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	s = typeParamRe.ReplaceAllString(s, " ")
	s = strings.Join(strings.Fields(s), " ")
	return s
}

// CanonicalType 把各数据库的原始类型名映射为统一逻辑类型。
// 例如：Oracle NUMBER → decimal，DM VARCHAR2 → string，SQL Server NVARCHAR → string，
// SQL Server datetime2/timestamp/rowversion 等按语义归类（timestamp 为二进制版本号）。
func CanonicalType(d Dialect, rawType string) string {
	dt := baseTypeName(rawType)
	if dt == "" {
		return LogicalOther
	}
	switch NormalizeDialect(string(d)) {
	case DialectOracle:
		return canonicalOracleType(dt)
	case DialectDM:
		return canonicalDMType(dt)
	case DialectSQLServer:
		return canonicalSQLServerType(dt)
	case DialectPostgres:
		return canonicalPostgresType(dt)
	default:
		return canonicalMySQLType(dt)
	}
}

func canonicalMySQLType(dt string) string {
	switch dt {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint", "year":
		return LogicalInteger
	case "decimal", "numeric", "dec", "fixed":
		return LogicalDecimal
	case "float", "double", "double precision", "real":
		return LogicalFloat
	case "bool", "boolean":
		return LogicalBoolean
	case "bit":
		// MySQL 的 BIT 是位域二进制类型，网格中按二进制只读处理。
		return LogicalBinary
	case "char", "varchar", "tinytext", "text", "mediumtext", "longtext", "enum", "set":
		return LogicalString
	case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob",
		"geometry", "point", "linestring", "polygon", "multipoint", "multilinestring",
		"multipolygon", "geometrycollection", "geomcollection":
		return LogicalBinary
	case "date":
		return LogicalDate
	case "time":
		return LogicalTime
	case "datetime":
		return LogicalDateTime
	case "timestamp":
		return LogicalTimestamp
	case "json":
		return LogicalJSON
	}
	return LogicalOther
}

func canonicalPostgresType(dt string) string {
	switch dt {
	case "smallint", "integer", "int", "bigint", "int2", "int4", "int8",
		"smallserial", "serial", "bigserial", "oid":
		return LogicalInteger
	case "decimal", "numeric", "money":
		return LogicalDecimal
	case "real", "float4", "double precision", "float8":
		return LogicalFloat
	case "bool", "boolean":
		return LogicalBoolean
	case "char", "character", "bpchar", "varchar", "character varying", "text", "citext", "name", "xml", "tsvector":
		return LogicalString
	case "bytea":
		return LogicalBinary
	case "date":
		return LogicalDate
	case "time", "time without time zone", "timetz", "time with time zone":
		return LogicalTime
	case "timestamp", "timestamp without time zone", "timestamptz", "timestamp with time zone":
		return LogicalTimestamp
	case "json", "jsonb":
		return LogicalJSON
	case "uuid":
		return LogicalUUID
	}
	return LogicalOther
}

func canonicalOracleType(dt string) string {
	switch {
	case dt == "integer" || dt == "int" || dt == "smallint":
		return LogicalInteger
	case dt == "number" || dt == "numeric" || dt == "decimal" || dt == "dec":
		return LogicalDecimal
	case dt == "float" || dt == "binary_float" || dt == "binary_double" || dt == "double precision":
		return LogicalFloat
	case dt == "char" || dt == "nchar" || dt == "varchar" || dt == "varchar2" ||
		dt == "nvarchar2" || dt == "clob" || dt == "nclob" || dt == "long" ||
		dt == "xmltype" || dt == "rowid" || dt == "urowid":
		return LogicalString
	case dt == "blob" || dt == "raw" || dt == "long raw" || dt == "bfile":
		return LogicalBinary
	case dt == "date":
		// Oracle DATE 同时包含日期与时间。
		return LogicalDateTime
	case strings.HasPrefix(dt, "timestamp"):
		return LogicalTimestamp
	case dt == "json":
		return LogicalJSON
	}
	return LogicalOther
}

func canonicalDMType(dt string) string {
	switch {
	case dt == "tinyint" || dt == "smallint" || dt == "int" || dt == "integer" ||
		dt == "bigint" || dt == "byte" || dt == "binary_integer" || dt == "pls_integer":
		return LogicalInteger
	case dt == "number" || dt == "numeric" || dt == "decimal" || dt == "dec" ||
		dt == "money" || dt == "smallmoney":
		return LogicalDecimal
	case dt == "float" || dt == "double" || dt == "double precision" || dt == "real" ||
		dt == "binary_float" || dt == "binary_double":
		return LogicalFloat
	case dt == "bit" || dt == "bool" || dt == "boolean":
		return LogicalBoolean
	case dt == "char" || dt == "character" || dt == "varchar" || dt == "varchar2" ||
		dt == "nchar" || dt == "nvarchar" || dt == "nvarchar2" || dt == "text" ||
		dt == "clob" || dt == "nclob" || dt == "long" || dt == "longvarchar" ||
		dt == "xml" || dt == "xmltype":
		return LogicalString
	case dt == "binary" || dt == "varbinary" || dt == "longvarbinary" || dt == "raw" ||
		dt == "blob" || dt == "bfile" || dt == "image" || dt == "geometry" ||
		dt == "point" || dt == "linestring" || dt == "polygon":
		return LogicalBinary
	case dt == "date":
		return LogicalDate
	case dt == "time" || strings.HasPrefix(dt, "time with") || strings.HasPrefix(dt, "time("):
		return LogicalTime
	case dt == "datetime" || strings.HasPrefix(dt, "datetime with") || dt == "smalldatetime":
		return LogicalDateTime
	case dt == "timestamp" || strings.HasPrefix(dt, "timestamp"):
		return LogicalTimestamp
	}
	return LogicalOther
}

func canonicalSQLServerType(dt string) string {
	switch dt {
	case "tinyint", "smallint", "int", "bigint":
		return LogicalInteger
	case "decimal", "numeric", "money", "smallmoney":
		return LogicalDecimal
	case "float", "real":
		return LogicalFloat
	case "bit":
		return LogicalBoolean
	case "char", "nchar", "varchar", "nvarchar", "text", "ntext", "xml", "sysname":
		return LogicalString
	case "binary", "varbinary", "image", "timestamp", "rowversion":
		// SQL Server 的 timestamp 是行版本号（二进制），不是时间类型。
		return LogicalBinary
	case "date":
		return LogicalDate
	case "time":
		return LogicalTime
	case "datetime", "datetime2", "smalldatetime":
		return LogicalDateTime
	case "datetimeoffset":
		return LogicalTimestamp
	case "uniqueidentifier":
		return LogicalUUID
	case "geometry", "geography", "hierarchyid":
		return LogicalBinary
	}
	return LogicalOther
}

// isBinaryType 判断列类型是否属于二进制/空间类型（结果不可在网格中编辑）。
func isBinaryType(d Dialect, dataType string) bool {
	return CanonicalType(d, dataType) == LogicalBinary
}

// isNumericType 判断原始类型是否数值/布尔类型（用于字面量渲染，避免给数字加引号）。
func isNumericType(d Dialect, dataType string) bool {
	switch CanonicalType(d, dataType) {
	case LogicalInteger, LogicalDecimal, LogicalFloat, LogicalBoolean:
		return true
	}
	return false
}

// isNumericColumn 按连接方言判断列是否数值列。
func isNumericColumn(d Dialect, col ColumnMeta) bool {
	return isNumericType(d, col.DataType)
}

// isDateTimeType 判断类型是否为日期/时间类型（含 Oracle DATE）。
func isDateTimeType(d Dialect, dataType string) bool {
	switch CanonicalType(d, dataType) {
	case LogicalDate, LogicalTime, LogicalDateTime, LogicalTimestamp:
		return true
	}
	return false
}

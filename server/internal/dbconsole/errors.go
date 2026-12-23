package dbconsole

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/go-sql-driver/mysql"
	mssql "github.com/microsoft/go-mssqldb"
	network "github.com/sijms/go-ora/v2/network"
)

var (
	oraCodeRe = regexp.MustCompile(`(?i)ORA-(\d{1,5})`)
	msgCodeRe = regexp.MustCompile(`\((\d+)\)`)
	pgCodeRe  = regexp.MustCompile(`SQLSTATE\s+([0-9A-Z]{5})`)
)

// FormatError 把各数据库驱动返回的原始错误归一化为面向用户的中文提示，
// 同时保留原始错误信息方便排查。无法识别的错误原样返回，不改变既有行为。
func FormatError(d Dialect, err error) string {
	if err == nil {
		return ""
	}
	d = NormalizeDialect(string(d))
	raw := strings.TrimSpace(err.Error())
	if raw == "" {
		raw = "未知错误"
	}
	if isCanceled(err, raw) {
		return "已取消执行"
	}
	if isDeadlineExceeded(err, raw) {
		return "执行超时"
	}
	hint := classifyError(d, err, raw)
	if hint == "" {
		return raw
	}
	return hint + "（" + truncateErrText(raw, 400) + "）"
}

func isCanceled(err error, raw string) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "context canceled") ||
		strings.Contains(lower, "user requested cancel") ||
		strings.Contains(lower, "operation canceled")
}

func isDeadlineExceeded(err error, raw string) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "context deadline exceeded") ||
		strings.Contains(lower, "canceling statement due to statement timeout")
}

func lowerContains(raw string, needles ...string) bool {
	lower := strings.ToLower(raw)
	for _, n := range needles {
		if strings.Contains(lower, strings.ToLower(n)) {
			return true
		}
	}
	return false
}

func truncateErrText(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 1 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + "…"
}

func extractOracleCode(err error, raw string) int {
	var oe *network.OracleError
	if errors.As(err, &oe) && oe != nil {
		return oe.ErrCode
	}
	if m := oraCodeRe.FindStringSubmatch(raw); len(m) == 2 {
		if n, convErr := strconv.Atoi(m[1]); convErr == nil {
			return n
		}
	}
	return 0
}

func extractSQLServerNumber(err error, raw string) int32 {
	var me mssql.Error
	if errors.As(err, &me) {
		return me.Number
	}
	var mpe *mssql.Error
	if errors.As(err, &mpe) && mpe != nil {
		return mpe.Number
	}
	if m := msgCodeRe.FindStringSubmatch(raw); len(m) == 2 {
		if n, convErr := strconv.ParseInt(m[1], 10, 32); convErr == nil {
			return int32(n)
		}
	}
	return 0
}

func extractMySQLNumber(err error, raw string) uint16 {
	var me *mysql.MySQLError
	if errors.As(err, &me) && me != nil {
		return me.Number
	}
	if m := msgCodeRe.FindStringSubmatch(raw); len(m) == 2 {
		if n, convErr := strconv.ParseUint(m[1], 10, 16); convErr == nil {
			return uint16(n)
		}
	}
	return 0
}

func classifyError(d Dialect, err error, raw string) string {
	// 网络层与连接建立失败（各数据库通用）。
	if errors.Is(err, syscall.ECONNREFUSED) || lowerContains(raw, "connection refused", "actively refused") {
		return "无法连接数据库服务器（连接被拒绝）"
	}
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return "无法连接数据库服务器（网络不可达）"
	}
	if lowerContains(raw, "no such host", "name resolution", "server misbehaving") {
		return "无法解析数据库主机地址"
	}
	if lowerContains(raw, "i/o timeout", "connection timed out", "connect timeout", "connection timeout") {
		return "连接数据库超时"
	}
	if lowerContains(raw, "connection reset by peer", "broken pipe", "unexpected eof", "connection closed") {
		return "数据库连接已断开"
	}

	switch d {
	case DialectOracle:
		code := extractOracleCode(err, raw)
		switch code {
		case 1017, 28001:
			return "用户名或密码错误"
		case 12541:
			return "无法连接数据库监听（主机或端口不可达）"
		case 12514, 12505, 12504:
			return "Oracle 服务名不存在或监听未注册"
		case 12170, 12535, 12545:
			return "连接 Oracle 超时或主机不可达"
		case 942:
			return "表或视图不存在（请检查模式与表名）"
		case 904:
			return "列名不存在或无效"
		case 900, 905, 906, 907, 908, 917, 920, 921, 922, 933, 936, 1742:
			return "SQL 语法错误"
		case 1:
			return "违反唯一约束（记录已存在）"
		case 1400:
			return "非空字段不能为空"
		case 2291, 2292:
			return "违反外键约束"
		case 1722, 1438, 12899:
			return "字段值类型或长度不匹配"
		case 1031, 1032:
			return "权限不足"
		case 32795:
			return "自增列由数据库自动生成，不能显式写入"
		case 60:
			return "事务死锁，请重试"
		case 1013:
			return "已取消执行"
		}
	case DialectDM:
		if lowerContains(raw, "无效的表或视图", "表或视图不存在", "无效的表名", "无效的对象", "invalid table or view", "invalid table name") {
			return "表或视图不存在（请检查模式与表名）"
		}
		if lowerContains(raw, "无效的列", "列名无效", "列不存在", "无效列名", "invalid column") {
			return "列名不存在或无效"
		}
		if lowerContains(raw, "语法分析", "语法错误", "sql语法", "syntax error") {
			return "SQL 语法错误"
		}
		if lowerContains(raw, "唯一性约束", "唯一索引", "唯一约束", "unique constraint", "duplicate key") {
			return "违反唯一约束（记录已存在）"
		}
		if lowerContains(raw, "不能为空", "不允许为空", "非空约束", "cannot be null", "not null") {
			return "非空字段不能为空"
		}
		if lowerContains(raw, "外键约束") {
			return "违反外键约束"
		}
		if lowerContains(raw, "数据转换", "类型转换", "转换失败", "超出定义长度") {
			return "字段值类型或长度不匹配"
		}
		if lowerContains(raw, "没有权限", "权限不够", "权限不足") {
			return "权限不足"
		}
		if lowerContains(raw, "死锁") {
			return "事务死锁，请重试"
		}
	case DialectSQLServer:
		num := extractSQLServerNumber(err, raw)
		switch num {
		case 18456, 18452:
			return "用户名或密码错误"
		case 4060:
			return "无法打开指定数据库（数据库不存在或无权限）"
		case 53, 40, 10061, -1:
			return "无法连接 SQL Server 服务器"
		case 208:
			return "表或视图不存在（请检查数据库与表名）"
		case 207:
			return "列名不存在或无效"
		case 102, 105, 156, 170, 172, 319:
			return "SQL 语法错误"
		case 2601, 2627:
			return "违反唯一约束（记录已存在）"
		case 515:
			return "非空字段不能为空"
		case 547:
			return "违反外键或检查约束"
		case 241, 245, 8114, 8152, 2628:
			return "字段值类型或长度不匹配"
		case 229, 230, 262:
			return "权限不足"
		case 544:
			return "自增列由数据库自动生成，不能显式写入"
		case 1205:
			return "事务死锁，请重试"
		case 3980:
			return "已取消执行"
		}
	case DialectPostgres:
		sqlState := extractPostgresCode(err, raw)
		switch sqlState {
		case "28P01", "28000":
			return "用户名或密码错误"
		case "3D000":
			return "指定数据库不存在"
		case "42P01":
			return "表或视图不存在（请检查模式与表名）"
		case "42703":
			return "列名不存在或无效"
		case "42601":
			return "SQL 语法错误"
		case "23505":
			return "违反唯一约束（记录已存在）"
		case "23502":
			return "非空字段不能为空"
		case "23503":
			return "违反外键约束"
		case "42501":
			return "权限不足"
		case "40P01":
			return "事务死锁，请重试"
		case "22001", "22P02":
			return "字段值类型或长度不匹配"
		}
	case DialectMySQL:
		num := extractMySQLNumber(err, raw)
		switch num {
		case 1045:
			return "用户名或密码错误"
		case 1049:
			return "指定数据库不存在"
		case 1044, 1142:
			return "权限不足"
		case 1146:
			return "表或视图不存在（请检查数据库与表名）"
		case 1054:
			return "列名不存在或无效"
		case 1064:
			return "SQL 语法错误"
		case 1062:
			return "违反唯一约束（记录已存在）"
		case 1048:
			return "非空字段不能为空"
		case 1451, 1452:
			return "违反外键约束"
		case 1292, 1406:
			return "字段值类型或长度不匹配"
		case 1213:
			return "事务死锁，请重试"
		}
		if lowerContains(raw, "access denied") {
			return "用户名或密码错误"
		}
	}

	// 驱动未命中特定错误码时，按通用文本兜底。
	if lowerContains(raw, "login failed", "authentication failed", "invalid username/password", "用户名或密码错误", "密码错误") {
		return "用户名或密码错误"
	}
	if lowerContains(raw, "does not exist") && lowerContains(raw, "relation") {
		return "表或视图不存在（请检查模式与表名）"
	}
	return ""
}

func extractPostgresCode(err error, raw string) string {
	if m := pgCodeRe.FindStringSubmatch(raw); len(m) == 2 {
		return m[1]
	}
	// pgx 错误通常带 SQLSTATE 字段，如 "ERROR: relation \"x\" does not exist (SQLSTATE 42P01)"。
	text := strings.ToUpper(raw)
	if idx := strings.Index(text, "SQLSTATE "); idx >= 0 {
		code := strings.TrimSpace(text[idx+len("SQLSTATE "):])
		if len(code) >= 5 {
			return code[:5]
		}
	}
	return ""
}

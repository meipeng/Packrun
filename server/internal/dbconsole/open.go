package dbconsole

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	go_ora "github.com/sijms/go-ora/v2"

	// 达梦驱动与 SQL Server 驱动通过 init 注册 database/sql 驱动名。
	_ "gitee.com/chunanyong/dm"
	_ "github.com/microsoft/go-mssqldb"
)

const (
	// DefaultQueryLimit 查询默认返回行数上限。
	DefaultQueryLimit = 200
	// MaxQueryLimit 查询允许的最大返回行数上限。
	MaxQueryLimit = 1000
	// connectTimeout 数据库连接建立超时时间。
	connectTimeout = 10 * time.Second
)

// ConnConfig 外部数据库连接参数。
type ConnConfig struct {
	// Type 数据库类型：mysql（默认）/ postgres / oracle / dm / sqlserver。
	Type Dialect
	Host string
	Port int
	// Username / Password 登录凭据。
	Username string
	Password string
	// Database 连接默认库：MySQL 库名 / PostgreSQL 数据库 / Oracle 服务名 / 达梦模式 / SQL Server 库。
	Database string
	// Schema 本次操作选择的目标库/模式（前端「库表」下拉选中的值）：
	// MySQL/达梦/SQL Server 会切换连接默认库或模式；PostgreSQL 作为 search_path；Oracle 由各查询显式限定。
	Schema string
}

// sessionSchema 返回当前操作应切换到的库/模式。
func (c ConnConfig) sessionSchema() string {
	if s := strings.TrimSpace(c.Schema); s != "" {
		return s
	}
	if c.dialect() == DialectOracle {
		// Oracle 的 Database 是服务名而非模式名，不能当 schema 使用。
		return ""
	}
	return strings.TrimSpace(c.Database)
}

func effectivePort(cfg ConnConfig, d Dialect) int {
	if cfg.Port > 0 {
		return cfg.Port
	}
	if port := DefaultPort(d); port > 0 {
		return port
	}
	return cfg.Port
}

// Open 按配置打开一个数据库连接。每次请求打开、用完 Close，不做连接池缓存，
// 连接配置修改或删除后立即生效。
func Open(cfg ConnConfig) (*sql.DB, error) {
	switch cfg.dialect() {
	case DialectMySQL:
		return openMySQL(cfg)
	case DialectPostgres:
		return openPostgres(cfg)
	case DialectOracle:
		return openOracle(cfg)
	case DialectDM:
		return openDM(cfg)
	case DialectSQLServer:
		return openSQLServer(cfg)
	}
	return nil, fmt.Errorf("不支持的数据库类型：%s", cfg.Type)
}

// buildDSN 构造各数据库类型的连接串（不含密码脱敏，仅内部使用与单元测试）。
func buildDSN(cfg ConnConfig) (string, error) {
	switch cfg.dialect() {
	case DialectMySQL:
		return buildMySQLDSN(cfg), nil
	case DialectPostgres:
		return buildPostgresDSN(cfg), nil
	case DialectOracle:
		return buildOracleDSN(cfg), nil
	case DialectDM:
		return buildDMDSN(cfg)
	case DialectSQLServer:
		return buildSQLServerDSN(cfg), nil
	}
	return "", fmt.Errorf("不支持的数据库类型：%s", cfg.Type)
}

func buildMySQLDSN(cfg ConnConfig) string {
	mc := mysql.NewConfig()
	mc.User = cfg.Username
	mc.Passwd = cfg.Password
	mc.Net = "tcp"
	mc.Addr = net.JoinHostPort(cfg.Host, strconv.Itoa(effectivePort(cfg, DialectMySQL)))
	mc.DBName = cfg.sessionSchema()
	mc.Timeout = 5 * time.Second
	mc.ReadTimeout = 30 * time.Second
	mc.WriteTimeout = 30 * time.Second
	mc.ParseTime = false
	mc.MultiStatements = false
	mc.Params = map[string]string{"charset": "utf8mb4"}
	return mc.FormatDSN()
}

func buildPostgresDSN(cfg ConnConfig) string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(cfg.Username, cfg.Password),
		Host:   net.JoinHostPort(cfg.Host, strconv.Itoa(effectivePort(cfg, DialectPostgres))),
	}
	if dbName := strings.TrimSpace(cfg.Database); dbName != "" {
		u.Path = "/" + dbName
	}
	q := u.Query()
	q.Set("connect_timeout", "5")
	if schema := strings.TrimSpace(cfg.Schema); schema != "" {
		q.Set("search_path", schema)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func buildOracleDSN(cfg ConnConfig) string {
	return go_ora.BuildUrl(cfg.Host, effectivePort(cfg, DialectOracle), strings.TrimSpace(cfg.Database),
		cfg.Username, cfg.Password, map[string]string{"CONNECTION TIMEOUT": "10"})
}

func buildDMDSN(cfg ConnConfig) (string, error) {
	port := effectivePort(cfg, DialectDM)
	var b strings.Builder
	b.WriteString("dm://")
	if cfg.Username != "" {
		b.WriteString(cfg.Username)
		if cfg.Password != "" {
			b.WriteByte(':')
			b.WriteString(cfg.Password)
		}
		b.WriteByte('@')
	}
	b.WriteString(net.JoinHostPort(cfg.Host, strconv.Itoa(port)))
	params := make([]string, 0, 2)
	params = append(params, "connectTimeout="+strconv.Itoa(int(connectTimeout/time.Millisecond)))
	if schema := cfg.sessionSchema(); schema != "" {
		// 达梦驱动不解析 URL 编码且以 & / ? 分隔参数，含保留字符的模式名会破坏连接串。
		if strings.ContainsAny(schema, "&?#=") {
			return "", fmt.Errorf("达梦目标模式名包含非法字符：%s", schema)
		}
		params = append(params, "schema="+schema)
	}
	b.WriteByte('?')
	b.WriteString(strings.Join(params, "&"))
	return b.String(), nil
}

func buildSQLServerDSN(cfg ConnConfig) string {
	port := effectivePort(cfg, DialectSQLServer)
	u := url.URL{
		Scheme: "sqlserver",
		User:   url.UserPassword(cfg.Username, cfg.Password),
		Host:   net.JoinHostPort(cfg.Host, strconv.Itoa(port)),
	}
	q := url.Values{}
	if dbName := firstNonEmpty(cfg.Schema, cfg.Database); dbName != "" {
		q.Set("database", dbName)
	}
	// 内网控制台直连数据库实例，不强制 TLS（自签证书会导致默认加密校验失败）。
	q.Set("encrypt", "disable")
	q.Set("connection timeout", strconv.Itoa(int(connectTimeout/time.Second)))
	u.RawQuery = q.Encode()
	return u.String()
}

func openMySQL(cfg ConnConfig) (*sql.DB, error) {
	return sql.Open("mysql", buildMySQLDSN(cfg))
}

func openPostgres(cfg ConnConfig) (*sql.DB, error) {
	// 通过 pgx 配置对象设置 search_path，避免在 URL 中拼接 schema 带来的转义问题。
	pgCfg, err := pgx.ParseConfig(buildPostgresDSN(cfg))
	if err != nil {
		return nil, err
	}
	if schema := strings.TrimSpace(cfg.Schema); schema != "" {
		pgCfg.RuntimeParams["search_path"] = schema
	}
	return stdlib.OpenDB(*pgCfg), nil
}

// sessionInitConnector 在每条新建连接上执行一次会话初始化语句（如切换 Oracle 当前模式）。
type sessionInitConnector struct {
	driver.Connector
	initSQL string
}

func (c sessionInitConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("数据库驱动不支持会话初始化")
	}
	if _, err := execer.ExecContext(ctx, c.initSQL, nil); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("初始化会话失败: %w", err)
	}
	return conn, nil
}

func openOracle(cfg ConnConfig) (*sql.DB, error) {
	dsn := buildOracleDSN(cfg)
	connector := go_ora.NewConnector(dsn)
	// Oracle 的 Database 是服务名，Schema 才是目标模式；选中其它模式时需切换 CURRENT_SCHEMA。
	if schema := strings.TrimSpace(cfg.Schema); schema != "" {
		connector = sessionInitConnector{
			Connector: connector,
			initSQL:   "ALTER SESSION SET CURRENT_SCHEMA = " + QuoteIdent(DialectOracle, schema),
		}
	}
	return sql.OpenDB(connector), nil
}

func openDM(cfg ConnConfig) (*sql.DB, error) {
	dsn, err := buildDMDSN(cfg)
	if err != nil {
		return nil, err
	}
	return sql.Open("dm", dsn)
}

func openSQLServer(cfg ConnConfig) (*sql.DB, error) {
	return sql.Open("sqlserver", buildSQLServerDSN(cfg))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// versionQuery 返回各数据库类型的版本查询语句。
func versionQuery(d Dialect) string {
	switch NormalizeDialect(string(d)) {
	case DialectPostgres:
		return "SELECT current_setting('server_version')"
	case DialectOracle:
		return "SELECT banner FROM v$version WHERE ROWNUM = 1"
	case DialectDM:
		// 达梦部分版本允许访问 v$version，低权限账号可能无权限，失败时回退达梦版本函数。
		return "SELECT banner FROM v$version WHERE ROWNUM = 1"
	case DialectSQLServer:
		return "SELECT CAST(SERVERPROPERTY('ProductVersion') AS VARCHAR(128))"
	default:
		return "SELECT VERSION()"
	}
}

// Test 测试连接并返回数据库版本与耗时（毫秒）。
func Test(ctx context.Context, cfg ConnConfig) (version string, elapsedMs int64, err error) {
	start := time.Now()
	db, err := Open(cfg)
	if err != nil {
		return "", 0, err
	}
	defer db.Close()

	if err := db.PingContext(ctx); err != nil {
		return "", time.Since(start).Milliseconds(), err
	}
	version = DialectLabel(cfg.dialect())
	var v string
	if err := db.QueryRowContext(ctx, versionQuery(cfg.dialect())).Scan(&v); err == nil {
		if cleaned := firstLine(v); cleaned != "" {
			version = cleaned
		}
	} else if cfg.dialect() == DialectDM {
		// 达梦低权限账号可能无权读取 v$version，回退到版本查询函数。
		if err := db.QueryRowContext(ctx, "SELECT BANNER FROM SYS.V$VERSION WHERE ROWNUM = 1").Scan(&v); err == nil {
			if cleaned := firstLine(v); cleaned != "" {
				version = cleaned
			}
		}
	}
	return version, time.Since(start).Milliseconds(), nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

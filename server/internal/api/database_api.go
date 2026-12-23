package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/packrun/packrun/internal/dbconsole"
	"github.com/packrun/packrun/internal/model"
	"github.com/packrun/packrun/internal/secret"
)

// ---------- 数据库连接管理 ----------

type databaseReq struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	Database string `json:"database"`
	Remark   string `json:"remark"`
}

func (r *databaseReq) normalize() {
	r.Name = strings.TrimSpace(r.Name)
	r.Type = string(dbconsole.NormalizeDialect(r.Type))
	r.Host = strings.TrimSpace(r.Host)
	r.Username = strings.TrimSpace(r.Username)
	r.Database = strings.TrimSpace(r.Database)
	r.Remark = strings.TrimSpace(r.Remark)
	if r.Port == 0 {
		if port := dbconsole.DefaultPort(dbconsole.Dialect(r.Type)); port > 0 {
			r.Port = port
		} else {
			r.Port = dbconsole.DefaultPort(dbconsole.DialectMySQL)
		}
	}
}

func (r databaseReq) validate() string {
	if !dbconsole.IsSupportedDialect(dbconsole.Dialect(r.Type)) {
		return "不支持的数据库类型"
	}
	if r.Name == "" {
		return "连接名称不能为空"
	}
	if utf8.RuneCountInString(r.Name) > 64 {
		return "连接名称不能超过 64 个字符"
	}
	if r.Host == "" {
		return "主机地址不能为空"
	}
	if utf8.RuneCountInString(r.Host) > 128 {
		return "主机地址不能超过 128 个字符"
	}
	if r.Port < 1 || r.Port > 65535 {
		return "端口必须在 1-65535 之间"
	}
	if r.Username == "" {
		return "用户名不能为空"
	}
	if utf8.RuneCountInString(r.Username) > 64 {
		return "用户名不能超过 64 个字符"
	}
	if utf8.RuneCountInString(r.Database) > 128 {
		return "默认数据库名不能超过 128 个字符"
	}
	if utf8.RuneCountInString(r.Remark) > 255 {
		return "备注不能超过 255 个字符"
	}
	return ""
}

func (a *App) sealDatabasePassword(plain string) (string, error) {
	key, err := a.Cfg.UsableCredentialKey()
	if err != nil {
		return "", err
	}
	return secret.Seal(key, plain)
}

func (a *App) openDatabasePassword(conn *model.DatabaseConnection) (string, error) {
	if strings.TrimSpace(conn.PasswordCipher) == "" {
		return "", nil
	}
	key, err := a.Cfg.UsableCredentialKey()
	if err != nil {
		return "", err
	}
	return secret.Open(key, conn.PasswordCipher)
}

// loadDatabaseConn 按路径参数 :id 加载连接配置，不存在时直接写 404 响应。
func (a *App) loadDatabaseConn(c *gin.Context) (*model.DatabaseConnection, bool) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || id == 0 {
		notFound(c, "数据库连接不存在")
		return nil, false
	}
	var conn model.DatabaseConnection
	if err := a.DB.First(&conn, uint(id)).Error; err != nil {
		notFound(c, "数据库连接不存在")
		return nil, false
	}
	conn.Type = string(dbconsole.NormalizeDialect(conn.Type))
	conn.HasPassword = strings.TrimSpace(conn.PasswordCipher) != ""
	return &conn, true
}

// selectedDatabase 解析请求选中的库/模式：为空时回退连接默认库。
// Oracle / 达梦：默认模式与登录用户同名（通常大写）；Oracle 的「默认数据库」字段是服务名而非模式名。
func selectedDatabase(conn *model.DatabaseConnection, requested string) string {
	if s := strings.TrimSpace(requested); s != "" {
		return s
	}
	switch dbconsole.NormalizeDialect(conn.Type) {
	case dbconsole.DialectOracle, dbconsole.DialectDM:
		if user := strings.TrimSpace(conn.Username); user != "" {
			return strings.ToUpper(user)
		}
		return ""
	}
	return strings.TrimSpace(conn.Database)
}

// databaseConnConfig 组装连接参数：database 为本次操作选中的库/模式，
// 连接默认库（Oracle 服务名 / PG 数据库 / SQL Server 默认库）保留在 Database 字段中。
func (a *App) databaseConnConfig(conn *model.DatabaseConnection, database string) (dbconsole.ConnConfig, error) {
	password, err := a.openDatabasePassword(conn)
	if err != nil {
		return dbconsole.ConnConfig{}, err
	}
	return dbconsole.ConnConfig{
		Type:     dbconsole.NormalizeDialect(conn.Type),
		Host:     conn.Host,
		Port:     conn.Port,
		Username: conn.Username,
		Password: password,
		Database: strings.TrimSpace(conn.Database),
		Schema:   strings.TrimSpace(database),
	}, nil
}

// truncateText 按字符截断文本，超出时末尾以省略号结尾。
func truncateText(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(runes[:max-1]) + "…"
}

func (a *App) listDatabaseConnections(c *gin.Context) {
	list := make([]model.DatabaseConnection, 0)
	if err := a.DB.Order("id asc").Find(&list).Error; err != nil {
		internal(c, "查询数据库连接失败")
		return
	}
	for i := range list {
		list[i].Type = string(dbconsole.NormalizeDialect(list[i].Type))
		list[i].HasPassword = strings.TrimSpace(list[i].PasswordCipher) != ""
	}
	ok(c, list)
}

func (a *App) createDatabaseConnection(c *gin.Context) {
	var req databaseReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数格式错误")
		return
	}
	req.normalize()
	if msg := req.validate(); msg != "" {
		badRequest(c, msg)
		return
	}

	var count int64
	if err := a.DB.Model(&model.DatabaseConnection{}).Where("name = ?", req.Name).Count(&count).Error; err != nil {
		internal(c, "保存数据库连接失败")
		return
	}
	if count > 0 {
		fail(c, http.StatusConflict, CodeConflict, "连接名称已存在")
		return
	}

	cipherText := ""
	if req.Password != "" {
		sealed, err := a.sealDatabasePassword(req.Password)
		if err != nil {
			badRequest(c, err.Error())
			return
		}
		cipherText = sealed
	}
	conn := model.DatabaseConnection{
		Name:           req.Name,
		Type:           req.Type,
		Host:           req.Host,
		Port:           req.Port,
		Username:       req.Username,
		PasswordCipher: cipherText,
		Database:       req.Database,
		Remark:         req.Remark,
		HasPassword:    cipherText != "",
	}
	if err := a.DB.Create(&conn).Error; err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			fail(c, http.StatusConflict, CodeConflict, "连接名称已存在")
			return
		}
		internal(c, "保存数据库连接失败")
		return
	}

	detail := fmt.Sprintf("新增数据库连接（%s） %s:%d", dbconsole.DialectLabel(dbconsole.Dialect(conn.Type)), conn.Host, conn.Port)
	if conn.Database != "" {
		detail += " 默认库=" + conn.Database
	}
	if cipherText != "" {
		detail += "（密码已加密保存）"
	}
	a.audit(c, "database.create", conn.Name, "ok", "", detail, false)
	ok(c, conn)
}

func (a *App) updateDatabaseConnection(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	var req databaseReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数格式错误")
		return
	}
	req.normalize()
	if msg := req.validate(); msg != "" {
		badRequest(c, msg)
		return
	}

	var count int64
	if err := a.DB.Model(&model.DatabaseConnection{}).
		Where("name = ? AND id <> ?", req.Name, conn.ID).Count(&count).Error; err != nil {
		internal(c, "保存数据库连接失败")
		return
	}
	if count > 0 {
		fail(c, http.StatusConflict, CodeConflict, "连接名称已存在")
		return
	}

	updates := map[string]any{
		"name": req.Name, "type": req.Type, "host": req.Host, "port": req.Port,
		"username": req.Username, "database": req.Database, "remark": req.Remark,
	}
	passwordChanged := false
	if req.Password != "" {
		sealed, err := a.sealDatabasePassword(req.Password)
		if err != nil {
			badRequest(c, err.Error())
			return
		}
		updates["password_cipher"] = sealed
		passwordChanged = true
	}
	if err := a.DB.Model(conn).Updates(updates).Error; err != nil {
		internal(c, "保存数据库连接失败")
		return
	}

	var saved model.DatabaseConnection
	if err := a.DB.First(&saved, conn.ID).Error; err != nil {
		saved = *conn
		if passwordChanged {
			if sealed, okCast := updates["password_cipher"].(string); okCast {
				saved.PasswordCipher = sealed
			}
		}
	}
	saved.HasPassword = strings.TrimSpace(saved.PasswordCipher) != ""

	detail := fmt.Sprintf("修改数据库连接（%s） %s:%d", dbconsole.DialectLabel(dbconsole.Dialect(saved.Type)), saved.Host, saved.Port)
	if passwordChanged {
		detail += "（已更新密码）"
	} else {
		detail += "（密码保持不变）"
	}
	a.audit(c, "database.update", saved.Name, "ok", "", detail, false)
	ok(c, saved)
}

func (a *App) deleteDatabaseConnection(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	if err := a.DB.Delete(conn).Error; err != nil {
		internal(c, "删除数据库连接失败")
		return
	}
	a.audit(c, "database.delete", conn.Name, "ok", "",
		fmt.Sprintf("删除数据库连接 %s:%d", conn.Host, conn.Port), false)
	ok(c, gin.H{"deleted": true})
}

// testDatabaseConnectionConfig 用表单值测试尚未保存的连接。
func (a *App) testDatabaseConnectionConfig(c *gin.Context) {
	var req databaseReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数格式错误")
		return
	}
	req.normalize()
	if msg := req.validate(); msg != "" {
		badRequest(c, msg)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	dialect := dbconsole.NormalizeDialect(req.Type)
	cfg := dbconsole.ConnConfig{
		Type: dialect, Host: req.Host, Port: req.Port, Username: req.Username,
		Password: req.Password, Database: req.Database,
	}
	label := dbconsole.DialectLabel(dialect)
	version, elapsedMs, err := dbconsole.Test(ctx, cfg)
	target := req.Name
	if target == "" {
		target = fmt.Sprintf("%s:%d", req.Host, req.Port)
	}
	if err != nil {
		formatted := dbconsole.FormatError(dialect, err)
		a.audit(c, "database.test", target, "fail", "",
			fmt.Sprintf("测试 %s 连接 %s:%d 失败: %s", label, req.Host, req.Port, truncateText(formatted, 300)), false)
		badRequest(c, "连接测试失败: "+formatted)
		return
	}
	a.audit(c, "database.test", target, "ok", "",
		fmt.Sprintf("测试 %s 连接 %s:%d 成功，版本 %s，耗时 %d ms", label, req.Host, req.Port, version, elapsedMs), false)
	ok(c, gin.H{"version": version, "elapsedMs": elapsedMs})
}

// testDatabaseConnection 测试已保存连接（使用已存密码）。
func (a *App) testDatabaseConnection(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	cfg, err := a.databaseConnConfig(conn, "")
	if err != nil {
		a.audit(c, "database.test", conn.Name, "fail", "",
			fmt.Sprintf("读取连接密码失败: %s", truncateText(err.Error(), 300)), false)
		badRequest(c, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	label := dbconsole.DialectLabel(cfg.Type)
	version, elapsedMs, err := dbconsole.Test(ctx, cfg)
	if err != nil {
		formatted := dbconsole.FormatError(cfg.Type, err)
		a.audit(c, "database.test", conn.Name, "fail", "",
			fmt.Sprintf("测试 %s 连接 %s:%d 失败: %s", label, conn.Host, conn.Port, truncateText(formatted, 300)), false)
		badRequest(c, "连接测试失败: "+formatted)
		return
	}
	a.audit(c, "database.test", conn.Name, "ok", "",
		fmt.Sprintf("测试 %s 连接 %s:%d 成功，版本 %s，耗时 %d ms", label, conn.Host, conn.Port, version, elapsedMs), false)
	ok(c, gin.H{"version": version, "elapsedMs": elapsedMs})
}

// ---------- 元数据浏览与 SQL 查询 ----------

func (a *App) listDatabaseSchemas(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	cfg, err := a.databaseConnConfig(conn, "")
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	list, err := dbconsole.ListSchemas(ctx, cfg)
	if err != nil {
		badRequest(c, "读取数据库列表失败: "+dbconsole.FormatError(cfg.Type, err))
		return
	}
	ok(c, list)
}

func (a *App) listDatabaseTables(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	database := selectedDatabase(conn, c.Query("database"))
	if database == "" {
		badRequest(c, "请先选择数据库")
		return
	}
	cfg, err := a.databaseConnConfig(conn, database)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	list, err := dbconsole.ListTables(ctx, cfg, database)
	if err != nil {
		badRequest(c, "读取数据表列表失败: "+dbconsole.FormatError(cfg.Type, err))
		return
	}
	ok(c, list)
}

// listDatabaseColumns 返回指定表的列元数据，供 SQL 编辑器字段名自动补全使用。
func (a *App) listDatabaseColumns(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	database := selectedDatabase(conn, c.Query("database"))
	if database == "" {
		badRequest(c, "请先选择数据库")
		return
	}
	table := strings.TrimSpace(c.Query("table"))
	if table == "" {
		badRequest(c, "缺少表名")
		return
	}
	cfg, err := a.databaseConnConfig(conn, database)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	meta, err := dbconsole.LoadTableMeta(ctx, cfg, database, table)
	if err != nil {
		if errors.Is(err, dbconsole.ErrTableNotFound) {
			badRequest(c, "数据表不存在")
			return
		}
		badRequest(c, "读取表结构失败: "+dbconsole.FormatError(cfg.Type, err))
		return
	}
	ok(c, meta.Columns)
}

type databaseQueryReq struct {
	Database string `json:"database"`
	SQL      string `json:"sql"`
	Limit    int    `json:"limit"`
	Offset   int    `json:"offset"` // 分页偏移量（仅单条查询接口支持，按数据库方言生成分页子句）
	Mode     string `json:"mode"`   // parallel（默认）| sequential（单会话顺序执行）
}

func (a *App) queryDatabase(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	var req databaseQueryReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数格式错误")
		return
	}
	if strings.TrimSpace(req.SQL) == "" {
		badRequest(c, "SQL 不能为空")
		return
	}
	if req.Offset < 0 {
		badRequest(c, "分页偏移量不能为负数")
		return
	}
	database := selectedDatabase(conn, req.Database)
	cfg, err := a.databaseConnConfig(conn, database)
	if err != nil {
		a.audit(c, "database.query", conn.Name, "fail", "",
			fmt.Sprintf("库=%s SQL=%s 错误=%s", database, truncateText(req.SQL, 300), truncateText(err.Error(), 300)), false)
		badRequest(c, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	var res *dbconsole.QueryResult
	if req.Offset > 0 {
		res, err = dbconsole.RunPage(ctx, cfg, req.SQL, req.Limit, req.Offset)
	} else {
		res, err = dbconsole.Run(ctx, cfg, req.SQL, req.Limit)
	}
	if err != nil {
		formatted := dbconsole.FormatError(cfg.Type, err)
		a.audit(c, "database.query", conn.Name, "fail", "",
			fmt.Sprintf("库=%s SQL=%s 错误=%s", database, truncateText(req.SQL, 300), truncateText(formatted, 300)), false)
		badRequest(c, "SQL 执行失败: "+formatted)
		return
	}
	dbconsole.ResolveEditable(ctx, cfg, database, req.SQL, res)
	a.audit(c, "database.query", conn.Name, "ok", "",
		fmt.Sprintf("库=%s SQL=%s", database, truncateText(req.SQL, 300)), false)
	ok(c, res)
}

// queryDatabaseBatch 一次提交多条 SQL（分号分隔），并行执行并按输入顺序返回每条语句的结果。
func (a *App) queryDatabaseBatch(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	var req databaseQueryReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数格式错误")
		return
	}
	if strings.TrimSpace(req.SQL) == "" {
		badRequest(c, "SQL 不能为空")
		return
	}
	if req.Offset < 0 {
		badRequest(c, "分页偏移量不能为负数")
		return
	}
	database := selectedDatabase(conn, req.Database)
	cfg, err := a.databaseConnConfig(conn, database)
	if err != nil {
		a.audit(c, "database.query", conn.Name, "fail", "",
			fmt.Sprintf("库=%s SQL=%s 错误=%s", database, truncateText(req.SQL, 300), truncateText(err.Error(), 300)), false)
		badRequest(c, err.Error())
		return
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = dbconsole.ModeParallel
	}
	if mode != dbconsole.ModeParallel && mode != dbconsole.ModeSequential {
		badRequest(c, "执行模式只能是 parallel 或 sequential")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	batch, err := dbconsole.RunBatch(ctx, cfg, database, req.SQL, req.Limit, mode)
	if err != nil {
		if errors.Is(err, dbconsole.ErrNoStatements) {
			badRequest(c, err.Error())
			return
		}
		a.audit(c, "database.query", conn.Name, "fail", "",
			fmt.Sprintf("库=%s SQL=%s 错误=%s", database, truncateText(req.SQL, 300), truncateText(err.Error(), 300)), false)
		badRequest(c, "SQL 解析失败: "+err.Error())
		return
	}

	result := "ok"
	if batch.Total > 0 && batch.Failed == batch.Total {
		result = "fail"
	}
	a.audit(c, "database.query", conn.Name, result, "",
		fmt.Sprintf("库=%s 模式=%s 共=%d 成功=%d 失败=%d SQL=%s",
			database, batch.Mode, batch.Total, batch.Succeeded, batch.Failed, truncateText(req.SQL, 300)), false)
	ok(c, batch)
}

// ---------- 表格修改语句生成与执行 ----------

func decodeDatabaseChanges(c *gin.Context) (*dbconsole.ChangesRequest, bool) {
	var req dbconsole.ChangesRequest
	dec := json.NewDecoder(c.Request.Body)
	// UseNumber 保护 BIGINT / DECIMAL 精度，避免大整数经 float64 失真。
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		badRequest(c, "参数格式错误")
		return nil, false
	}
	return &req, true
}

// buildDatabaseChanges 读取表结构并生成变更语句；返回非空 errorMsg 表示参数或结构错误。
func (a *App) buildDatabaseChanges(ctx context.Context, conn *model.DatabaseConnection, req *dbconsole.ChangesRequest) (dbconsole.ConnConfig, []dbconsole.BuiltStatement, string) {
	database := selectedDatabase(conn, req.Database)
	if database == "" {
		return dbconsole.ConnConfig{}, nil, "请先选择数据库"
	}
	table := strings.TrimSpace(req.Table)
	if table == "" {
		return dbconsole.ConnConfig{}, nil, "数据表不存在"
	}
	cfg, err := a.databaseConnConfig(conn, database)
	if err != nil {
		return dbconsole.ConnConfig{}, nil, err.Error()
	}
	meta, err := dbconsole.LoadTableMeta(ctx, cfg, database, table)
	if err != nil {
		if errors.Is(err, dbconsole.ErrTableNotFound) {
			return dbconsole.ConnConfig{}, nil, "数据表不存在"
		}
		return dbconsole.ConnConfig{}, nil, "读取表结构失败: " + dbconsole.FormatError(cfg.Type, err)
	}
	req.Database = database
	req.Table = meta.Table
	stmts, err := dbconsole.BuildChanges(cfg.Type, meta, *req)
	if err != nil {
		return dbconsole.ConnConfig{}, nil, err.Error()
	}
	return cfg, stmts, ""
}

func summarizeStatements(stmts []dbconsole.BuiltStatement) string {
	parts := make([]string, 0, len(stmts))
	for _, stmt := range stmts {
		parts = append(parts, stmt.Preview)
	}
	return truncateText(strings.Join(parts, "; "), 300)
}

func (a *App) previewDatabaseChanges(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	req, okDecode := decodeDatabaseChanges(c)
	if !okDecode {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	_, stmts, msg := a.buildDatabaseChanges(ctx, conn, req)
	if msg != "" {
		badRequest(c, msg)
		return
	}
	ok(c, dbconsole.SetFromStatements(stmts))
}

func (a *App) applyDatabaseChanges(c *gin.Context) {
	conn, found := a.loadDatabaseConn(c)
	if !found {
		return
	}
	req, okDecode := decodeDatabaseChanges(c)
	if !okDecode {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	database := selectedDatabase(conn, req.Database)
	table := strings.TrimSpace(req.Table)
	cfg, stmts, msg := a.buildDatabaseChanges(ctx, conn, req)
	if msg != "" {
		a.audit(c, "database.apply", conn.Name, "fail", "",
			fmt.Sprintf("库=%s 表=%s 错误=%s", database, table, msg), false)
		badRequest(c, msg)
		return
	}

	db, err := dbconsole.Open(cfg)
	if err != nil {
		a.audit(c, "database.apply", conn.Name, "fail", "",
			fmt.Sprintf("库=%s 表=%s 错误=%s", database, table, err.Error()), false)
		badRequest(c, "保存失败: "+err.Error())
		return
	}
	defer db.Close()

	updated, inserted, deleted, err := dbconsole.Apply(ctx, db, stmts)
	if err != nil {
		a.audit(c, "database.apply", conn.Name, "fail", "",
			fmt.Sprintf("库=%s 表=%s 错误=%s 语句=%s", database, table, err.Error(), summarizeStatements(stmts)), false)
		badRequest(c, "保存失败: "+err.Error())
		return
	}

	set := dbconsole.SetFromStatements(stmts)
	detail := fmt.Sprintf("库=%s 表=%s 更新=%d 新增=%d 删除=%d 语句=%s",
		database, table, updated, inserted, deleted, summarizeStatements(stmts))
	a.audit(c, "database.apply", conn.Name, "ok", "", detail, false)
	ok(c, gin.H{"updated": updated, "inserted": inserted, "deleted": deleted, "statements": set})
}

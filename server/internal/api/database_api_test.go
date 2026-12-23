package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/packrun/packrun/internal/model"
	"github.com/packrun/packrun/internal/secret"
)

const testDatabaseCredentialKey = "packrun-test-credential-key-0123456789"

func newDatabaseTestEnv(t *testing.T) (*App, *gin.Engine, *gorm.DB) {
	t.Helper()
	app, router, db := newAuthTestEnv(t)
	if err := db.AutoMigrate(&model.DatabaseConnection{}); err != nil {
		t.Fatalf("迁移数据库连接表失败: %v", err)
	}
	app.Cfg.Security.CredentialKey = testDatabaseCredentialKey
	return app, router, db
}

func TestDatabaseRoutesRequireAdmin(t *testing.T) {
	app, router, db := newAuthTestEnv(t)
	if err := db.AutoMigrate(&model.DatabaseConnection{}); err != nil {
		t.Fatalf("迁移数据库连接表失败: %v", err)
	}
	app.Cfg.Security.CredentialKey = testDatabaseCredentialKey

	deployer := mustCreateRoleUser(t, db, "dep-db", model.RoleDeployer, "*", "active")
	auditor := mustCreateRoleUser(t, db, "aud-db", model.RoleAuditor, "*", "active")
	admin := mustCreateRoleUser(t, db, "admin-db", model.RoleAdmin, "*", "active")

	type endpoint struct {
		method string
		path   string
		body   any
	}
	endpoints := []endpoint{
		{http.MethodGet, "/api/v1/databases", nil},
		{http.MethodPost, "/api/v1/databases", map[string]any{"name": "x", "host": "127.0.0.1", "username": "root"}},
		{http.MethodPost, "/api/v1/databases/test-connection", map[string]any{"name": "x", "host": "127.0.0.1", "username": "root"}},
		{http.MethodPut, "/api/v1/databases/1", map[string]any{"name": "x", "host": "127.0.0.1", "username": "root"}},
		{http.MethodDelete, "/api/v1/databases/1", nil},
		{http.MethodPost, "/api/v1/databases/1/test", nil},
		{http.MethodGet, "/api/v1/databases/1/schemas", nil},
		{http.MethodGet, "/api/v1/databases/1/tables?database=app", nil},
		{http.MethodGet, "/api/v1/databases/1/columns?database=app&table=users", nil},
		{http.MethodPost, "/api/v1/databases/1/query", map[string]any{"sql": "SELECT 1"}},
		{http.MethodPost, "/api/v1/databases/1/query/batch", map[string]any{"sql": "SELECT 1"}},
		{http.MethodPost, "/api/v1/databases/1/changes/preview", map[string]any{}},
		{http.MethodPost, "/api/v1/databases/1/changes/apply", map[string]any{}},
	}

	for _, role := range []struct {
		name string
		user *model.User
	}{{"deployer", deployer}, {"auditor", auditor}} {
		token := mustToken(t, app, role.user)
		for _, ep := range endpoints {
			rec, resp := doJSON(t, router, ep.method, ep.path, ep.body, token)
			if rec.Code != http.StatusForbidden || resp.Code != CodeForbidden {
				t.Fatalf("%s %s %s: 状态=%d code=%d，期望 403/CodeForbidden",
					role.name, ep.method, ep.path, rec.Code, resp.Code)
			}
		}
	}

	adminToken := mustToken(t, app, admin)
	rec, resp := doJSON(t, router, http.MethodGet, "/api/v1/databases", nil, adminToken)
	if rec.Code != http.StatusOK || resp.Code != CodeOK {
		t.Fatalf("admin 访问连接列表失败: 状态=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDatabaseConnectionCRUDAndPasswordSecrecy(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-crud", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	// 新增（port=0 默认 3306）
	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "主库", "host": " 127.0.0.1 ", "port": 0,
		"username": "root", "password": "s3cret-pass", "database": "app", "remark": "测试连接",
	}, token)
	if rec.Code != http.StatusOK || resp.Code != CodeOK {
		t.Fatalf("新增连接失败: 状态=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "s3cret-pass") {
		t.Fatalf("响应不应包含明文密码: %s", rec.Body.String())
	}
	var created model.DatabaseConnection
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("解析新增响应失败: %v", err)
	}
	if created.ID == 0 || created.Port != 3306 || created.Host != "127.0.0.1" || !created.HasPassword {
		t.Fatalf("新增连接字段异常: %+v", created)
	}

	var stored model.DatabaseConnection
	if err := db.First(&stored, created.ID).Error; err != nil {
		t.Fatalf("查询落库连接失败: %v", err)
	}
	if stored.PasswordCipher == "" || stored.PasswordCipher == "s3cret-pass" {
		t.Fatalf("密码应加密落库，当前密文=%q", stored.PasswordCipher)
	}
	plain, err := secret.Open(testDatabaseCredentialKey, stored.PasswordCipher)
	if err != nil || plain != "s3cret-pass" {
		t.Fatalf("密文解密失败: plain=%q err=%v", plain, err)
	}

	// 重名 409
	rec, resp = doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "主库", "host": "127.0.0.1", "username": "root",
	}, token)
	if rec.Code != http.StatusConflict || resp.Code != CodeConflict || resp.Message != "连接名称已存在" {
		t.Fatalf("重名期望 409/连接名称已存在，实际 状态=%d code=%d msg=%s", rec.Code, resp.Code, resp.Message)
	}

	// 参数校验
	for _, payload := range []map[string]any{
		{"name": "", "host": "127.0.0.1", "username": "root"},
		{"name": "a", "host": "", "username": "root"},
		{"name": "a", "host": "127.0.0.1", "port": 70000, "username": "root"},
		{"name": "a", "host": "127.0.0.1", "username": ""},
	} {
		rec, resp = doJSON(t, router, http.MethodPost, "/api/v1/databases", payload, token)
		if rec.Code != http.StatusBadRequest || resp.Code != CodeBadRequest {
			t.Fatalf("非法参数 %+v 期望 400，实际 状态=%d body=%s", payload, rec.Code, rec.Body.String())
		}
	}

	// 列表：不泄露密文/明文，hasPassword 正确
	rec, resp = doJSON(t, router, http.MethodGet, "/api/v1/databases", nil, token)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), stored.PasswordCipher) {
		t.Fatalf("列表响应异常或泄露密文: %s", rec.Body.String())
	}
	var list []model.DatabaseConnection
	if err := json.Unmarshal(resp.Data, &list); err != nil || len(list) != 1 || !list[0].HasPassword {
		t.Fatalf("列表解析异常: list=%+v err=%v", list, err)
	}

	// 编辑留空密码：保持原密文
	rec, resp = doJSON(t, router, http.MethodPut, fmt.Sprintf("/api/v1/databases/%d", created.ID), map[string]any{
		"name": "主库-改", "host": "127.0.0.2", "port": 3307,
		"username": "root2", "password": "", "database": "app2", "remark": "已修改",
	}, token)
	if rec.Code != http.StatusOK || resp.Code != CodeOK {
		t.Fatalf("编辑连接失败: 状态=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated model.DatabaseConnection
	if err := json.Unmarshal(resp.Data, &updated); err != nil {
		t.Fatalf("解析编辑响应失败: %v", err)
	}
	if updated.Name != "主库-改" || updated.Host != "127.0.0.2" || updated.Port != 3307 || !updated.HasPassword {
		t.Fatalf("编辑后字段异常: %+v", updated)
	}
	var afterUpdate model.DatabaseConnection
	if err := db.First(&afterUpdate, created.ID).Error; err != nil {
		t.Fatalf("查询编辑后连接失败: %v", err)
	}
	if afterUpdate.PasswordCipher != stored.PasswordCipher {
		t.Fatalf("密码留空应保持原密文: before=%q after=%q", stored.PasswordCipher, afterUpdate.PasswordCipher)
	}

	// 编辑提供新密码：重新加密
	rec, resp = doJSON(t, router, http.MethodPut, fmt.Sprintf("/api/v1/databases/%d", created.ID), map[string]any{
		"name": "主库-改", "host": "127.0.0.2", "port": 3307,
		"username": "root2", "password": "new-secret", "database": "app2", "remark": "已修改",
	}, token)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "new-secret") {
		t.Fatalf("修改密码失败或泄露明文: 状态=%d body=%s", rec.Code, rec.Body.String())
	}
	var afterPwd model.DatabaseConnection
	if err := db.First(&afterPwd, created.ID).Error; err != nil {
		t.Fatalf("查询改密后连接失败: %v", err)
	}
	if afterPwd.PasswordCipher == afterUpdate.PasswordCipher {
		t.Fatal("提供新密码后密文应变化")
	}
	plain, err = secret.Open(testDatabaseCredentialKey, afterPwd.PasswordCipher)
	if err != nil || plain != "new-secret" {
		t.Fatalf("新密码解密失败: plain=%q err=%v", plain, err)
	}

	// 编辑重名 409
	rec, resp = doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "第二个", "host": "127.0.0.1", "username": "root",
	}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建第二个连接失败: %s", rec.Body.String())
	}
	var second model.DatabaseConnection
	_ = json.Unmarshal(resp.Data, &second)
	rec, resp = doJSON(t, router, http.MethodPut, fmt.Sprintf("/api/v1/databases/%d", second.ID), map[string]any{
		"name": "主库-改", "host": "127.0.0.1", "username": "root",
	}, token)
	if rec.Code != http.StatusConflict || resp.Message != "连接名称已存在" {
		t.Fatalf("编辑重名期望 409，实际 状态=%d body=%s", rec.Code, rec.Body.String())
	}

	// 不存在的连接 404
	rec, _ = doJSON(t, router, http.MethodGet, "/api/v1/databases/9999/schemas", nil, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在连接期望 404，实际 %d", rec.Code)
	}

	// 删除
	rec, resp = doJSON(t, router, http.MethodDelete, fmt.Sprintf("/api/v1/databases/%d", created.ID), nil, token)
	if rec.Code != http.StatusOK || resp.Code != CodeOK {
		t.Fatalf("删除连接失败: 状态=%d body=%s", rec.Code, rec.Body.String())
	}
	var count int64
	db.Model(&model.DatabaseConnection{}).Where("id = ?", created.ID).Count(&count)
	if count != 0 {
		t.Fatalf("删除后仍存在记录 count=%d", count)
	}
	rec, _ = doJSON(t, router, http.MethodDelete, fmt.Sprintf("/api/v1/databases/%d", created.ID), nil, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("重复删除期望 404，实际 %d", rec.Code)
	}

	// 审计日志覆盖连接增删改
	var actions []string
	db.Model(&model.AuditLog{}).Where("action LIKE ?", "database.%").Pluck("action", &actions)
	joined := strings.Join(actions, ",")
	for _, want := range []string{"database.create", "database.update", "database.delete"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("审计日志缺少 %s，实际 %v", want, actions)
		}
	}
}

func TestDatabaseConnectionPasswordNeedsMasterKey(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-key", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	app.Cfg.Security.CredentialKey = ""
	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "带密码", "host": "127.0.0.1", "username": "root", "password": "secret",
	}, token)
	if rec.Code != http.StatusBadRequest || !strings.Contains(resp.Message, "credential_key") {
		t.Fatalf("未配置主密钥时保存带密码连接应报错，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}

	// 无密码连接仍可保存
	rec, resp = doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "无密码", "host": "127.0.0.1", "username": "root",
	}, token)
	if rec.Code != http.StatusOK || resp.Code != CodeOK {
		t.Fatalf("无密码连接应可保存: 状态=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDatabaseQueryAndChangesValidation(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-query", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	// 无默认库的连接，避免校验用例触发真实网络连接
	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "空库连接", "host": "127.0.0.1", "port": 3306, "username": "root",
	}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建连接失败: %s", rec.Body.String())
	}
	var conn model.DatabaseConnection
	_ = json.Unmarshal(resp.Data, &conn)

	// 空 SQL 400
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/query", conn.ID),
		map[string]any{"sql": "   "}, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "SQL 不能为空" {
		t.Fatalf("空 SQL 期望 400/SQL 不能为空，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}

	// 非法 JSON 400
	rec, _ = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/changes/preview", conn.ID),
		"not-an-object", token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法请求体期望 400，实际 %d", rec.Code)
	}

	// preview/apply 缺少数据库 400
	payload := map[string]any{
		"table":   "users",
		"updates": []map[string]any{{"keys": map[string]any{"id": 1}, "changes": map[string]any{"name": "x"}}},
	}
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/changes/preview", conn.ID), payload, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "请先选择数据库" {
		t.Fatalf("preview 缺库期望 400/请先选择数据库，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/changes/apply", conn.ID), payload, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "请先选择数据库" {
		t.Fatalf("apply 缺库期望 400/请先选择数据库，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}
	// apply 失败写入审计
	var failCount int64
	db.Model(&model.AuditLog{}).Where("action = ? AND result = ?", "database.apply", "fail").Count(&failCount)
	if failCount == 0 {
		t.Fatal("apply 失败应写入 fail 审计日志")
	}

	// test-connection 校验
	rec, resp = doJSON(t, router, http.MethodPost, "/api/v1/databases/test-connection",
		map[string]any{"name": "t", "host": "", "username": "root"}, token)
	if rec.Code != http.StatusBadRequest || resp.Code != CodeBadRequest {
		t.Fatalf("test-connection 空主机期望 400，实际 状态=%d body=%s", rec.Code, rec.Body.String())
	}
	rec, _ = doJSON(t, router, http.MethodPost, "/api/v1/databases/test-connection",
		map[string]any{"name": "t", "host": "127.0.0.1", "port": 99999, "username": "root"}, token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("test-connection 非法端口期望 400，实际 %d", rec.Code)
	}
}

func TestDatabaseQueryBatchValidationAndErrorResults(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-batch", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	// 使用不可达端口，验证校验分支与单条语句失败仍返回 200 列表
	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "不可达连接", "host": "127.0.0.1", "port": 1, "username": "root", "database": "app",
	}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建连接失败: %s", rec.Body.String())
	}
	var conn model.DatabaseConnection
	_ = json.Unmarshal(resp.Data, &conn)

	// 空 SQL
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/query/batch", conn.ID),
		map[string]any{"sql": "   "}, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "SQL 不能为空" {
		t.Fatalf("批量查询空 SQL 期望 400/SQL 不能为空，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}

	// 仅空语句/注释
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/query/batch", conn.ID),
		map[string]any{"sql": " ; ; /* c */ ; -- x\n"}, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "没有可执行的 SQL 语句" {
		t.Fatalf("仅空语句期望 400/没有可执行的 SQL 语句，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}

	// 未闭合引号
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/query/batch", conn.ID),
		map[string]any{"sql": "SELECT 'unterminated"}, token)
	if rec.Code != http.StatusBadRequest || !strings.Contains(resp.Message, "SQL 解析失败") {
		t.Fatalf("未闭合引号期望 400/SQL 解析失败，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}

	// 多条语句并行执行：连接失败时每条语句仍按顺序返回独立错误
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/query/batch", conn.ID),
		map[string]any{"sql": "SELECT 1; SELECT 2;", "database": "app"}, token)
	if rec.Code != http.StatusOK || resp.Code != CodeOK {
		t.Fatalf("批量查询应返回 200 汇总结果，实际 状态=%d body=%s", rec.Code, rec.Body.String())
	}
	var batch struct {
		Statements []struct {
			SQL       string `json:"sql"`
			Status    string `json:"status"`
			Error     string `json:"error"`
			ElapsedMs int64  `json:"elapsedMs"`
			Result    any    `json:"result"`
		} `json:"statements"`
		Total     int    `json:"total"`
		Succeeded int    `json:"succeeded"`
		Failed    int    `json:"failed"`
		ElapsedMs int64  `json:"elapsedMs"`
		Mode      string `json:"mode"`
	}
	if err := json.Unmarshal(resp.Data, &batch); err != nil {
		t.Fatalf("解析批量结果失败: %v", err)
	}
	if batch.Total != 2 || batch.Succeeded != 0 || batch.Failed != 2 || len(batch.Statements) != 2 || batch.Mode != "parallel" {
		t.Fatalf("批量汇总异常: %+v", batch)
	}
	if batch.Statements[0].SQL != "SELECT 1" || batch.Statements[1].SQL != "SELECT 2" {
		t.Fatalf("语句顺序异常: %+v", batch.Statements)
	}
	for i, item := range batch.Statements {
		if item.Status != "error" || !strings.Contains(item.Error, "SQL 执行失败") || item.Result != nil {
			t.Fatalf("statements[%d] 异常: %+v", i, item)
		}
	}

	// 全部失败时写入 fail 审计
	var count int64
	db.Model(&model.AuditLog{}).
		Where("action = ? AND result = ? AND detail LIKE ?", "database.query", "fail", "%共=2%").
		Count(&count)
	if count == 0 {
		t.Fatal("批量查询全部失败应写入 fail 审计日志")
	}
}

func TestDatabaseColumnsValidation(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-cols", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	// 无默认库连接：缺少库名 400
	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "列测试连接", "host": "127.0.0.1", "port": 1, "username": "root",
	}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建连接失败: %s", rec.Body.String())
	}
	var conn model.DatabaseConnection
	_ = json.Unmarshal(resp.Data, &conn)

	rec, resp = doJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/databases/%d/columns?table=users", conn.ID), nil, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "请先选择数据库" {
		t.Fatalf("缺库名期望 400/请先选择数据库，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}
	rec, resp = doJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/databases/%d/columns?database=app", conn.ID), nil, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "缺少表名" {
		t.Fatalf("缺表名期望 400/缺少表名，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}
	// 不可达连接：读取表结构失败 400
	rec, resp = doJSON(t, router, http.MethodGet, fmt.Sprintf("/api/v1/databases/%d/columns?database=app&table=users", conn.ID), nil, token)
	if rec.Code != http.StatusBadRequest || !strings.Contains(resp.Message, "读取表结构失败") {
		t.Fatalf("不可达连接期望 400/读取表结构失败，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}
	// 不存在的连接 404
	rec, _ = doJSON(t, router, http.MethodGet, "/api/v1/databases/9999/columns?database=app&table=users", nil, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在连接期望 404，实际 %d", rec.Code)
	}
}

func TestDatabaseQueryBatchModeValidation(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-mode", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "模式测试连接", "host": "127.0.0.1", "port": 1, "username": "root", "database": "app",
	}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建连接失败: %s", rec.Body.String())
	}
	var conn model.DatabaseConnection
	_ = json.Unmarshal(resp.Data, &conn)

	// 非法模式 400
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/query/batch", conn.ID),
		map[string]any{"sql": "SELECT 1", "mode": "serial"}, token)
	if rec.Code != http.StatusBadRequest || !strings.Contains(resp.Message, "执行模式") {
		t.Fatalf("非法模式期望 400，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}

	// 顺序模式：连接失败时所有语句仍按顺序返回错误，mode 回显 sequential
	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/query/batch", conn.ID),
		map[string]any{"sql": "SELECT 1; SELECT 2", "mode": "sequential"}, token)
	if rec.Code != http.StatusOK || resp.Code != CodeOK {
		t.Fatalf("顺序模式应返回 200 汇总结果，实际 状态=%d body=%s", rec.Code, rec.Body.String())
	}
	var batch struct {
		Statements []struct {
			SQL    string `json:"sql"`
			Status string `json:"status"`
			Error  string `json:"error"`
		} `json:"statements"`
		Total  int    `json:"total"`
		Failed int    `json:"failed"`
		Mode   string `json:"mode"`
	}
	if err := json.Unmarshal(resp.Data, &batch); err != nil {
		t.Fatalf("解析顺序模式结果失败: %v", err)
	}
	if batch.Mode != "sequential" || batch.Total != 2 || batch.Failed != 2 || len(batch.Statements) != 2 {
		t.Fatalf("顺序模式汇总异常: %+v", batch)
	}
	if batch.Statements[0].SQL != "SELECT 1" || batch.Statements[1].SQL != "SELECT 2" {
		t.Fatalf("顺序模式语句顺序异常: %+v", batch.Statements)
	}
}

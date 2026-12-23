package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/packrun/packrun/internal/model"
)

func TestDatabaseConnectionDialectAliasesAndDefaultPorts(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-dialect", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	cases := []struct {
		name     string
		reqType  string
		wantType string
		wantPort int
		database string
		username string
	}{
		{"默认 MySQL", "", "mysql", 3306, "app", "root"},
		{"Oracle 别名", "ORA", "oracle", 1521, "ORCL", "scott"},
		{"达梦别名", "DM8", "dm", 5236, "APP", "SYSDBA"},
		{"达梦中文名", "达梦", "dm", 5236, "APP", "SYSDBA2"},
		{"SQL Server 别名", "mssql", "sqlserver", 1433, "master", "sa"},
		{"PostgreSQL 别名", "postgresql", "postgres", 5432, "appdb", "pg"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
				"name": tc.name, "type": tc.reqType, "host": "127.0.0.1",
				"username": tc.username, "database": tc.database, "remark": "方言测试",
			}, token)
			if rec.Code != http.StatusOK || resp.Code != CodeOK {
				t.Fatalf("创建连接失败: 状态=%d body=%s", rec.Code, rec.Body.String())
			}
			var created model.DatabaseConnection
			if err := json.Unmarshal(resp.Data, &created); err != nil {
				t.Fatalf("解析连接失败: %v", err)
			}
			if created.Type != tc.wantType || created.Port != tc.wantPort {
				t.Fatalf("type/port = %s/%d，期望 %s/%d", created.Type, created.Port, tc.wantType, tc.wantPort)
			}
			if created.PasswordCipher != "" {
				t.Fatalf("响应不应包含密码密文: %+v", created)
			}
		})
	}

	// 列表中的类型同样归一化
	rec, resp := doJSON(t, router, http.MethodGet, "/api/v1/databases", nil, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("列表失败: %s", rec.Body.String())
	}
	var list []model.DatabaseConnection
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		t.Fatalf("解析列表失败: %v", err)
	}
	if len(list) != len(cases) {
		t.Fatalf("连接数 = %d，期望 %d", len(list), len(cases))
	}
	for _, conn := range list {
		switch conn.Type {
		case "mysql", "postgres", "oracle", "dm", "sqlserver":
		default:
			t.Fatalf("列表返回了未归一化的类型: %q", conn.Type)
		}
	}
}

func TestDatabaseConnectionUnsupportedDialectRejected(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-dialect-bad", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "非法类型", "type": "db2", "host": "127.0.0.1", "username": "root",
	}, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "不支持的数据库类型" {
		t.Fatalf("非法类型期望 400/不支持的数据库类型，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}

	rec, resp = doJSON(t, router, http.MethodPost, "/api/v1/databases/test-connection", map[string]any{
		"name": "非法类型测试", "type": "sqlite", "host": "127.0.0.1", "username": "root",
	}, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "不支持的数据库类型" {
		t.Fatalf("测试连接非法类型期望 400，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}
}

func TestDatabaseUpdateCanSwitchDialect(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-dialect-switch", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "可切换连接", "type": "mysql", "host": "127.0.0.1", "username": "root", "database": "app",
	}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建连接失败: %s", rec.Body.String())
	}
	var created model.DatabaseConnection
	_ = json.Unmarshal(resp.Data, &created)

	rec, resp = doJSON(t, router, http.MethodPut, fmt.Sprintf("/api/v1/databases/%d", created.ID), map[string]any{
		"name": "可切换连接", "type": "oracle", "host": "10.0.0.20", "port": 1521,
		"username": "scott", "database": "ORCL", "remark": "改为 Oracle",
	}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("切换类型失败: 状态=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated model.DatabaseConnection
	_ = json.Unmarshal(resp.Data, &updated)
	if updated.Type != "oracle" || updated.Port != 1521 || updated.Database != "ORCL" {
		t.Fatalf("更新后的连接异常: %+v", updated)
	}
	var stored model.DatabaseConnection
	if err := db.First(&stored, created.ID).Error; err != nil {
		t.Fatalf("读取连接失败: %v", err)
	}
	if stored.Type != "oracle" || stored.Username != "scott" {
		t.Fatalf("数据库中的连接未更新: %+v", stored)
	}
}

func TestSelectedDatabaseFallbackByDialect(t *testing.T) {
	cases := []struct {
		name      string
		conn      model.DatabaseConnection
		requested string
		want      string
	}{
		{"mysql 默认库", model.DatabaseConnection{Type: "mysql", Database: "app"}, "", "app"},
		{"oracle 回退用户名大写", model.DatabaseConnection{Type: "oracle", Database: "ORCL", Username: "scott"}, "", "SCOTT"},
		{"oracle 服务名不当作模式", model.DatabaseConnection{Type: "ora", Database: "ORCL", Username: ""}, "", ""},
		{"dm 回退用户名大写", model.DatabaseConnection{Type: "dm8", Database: "", Username: "sysdba"}, "", "SYSDBA"},
		{"pg 默认库", model.DatabaseConnection{Type: "postgresql", Database: "appdb"}, "", "appdb"},
		{"sqlserver 默认库", model.DatabaseConnection{Type: "sqlserver", Database: "master"}, "", "master"},
		{"请求显式指定优先", model.DatabaseConnection{Type: "oracle", Database: "ORCL", Username: "scott"}, "HR", "HR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectedDatabase(&tc.conn, tc.requested); got != tc.want {
				t.Fatalf("selectedDatabase = %q，期望 %q", got, tc.want)
			}
		})
	}
}

func TestDatabaseQueryRejectsNegativeOffset(t *testing.T) {
	app, router, db := newDatabaseTestEnv(t)
	admin := mustCreateRoleUser(t, db, "admin-offset", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)

	rec, resp := doJSON(t, router, http.MethodPost, "/api/v1/databases", map[string]any{
		"name": "分页校验连接", "type": "oracle", "host": "127.0.0.1", "port": 1,
		"username": "scott", "database": "ORCL",
	}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建连接失败: %s", rec.Body.String())
	}
	var conn model.DatabaseConnection
	_ = json.Unmarshal(resp.Data, &conn)

	rec, resp = doJSON(t, router, http.MethodPost, fmt.Sprintf("/api/v1/databases/%d/query", conn.ID), map[string]any{
		"sql": "SELECT 1 FROM DUAL", "offset": -1,
	}, token)
	if rec.Code != http.StatusBadRequest || resp.Message != "分页偏移量不能为负数" {
		t.Fatalf("负偏移量期望 400，实际 状态=%d msg=%s", rec.Code, resp.Message)
	}
}

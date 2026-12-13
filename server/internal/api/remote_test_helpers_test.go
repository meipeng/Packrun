package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"gorm.io/gorm"

	"github.com/packrun/packrun/internal/model"
)

// testRemoteEnv 终端/SFTP 测试共用环境：httptest 服务器 + 角色用户/服务器构造器。
type testRemoteEnv struct {
	app    *App
	db     *gorm.DB
	server *httptest.Server
	users  map[string]*model.User
}

func (e *testRemoteEnv) mustUser(t *testing.T, username, role, scope, status string) *model.User {
	t.Helper()
	if u := e.lookupUser(username); u != nil {
		return u
	}
	u := mustCreateRoleUser(t, e.db, username, role, scope, status)
	if e.users == nil {
		e.users = map[string]*model.User{}
	}
	e.users[username] = u
	return u
}

func (e *testRemoteEnv) lookupUser(username string) *model.User {
	if u, ok := e.users[username]; ok {
		return u
	}
	var u model.User
	if err := e.db.Where("username = ?", username).First(&u).Error; err == nil {
		if e.users == nil {
			e.users = map[string]*model.User{}
		}
		e.users[username] = &u
		return &u
	}
	return nil
}

func (e *testRemoteEnv) mustToken(t *testing.T, u *model.User) string {
	t.Helper()
	return mustToken(t, e.app, u)
}

func (e *testRemoteEnv) mustServer(t *testing.T, name, env string) *model.Server {
	t.Helper()
	return mustCreateServer(t, e.db, name, env)
}

// terminalURL 组装带 query token 的终端 WS 地址（HTTP 协议，握手前校验用）。
func (e *testRemoteEnv) terminalURL(token string, serverID uint) string {
	return fmt.Sprintf("%s/api/v1/servers/%d/terminal/ws?token=%s",
		e.server.URL, serverID, url.QueryEscape(token))
}

// filesURL 组装文件管理 REST 地址。
func (e *testRemoteEnv) filesURL(serverID uint, suffix string) string {
	return fmt.Sprintf("%s/api/v1/servers/%d/files%s", e.server.URL, serverID, suffix)
}

// getWithToken 带 Bearer 令牌发起 GET。
func (e *testRemoteEnv) getWithToken(url, token string) (*http.Response, error) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultClient.Do(req)
}

// readRemoteBody 读取响应体全文（失败路径都很小，直接读完）。
func readRemoteBody(resp *http.Response) string {
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// assertRemoteFailure 校验拒绝响应的状态码与业务码，返回响应体便于追加断言。
func assertRemoteFailure(t *testing.T, resp *http.Response, status, code int) string {
	t.Helper()
	raw := readRemoteBody(resp)
	if resp.StatusCode != status {
		t.Fatalf("状态码 = %d，期望 %d，响应 = %s", resp.StatusCode, status, raw)
	}
	var payload body
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("解析响应 JSON 失败: %v，响应 = %s", err, raw)
	}
	if payload.Code != code {
		t.Fatalf("业务码 = %d，期望 %d，响应 = %s", payload.Code, code, raw)
	}
	return raw
}

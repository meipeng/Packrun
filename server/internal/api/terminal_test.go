package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/packrun/packrun/internal/auth"
	"github.com/packrun/packrun/internal/config"
	"github.com/packrun/packrun/internal/deploy"
	"github.com/packrun/packrun/internal/model"
)

// newTerminalTestEnv 终端/文件接口共用的测试环境：开启 remote 能力、准备业务表与角色用户。
// newAuthTestEnv 直接构造 Config 结构体（不经 defaults()），remote 开关需在此显式打开。
func newTerminalTestEnv(t *testing.T) (*App, *httptest.Server, *testRemoteEnv) {
	t.Helper()
	app, _, db := newSecurityTestEnv(t)
	app.Cfg.Remote = remoteTestConfig()

	ts := &testRemoteEnv{app: app, db: db}
	// 测试环境用 stubDeployer，App.SSH 为 nil，走到「仅 SSH 模式可用」分支；
	// 需要模拟 SSH 模式的用例通过 fakeSSHForTerminal 注入非 nil 指针打通前置检查。
	ts.server = httptest.NewServer(NewRouter(app))
	t.Cleanup(ts.server.Close)
	return app, ts.server, ts
}

// remoteTestConfig 返回开启终端与文件能力上限的 remote 配置。
func remoteTestConfig() config.RemoteConfig {
	return config.RemoteConfig{
		TerminalEnabled:    true,
		IdleTimeoutSeconds: 600,
		MaxSessionsPerUser: 2,
		UploadMaxMB:        1,
	}
}

// fakeSSHForTerminal 注入非 nil 的 SSH 执行器，仅打通模式前置检查；
// 测试用例都在升级 SSH 拨号之前被拒绝，不会真正触发连接。
func fakeSSHForTerminal() *deploy.SSHDeployer {
	return &deploy.SSHDeployer{}
}

// mustOTPSecret 生成测试用 OTP 种子。
func mustOTPSecret(t *testing.T) string {
	t.Helper()
	secret, err := auth.GenerateSecret()
	if err != nil {
		t.Fatalf("生成 OTP 种子失败: %v", err)
	}
	return secret
}

// fakeSSHDeployer 让 App.SSH 非 nil，用于打通「仅 SSH 模式可用」前置检查的用例。
type fakeSSHDeployer struct{}

func (fakeSSHDeployer) Close() {}

func TestTerminalWSRejectsMissingToken(t *testing.T) {
	_, server, _ := newTerminalTestEnv(t)

	// 终端 WS 挂在 v1 组（无 authRequired），无 token 直接被 authenticateToken 拒绝。
	resp, err := http.Get(server.URL + "/api/v1/servers/1/terminal/ws")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusUnauthorized, CodeTokenInvalid)
}

func TestTerminalWSRejectsBadToken(t *testing.T) {
	app, server, _ := newTerminalTestEnv(t)
	app.Cfg.Remote.TerminalEnabled = true

	resp, err := http.Get(server.URL + "/api/v1/servers/1/terminal/ws?token=not-a-jwt")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusUnauthorized, CodeTokenInvalid)
}

func TestTerminalWSRejectsExpiredToken(t *testing.T) {
	_, _, env := newTerminalTestEnv(t)
	env.mustUser(t, "expuser", model.RoleDeployer, "*", "active")
	token, err := auth.IssueToken(env.app.Cfg.Auth.JWTSecret, env.users["expuser"].ID, "expuser",
		model.RoleDeployer, 1, -time.Minute) // 已过期
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}
	resp, err := http.Get(env.terminalURL(token, 1))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusUnauthorized, CodeTokenInvalid)
}

func TestTerminalWSRejectsDisabledUser(t *testing.T) {
	_, _, env := newTerminalTestEnv(t)
	env.app.SSH = fakeSSHForTerminal()
	u := env.mustUser(t, "disabled", model.RoleDeployer, "*", "disabled")
	token := env.mustToken(t, u)

	resp, err := http.Get(env.terminalURL(token, 1))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusForbidden, CodeForbidden)
}

func TestTerminalWSRejectsOldTokenVersion(t *testing.T) {
	_, _, env := newTerminalTestEnv(t)
	env.app.SSH = fakeSSHForTerminal()
	u := env.mustUser(t, "oldver", model.RoleDeployer, "*", "active")
	token, err := auth.IssueToken(env.app.Cfg.Auth.JWTSecret, u.ID, u.Username, u.Role, 1, time.Hour)
	if err != nil {
		t.Fatalf("签发令牌失败: %v", err)
	}
	// 改密/禁用即时失效：库中 TokenVersion 已前进而令牌仍是 v1。
	if err := env.db.Model(&model.User{}).Where("id = ?", u.ID).Update("token_version", 2).Error; err != nil {
		t.Fatalf("更新 TokenVersion 失败: %v", err)
	}

	resp, err := http.Get(env.terminalURL(token, 1))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusUnauthorized, CodeTokenInvalid)
}

func TestTerminalWSRejectsAuditorAndOutOfScope(t *testing.T) {
	_, _, env := newTerminalTestEnv(t)
	env.app.SSH = fakeSSHForTerminal()
	inSrv := env.mustServer(t, "term-in", model.EnvDev)
	outSrv := env.mustServer(t, "term-out", model.EnvDev)
	auditor := env.mustUser(t, "aud", model.RoleAuditor, "*", "active")
	deployer := env.mustUser(t, "dep", model.RoleDeployer, strconv.Itoa(int(inSrv.ID)), "active")

	// auditor 角色无权使用终端
	token := env.mustToken(t, auditor)
	resp, err := http.Get(env.terminalURL(token, inSrv.ID))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusForbidden, CodeForbidden)
	resp.Body.Close()

	// scope 外服务器
	token = env.mustToken(t, deployer)
	resp, err = http.Get(env.terminalURL(token, outSrv.ID))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusForbidden, CodeForbidden)
}

func TestTerminalWSRejectsWhenDisabledOrLocalMode(t *testing.T) {
	// newTerminalTestEnv 用 stubDeployer，App.SSH 为 nil，即 local 沙箱模式
	_, _, env := newTerminalTestEnv(t)
	srv := env.mustServer(t, "srv-local", model.EnvDev)
	u := env.mustUser(t, "admin", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, u)

	// 功能开关关闭优先于模式检查（两者都在认证与授权之后）
	env.app.Cfg.Remote.TerminalEnabled = false
	resp, err := http.Get(env.terminalURL(token, srv.ID))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusForbidden, CodeForbidden)
	resp.Body.Close()

	env.app.Cfg.Remote.TerminalEnabled = true
	resp, err = http.Get(env.terminalURL(token, srv.ID))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	respBody := assertRemoteFailure(t, resp, http.StatusBadRequest, CodeBadRequest)
	defer resp.Body.Close()
	if !strings.Contains(respBody, "仅 SSH 部署模式可用") {
		t.Fatalf("local 模式提示文案缺失: %s", respBody)
	}
}

func TestTerminalWSRejectsProdWithoutOTP(t *testing.T) {
	_, _, env := newTerminalTestEnv(t)
	env.app.SSH = fakeSSHForTerminal()
	srv := env.mustServer(t, "srv-prod", model.EnvProd)
	u := env.mustUser(t, "otpadm", model.RoleAdmin, "*", "active")
	if err := env.db.Model(&model.User{}).Where("id = ?", u.ID).
		Update("otp_enabled", true).Update("otp_secret", mustOTPSecret(t)).Error; err != nil {
		t.Fatalf("绑定 OTP 失败: %v", err)
	}
	token := env.mustToken(t, u)

	resp, err := http.Get(env.terminalURL(token, srv.ID))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusUnauthorized, CodeOTPRequired)
}

// 生产环境口令错误/已使用必须通过升级后的 closed 控制帧返回真实原因
// （浏览器读不到握手失败响应体），且失败后不泄漏会话额度、审计记录真实操作人。
func TestTerminalWSProdOTPFailureDeliversClosedReason(t *testing.T) {
	app, server, env := newTerminalTestEnv(t)
	app.SSH = fakeSSHForTerminal()
	srv := env.mustServer(t, "srv-prod-otp", model.EnvProd)
	u := env.mustUser(t, "otpreuse", model.RoleAdmin, "*", "active")
	secret := mustOTPSecret(t)
	if err := env.db.Model(&model.User{}).Where("id = ?", u.ID).
		Updates(map[string]any{"otp_enabled": true, "otp_secret": secret, "last_otp_step": 0}).Error; err != nil {
		t.Fatalf("绑定 OTP 失败: %v", err)
	}
	code, err := auth.GenerateOTP(secret, time.Now(), app.Cfg.Auth.OTPPeriod)
	if err != nil {
		t.Fatalf("生成动态口令失败: %v", err)
	}
	// 模拟该口令已在登录或上一次终端尝试中被消费
	var loaded model.User
	if err := env.db.First(&loaded, u.ID).Error; err != nil {
		t.Fatalf("加载用户失败: %v", err)
	}
	if passed, msg := app.verifyStepUpOTP(&loaded, code); !passed {
		t.Fatalf("预消费动态口令失败: %s", msg)
	}

	token := env.mustToken(t, u)
	wsURL := "ws" + strings.TrimPrefix(env.terminalURL(token, srv.ID), "http") + "&otp=" + code
	header := http.Header{}
	header.Set("Origin", server.URL)
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("口令失败应升级后以 closed 帧返回原因，实际握手失败: %v (status=%d)", err, status)
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, raw, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("读取 closed 帧失败: %v", err)
	}
	if !strings.Contains(string(raw), "动态口令已使用") {
		t.Fatalf("closed 帧应包含口令已使用原因，实际: %s", raw)
	}

	var log model.AuditLog
	if err := env.db.Where("action = ? AND result = ?", "terminal.open", "fail").Last(&log).Error; err != nil {
		t.Fatalf("缺少失败审计: %v", err)
	}
	if log.Actor != "otpreuse" || !strings.Contains(log.Detail, "动态口令已使用") {
		t.Fatalf("审计未记录真实操作人或口令原因: %+v", log)
	}
	// 会话额度已释放
	if !app.termSessions.acquire(u.ID, 1) {
		t.Fatalf("口令校验失败后应释放会话额度")
	}
	app.termSessions.release(u.ID)
}

func TestTerminalSessionLimit(t *testing.T) {
	app, _, _ := newSecurityTestEnv(t)
	app.Cfg.Remote = remoteTestConfig()
	app.Cfg.Remote.MaxSessionsPerUser = 2
	if !app.termSessions.acquire(7, 2) {
		t.Fatalf("首次 acquire 不应被拒")
	}
	if !app.termSessions.acquire(7, 2) {
		t.Fatalf("第二次 acquire 不应被拒")
	}
	if app.termSessions.acquire(7, 2) {
		t.Fatalf("超过上限的 acquire 应被拒")
	}
	if !app.termSessions.acquire(8, 2) {
		t.Fatalf("其他用户不应被拒")
	}
	app.termSessions.release(7)
	app.termSessions.release(7)
	if !app.termSessions.acquire(7, 2) {
		t.Fatalf("释放后应可再次 acquire")
	}
}

func TestWSOriginAllowed(t *testing.T) {
	allowed := []string{"https://deploy.example.com"}
	host := "packrun.example.com:9000"
	cases := []struct {
		origin string
		host   string
		debug  bool
		want   bool
	}{
		{"https://deploy.example.com", host, false, true},      // 跨源白名单
		{"http://packrun.example.com:9000", host, false, true}, // 同源（大小写不敏感）
		{"http://PACKRUN.example.com:9000", host, false, true},
		{"https://evil.example.com", host, false, false},        // 跨源非白名单
		{"http://packrun.example.com:9001", host, false, false}, // 同主机不同端口不算同源
		{"null", host, false, false},                            // 沙箱/文件页
		{"", host, false, false},                                // release 下无 Origin 的非浏览器客户端拒绝
		{"", host, true, true},                                  // debug 下放行，便于本地工具调试
	}
	for _, tc := range cases {
		if got := wsOriginAllowed(tc.origin, tc.host, allowed, tc.debug); got != tc.want {
			t.Fatalf("wsOriginAllowed(%q, host=%q, debug=%v) = %v，期望 %v",
				tc.origin, tc.host, tc.debug, got, tc.want)
		}
	}
}

// 同源部署（应用自带前端 + API 同域）时浏览器 WS 握手带页面 Origin：
// 它不在跨源白名单里，但必须被放行，否则终端永久 403、前端只看到「连接已断开」。
func TestTerminalWSAllowsSameOriginHandshake(t *testing.T) {
	app, server, env := newTerminalTestEnv(t)
	app.SSH = &deploy.SSHDeployer{}
	srv := env.mustServer(t, "same-origin", model.EnvDev)
	if err := env.db.Model(srv).Update("credential_ref", "env:PACKRUN_TEST_UNSET_KEY").Error; err != nil {
		t.Fatalf("更新凭据引用失败: %v", err)
	}
	u := env.mustUser(t, "origin-user", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, u)

	// 确认跨源白名单里没有同源地址（确保走的是同源豁免分支）
	for _, o := range app.Cfg.Server.AllowedOrigins {
		if o == server.URL {
			t.Fatalf("测试前提错误：allowed_origins 不应包含同源地址")
		}
	}

	wsURL := "ws" + strings.TrimPrefix(env.terminalURL(token, srv.ID), "http")
	header := http.Header{}
	header.Set("Origin", server.URL)
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("同源 WS 握手应被放行，实际失败: %v (status=%d)", err, code)
	}
	_ = ws.Close()

	// 反证：非白名单跨源仍必须被拒（403）
	evil := http.Header{}
	evil.Set("Origin", "https://evil.example.com")
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL, evil); err == nil {
		t.Fatalf("非白名单跨源握手不应成功")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("非白名单跨源应返回 403，实际 resp=%v err=%v", resp, err)
	}
}

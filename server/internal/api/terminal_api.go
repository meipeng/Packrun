package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/packrun/packrun/internal/model"
)

// WebSocket 长会话的传输层参数：ping/pong 只探测链路活性，
// 空闲断开只看真实数据帧（touch），两者互不干扰。
const (
	wsPingPeriod = 30 * time.Second
	wsPongWait   = 60 * time.Second
	wsWriteWait  = 10 * time.Second
	// 单帧上限：键盘输入与终端回显都是小帧，超限帧视为异常直接断开。
	wsReadLimit = 64 << 10
)

// terminalMsg 终端控制帧（文本 JSON）；终端输入/输出走二进制帧。
type terminalMsg struct {
	Type   string `json:"type"`
	Cols   int    `json:"cols,omitempty"`
	Rows   int    `json:"rows,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// terminalSessions 浏览器终端会话计数：按用户限制并发会话数。
type terminalSessions struct {
	mu    sync.Mutex
	count map[uint]int
}

func (t *terminalSessions) acquire(userID uint, limit int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.count == nil {
		t.count = map[uint]int{}
	}
	if t.count[userID] >= limit {
		return false
	}
	t.count[userID]++
	return true
}

func (t *terminalSessions) release(userID uint) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.count[userID] <= 1 {
		delete(t.count, userID)
		return
	}
	t.count[userID]--
}

// wsOriginAllowed WS 握手来源校验：与 server.allowed_origins 白名单对齐。
// 浏览器发起的 WS 一定带 Origin；无 Origin 的非浏览器客户端仅在 debug 模式放行。
func wsOriginAllowed(origin string, allowed []string, allowEmpty bool) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return allowEmpty
	}
	for _, o := range allowed {
		if o == "*" || o == origin {
			return true
		}
	}
	return false
}

// terminalSession 一个浏览器终端会话：WS ↔ SSH PTY 双向搬运。
type terminalSession struct {
	app         *App
	ginCtx      *gin.Context
	userID      uint
	server      string // 服务器名，用于审计 target
	startedAt   time.Time
	otpVerified bool // 生产环境再认证是否通过（写审计）

	ws      *websocket.Conn
	client  *ssh.Client
	session *ssh.Session
	stdout  io.Reader

	writeMu   sync.Mutex
	closeOnce sync.Once
	done      chan struct{}

	// lastActivity 最近一次真实数据帧的时间（UnixNano，原子读写）。
	// 空闲断开用「周期扫描最后活动时间」而非 timer.Reset：规避 Reset 与到期消费的
	// 过期 tick 竞态，代价是最坏一个扫描周期（≤30s）的断开延迟。
	lastActivity int64
}

// touch 更新最后活动时间：任意方向的数据帧都算活动。
func (t *terminalSession) touch() {
	atomic.StoreInt64(&t.lastActivity, time.Now().UnixNano())
}

// idleSweeper 空闲看门狗：最后活动时间超过阈值即断开会话。
func (t *terminalSession) idleSweeper(idle time.Duration) {
	sweep := idle / 4
	if sweep > 30*time.Second {
		sweep = 30 * time.Second
	}
	if sweep < time.Second {
		sweep = time.Second
	}
	ticker := time.NewTicker(sweep)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			last := atomic.LoadInt64(&t.lastActivity)
			if time.Since(time.Unix(0, last)) > idle {
				t.shutdown("空闲超时，已自动断开")
				return
			}
		case <-t.done:
			return
		}
	}
}

// shutdown 幂等收尾：通知前端断开原因、关闭 WS 与 SSH、释放会话额度、写审计。
func (t *terminalSession) shutdown(reason string) {
	t.closeOnce.Do(func() {
		close(t.done)
		t.writeMu.Lock()
		payload, _ := json.Marshal(terminalMsg{Type: "closed", Reason: reason})
		_ = t.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
		_ = t.ws.WriteMessage(websocket.TextMessage, payload)
		_ = t.ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, reason))
		t.writeMu.Unlock()
		_ = t.ws.Close()
		if t.session != nil {
			_ = t.session.Close()
		}
		if t.client != nil {
			_ = t.client.Close()
		}
		t.app.termSessions.release(t.userID)

		elapsed := time.Since(t.startedAt).Truncate(time.Second)
		t.app.audit(t.ginCtx, "terminal.close", t.server, "ok", "",
			"会话时长 "+elapsed.String()+"，断开原因："+reason, t.otpVerified)
	})
}

// readPump WS → SSH：二进制帧写入 stdin，文本帧解析 resize。
func (t *terminalSession) readPump(stdin io.Writer) {
	defer t.shutdown("客户端连接已断开")
	t.ws.SetReadLimit(wsReadLimit)
	t.ws.SetReadDeadline(time.Now().Add(wsPongWait))
	t.ws.SetPongHandler(func(string) error {
		t.ws.SetReadDeadline(time.Now().Add(wsPongWait))
		return nil
	})
	for {
		mt, data, err := t.ws.ReadMessage()
		if err != nil {
			return
		}
		t.ws.SetReadDeadline(time.Now().Add(wsPongWait))
		t.touch()
		switch mt {
		case websocket.BinaryMessage:
			if _, err := stdin.Write(data); err != nil {
				t.shutdown("终端输入通道中断")
				return
			}
		case websocket.TextMessage:
			var msg terminalMsg
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			if msg.Type == "resize" && msg.Cols > 0 && msg.Rows > 0 {
				_ = t.session.WindowChange(int(msg.Rows), int(msg.Cols))
			}
		}
	}
}

// pumpOutput SSH stdout → WS：PTY 模式下 stderr 已由远端并入同一终端流。
func (t *terminalSession) pumpOutput() {
	defer t.shutdown("会话已结束")
	buf := make([]byte, 32<<10)
	for {
		n, err := t.stdout.Read(buf)
		if n > 0 {
			t.touch()
			t.writeMu.Lock()
			_ = t.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			werr := t.ws.WriteMessage(websocket.BinaryMessage, buf[:n])
			t.writeMu.Unlock()
			if werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// pingPump 周期 ping 维持代理链路上的长连接；pong 由 readPump 的 handler 处理。
func (t *terminalSession) pingPump() {
	ticker := time.NewTicker(wsPingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			t.writeMu.Lock()
			_ = t.ws.SetWriteDeadline(time.Now().Add(wsWriteWait))
			err := t.ws.WriteMessage(websocket.PingMessage, nil)
			t.writeMu.Unlock()
			if err != nil {
				return
			}
		case <-t.done:
			return
		}
	}
}

// terminalIdleTimeout 返回空闲超时配置（已由 config.Validate 保证 >0）。
func (a *App) terminalIdleTimeout() time.Duration {
	return time.Duration(a.Cfg.Remote.IdleTimeoutSeconds) * time.Second
}

// terminalWS GET /api/v1/servers/:id/terminal/ws?token=<JWT>[&otp=<code>]
// 浏览器 WebSocket 无法自定义 Authorization 头，query 传 token 是各运维面板的通行做法；
// 校验语义与 authRequired 完全一致（ParseToken → 用户存在 → TokenVersion → active）。
func (a *App) terminalWS(c *gin.Context) {
	// 校验顺序：认证 → 角色 → 服务器范围 → OTP → 功能开关 → 执行器模式 → 会话上限。
	// 认证类检查永远在前，避免向未登录方泄露功能配置状态。
	user, err := a.authenticateToken(c.Query("token"))
	if err != nil {
		var ae *authError
		if errors.As(err, &ae) {
			fail(c, ae.status, ae.code, ae.msg)
			return
		}
		fail(c, http.StatusUnauthorized, CodeTokenInvalid, "登录已失效，请重新登录")
		return
	}
	if user.Role != model.RoleAdmin && user.Role != model.RoleDeployer {
		forbidden(c, "当前角色无权使用浏览器终端")
		return
	}

	id, _ := strconv.Atoi(c.Param("id"))
	var srv model.Server
	if err := a.DB.First(&srv, id).Error; err != nil {
		notFound(c, "服务器不存在")
		return
	}
	if !checkServerScope(user, srv.ID) {
		forbidden(c, "无权访问该服务器")
		return
	}

	otpVerified := false
	if srv.Env == model.EnvProd {
		if pass, msg := a.verifyStepUpOTP(user, c.Query("otp")); !pass {
			fail(c, http.StatusUnauthorized, CodeOTPRequired, msg)
			return
		}
		otpVerified = true
	}

	if !a.Cfg.Remote.TerminalEnabled {
		fail(c, http.StatusForbidden, CodeForbidden, "终端功能已在配置中关闭（remote.terminal_enabled）")
		return
	}
	if a.SSH == nil {
		badRequest(c, "浏览器终端仅 SSH 部署模式可用，当前为本地沙箱模式")
		return
	}

	limit := a.Cfg.Remote.MaxSessionsPerUser
	if limit <= 0 {
		limit = 5
	}
	if !a.termSessions.acquire(user.ID, limit) {
		fail(c, http.StatusTooManyRequests, CodeBadRequest,
			"已达单用户终端会话上限（"+strconv.Itoa(limit)+"），请先关闭闲置会话")
		return
	}
	// 超限拒绝之后的所有失败路径都要释放额度；升级成功后改由 shutdown 释放。
	releaseOnFail := true
	defer func() {
		if releaseOnFail {
			a.termSessions.release(user.ID)
		}
	}()

	// CheckOrigin 在 Upgrader 内执行；升级失败时 gorilla 已写出 4xx，这里只返回。
	upgrader := websocket.Upgrader{
		ReadBufferSize:  4 << 10,
		WriteBufferSize: 4 << 10,
		CheckOrigin: func(r *http.Request) bool {
			return wsOriginAllowed(r.Header.Get("Origin"), a.Cfg.Server.AllowedOrigins, a.Cfg.Server.Mode == "debug")
		},
	}
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	releaseOnFail = false

	// http.Server 的 WriteTimeout 会在连接上留下 deadline，劫持后不清掉，
	// 长会话必然在超时点被内核掐断；探针实测见 docs wiki 09。
	if nc := ws.NetConn(); nc != nil {
		_ = nc.SetDeadline(time.Time{})
	}

	ts := &terminalSession{
		app:         a,
		// 会话收尾（shutdown 写审计）可能在 handler 返回后由读/写泵 goroutine 触发，
		// gin.Context 届时已被回收，必须持有副本保证存活。
		ginCtx:      c.Copy(),
		userID:      user.ID,
		server:      srv.Name,
		startedAt:   time.Now(),
		otpVerified: otpVerified,
		ws:          ws,
		done:        make(chan struct{}),
	}

	client, err := a.SSH.DialSSH(srv)
	if err != nil {
		ts.shutdown("SSH 连接失败：" + err.Error())
		return
	}
	ts.client = client

	session, err := client.NewSession()
	if err != nil {
		ts.shutdown("SSH 会话建立失败：" + err.Error())
		return
	}
	ts.session = session

	stdin, err := session.StdinPipe()
	if err != nil {
		ts.shutdown("打开终端输入失败：" + err.Error())
		return
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		ts.shutdown("打开终端输出失败：" + err.Error())
		return
	}
	ts.stdout = stdout

	// 前端连上后立即发 resize，这里以常规初始尺寸请求 PTY。
	modes := ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 14400, ssh.TTY_OP_OSPEED: 14400}
	if err := session.RequestPty("xterm-256color", 24, 80, modes); err != nil {
		ts.shutdown("申请伪终端失败：" + err.Error())
		return
	}
	if err := session.Shell(); err != nil {
		ts.shutdown("启动 Shell 失败：" + err.Error())
		return
	}
	a.audit(c, "terminal.open", srv.Name, "ok", "",
		"浏览器终端会话建立（"+user.Username+"）", otpVerified)

	// 空闲看门狗：touch() 在两个方向的数据帧上不断刷新最后活动时间。
	atomic.StoreInt64(&ts.lastActivity, time.Now().UnixNano())
	go ts.idleSweeper(a.terminalIdleTimeout())

	go ts.pingPump()
	go ts.readPump(stdin)
	ts.pumpOutput()
}

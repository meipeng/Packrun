package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/packrun/packrun/internal/config"
	"github.com/packrun/packrun/internal/deploy"
	"github.com/packrun/packrun/internal/model"
)

// mustOpenProbeDB 探针专用内存库（与 newAuthTestEnv 同构，但由探针自管生命周期）。
func mustOpenProbeDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("打开内存数据库失败: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("获取底层连接失败: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	return db
}

// mustCreateProbeServer 建一条指向探针 sshd 的服务器记录。
func mustCreateProbeServer(t *testing.T, db *gorm.DB, addr string) *model.Server {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("解析探针地址失败: %v", err)
	}
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)
	srv := model.Server{
		Name: "probe-sshd", Env: model.EnvDev, Host: host, Port: port,
		Username: "probe", AuthType: "key",
		CredentialRef: "env:PACKRUN_PROBE_SSH_KEY", Status: "unknown",
	}
	if err := db.Create(&srv).Error; err != nil {
		t.Fatalf("创建服务器失败: %v", err)
	}
	return &srv
}

// 浏览器终端 WriteTimeout 探针（probe-first）：http.Server 的 WriteTimeout 会在
// 连接上留下写 deadline，WS 劫持后若不显式 SetDeadline(time.Time{}) 清掉，
// 长会话必然在超时点被内核掐断。代码走读无法证明，只有真实会话跨过超时点才算数。
//
// 本测试用 20s 的 WriteTimeout（生产为 15min，机制与数值无关——清理是无条件 SetDeadline(0)），
// 将验证压缩到 40s：会话跨过 20s 超时点仍存活且可交互，即证明 deadline 已被清除。
//
// 运行条件：探针 SSH 服务端（见 docs wiki 09）已在 127.0.0.1:2222，
// 设置环境变量 PACKRUN_PROBE_SSHD_ADDR=127.0.0.1:2222 启用，否则跳过。
func TestTerminalSurvivesServerWriteTimeout(t *testing.T) {
	addr := os.Getenv("PACKRUN_PROBE_SSHD_ADDR")
	if addr == "" {
		t.Skip("未设置 PACKRUN_PROBE_SSHD_ADDR，跳过真实 SSH 终端超时探针")
	}

	// 探针 sshd 接受任意公钥：现场生成一把可用私钥供凭据解析
	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成探针密钥失败: %v", err)
	}
	signer, err := ssh.MarshalPrivateKey(privKey, "packrun-probe")
	if err != nil {
		t.Fatalf("编码探针密钥失败: %v", err)
	}
	t.Setenv("PACKRUN_PROBE_SSH_KEY", string(pem.EncodeToMemory(signer)))

	gin.SetMode(gin.TestMode)
	db := mustOpenProbeDB(t)
	t.Cleanup(func() { sqlDB, _ := db.DB(); _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.User{}, &model.AuditLog{}, &model.Server{}); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	cfg := &config.Config{
		Server: config.ServerConfig{
			Addr:           "127.0.0.1:0",
			Mode:           "debug",
			BasePath:       "/packrun",
			AllowedOrigins: []string{"http://localhost:5173"},
			TrustedProxies: []string{"127.0.0.1/32"},
		},
		Auth: config.AuthConfig{
			JWTSecret:      "packrun-test-secret-0123456789abcdef",
			TokenTTLMinute: 60,
			OTPIssuer:      "Packrun",
			OTPPeriod:      30,
			OTPSkew:        1,
		},
		Deploy: config.DeployConfig{Mode: "ssh", MaxConcurrent: 3, MaxPendingPerUser: 10},
		Remote: config.RemoteConfig{
			TerminalEnabled:    true,
			IdleTimeoutSeconds: 3600, // 本探针只看 WriteTimeout，把空闲断开调到一小时外
			MaxSessionsPerUser: 5,
			UploadMaxMB:        10,
		},
	}

	// 真实 SSHDeployer：debug 探针允许跳过指纹（生产禁止 PACKRUN_SSH_INSECURE）
	executor := &deploy.SSHDeployer{Insecure: true}
	app := NewApp(cfg, db, executor)

	admin := mustCreateRoleUser(t, db, "probe-admin", model.RoleAdmin, "*", "active")
	token := mustToken(t, app, admin)
	srv := mustCreateProbeServer(t, db, addr)

	// 真实 http.Server：WriteTimeout=20s（模拟生产 15min 的最坏行为，机制相同）
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	httpSrv := &http.Server{
		// 与生产一致：子路径包装后再挂 WS，同时验证 base-path 与 WS 劫持的兼容性
		Handler:           WithBasePath(NewRouter(app), cfg.Server.BasePath),
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       120 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	// 连接终端
	wsURL := fmt.Sprintf("ws://%s/packrun/api/v1/servers/%d/terminal/ws?token=%s", ln.Addr().String(), srv.ID, token)
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	ws, resp, err := dialer.Dial(wsURL, nil)
	if err != nil {
		body := ""
		if resp != nil {
			buf := make([]byte, 4096)
			n, _ := resp.Body.Read(buf)
			body = string(buf[:n])
		}
		t.Fatalf("WS 连接失败: %v %s", err, body)
	}
	defer ws.Close()
	ws.SetPingHandler(func(s string) error { return ws.WriteMessage(websocket.PongMessage, []byte(s)) })

	// 后台读泵：收集输出与 closed 帧
	output := make(chan string, 256)
	closed := make(chan string, 1)
	go func() {
		for {
			mt, data, err := ws.ReadMessage()
			if err != nil {
				closed <- err.Error()
				return
			}
			if mt == websocket.TextMessage {
				var m struct {
					Type   string `json:"type"`
					Reason string `json:"reason"`
				}
				if json.Unmarshal(data, &m) == nil && m.Type == "closed" {
					closed <- m.Reason
				}
			} else {
				output <- string(data)
			}
		}
	}()

	// 每 5s 发一条独立标记命令，跨过 20s WriteTimeout 后仍应拿到正确回显。
	// 45s 内第 5 轮（t=25s）起全部处于「无清理必断」的区间。
	type markerAt struct {
		name string
		late bool // 是否在 20s WriteTimeout 点之后发送
	}
	start := time.Now()
	var markers []markerAt
	var got strings.Builder
	deadline := start.Add(45 * time.Second)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	seq := 0
	for {
		select {
		case <-tick.C:
			seq++
			name := fmt.Sprintf("wt-probe-%d", seq)
			late := time.Since(start) >= 20*time.Second
			markers = append(markers, markerAt{name: name, late: late})
			_ = ws.WriteMessage(websocket.BinaryMessage, []byte("echo "+name+"\n"))
		case chunk := <-output:
			got.WriteString(chunk)
		case reason := <-closed:
			t.Fatalf("会话在探针期间被断开（若发生在 WriteTimeout 点即 deadline 未清理）：%s", reason)
		case <-time.After(400 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			break
		}
	}
	// 截止时刻发出的命令回显可能仍在路上，给 2s 排水窗口再统计
	drainDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(drainDeadline) {
		select {
		case chunk := <-output:
			got.WriteString(chunk)
		case <-time.After(200 * time.Millisecond):
		}
	}
	// 只统计「超时点之后发送」的标记：它们必须全部回显，否则 deadline 未被清理
	total, seen := 0, 0
	for _, m := range markers {
		if !m.late {
			continue
		}
		total++
		if strings.Contains(got.String(), m.name) {
			seen++
		}
	}
	if total == 0 || seen < total {
		t.Fatalf("跨过 WriteTimeout(20s) 后的命令回显不全（seen=%d/%d），deadline 可能未被清理；输出尾部=%q",
			seen, total, tailOf(got.String(), 300))
	}
}

func tailOf(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

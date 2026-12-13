package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/packrun/packrun/internal/deploy"
	"github.com/packrun/packrun/internal/model"
)

func TestLocalSSHKeyScanRequiresAdmin(t *testing.T) {
	app, router, db := newAuthTestEnv(t)

	home := t.TempDir()
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("创建 .ssh 失败: %v", err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "test")
	if err != nil {
		t.Fatalf("序列化私钥失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("写入测试私钥失败: %v", err)
	}

	admin := mustCreateRoleUser(t, db, "admin", model.RoleAdmin, "*", "active")
	deployer := mustCreateRoleUser(t, db, "dep", model.RoleDeployer, "*", "active")

	// 非管理员不可扫描中控机密钥目录。
	rec, _ := doJSON(t, router, http.MethodGet, "/api/v1/local-ssh-keys", nil, mustToken(t, app, deployer))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("非管理员状态码 = %d，期望 403，响应 = %s", rec.Code, rec.Body.String())
	}

	// 管理员可拿到候选元数据，且响应不含私钥内容。
	rec, resp := doJSON(t, router, http.MethodGet, "/api/v1/local-ssh-keys", nil, mustToken(t, app, admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("管理员状态码 = %d，期望 200，响应 = %s", rec.Code, rec.Body.String())
	}
	var data deploy.LocalSSHKeyScan
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("解析扫描结果失败: %v", err)
	}
	if data.Dir != sshDir {
		t.Fatalf("扫描目录 = %q，期望 %q", data.Dir, sshDir)
	}
	if len(data.Keys) != 1 || !data.Keys[0].Usable {
		t.Fatalf("候选 = %+v，期望 1 个可用私钥", data.Keys)
	}
	if data.Keys[0].Ref != "file:~/.ssh/id_ed25519" {
		t.Fatalf("引用 = %q，期望 file:~/.ssh/id_ed25519", data.Keys[0].Ref)
	}
	if strings.Contains(rec.Body.String(), "PRIVATE KEY") {
		t.Fatalf("响应不应包含私钥内容: %s", rec.Body.String())
	}
}

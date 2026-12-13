package deploy

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// writeTestKey 在指定路径写入一个 OpenSSH 私钥 PEM。
func writeTestKey(t *testing.T, path string, block *pem.Block) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("写入测试私钥失败: %v", err)
	}
}

func TestScanLocalSSHKeys(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("创建 .ssh 失败: %v", err)
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成 ed25519 密钥失败: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "test")
	if err != nil {
		t.Fatalf("序列化私钥失败: %v", err)
	}
	writeTestKey(t, filepath.Join(sshDir, "id_ed25519"), block)

	_, encPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成加密密钥失败: %v", err)
	}
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(encPriv, "test", []byte("secret"))
	if err != nil {
		t.Fatalf("序列化加密私钥失败: %v", err)
	}
	writeTestKey(t, filepath.Join(sshDir, "id_encrypted"), encBlock)

	// 应被跳过的文件：公钥、known_hosts、配置、非密钥文本。
	for name, content := range map[string]string{
		"id_ed25519.pub": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample",
		"known_hosts":    "github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample",
		"config":         "Host *\n  User deploy\n",
		"notes.txt":      "not a private key",
	} {
		if err := os.WriteFile(filepath.Join(sshDir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("写入 %s 失败: %v", name, err)
		}
	}

	result, err := ScanLocalSSHKeys()
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if result.Dir != sshDir {
		t.Fatalf("扫描目录 = %q，期望 %q", result.Dir, sshDir)
	}
	if len(result.Keys) != 2 {
		t.Fatalf("候选数量 = %d，期望 2（1 可用 + 1 加密），实际 %+v", len(result.Keys), result.Keys)
	}

	first := result.Keys[0]
	if !first.Usable {
		t.Fatalf("首个候选应可用: %+v", first)
	}
	if first.Ref != "file:~/.ssh/id_ed25519" {
		t.Fatalf("引用 = %q，期望 file:~/.ssh/id_ed25519", first.Ref)
	}
	if first.Path != filepath.Join(sshDir, "id_ed25519") {
		t.Fatalf("路径 = %q", first.Path)
	}
	if first.KeyType != "ssh-ed25519" {
		t.Fatalf("密钥算法 = %q，期望 ssh-ed25519", first.KeyType)
	}
	if !strings.HasPrefix(first.Fingerprint, "SHA256:") {
		t.Fatalf("指纹 = %q，期望 SHA256: 前缀", first.Fingerprint)
	}

	second := result.Keys[1]
	if second.Usable {
		t.Fatalf("加密私钥应不可用: %+v", second)
	}
	if second.Reason == "" {
		t.Fatalf("加密私钥应给出不可用原因")
	}
}

func TestScanLocalSSHKeysMissingDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	result, err := ScanLocalSSHKeys()
	if err != nil {
		t.Fatalf("~/.ssh 不存在时不应报错: %v", err)
	}
	if len(result.Keys) != 0 {
		t.Fatalf("~/.ssh 不存在时应返回空列表，实际 %+v", result.Keys)
	}
	if result.Dir != filepath.Join(home, ".ssh") {
		t.Fatalf("扫描目录 = %q，期望 %q", result.Dir, filepath.Join(home, ".ssh"))
	}
}

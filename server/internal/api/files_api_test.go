package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/packrun/packrun/internal/model"
)

// fakeSFTP 内存版 sftpClient：记录操作调用，覆盖 handler 的鉴权/审计/错误映射测试。
type fakeSFTP struct {
	entries    map[string][]os.FileInfo
	written    map[string][]byte
	mkdirs     []string
	renames    [][2]string
	removed    []string
	readErr    map[string]error
	writeErr   map[string]error
	closeCount int
}

func newFakeSFTP() *fakeSFTP {
	return &fakeSFTP{
		entries:  map[string][]os.FileInfo{},
		written:  map[string][]byte{},
		readErr:  map[string]error{},
		writeErr: map[string]error{},
	}
}

func (f *fakeSFTP) ReadDir(p string) ([]os.FileInfo, error) {
	if err := f.readErr[p]; err != nil {
		return nil, err
	}
	return f.entries[p], nil
}

func (f *fakeSFTP) Stat(p string) (os.FileInfo, error) {
	if err := f.readErr[p]; err != nil {
		return nil, err
	}
	parent := parentDir(p)
	for _, info := range f.entries[parent] {
		if info.Name() == baseName(p) {
			return info, nil
		}
	}
	return nil, os.ErrNotExist
}

// parentDir 取路径的父目录（根目录的父目录仍是根）。
func parentDir(p string) string {
	idx := strings.LastIndexByte(p, '/')
	if idx <= 0 {
		return "/"
	}
	return p[:idx]
}

func (f *fakeSFTP) Mkdir(p string) error {
	f.mkdirs = append(f.mkdirs, p)
	return nil
}

func (f *fakeSFTP) Rename(oldname, newname string) error {
	f.renames = append(f.renames, [2]string{oldname, newname})
	return nil
}

func (f *fakeSFTP) Remove(path string) error {
	f.removed = append(f.removed, path)
	return nil
}

func (f *fakeSFTP) OpenReader(p string) (io.ReadCloser, error) {
	if err := f.readErr[p]; err != nil {
		return nil, err
	}
	if data, ok := f.written[p]; ok {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeSFTP) OpenWriter(p string) (io.WriteCloser, error) {
	if err := f.writeErr[p]; err != nil {
		return nil, err
	}
	w := &fakeSFTPWriter{fs: f, path: p}
	return w, nil
}

func (f *fakeSFTP) Close() error {
	f.closeCount++
	return nil
}

// baseName 取路径最后一段（测试内不引入 path 依赖冲突）。
func baseName(p string) string {
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

type fakeSFTPWriter struct {
	fs   *fakeSFTP
	path string
	buf  bytes.Buffer
}

func (w *fakeSFTPWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *fakeSFTPWriter) Close() error {
	w.fs.written[w.path] = append([]byte(nil), w.buf.Bytes()...)
	return nil
}

// fakeFileInfo 满足 os.FileInfo 的最小实现。
type fakeFileInfo struct {
	name  string
	size  int64
	mode  os.FileMode
	isDir bool
}

func (fi fakeFileInfo) Name() string       { return fi.name }
func (fi fakeFileInfo) Size() int64        { return fi.size }
func (fi fakeFileInfo) Mode() os.FileMode  { return fi.mode }
func (fi fakeFileInfo) ModTime() time.Time { return time.Unix(1700000000, 0) }
func (fi fakeFileInfo) IsDir() bool        { return fi.isDir }
func (fi fakeFileInfo) Sys() any           { return nil }

// injectFakeSFTP 把 fake 挂到 App 并打通 SSH 模式前置检查。
func injectFakeSFTP(t *testing.T, app *App, fake *fakeSFTP) {
	t.Helper()
	app.SSH = fakeSSHForTerminal()
	app.sftpDial = func(*model.Server) (sftpClient, func(), error) {
		return fake, func() { _ = fake.Close() }, nil
	}
}

func TestSanitizeRemotePathTable(t *testing.T) {
	cases := []struct {
		raw    string
		want   string
		hasErr bool
	}{
		{"", "/", false},
		{"/opt/app", "/opt/app", false},
		{"/opt//app/", "/opt/app", false},
		{"/opt/./app", "/opt/app", false},
		{"/opt/a/../app", "/opt/app", false},
		{"relative/path", "", true},        // 必须绝对
		{"a\x00b", "", true},               // 拒 NUL
		{"/opt/\x00", "", true},            // 拒 NUL
		{"/opt/../../etc", "/etc", false},  // Clean 后仍绝对，穿越被收敛到根（与 SSH 账号权限边界一致）
		{"//opt//app", "/opt/app", false},
	}
	for _, tc := range cases {
		got, err := sanitizeRemotePath(tc.raw)
		if tc.hasErr {
			if err == nil {
				t.Fatalf("sanitizeRemotePath(%q) 应报错，实际返回 %q", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("sanitizeRemotePath(%q) 报错: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("sanitizeRemotePath(%q) = %q，期望 %q", tc.raw, got, tc.want)
		}
	}
}

func TestListFilesRequiresDeployRole(t *testing.T) {
	_, _, env := newTerminalTestEnv(t)
	srv := env.mustServer(t, "fs-srv", model.EnvDev)
	auditor := env.mustUser(t, "fsaud", model.RoleAuditor, "*", "active")
	token := env.mustToken(t, auditor)

	resp, err := env.getWithToken(env.filesURL(srv.ID, "?path=/"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	// auditor 命中 requireRoles 拒绝；与终端一致不开放只读。
	assertRemoteFailure(t, resp, http.StatusForbidden, CodeForbidden)
}

func TestListFilesScopeRejected(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	inSrv := env.mustServer(t, "fs-in", model.EnvDev)
	outSrv := env.mustServer(t, "fs-out", model.EnvDev)
	dep := env.mustUser(t, "fsdep", model.RoleDeployer, strconv.Itoa(int(inSrv.ID)), "active")
	token := env.mustToken(t, dep)

	resp, err := env.getWithToken(env.filesURL(outSrv.ID, "?path=/"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusForbidden, CodeForbidden)
}

func TestListFilesMapsEntriesAndNotExist(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	srv := env.mustServer(t, "fs-list", model.EnvDev)
	admin := env.mustUser(t, "fsadm", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, admin)

	// 正常列表
	fake.entries["/opt/app"] = []os.FileInfo{
		fakeFileInfo{name: "logs", isDir: true, mode: 0o755 | os.ModeDir},
		fakeFileInfo{name: "app.jar", size: 1024, mode: 0o644},
	}
	resp, err := env.getWithToken(env.filesURL(srv.ID, "?path=/opt/app"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	var list struct {
		Code int `json:"code"`
		Data struct {
			Path    string `json:"path"`
			Entries []struct {
				Name  string `json:"name"`
				Size  int64  `json:"size"`
				IsDir bool   `json:"isDir"`
				Mode  string `json:"mode"`
			} `json:"entries"`
		} `json:"data"`
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("解析响应失败: %v，响应 = %s", err, body)
	}
	if list.Code != CodeOK || len(list.Data.Entries) != 2 || list.Data.Entries[0].Name != "logs" {
		t.Fatalf("列表响应不符: %s", body)
	}
	if list.Data.Path != "/opt/app" {
		t.Fatalf("返回路径 = %q，期望 /opt/app", list.Data.Path)
	}

	// 不存在路径 → 404
	fake.readErr["/opt/missing"] = os.ErrNotExist
	resp, err = env.getWithToken(env.filesURL(srv.ID, "?path=/opt/missing"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusNotFound, CodeBadRequest)
}

func TestDownloadFileStreamsAndAudits(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	srv := env.mustServer(t, "fs-dl", model.EnvDev)
	admin := env.mustUser(t, "fsdladm", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, admin)

	fake.written["/opt/app/app.jar"] = []byte("PACKRUN-FAKE-BYTES")
	fake.entries["/opt/app"] = []os.FileInfo{
		fakeFileInfo{name: "app.jar", size: int64(len("PACKRUN-FAKE-BYTES")), mode: 0o644},
	}

	resp, err := env.getWithToken(env.filesURL(srv.ID, "/download?path=/opt/app/app.jar"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(data) != "PACKRUN-FAKE-BYTES" {
		t.Fatalf("下载内容不符: status=%d body=%q", resp.StatusCode, data)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("Content-Disposition 缺少 attachment: %q", cd)
	}
	var log model.AuditLog
	if err := env.db.Where("action = ?", "file.download").Order("id DESC").First(&log).Error; err != nil {
		t.Fatalf("未找到下载审计: %v", err)
	}
	if log.Result != "ok" || !strings.Contains(log.Target, "app.jar") {
		t.Fatalf("下载审计不符: %+v", log)
	}
}

func TestReadFileReturnsContentAndRejectsNonText(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	srv := env.mustServer(t, "fs-read", model.EnvDev)
	admin := env.mustUser(t, "fsread", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, admin)

	conf := "server {\n  listen 80;\n}\n"
	fake.written["/opt/nginx/nginx.conf"] = []byte(conf)
	fake.written["/opt/nginx/logo.png"] = []byte{0x89, 'P', 'N', 'G', 0x00}
	fake.entries["/opt/nginx"] = []os.FileInfo{
		fakeFileInfo{name: "nginx.conf", size: int64(len(conf)), mode: 0o644},
		fakeFileInfo{name: "logo.png", size: 5, mode: 0o644},
		fakeFileInfo{name: "logs", isDir: true, mode: 0o755 | os.ModeDir},
		fakeFileInfo{name: "huge.conf", size: fileEditMaxBytes + 1, mode: 0o644},
	}

	// 正常读取文本文件
	resp, err := env.getWithToken(env.filesURL(srv.ID, "/read?path=/opt/nginx/nginx.conf"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	var readResp struct {
		Code int `json:"code"`
		Data struct {
			Path    string `json:"path"`
			Content string `json:"content"`
			Size    int    `json:"size"`
		} `json:"data"`
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := json.Unmarshal(body, &readResp); err != nil {
		t.Fatalf("解析响应失败: %v，响应 = %s", err, body)
	}
	if readResp.Code != CodeOK || readResp.Data.Content != conf || readResp.Data.Size != len(conf) {
		t.Fatalf("读取响应不符: %s", body)
	}
	var log model.AuditLog
	if err := env.db.Where("action = ?", "file.read").Order("id DESC").First(&log).Error; err != nil {
		t.Fatalf("未找到读取审计: %v", err)
	}
	if log.Result != "ok" || !strings.Contains(log.Target, "nginx.conf") {
		t.Fatalf("读取审计不符: %+v", log)
	}

	// 二进制文件（含 NUL 字节）→ 400
	resp, err = env.getWithToken(env.filesURL(srv.ID, "/read?path=/opt/nginx/logo.png"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusBadRequest, CodeBadRequest)
	resp.Body.Close()

	// 目录 → 400
	resp, err = env.getWithToken(env.filesURL(srv.ID, "/read?path=/opt/nginx/logs"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusBadRequest, CodeBadRequest)
	resp.Body.Close()

	// 超过在线编辑上限 → 413
	resp, err = env.getWithToken(env.filesURL(srv.ID, "/read?path=/opt/nginx/huge.conf"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusRequestEntityTooLarge, CodeBadRequest)
	resp.Body.Close()
}

func TestWriteFileSavesContentAndRequiresProdOTP(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	srv := env.mustServer(t, "fs-edit", model.EnvDev)
	admin := env.mustUser(t, "fsedit", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, admin)

	base := fmt.Sprintf("%s/api/v1/servers/%d/files", env.server.URL, srv.ID)

	// dev 环境直接保存并审计
	resp, err := postJSON(base+"/write", token, map[string]any{
		"path": "/opt/nginx/nginx.conf", "content": "worker_processes 2;\n",
	})
	if err != nil {
		t.Fatalf("write 失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("write 状态码 = %d，响应 = %s", resp.StatusCode, readRemoteBody(resp))
	}
	resp.Body.Close()
	if got := string(fake.written["/opt/nginx/nginx.conf"]); got != "worker_processes 2;\n" {
		t.Fatalf("SFTP 写入内容不符: %q", got)
	}
	var log model.AuditLog
	if err := env.db.Where("action = ?", "file.edit").Order("id DESC").First(&log).Error; err != nil {
		t.Fatalf("未找到编辑审计: %v", err)
	}
	if log.Result != "ok" || !strings.Contains(log.Target, "nginx.conf") {
		t.Fatalf("编辑审计不符: %+v", log)
	}

	// 超过上限 → 413，不写入
	oversize := strings.Repeat("A", fileEditMaxBytes+1)
	resp, err = postJSON(base+"/write", token, map[string]any{
		"path": "/opt/nginx/huge.conf", "content": oversize,
	})
	if err != nil {
		t.Fatalf("write 超限失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusRequestEntityTooLarge, CodeBadRequest)
	resp.Body.Close()
	if _, ok := fake.written["/opt/nginx/huge.conf"]; ok {
		t.Fatalf("超限内容不应写入 SFTP")
	}

	// prod 环境缺 OTP → 1428，不写入
	prodSrv := env.mustServer(t, "fs-edit-prod", model.EnvProd)
	resp, err = postJSON(fmt.Sprintf("%s/api/v1/servers/%d/files/write", env.server.URL, prodSrv.ID),
		token, map[string]any{"path": "/opt/nginx/prod.conf", "content": "x"})
	if err != nil {
		t.Fatalf("write prod 失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusUnauthorized, CodeOTPRequired)
	resp.Body.Close()
	if _, ok := fake.written["/opt/nginx/prod.conf"]; ok {
		t.Fatalf("OTP 校验失败后不应写入 SFTP")
	}
}

func TestUploadWriteRequiresProdOTP(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	srv := env.mustServer(t, "fs-prod", model.EnvProd)
	admin := env.mustUser(t, "fsotp", model.RoleAdmin, "*", "active")
	if err := env.db.Model(&model.User{}).Where("id = ?", admin.ID).
		Update("otp_enabled", true).Update("otp_secret", mustOTPSecret(t)).Error; err != nil {
		t.Fatalf("绑定 OTP 失败: %v", err)
	}
	token := env.mustToken(t, admin)

	// mkdir：生产环境缺 OTP → 1428
	resp, err := postJSON(env.server.URL+fmt.Sprintf("/api/v1/servers/%d/files/mkdir", srv.ID),
		token, map[string]any{"path": "/opt/newdir"})
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusUnauthorized, CodeOTPRequired)
	resp.Body.Close()
	if len(fake.mkdirs) != 0 {
		t.Fatalf("OTP 校验失败后不应执行 Mkdir")
	}
}

func TestUploadFileStoresContent(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	srv := env.mustServer(t, "fs-up", model.EnvDev)
	admin := env.mustUser(t, "fsup", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, admin)

	// multipart 上传
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("path", "/opt/app/payload.bin")
	part, _ := mw.CreateFormFile("file", "payload.bin")
	_, _ = part.Write([]byte("upload-content"))
	_ = mw.Close()

	req, _ := http.NewRequest(http.MethodPost,
		fmt.Sprintf("%s/api/v1/servers/%d/files/upload", env.server.URL, srv.ID), &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("上传状态码 = %d，响应 = %s", resp.StatusCode, readRemoteBody(resp))
	}
	if got := string(fake.written["/opt/app/payload.bin"]); got != "upload-content" {
		t.Fatalf("SFTP 写入内容不符: %q", got)
	}
	var log model.AuditLog
	if err := env.db.Where("action = ?", "file.upload").Order("id DESC").First(&log).Error; err != nil {
		t.Fatalf("未找到上传审计: %v", err)
	}
	if log.Result != "ok" {
		t.Fatalf("上传审计不符: %+v", log)
	}
}

func TestUploadRejectsOversize(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	srv := env.mustServer(t, "fs-big", model.EnvDev)
	admin := env.mustUser(t, "fsbig", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, admin)

	// UploadMaxMB = 1，构造 ContentLength 超限的大请求体声明（不需要真实 1MB 内容：
	// 服务端按 Content-Length 先拒）。
	big := bytes.Repeat([]byte("A"), 2<<20)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("path", "/opt/app/big.bin")
	part, _ := mw.CreateFormFile("file", "big.bin")
	_, _ = part.Write(big)
	_ = mw.Close()

	req, _ := http.NewRequest(http.MethodPost,
		fmt.Sprintf("%s/api/v1/servers/%d/files/upload", env.server.URL, srv.ID), &buf)
	req.ContentLength = int64(buf.Len())
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	assertRemoteFailure(t, resp, http.StatusRequestEntityTooLarge, CodeBadRequest)
	if len(fake.written) != 0 {
		t.Fatalf("超限上传不应写入 SFTP")
	}
}

func TestMkdirRenameDeleteAudit(t *testing.T) {
	app, _, env := newTerminalTestEnv(t)
	fake := newFakeSFTP()
	injectFakeSFTP(t, app, fake)
	srv := env.mustServer(t, "fs-op", model.EnvDev)
	admin := env.mustUser(t, "fsop", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, admin)

	base := fmt.Sprintf("%s/api/v1/servers/%d/files", env.server.URL, srv.ID)

	// mkdir
	resp, err := postJSON(base+"/mkdir", token, map[string]any{"path": "/opt/app/newdir"})
	if err != nil {
		t.Fatalf("mkdir 失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mkdir 状态码 = %d，响应 = %s", resp.StatusCode, readRemoteBody(resp))
	}
	if len(fake.mkdirs) != 1 || fake.mkdirs[0] != "/opt/app/newdir" {
		t.Fatalf("Mkdir 调用不符: %v", fake.mkdirs)
	}
	resp.Body.Close()

	// rename
	resp, err = postJSON(base+"/rename", token, map[string]any{"from": "/opt/app/a.txt", "to": "/opt/app/b.txt"})
	if err != nil {
		t.Fatalf("rename 失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename 状态码 = %d，响应 = %s", resp.StatusCode, readRemoteBody(resp))
	}
	if len(fake.renames) != 1 || fake.renames[0][0] != "/opt/app/a.txt" || fake.renames[0][1] != "/opt/app/b.txt" {
		t.Fatalf("Rename 调用不符: %v", fake.renames)
	}
	resp.Body.Close()

	// delete（单文件）
	resp, err = postJSON(base+"/delete", token, map[string]any{"path": "/opt/app/b.txt"})
	if err != nil {
		t.Fatalf("delete 失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete 状态码 = %d，响应 = %s", resp.StatusCode, readRemoteBody(resp))
	}
	if len(fake.removed) != 1 || fake.removed[0] != "/opt/app/b.txt" {
		t.Fatalf("Remove 调用不符: %v", fake.removed)
	}
	resp.Body.Close()

	// delete 根目录必须拒绝
	resp, err = postJSON(base+"/delete", token, map[string]any{"path": "/", "recursive": true})
	if err != nil {
		t.Fatalf("delete / 失败: %v", err)
	}
	assertRemoteFailure(t, resp, http.StatusBadRequest, CodeBadRequest)
	resp.Body.Close()

	// 审计逐项核对
	for _, action := range []string{"file.mkdir", "file.rename", "file.delete"} {
		var log model.AuditLog
		if err := env.db.Where("action = ?", action).Order("id DESC").First(&log).Error; err != nil {
			t.Fatalf("未找到 %s 审计: %v", action, err)
		}
		if log.Result != "ok" {
			t.Fatalf("%s 审计结果不符: %+v", action, log)
		}
	}
}

func TestLocalModeFilesRejected(t *testing.T) {
	// newTerminalTestEnv 的 App.SSH 为 nil（stubDeployer），即 local 沙箱模式
	_, _, env := newTerminalTestEnv(t)
	srv := env.mustServer(t, "fs-local", model.EnvDev)
	admin := env.mustUser(t, "fsloc", model.RoleAdmin, "*", "active")
	token := env.mustToken(t, admin)

	resp, err := env.getWithToken(env.filesURL(srv.ID, "?path=/"), token)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	respBody := assertRemoteFailure(t, resp, http.StatusBadRequest, CodeBadRequest)
	defer resp.Body.Close()
	if !strings.Contains(respBody, "仅 SSH 部署模式可用") {
		t.Fatalf("local 模式提示文案缺失: %s", respBody)
	}
}

func TestSftpRemoveAllRecursive(t *testing.T) {
	// 递归删除：ReadDir 深度优先 + 逐层 Remove（fake 全部成功）
	fake := newFakeSFTP()
	fake.entries["/opt"] = []os.FileInfo{
		fakeFileInfo{name: "dir", isDir: true, mode: os.ModeDir},
	}
	fake.entries["/opt/dir"] = []os.FileInfo{
		fakeFileInfo{name: "sub", isDir: true, mode: os.ModeDir},
		fakeFileInfo{name: "f.txt", mode: 0o644},
	}
	fake.entries["/opt/dir/sub"] = []os.FileInfo{
		fakeFileInfo{name: "g.txt", mode: 0o644},
	}
	if err := sftpRemoveAll(fake, "/opt/dir"); err != nil {
		t.Fatalf("递归删除失败: %v", err)
	}
	removed := map[string]bool{}
	for _, p := range fake.removed {
		removed[p] = true
	}
	for _, want := range []string{"/opt/dir/sub/g.txt", "/opt/dir/sub", "/opt/dir/f.txt", "/opt/dir"} {
		if !removed[want] {
			t.Fatalf("递归删除缺少 %s，已删: %v", want, fake.removed)
		}
	}
}

func TestIsUploadRequestExemptsSFTPUpload(t *testing.T) {
	// SFTP 上传路径豁免 1MiB bodyLimit；其他 POST 不豁免
	c := pathOnlyContext(http.MethodPost, "/api/v1/servers/3/files/upload")
	if !isUploadRequest(c) {
		t.Fatalf("SFTP 上传应豁免 bodyLimit")
	}
	c = pathOnlyContext(http.MethodPost, "/api/v1/servers/3/files/mkdir")
	if isUploadRequest(c) {
		t.Fatalf("非上传接口不应豁免 bodyLimit")
	}
	c = pathOnlyContext(http.MethodPost, "/api/v1/packages")
	if !isUploadRequest(c) {
		t.Fatalf("包上传应豁免 bodyLimit")
	}
}

// pathOnlyContext 构造仅带方法与路径的 gin 上下文（isUploadRequest 只看这两个字段）。
func pathOnlyContext(method, path string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(method, path, nil)
	return c
}

// postJSON 以 JSON 体 + Bearer 令牌发起 POST。
func postJSON(url, token string, payload map[string]any) (*http.Response, error) {
	data, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultClient.Do(req)
}

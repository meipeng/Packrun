package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/packrun/packrun/internal/model"
)

func decodeRespData(t *testing.T, resp apiResp, out any) {
	t.Helper()
	if err := json.Unmarshal(resp.Data, out); err != nil {
		t.Fatalf("解析响应数据失败: %v（原始数据 %s）", err, string(resp.Data))
	}
}

func doUploadJSON(t *testing.T, r http.Handler, method, path string, payload any, bearer, uploadToken string) (*httptest.ResponseRecorder, apiResp) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("序列化请求失败: %v", err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if uploadToken != "" {
		req.Header.Set("X-Upload-Token", uploadToken)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var resp apiResp
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w, resp
}

func doChunkPut(t *testing.T, r http.Handler, uploadID string, idx int, data []byte, bearer string) (*httptest.ResponseRecorder, apiResp) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut,
		fmt.Sprintf("/api/v1/packages/uploads/%s/chunks/%d", uploadID, idx), bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	var resp apiResp
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w, resp
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// 分片上传全流程：初始化 -> 上传一部分 -> 重新初始化续传 -> 上传剩余 -> 合并 -> 重试完成接口。
func TestChunkedUploadResumeAndComplete(t *testing.T) {
	app, router, db := newSecurityTestEnv(t)
	alice := mustCreateRoleUser(t, db, "alice", model.RoleDeployer, "*", "active")
	bearer := mustToken(t, app, alice)

	content := makeStoredZip(t, "big.bin", uploadChunkSize+4096)
	sum := sha256Hex(content)
	token := "chunk-resume-0001"

	initPayload := map[string]any{"name": "app.zip", "size": len(content), "sha256": sum}
	rec, resp := doUploadJSON(t, router, http.MethodPost, "/api/v1/packages/uploads", initPayload, bearer, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("初始化分片上传失败: %d / %s", rec.Code, resp.Message)
	}
	var init uploadInitResponse
	decodeRespData(t, resp, &init)
	if init.UploadID == "" || init.ChunkSize != uploadChunkSize || init.TotalChunks != 2 || len(init.Received) != 0 {
		t.Fatalf("初始化响应不符: %+v", init)
	}

	// 只上传第一片，模拟中途断网。
	first := content[:init.ChunkSize]
	if rec, resp := doChunkPut(t, router, init.UploadID, 0, first, bearer); rec.Code != http.StatusOK {
		t.Fatalf("上传第一片失败: %d / %s", rec.Code, resp.Message)
	}

	// 重新初始化：同一令牌应恢复同一会话，并返回已完成的分片。
	rec, resp = doUploadJSON(t, router, http.MethodPost, "/api/v1/packages/uploads", initPayload, bearer, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("恢复上传会话失败: %d / %s", rec.Code, resp.Message)
	}
	var resumed uploadInitResponse
	decodeRespData(t, resp, &resumed)
	if resumed.UploadID != init.UploadID {
		t.Fatalf("续传应使用同一会话，期望 %s，实际 %s", init.UploadID, resumed.UploadID)
	}
	if len(resumed.Received) != 1 || resumed.Received[0] != 0 {
		t.Fatalf("续传应返回已上传分片 [0]，实际 %v", resumed.Received)
	}

	// 重复上传同一分片是幂等的。
	if rec, resp := doChunkPut(t, router, init.UploadID, 0, first, bearer); rec.Code != http.StatusOK {
		t.Fatalf("重复上传分片应成功: %d / %s", rec.Code, resp.Message)
	}
	// 上传剩余分片。
	if rec, resp := doChunkPut(t, router, init.UploadID, 1, content[init.ChunkSize:], bearer); rec.Code != http.StatusOK {
		t.Fatalf("上传第二片失败: %d / %s", rec.Code, resp.Message)
	}

	rec, resp = doUploadJSON(t, router, http.MethodPost,
		"/api/v1/packages/uploads/"+init.UploadID+"/complete", map[string]string{"sha256": sum}, bearer, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("合并分片失败: %d / %s", rec.Code, resp.Message)
	}
	pkg := packageFromResp(t, resp)
	if pkg.Name != "app.zip" || pkg.Size != int64(len(content)) || pkg.SHA256 != sum || pkg.Kind != "zip" {
		t.Fatalf("包记录不符: %+v", pkg)
	}

	var stored model.Package
	if err := db.First(&stored, pkg.ID).Error; err != nil {
		t.Fatalf("查询包记录失败: %v", err)
	}
	if stored.StorageKey == "" {
		t.Fatalf("包记录缺少存储键")
	}
	got, err := os.ReadFile(filepath.Join(app.Cfg.Storage.PackageDir, stored.StorageKey))
	if err != nil {
		t.Fatalf("读取落盘包失败: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("落盘内容与上传内容不一致")
	}

	// 完成接口重试应返回同一记录（会话保留完成标记）。
	rec, resp = doUploadJSON(t, router, http.MethodPost,
		"/api/v1/packages/uploads/"+init.UploadID+"/complete", map[string]string{"sha256": sum}, bearer, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("完成接口幂等重试失败: %d / %s", rec.Code, resp.Message)
	}
	if retry := packageFromResp(t, resp); retry.ID != pkg.ID {
		t.Fatalf("完成重试应返回原记录 ID=%d，实际 %d", pkg.ID, retry.ID)
	}

	var count int64
	db.Model(&model.Package{}).Count(&count)
	if count != 1 {
		t.Fatalf("分片上传应只登记 1 条记录，实际 %d 条", count)
	}
}

// 分片大小不符、提前完成都应被拒绝，且不能登记包记录。
func TestChunkedUploadRejectsWrongChunkAndIncomplete(t *testing.T) {
	app, router, db := newSecurityTestEnv(t)
	alice := mustCreateRoleUser(t, db, "alice", model.RoleDeployer, "*", "active")
	bearer := mustToken(t, app, alice)

	content := makeStoredZip(t, "a.txt", 2048)
	sum := sha256Hex(content)
	token := "chunk-bad-0001"

	rec, resp := doUploadJSON(t, router, http.MethodPost, "/api/v1/packages/uploads",
		map[string]any{"name": "app.zip", "size": len(content), "sha256": sum}, bearer, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("初始化失败: %d / %s", rec.Code, resp.Message)
	}
	var init uploadInitResponse
	decodeRespData(t, resp, &init)

	// 少传字节。
	rec, resp = doChunkPut(t, router, init.UploadID, 0, content[:len(content)/2], bearer)
	if rec.Code != http.StatusBadRequest || !strings.Contains(resp.Message, "分片大小不正确") {
		t.Fatalf("短分片应 400，实际 %d / %q", rec.Code, resp.Message)
	}

	// 未传完就完成。
	rec, resp = doUploadJSON(t, router, http.MethodPost,
		"/api/v1/packages/uploads/"+init.UploadID+"/complete", map[string]string{"sha256": sum}, bearer, token)
	if rec.Code != http.StatusBadRequest || !strings.Contains(resp.Message, "分片尚未上传完整") {
		t.Fatalf("未传完应 400，实际 %d / %q", rec.Code, resp.Message)
	}

	// 超出期望大小的分片。
	rec, resp = doChunkPut(t, router, init.UploadID, 0, append(append([]byte{}, content...), 0), bearer)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超长分片应 413，实际 %d / %q", rec.Code, resp.Message)
	}

	var count int64
	db.Model(&model.Package{}).Count(&count)
	if count != 0 {
		t.Fatalf("失败的上传不应登记包记录，实际 %d 条", count)
	}
}

// 合并后摘要不一致时拒绝登记，并清理会话让客户端重新上传。
func TestChunkedUploadRejectsCorruptHash(t *testing.T) {
	app, router, db := newSecurityTestEnv(t)
	alice := mustCreateRoleUser(t, db, "alice", model.RoleDeployer, "*", "active")
	bearer := mustToken(t, app, alice)

	content := makeStoredZip(t, "a.txt", 1024)
	sum := sha256Hex(content)
	token := "chunk-corrupt-0001"

	// 初始化时不带摘要，让服务端在合并后才发现内容哈希不一致。
	rec, resp := doUploadJSON(t, router, http.MethodPost, "/api/v1/packages/uploads",
		map[string]any{"name": "app.zip", "size": len(content)}, bearer, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("初始化失败: %d / %s", rec.Code, resp.Message)
	}
	var init uploadInitResponse
	decodeRespData(t, resp, &init)
	if rec, resp := doChunkPut(t, router, init.UploadID, 0, content, bearer); rec.Code != http.StatusOK {
		t.Fatalf("上传分片失败: %d / %s", rec.Code, resp.Message)
	}

	wrong := strings.Repeat("0", 64)
	rec, resp = doUploadJSON(t, router, http.MethodPost,
		"/api/v1/packages/uploads/"+init.UploadID+"/complete", map[string]string{"sha256": wrong}, bearer, token)
	if rec.Code != http.StatusBadRequest || !strings.Contains(resp.Message, "文件校验失败") {
		t.Fatalf("摘要不一致应 400，实际 %d / %q", rec.Code, resp.Message)
	}
	var count int64
	db.Model(&model.Package{}).Count(&count)
	if count != 0 {
		t.Fatalf("摘要不一致不应登记包记录，实际 %d 条", count)
	}

	// 会话已作废：重新初始化应得到空进度。
	rec, resp = doUploadJSON(t, router, http.MethodPost, "/api/v1/packages/uploads",
		map[string]any{"name": "app.zip", "size": len(content), "sha256": sum}, bearer, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("重新初始化失败: %d / %s", rec.Code, resp.Message)
	}
	var reinit uploadInitResponse
	decodeRespData(t, resp, &reinit)
	if len(reinit.Received) != 0 {
		t.Fatalf("会话作废后应从头开始，实际已收到 %v", reinit.Received)
	}
}

// 上传会话按用户隔离：其他用户不能写分片、完成或放弃。
func TestChunkedUploadSessionIsolation(t *testing.T) {
	app, router, db := newSecurityTestEnv(t)
	alice := mustCreateRoleUser(t, db, "alice", model.RoleDeployer, "*", "active")
	bob := mustCreateRoleUser(t, db, "bob", model.RoleDeployer, "*", "active")
	aliceBearer := mustToken(t, app, alice)
	bobBearer := mustToken(t, app, bob)

	content := makeStoredZip(t, "a.txt", 256)
	rec, resp := doUploadJSON(t, router, http.MethodPost, "/api/v1/packages/uploads",
		map[string]any{"name": "app.zip", "size": len(content), "sha256": sha256Hex(content)}, aliceBearer, "chunk-isolation-0001")
	if rec.Code != http.StatusOK {
		t.Fatalf("初始化失败: %d / %s", rec.Code, resp.Message)
	}
	var init uploadInitResponse
	decodeRespData(t, resp, &init)

	if rec, _ := doChunkPut(t, router, init.UploadID, 0, content, bobBearer); rec.Code != http.StatusForbidden {
		t.Fatalf("其他用户写分片应 403，实际 %d", rec.Code)
	}
	rec, _ = doUploadJSON(t, router, http.MethodPost,
		"/api/v1/packages/uploads/"+init.UploadID+"/complete", map[string]string{"sha256": sha256Hex(content)}, bobBearer, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("其他用户完成上传应 403，实际 %d", rec.Code)
	}
	rec, _ = doUploadJSON(t, router, http.MethodPost,
		"/api/v1/packages/uploads/"+init.UploadID+"/abort", map[string]any{}, bobBearer, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("其他用户放弃上传应 403，实际 %d", rec.Code)
	}
}

// 秒传命中后登记新记录但复用底层文件；删除其中一条记录不能删掉共享文件。
func TestQuickUploadSharesStorageAndKeepsFile(t *testing.T) {
	app, router, db := newSecurityTestEnv(t)
	alice := mustCreateRoleUser(t, db, "alice", model.RoleDeployer, "*", "active")
	bearer := mustToken(t, app, alice)

	content := makeStoredZip(t, "hello.txt", 512)
	rec, resp := doUpload(t, router, "app.zip", content, bearer)
	if rec.Code != http.StatusOK {
		t.Fatalf("首次上传失败: %d / %s", rec.Code, resp.Message)
	}
	first := packageFromResp(t, resp)

	var stored model.Package
	if err := db.First(&stored, first.ID).Error; err != nil {
		t.Fatalf("查询包记录失败: %v", err)
	}
	sharedPath := filepath.Join(app.Cfg.Storage.PackageDir, stored.StorageKey)

	rec, resp = doUploadJSON(t, router, http.MethodPost, "/api/v1/packages/quick",
		map[string]any{"name": "copy.zip", "size": len(content), "sha256": sha256Hex(content)}, bearer, "quick-0001")
	if rec.Code != http.StatusOK {
		t.Fatalf("秒传请求失败: %d / %s", rec.Code, resp.Message)
	}
	var result struct {
		Hit     bool          `json:"hit"`
		Package model.Package `json:"package"`
	}
	decodeRespData(t, resp, &result)
	if !result.Hit || result.Package.ID == 0 || result.Package.ID == first.ID {
		t.Fatalf("秒传应命中并登记新记录，实际 %+v", result)
	}
	if result.Package.Name != "copy.zip" || result.Package.SHA256 != sha256Hex(content) {
		t.Fatalf("秒传记录信息不符: %+v", result.Package)
	}
	var shared model.Package
	if err := db.First(&shared, result.Package.ID).Error; err != nil {
		t.Fatalf("查询秒传记录失败: %v", err)
	}
	if shared.StorageKey != stored.StorageKey {
		t.Fatalf("秒传应复用存储文件，期望 %s，实际 %s", stored.StorageKey, shared.StorageKey)
	}
	if n := countPackageFiles(t, app.Cfg.Storage.PackageDir); n != 1 {
		t.Fatalf("秒传不应复制文件，实际仓库内 %d 个文件", n)
	}

	// 删除第一条记录：文件仍被第二条引用，必须保留。
	if rec, resp := doJSON(t, router, http.MethodDelete, fmt.Sprintf("/api/v1/packages/%d", first.ID), nil, bearer); rec.Code != http.StatusOK {
		t.Fatalf("删除首条记录失败: %d / %s", rec.Code, resp.Message)
	}
	if _, err := os.Stat(sharedPath); err != nil {
		t.Fatalf("共享文件不应在仍有引用时被删除: %v", err)
	}
	// 删除最后一条：文件才真正释放。
	if rec, resp := doJSON(t, router, http.MethodDelete, fmt.Sprintf("/api/v1/packages/%d", result.Package.ID), nil, bearer); rec.Code != http.StatusOK {
		t.Fatalf("删除秒传记录失败: %d / %s", rec.Code, resp.Message)
	}
	if _, err := os.Stat(sharedPath); !os.IsNotExist(err) {
		t.Fatalf("最后一条记录删除后共享文件应被清理: %v", err)
	}
}

// 秒传不能跨用户复用：普通发布者只能命中自己上传过的文件。
func TestQuickUploadDoesNotLeakOtherUsersPackages(t *testing.T) {
	app, router, db := newSecurityTestEnv(t)
	alice := mustCreateRoleUser(t, db, "alice", model.RoleDeployer, "*", "active")
	bob := mustCreateRoleUser(t, db, "bob", model.RoleDeployer, "*", "active")
	content := makeStoredZip(t, "hello.txt", 256)

	if rec, resp := doUpload(t, router, "alice.zip", content, mustToken(t, app, alice)); rec.Code != http.StatusOK {
		t.Fatalf("alice 上传失败: %d / %s", rec.Code, resp.Message)
	}

	rec, resp := doUploadJSON(t, router, http.MethodPost, "/api/v1/packages/quick",
		map[string]any{"name": "bob.zip", "size": len(content), "sha256": sha256Hex(content)}, mustToken(t, app, bob), "quick-bob-0001")
	if rec.Code != http.StatusOK {
		t.Fatalf("秒传请求失败: %d / %s", rec.Code, resp.Message)
	}
	var result struct {
		Hit bool `json:"hit"`
	}
	decodeRespData(t, resp, &result)
	if result.Hit {
		t.Fatalf("bob 不应命中 alice 上传的文件")
	}
	var count int64
	db.Model(&model.Package{}).Count(&count)
	if count != 1 {
		t.Fatalf("未命中秒传不应登记记录，实际 %d 条", count)
	}
}

// 包仓库容量统计应排除未完成的分片上传会话。
func TestPackageDirBytesExcludesUploadSessions(t *testing.T) {
	root := t.TempDir()
	sessionChunk := filepath.Join(root, uploadSessionDirName, strings.Repeat("a", 32), "chunks", "0")
	if err := os.MkdirAll(filepath.Dir(sessionChunk), 0o755); err != nil {
		t.Fatalf("创建会话目录失败: %v", err)
	}
	if err := os.WriteFile(sessionChunk, make([]byte, 10), 0o600); err != nil {
		t.Fatalf("写入分片失败: %v", err)
	}
	pkgFile := filepath.Join(root, "202601", "x.zip")
	if err := os.MkdirAll(filepath.Dir(pkgFile), 0o755); err != nil {
		t.Fatalf("创建包目录失败: %v", err)
	}
	if err := os.WriteFile(pkgFile, make([]byte, 20), 0o600); err != nil {
		t.Fatalf("写入包文件失败: %v", err)
	}

	got, err := packageDirBytes(root)
	if err != nil {
		t.Fatalf("统计目录失败: %v", err)
	}
	if got != 20 {
		t.Fatalf("容量统计应排除分片会话，期望 20，实际 %d", got)
	}
}

func TestSweepStaleUploadSessions(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, uploadSessionDirName, strings.Repeat("a", 32))
	fresh := filepath.Join(root, uploadSessionDirName, strings.Repeat("b", 32))
	for _, dir := range []string{stale, fresh} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("创建会话目录失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, uploadSessionMetaFile), []byte("{}"), 0o600); err != nil {
			t.Fatalf("写入会话元数据失败: %v", err)
		}
	}
	old := time.Now().Add(-uploadSessionTTL - time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatalf("调整会话时间失败: %v", err)
	}

	if removed := sweepStaleUploadSessions(root, uploadSessionTTL); removed != 1 {
		t.Fatalf("应清理 1 个过期会话，实际 %d", removed)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("过期会话应被删除: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("未过期会话不应被删除: %v", err)
	}
}

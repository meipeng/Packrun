package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/packrun/packrun/internal/model"
)

// 分片上传：浏览器按服务端下发的 chunkSize 切片，逐片上传。
// 会话元数据落盘在包仓库的 .uploads 目录，进程重启或网络中断后可继续未完成的分片。
const (
	uploadChunkSize       = 8 << 20
	uploadSessionTTL      = 24 * time.Hour
	uploadSessionDirName  = ".uploads"
	uploadSessionMetaFile = "meta.json"
)

var uploadSessionIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

// uploadSessionMeta 是一次分片上传的持久化状态。
// CompletedPackageID 非 0 表示上传已完成：保留元数据用于完成接口的幂等重试，
// 分片文件在完成时立即删除，不在仓库里长期占用空间。
type uploadSessionMeta struct {
	ID                 string    `json:"id"`
	OwnerID            uint      `json:"ownerId"`
	ProjectID          uint      `json:"projectId,omitempty"`
	Name               string    `json:"name"`
	Ext                string    `json:"ext"`
	Size               int64     `json:"size"`
	SHA256             string    `json:"sha256,omitempty"`
	ChunkSize          int64     `json:"chunkSize"`
	TotalChunks        int       `json:"totalChunks"`
	Received           []bool    `json:"received"`
	CompletedPackageID uint      `json:"completedPackageId,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

func uploadSessionsRoot(packageDir string) string {
	return filepath.Join(packageDir, uploadSessionDirName)
}

func uploadSessionDir(packageDir, id string) string {
	return filepath.Join(uploadSessionsRoot(packageDir), id)
}

func uploadSessionChunksDir(packageDir, id string) string {
	return filepath.Join(uploadSessionDir(packageDir, id), "chunks")
}

func uploadSessionMetaPath(packageDir, id string) string {
	return filepath.Join(uploadSessionDir(packageDir, id), uploadSessionMetaFile)
}

// newUploadSessionID 用「用户 + 令牌 + 文件名 + 大小」派生稳定会话 ID：
// 客户端重试或重复 init 时能找回同一个会话；没有令牌时退化为随机 ID。
func newUploadSessionID(ownerID uint, token, name string, size int64) string {
	if token == "" {
		return randomHex(16)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\n%s\n%s\n%d", ownerID, token, name, size)))
	return hex.EncodeToString(sum[:16])
}

func (s *uploadSessionMeta) expired(now time.Time) bool {
	return now.Sub(s.UpdatedAt) > uploadSessionTTL
}

func (s *uploadSessionMeta) allReceived() bool {
	for _, ok := range s.Received {
		if !ok {
			return false
		}
	}
	return len(s.Received) > 0
}

func readUploadSession(packageDir, id string) (*uploadSessionMeta, error) {
	b, err := os.ReadFile(uploadSessionMetaPath(packageDir, id))
	if err != nil {
		return nil, err
	}
	var s uploadSessionMeta
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	if s.ID != id {
		return nil, errors.New("上传会话标识不一致")
	}
	if len(s.Received) != s.TotalChunks {
		s.Received = make([]bool, s.TotalChunks)
	}
	return &s, nil
}

// writeUploadSession 原子写入会话元数据：临时文件 + fsync + rename。
func writeUploadSession(packageDir string, s *uploadSessionMeta) error {
	dir := uploadSessionDir(packageDir, s.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := uploadSessionMetaPath(packageDir, s.ID) + uploadTempMarker + randomHex(4)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, uploadSessionMetaPath(packageDir, s.ID)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(dir)
	return nil
}

// uploadInitRequest 分片上传初始化：客户端只需声明文件基本信息。
type uploadInitRequest struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	ProjectID uint   `json:"projectId"`
}

// uploadInitResponse 初始化/续传响应：received 是已完成的分片下标。
type uploadInitResponse struct {
	UploadID    string         `json:"uploadId"`
	ChunkSize   int64          `json:"chunkSize"`
	TotalChunks int            `json:"totalChunks"`
	Received    []int          `json:"received"`
	Completed   bool           `json:"completed"`
	Package     *model.Package `json:"package,omitempty"`
}

type uploadCompleteRequest struct {
	SHA256 string `json:"sha256"`
}

// validatePackageUploadName 复用上传文件名清洗与扩展名限制。
func validatePackageUploadName(raw string) (name, ext string, err error) {
	name, err = sanitizePackageName(raw)
	if err != nil {
		return "", "", err
	}
	ext = strings.ToLower(filepath.Ext(name))
	if ext != ".zip" && ext != ".jar" {
		return "", "", errors.New("仅支持 .zip 与 .jar 包")
	}
	return name, ext, nil
}

// normalizePackageSHA256 归一化客户端摘要：空值表示不预校验，非空必须是 64 位十六进制。
func normalizePackageSHA256(raw string) (string, error) {
	sha := strings.ToLower(strings.TrimSpace(raw))
	if sha == "" {
		return "", nil
	}
	if len(sha) != sha256.Size*2 {
		return "", errors.New("文件摘要格式不正确")
	}
	if _, err := hex.DecodeString(sha); err != nil {
		return "", errors.New("文件摘要格式不正确")
	}
	return sha, nil
}

func uploadTotalChunks(size, chunkSize int64) int {
	if size <= 0 || chunkSize <= 0 {
		return 0
	}
	return int((size + chunkSize - 1) / chunkSize)
}

// uploadChunkBytes 返回指定分片的期望字节数（最后一片可能更短）。
func uploadChunkBytes(size, chunkSize int64, total, idx int) int64 {
	if idx < total-1 {
		return chunkSize
	}
	return size - int64(total-1)*chunkSize
}

func receivedIndices(received []bool) []int {
	out := make([]int, 0, len(received))
	for i, ok := range received {
		if ok {
			out = append(out, i)
		}
	}
	return out
}

// initPackageUpload 创建或恢复一个分片上传会话。
func (a *App) initPackageUpload(c *gin.Context) {
	u := currentUser(c)
	if u.Role == model.RoleAuditor {
		forbidden(c, "审计角色不可上传安装包")
		return
	}
	var req uploadInitRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "上传请求格式不正确，请重新选择文件")
		return
	}
	name, ext, err := validatePackageUploadName(req.Name)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	if req.Size <= 0 {
		badRequest(c, "包文件为空")
		return
	}
	if req.Size > maxPackageSize {
		fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest,
			fmt.Sprintf("包大小超过上限 %d MB", maxPackageSize>>20))
		return
	}
	sha, err := normalizePackageSHA256(req.SHA256)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	if !a.resolvePackageProject(c, u, req.ProjectID) {
		return
	}
	token := uploadToken(c)

	// 之前同令牌的上传已成功（响应丢失重试）：直接返回原包记录。
	if e, hit := a.uploadTokens.claim(token, name, u.ID); hit {
		var pkg model.Package
		if err := a.DB.First(&pkg, e.packageID).Error; err == nil {
			ok(c, uploadInitResponse{Completed: true, Package: &pkg})
			return
		}
	}

	id := newUploadSessionID(u.ID, token, name, req.Size)
	now := time.Now()

	a.uploadSessionMu.Lock()
	defer a.uploadSessionMu.Unlock()

	existing, readErr := readUploadSession(a.Cfg.Storage.PackageDir, id)
	switch {
	case readErr == nil:
		// 令牌相同但内容摘要不同：旧会话作废，按新文件重新开始。
		reset := existing.expired(now) ||
			(existing.SHA256 != "" && sha != "" && existing.SHA256 != sha) ||
			existing.Name != name || existing.Size != req.Size || existing.Ext != ext ||
			existing.ProjectID != req.ProjectID
		if reset {
			a.dropUploadSession(existing)
			existing = nil
		}
	case !os.IsNotExist(readErr):
		internal(c, "读取上传会话失败")
		return
	}

	if existing != nil {
		resp := uploadInitResponse{
			UploadID:    existing.ID,
			ChunkSize:   existing.ChunkSize,
			TotalChunks: existing.TotalChunks,
			Received:    receivedIndices(existing.Received),
		}
		if existing.CompletedPackageID != 0 {
			var pkg model.Package
			if err := a.DB.First(&pkg, existing.CompletedPackageID).Error; err == nil {
				resp.Completed = true
				resp.Package = &pkg
			}
		}
		ok(c, resp)
		return
	}

	// 仅新建会话时预检容量；恢复已有会话不应被当前占用挡住。
	if a.packageQuotaExceeded(req.Size) {
		fail(c, http.StatusInsufficientStorage, CodeInternalError, "包仓库容量已满")
		return
	}

	total := uploadTotalChunks(req.Size, uploadChunkSize)
	session := &uploadSessionMeta{
		ID:          id,
		OwnerID:     u.ID,
		ProjectID:   req.ProjectID,
		Name:        name,
		Ext:         ext,
		Size:        req.Size,
		SHA256:      sha,
		ChunkSize:   uploadChunkSize,
		TotalChunks: total,
		Received:    make([]bool, total),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := writeUploadSession(a.Cfg.Storage.PackageDir, session); err != nil {
		internal(c, "创建上传会话失败")
		return
	}
	ok(c, uploadInitResponse{
		UploadID:    id,
		ChunkSize:   uploadChunkSize,
		TotalChunks: total,
		Received:    []int{},
	})
}

// uploadPackageChunk 写入单个分片。分片可重复上传，后写覆盖前写。
func (a *App) uploadPackageChunk(c *gin.Context) {
	u := currentUser(c)
	id := c.Param("id")
	if !uploadSessionIDPattern.MatchString(id) {
		notFound(c, "上传会话不存在或已过期")
		return
	}
	idx, err := strconv.Atoi(c.Param("index"))
	if err != nil || idx < 0 {
		badRequest(c, "分片序号不正确")
		return
	}
	now := time.Now()

	a.uploadSessionMu.Lock()
	s, err := readUploadSession(a.Cfg.Storage.PackageDir, id)
	if err != nil {
		a.uploadSessionMu.Unlock()
		if os.IsNotExist(err) {
			notFound(c, "上传会话不存在或已过期")
			return
		}
		internal(c, "读取上传会话失败")
		return
	}
	if s.OwnerID != u.ID {
		a.uploadSessionMu.Unlock()
		forbidden(c, "只能操作自己的上传会话")
		return
	}
	if s.expired(now) {
		a.dropUploadSession(s)
		a.uploadSessionMu.Unlock()
		badRequest(c, "上传会话已过期，请重新上传")
		return
	}
	if s.CompletedPackageID != 0 {
		a.uploadSessionMu.Unlock()
		badRequest(c, "上传已完成，无需继续上传分片")
		return
	}
	if idx >= s.TotalChunks {
		a.uploadSessionMu.Unlock()
		badRequest(c, "分片序号超出范围")
		return
	}
	expected := uploadChunkBytes(s.Size, s.ChunkSize, s.TotalChunks, idx)
	a.uploadSessionMu.Unlock()

	if c.Request.ContentLength > expected {
		fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest, "分片大小超过预期")
		return
	}
	dst := filepath.Join(uploadSessionChunksDir(a.Cfg.Storage.PackageDir, id), strconv.Itoa(idx))
	written, _, err := savePackageFile(dst, c.Request.Body, expected)
	if err != nil {
		writeUploadFailure(c, err)
		return
	}
	if written != expected {
		_ = os.Remove(dst)
		badRequest(c, "分片大小不正确，请重新上传")
		return
	}

	a.uploadSessionMu.Lock()
	defer a.uploadSessionMu.Unlock()
	s, err = readUploadSession(a.Cfg.Storage.PackageDir, id)
	if err != nil {
		if os.IsNotExist(err) {
			notFound(c, "上传会话不存在或已过期")
			return
		}
		internal(c, "读取上传会话失败")
		return
	}
	if s.OwnerID != u.ID || s.CompletedPackageID != 0 {
		badRequest(c, "上传会话状态已变化，请重新初始化")
		return
	}
	received := 0
	for _, ok := range s.Received {
		if ok {
			received++
		}
	}
	if !s.Received[idx] {
		s.Received[idx] = true
		received++
	}
	s.UpdatedAt = time.Now()
	if err := writeUploadSession(a.Cfg.Storage.PackageDir, s); err != nil {
		internal(c, "更新上传进度失败")
		return
	}
	ok(c, gin.H{"index": idx, "received": received, "total": s.TotalChunks})
}

// completePackageUpload 合并全部分片、校验摘要并登记为安装包。
func (a *App) completePackageUpload(c *gin.Context) {
	u := currentUser(c)
	if u.Role == model.RoleAuditor {
		forbidden(c, "审计角色不可上传安装包")
		return
	}
	id := c.Param("id")
	if !uploadSessionIDPattern.MatchString(id) {
		notFound(c, "上传会话不存在或已过期")
		return
	}
	var req uploadCompleteRequest
	_ = c.ShouldBindJSON(&req) // 摘要可选，兼容不携带请求体的客户端
	sha, err := normalizePackageSHA256(req.SHA256)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	now := time.Now()

	a.uploadSessionMu.Lock()
	defer a.uploadSessionMu.Unlock()

	s, err := readUploadSession(a.Cfg.Storage.PackageDir, id)
	if err != nil {
		if os.IsNotExist(err) {
			notFound(c, "上传会话不存在或已过期")
			return
		}
		internal(c, "读取上传会话失败")
		return
	}
	if s.OwnerID != u.ID {
		forbidden(c, "只能操作自己的上传会话")
		return
	}
	if s.CompletedPackageID != 0 {
		var pkg model.Package
		if err := a.DB.First(&pkg, s.CompletedPackageID).Error; err == nil {
			ok(c, pkg)
			return
		}
		// 包记录已被删除，会话失去意义；让客户端重新上传。
		a.dropUploadSession(s)
		notFound(c, "上传记录已不存在，请重新上传")
		return
	}
	if s.expired(now) {
		a.dropUploadSession(s)
		badRequest(c, "上传会话已过期，请重新上传")
		return
	}
	if sha != "" && s.SHA256 != "" && sha != s.SHA256 {
		badRequest(c, "文件摘要与初始化时不一致，请重新上传")
		return
	}
	if !s.allReceived() {
		badRequest(c, "分片尚未上传完整，请继续上传")
		return
	}

	// 按序拼接分片；savePackageFile 统一负责临时文件、fsync 与原子改名。
	readers := make([]io.Reader, 0, s.TotalChunks)
	files := make([]*os.File, 0, s.TotalChunks)
	closeFiles := func() {
		for _, f := range files {
			_ = f.Close()
		}
	}
	for idx := 0; idx < s.TotalChunks; idx++ {
		f, openErr := os.Open(filepath.Join(uploadSessionChunksDir(a.Cfg.Storage.PackageDir, id), strconv.Itoa(idx)))
		if openErr != nil {
			closeFiles()
			a.dropUploadSession(s)
			badRequest(c, "分片文件缺失，请重新上传")
			return
		}
		files = append(files, f)
		readers = append(readers, f)
	}

	key := filepath.Join(time.Now().Format("200601"), randomHex(8)+s.Ext)
	dst := filepath.Join(a.Cfg.Storage.PackageDir, key)
	written, sum, err := savePackageFile(dst, io.MultiReader(readers...), maxPackageSize)
	closeFiles()
	if err != nil {
		writeUploadFailure(c, err)
		return
	}
	if written != s.Size {
		_ = os.Remove(dst)
		a.dropUploadSession(s)
		badRequest(c, "文件大小与声明不一致，请重新上传")
		return
	}
	// 以初始化或完成请求中提供的摘要为准校验实际内容。
	expectedSHA := s.SHA256
	if sha != "" {
		expectedSHA = sha
	}
	if expectedSHA != "" && sum != expectedSHA {
		_ = os.Remove(dst)
		a.dropUploadSession(s)
		badRequest(c, "文件校验失败，请重新上传")
		return
	}
	if err := verifyPackageMagic(dst); err != nil {
		_ = os.Remove(dst)
		a.dropUploadSession(s)
		badRequest(c, err.Error())
		return
	}
	if a.packageDirExceedsQuota() {
		_ = os.Remove(dst)
		fail(c, http.StatusInsufficientStorage, CodeInternalError, "包仓库容量已满")
		return
	}

	// 相同内容已存在时复用底层文件，仅登记新记录（秒传/去重）。
	storageKey := key
	deduped := false
	if existing, hit := a.reusablePackage(u, sum, s.Size); hit {
		if err := os.Remove(dst); err == nil {
			storageKey = existing.StorageKey
			deduped = true
		}
	}

	pkg := model.Package{
		Name:       s.Name,
		Kind:       strings.TrimPrefix(s.Ext, "."),
		Size:       s.Size,
		SHA256:     sum,
		StorageKey: storageKey,
		UploaderID: u.ID,
		ProjectID:  s.ProjectID,
	}
	if err := a.DB.Create(&pkg).Error; err != nil {
		if !deduped {
			_ = os.Remove(dst)
		}
		internal(c, "登记包记录失败")
		return
	}

	token := uploadToken(c)
	a.uploadTokens.remember(token, uploadTokenEntry{
		packageID: pkg.ID, uploaderID: u.ID, name: pkg.Name,
	})

	// 先落完成标记，再删分片：完成接口重试可直接返回同一记录。
	s.CompletedPackageID = pkg.ID
	s.SHA256 = sum
	s.UpdatedAt = time.Now()
	if err := writeUploadSession(a.Cfg.Storage.PackageDir, s); err != nil {
		logUploadSessionError("写入完成标记失败", err)
	}
	if err := os.RemoveAll(uploadSessionChunksDir(a.Cfg.Storage.PackageDir, id)); err != nil {
		logUploadSessionError("清理分片失败", err)
	}

	detail := fmt.Sprintf("%s %d 字节 sha256=%s", pkg.Kind, pkg.Size, pkg.SHA256)
	if deduped {
		detail += "（秒传复用已有文件）"
	}
	a.audit(c, "package.upload", pkg.Name, "ok", "", detail, false)
	ok(c, pkg)
}

// abortPackageUpload 放弃一个上传会话并清理已上传分片。
func (a *App) abortPackageUpload(c *gin.Context) {
	u := currentUser(c)
	id := c.Param("id")
	if !uploadSessionIDPattern.MatchString(id) {
		ok(c, gin.H{"aborted": true})
		return
	}
	a.uploadSessionMu.Lock()
	defer a.uploadSessionMu.Unlock()
	s, err := readUploadSession(a.Cfg.Storage.PackageDir, id)
	if err != nil {
		if os.IsNotExist(err) {
			ok(c, gin.H{"aborted": true})
			return
		}
		internal(c, "读取上传会话失败")
		return
	}
	if s.OwnerID != u.ID {
		forbidden(c, "只能操作自己的上传会话")
		return
	}
	a.dropUploadSession(s)
	ok(c, gin.H{"aborted": true})
}

// quickUploadPackage 秒传：客户端已算出 SHA256，且库中存在同一文件的可见记录时，
// 直接登记新包记录并复用底层存储文件，不再传输文件内容。
func (a *App) quickUploadPackage(c *gin.Context) {
	u := currentUser(c)
	if u.Role == model.RoleAuditor {
		forbidden(c, "审计角色不可上传安装包")
		return
	}
	var req uploadInitRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "上传请求格式不正确，请重新选择文件")
		return
	}
	name, ext, err := validatePackageUploadName(req.Name)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	if req.Size <= 0 {
		badRequest(c, "包文件为空")
		return
	}
	if req.Size > maxPackageSize {
		fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest,
			fmt.Sprintf("包大小超过上限 %d MB", maxPackageSize>>20))
		return
	}
	sha, err := normalizePackageSHA256(req.SHA256)
	if err != nil || sha == "" {
		badRequest(c, "秒传需要提供文件摘要")
		return
	}
	if !a.resolvePackageProject(c, u, req.ProjectID) {
		return
	}
	token := uploadToken(c)

	if e, hit := a.uploadTokens.claim(token, name, u.ID); hit {
		var pkg model.Package
		if err := a.DB.First(&pkg, e.packageID).Error; err == nil {
			ok(c, gin.H{"hit": true, "package": pkg})
			return
		}
	}

	existing, hit := a.reusablePackage(u, sha, req.Size)
	if !hit {
		ok(c, gin.H{"hit": false})
		return
	}
	pkg := model.Package{
		Name:       name,
		Kind:       strings.TrimPrefix(ext, "."),
		Size:       req.Size,
		SHA256:     sha,
		StorageKey: existing.StorageKey,
		UploaderID: u.ID,
		ProjectID:  req.ProjectID,
	}
	if err := a.DB.Create(&pkg).Error; err != nil {
		internal(c, "登记包记录失败")
		return
	}
	a.uploadTokens.remember(token, uploadTokenEntry{
		packageID: pkg.ID, uploaderID: u.ID, name: pkg.Name,
	})
	a.audit(c, "package.upload", pkg.Name, "ok", "", fmt.Sprintf("%s %d 字节 sha256=%s（秒传）", pkg.Kind, pkg.Size, pkg.SHA256), false)
	ok(c, gin.H{"hit": true, "package": pkg})
}

// reusablePackage 查找当前用户可见、摘要与大小一致且文件仍存在的包记录。
// 普通发布者只能复用自己上传的文件；管理员可复用全局记录。
func (a *App) reusablePackage(u *model.User, sha string, size int64) (model.Package, bool) {
	q := a.DB.Where("sha256 = ? AND storage_key <> '' AND size = ?", sha, size)
	if u.Role != model.RoleAdmin && u.Role != model.RoleAuditor {
		q = q.Where("uploader_id = ?", u.ID)
	}
	var pkg model.Package
	if err := q.Order("id desc").First(&pkg).Error; err != nil {
		return model.Package{}, false
	}
	info, err := os.Stat(filepath.Join(a.Cfg.Storage.PackageDir, pkg.StorageKey))
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return model.Package{}, false
	}
	return pkg, true
}

// verifyPackageMagic 确认合并后的文件确实是 ZIP/JAR（不信任扩展名）。
func verifyPackageMagic(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.New("读取包文件失败")
	}
	defer f.Close()
	header := make([]byte, len(zipMagic))
	n, err := io.ReadFull(f, header)
	if err != nil || n != len(zipMagic) || !bytes.Equal(header, zipMagic) {
		return errors.New("文件内容不是有效的 ZIP/JAR")
	}
	return nil
}

// uploadToken 读取并归一化幂等令牌；超长令牌直接忽略。
func uploadToken(c *gin.Context) string {
	token := tokenKey(c.GetHeader("X-Upload-Token"))
	if len(token) > 64 {
		return ""
	}
	return token
}

// dropUploadSession 删除会话目录；调用方需持有 uploadSessionMu。
func (a *App) dropUploadSession(s *uploadSessionMeta) {
	if s == nil {
		return
	}
	if err := os.RemoveAll(uploadSessionDir(a.Cfg.Storage.PackageDir, s.ID)); err != nil {
		logUploadSessionError("清理上传会话失败", err)
	}
}

// sweepStaleUploadSessions 清理超过 TTL 未活动的上传会话。
// 会话目录的 mtime 在每次写入元数据后更新，因此以目录 mtime 判断最后活动时间。
func sweepStaleUploadSessions(packageDir string, ttl time.Duration) int {
	root := uploadSessionsRoot(packageDir)
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	now := time.Now()
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < ttl {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err == nil {
			removed++
		}
	}
	return removed
}

// logUploadSessionError 会话清理类失败不影响主流程，只记录日志。
func logUploadSessionError(msg string, err error) {
	if err != nil {
		log.Printf("[packages] %s: %v", msg, err)
	}
}

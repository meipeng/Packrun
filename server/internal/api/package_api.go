package api

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"

	"github.com/packrun/packrun/internal/model"
)

const maxPackageSize = 512 << 20 // 单包上限 512MB，与 NG 侧 client_max_body_size 保持一致

// packageRetentionDays 最近上传仅保留含当天在内的最近 3 天记录，超期自动清理。
const packageRetentionDays = 3

// zipMagic 是 ZIP/JAR 的本地文件头签名。
var zipMagic = []byte{'P', 'K', 0x03, 0x04}

func (a *App) uploadPackage(c *gin.Context) {
	u := currentUser(c)
	if u.Role == model.RoleAuditor {
		forbidden(c, "审计角色不可上传安装包")
		return
	}
	projectID := packageProjectIDFromQuery(c)
	if !a.resolvePackageProject(c, u, projectID) {
		return
	}
	// 声明长度已超限时直接拒绝，不必先读完整个请求体。
	if c.Request.ContentLength > int64(maxPackageSize)+uploadMaxOverhead {
		fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest,
			fmt.Sprintf("包大小超过上限 %d MB", maxPackageSize>>20))
		return
	}

	// 流式解析 multipart：文件段直接写进仓库目录，
	// 不再经 ParseMultipartForm 先落系统临时目录再复制一次（省一半磁盘 IO 与空间）。
	reader, err := c.Request.MultipartReader()
	if err != nil {
		badRequest(c, "上传请求格式不正确，请重新选择文件")
		return
	}
	part, err := nextFilePart(reader)
	if err != nil {
		writeUploadFailure(c, err)
		return
	}
	if part == nil {
		badRequest(c, "请选择要上传的包文件")
		return
	}
	// 这里不做 defer part.Close()：Part.Close 会把该段剩余字节全部读完，
	// 遇到「超限」「配额已满」等提前返回时会被迫读完整包才响应。
	// 交给 HTTP 服务端按 256KB 上限排空后关连接即可。

	filename := part.FileName()
	ext := strings.ToLower(filepath.Ext(filename))
	if ext != ".zip" && ext != ".jar" {
		badRequest(c, "仅支持 .zip 与 .jar 包")
		return
	}
	name, err := sanitizePackageName(filename)
	if err != nil {
		badRequest(c, err.Error())
		return
	}

	// 幂等重放检查（收口手册 §21.4）：上次上传已成功、只是响应丢失时，
	// 客户端携带同一令牌重试，这里直接返回原记录，不再登记重复的包。
	if e, hit := a.uploadTokens.claim(tokenKey(c.GetHeader("X-Upload-Token")), name, u.ID); hit {
		var pkg model.Package
		if err := a.DB.First(&pkg, e.packageID).Error; err == nil {
			ok(c, pkg)
			return
		}
		// 原包记录已被删除：按全新上传继续处理
	}

	// 不信任扩展名：先读文件头确认确实是 ZIP/JAR，已读字节稍后接回写入流。
	header := make([]byte, len(zipMagic))
	n, err := io.ReadFull(part, header)
	if n == 0 {
		badRequest(c, "包文件为空")
		return
	}
	if err != nil || !bytes.Equal(header[:n], zipMagic) {
		badRequest(c, "文件内容不是有效的 ZIP/JAR")
		return
	}

	// 仓库容量预检：按请求体估算先拦一次，写入后按实际占用复核。
	if tooLarge := a.packageQuotaExceeded(uploadPayloadEstimate(c.Request.ContentLength)); tooLarge {
		fail(c, http.StatusInsufficientStorage, CodeInternalError, "包仓库容量已满")
		return
	}

	key := filepath.Join(time.Now().Format("200601"), randomHex(8)+ext)
	dst := filepath.Join(a.Cfg.Storage.PackageDir, key)
	written, sum, err := savePackageFile(dst, io.MultiReader(bytes.NewReader(header[:n]), part), maxPackageSize)
	if err != nil {
		writeUploadFailure(c, err)
		return
	}
	if tooLarge := a.packageDirExceedsQuota(); tooLarge {
		os.Remove(dst)
		fail(c, http.StatusInsufficientStorage, CodeInternalError, "包仓库容量已满")
		return
	}

	pkg := model.Package{
		Name:       name,
		Kind:       strings.TrimPrefix(ext, "."),
		Size:       written,
		SHA256:     sum,
		StorageKey: key,
		UploaderID: u.ID,
		ProjectID:  projectID,
	}
	if err := a.DB.Create(&pkg).Error; err != nil {
		os.Remove(dst)
		internal(c, "登记包记录失败")
		return
	}

	// 登记幂等令牌：后续同令牌重试直接命中上面的重放检查。
	a.uploadTokens.remember(tokenKey(c.GetHeader("X-Upload-Token")), uploadTokenEntry{
		packageID: pkg.ID, uploaderID: u.ID, name: name,
	})

	a.audit(c, "package.upload", pkg.Name, "ok", "", fmt.Sprintf("%s %d 字节 sha256=%s", pkg.Kind, pkg.Size, pkg.SHA256), false)
	ok(c, pkg)
}

// ---------- 上传幂等登记 ----------

// uploadTokenTTL 幂等令牌有效期：自动重试发生在秒级，1 小时绰绰有余；
// 过期项在每次查询时惰性清理。
const uploadTokenTTL = time.Hour

// uploadTokenEntry 令牌对应的已登记安装包。
type uploadTokenEntry struct {
	packageID  uint
	uploaderID uint
	name       string
	expiresAt  time.Time
}

// uploadTokenRegistry 上传幂等登记：token → 已登记的包记录。
// 状态保存在进程内存即可：重试窗口在秒级，进程重启后前端会重新生成令牌发起新上传。
type uploadTokenRegistry struct {
	mu    sync.Mutex
	items map[string]uploadTokenEntry
}

func newUploadTokenRegistry() *uploadTokenRegistry {
	return &uploadTokenRegistry{items: map[string]uploadTokenEntry{}}
}

// claim 查询令牌：命中、未过期、同一上传者且文件名一致时返回已登记的包。
func (r *uploadTokenRegistry) claim(token, name string, uploaderID uint) (uploadTokenEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range r.items {
		if time.Now().After(v.expiresAt) {
			delete(r.items, k)
		}
	}
	if token == "" || len(token) > 64 {
		return uploadTokenEntry{}, false
	}
	e, ok := r.items[token]
	if !ok || e.uploaderID != uploaderID || e.name != name || time.Now().After(e.expiresAt) {
		return uploadTokenEntry{}, false
	}
	return e, true
}

// remember 登记令牌；空令牌与超长令牌忽略。
func (r *uploadTokenRegistry) remember(token string, e uploadTokenEntry) {
	if token == "" || len(token) > 64 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e.expiresAt = time.Now().Add(uploadTokenTTL)
	r.items[token] = e
}

// tokenKey 归一化幂等令牌：去空白，最多保留 64 字符。
func tokenKey(raw string) string {
	return strings.TrimSpace(raw)
}

// packageQuotaExceeded 判断包仓库当前占用加上本次字节数是否超过配置上限。
func (a *App) packageQuotaExceeded(incoming int64) bool {
	if a.Cfg.Storage.MaxTotalMB <= 0 {
		return false
	}
	used, err := packageDirBytes(a.Cfg.Storage.PackageDir)
	if err != nil {
		// 统计失败时放行，避免因目录暂时不可读而阻断上传；写入后的复核同样安全。
		return false
	}
	return used+incoming > int64(a.Cfg.Storage.MaxTotalMB)<<20
}

// packageDirExceedsQuota 在写入完成后按目录实际占用复核容量。
func (a *App) packageDirExceedsQuota() bool {
	if a.Cfg.Storage.MaxTotalMB <= 0 {
		return false
	}
	used, err := packageDirBytes(a.Cfg.Storage.PackageDir)
	if err != nil {
		return false
	}
	return used > int64(a.Cfg.Storage.MaxTotalMB)<<20
}

// packageDirBytes 递归统计目录内普通文件的总字节数。
// 分片上传会话（.uploads）是未完成的临时数据，不计入包仓库占用。
func packageDirBytes(root string) (int64, error) {
	var total int64
	sessionsRoot := uploadSessionsRoot(root)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() {
			if path == sessionsRoot {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	if os.IsNotExist(err) {
		return 0, nil
	}
	return total, err
}

// sanitizePackageName 取文件名最后一段并替换路径分隔符与控制字符，保留可读中文。
func sanitizePackageName(raw string) (string, error) {
	base := filepath.Base(raw)
	var b strings.Builder
	for _, r := range base {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			b.WriteRune('_')
			continue
		}
		b.WriteRune(r)
	}
	name := strings.TrimSpace(b.String())
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("包文件名称不合法")
	}
	return name, nil
}

// deletePackage 移除未被发布任务引用的安装包，同时删除仓库文件，释放容量。
func (a *App) deletePackage(c *gin.Context) {
	u := currentUser(c)
	if u.Role == model.RoleAuditor {
		forbidden(c, "审计角色不可移除安装包")
		return
	}
	id, _ := strconv.Atoi(c.Param("id"))
	var pkg model.Package
	if err := a.DB.First(&pkg, id).Error; err != nil {
		notFound(c, "安装包不存在")
		return
	}
	if u.Role != model.RoleAdmin && pkg.UploaderID != u.ID {
		forbidden(c, "只能移除自己上传的安装包")
		return
	}

	// 已被发布/回滚任务使用的包必须保留，否则对应批次无法回滚。
	var used int64
	if err := a.DB.Model(&model.Task{}).Where("package_id = ?", pkg.ID).Count(&used).Error; err != nil {
		internal(c, "检查安装包引用失败")
		return
	}
	if used > 0 {
		badRequest(c, "该安装包已被发布任务使用，无法移除")
		return
	}

	// 秒传会让多条包记录共享同一存储文件：还有其它记录引用时只删记录，保留文件。
	if err := a.removePackageFile(pkg); err != nil {
		internal(c, "删除安装包文件失败")
		return
	}
	if err := a.DB.Delete(&pkg).Error; err != nil {
		internal(c, "删除安装包记录失败")
		return
	}

	a.audit(c, "package.delete", pkg.Name, "ok", "", fmt.Sprintf("%s %d 字节 sha256=%s", pkg.Kind, pkg.Size, pkg.SHA256), false)
	ok(c, gin.H{"deleted": true})
}

// removePackageFile 删除包的底层文件。
// 秒传会让多条包记录共享同一 storage_key，仍有其它记录引用时只删记录、保留文件。
func (a *App) removePackageFile(pkg model.Package) error {
	if pkg.StorageKey == "" {
		return nil
	}
	var refs int64
	if err := a.DB.Model(&model.Package{}).
		Where("storage_key = ? AND id <> ?", pkg.StorageKey, pkg.ID).
		Count(&refs).Error; err != nil {
		return err
	}
	if refs > 0 {
		return nil
	}
	if err := os.Remove(filepath.Join(a.Cfg.Storage.PackageDir, pkg.StorageKey)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (a *App) listPackages(c *gin.Context) {
	q := a.DB.Where("created_at >= ?", packageRetentionCutoff(time.Now()))
	// 最近上传按项目隔离：工作台带上 projectId 只返回该项目的包；
	// 不带参数时保持全量（部署向导等场景由调用方显式传 projectId=0）。
	if raw, exists := c.GetQuery("projectId"); exists {
		id, err := strconv.Atoi(raw)
		if err != nil || id < 0 {
			badRequest(c, "项目参数不正确")
			return
		}
		if id > 0 && !a.canReadProject(currentUser(c), uint(id)) {
			forbidden(c, "尚未被授权操作该项目")
			return
		}
		q = q.Where("project_id = ?", id)
	}
	// 安装包按上传者隔离：发布者只看得到自己的包，避免包名与历史版本互相暴露；
	// 管理员与审计员保留全局视野，便于排障与审计。
	if u := currentUser(c); u != nil && u.Role != model.RoleAdmin && u.Role != model.RoleAuditor {
		q = q.Where("uploader_id = ?", u.ID)
	}
	var list []model.Package
	if err := q.Order("id desc").Limit(200).Find(&list).Error; err != nil {
		internal(c, "查询包列表失败")
		return
	}
	ok(c, list)
}

// packageProjectIDFromQuery 读取上传请求携带的归属项目；缺省或非法值按 0（部署向导）处理。
func packageProjectIDFromQuery(c *gin.Context) uint {
	id, err := strconv.Atoi(strings.TrimSpace(c.Query("projectId")))
	if err != nil || id < 0 {
		return 0
	}
	return uint(id)
}

// resolvePackageProject 校验上传归属项目：0 表示部署向导上传，无需项目授权；
// 非 0 时当前用户必须能访问该项目，避免把包挂到无权访问的项目下。
func (a *App) resolvePackageProject(c *gin.Context, u *model.User, projectID uint) bool {
	if projectID == 0 {
		return true
	}
	if !a.canReadProject(u, projectID) {
		forbidden(c, "尚未被授权操作该项目")
		return false
	}
	return true
}

// canUsePackage 判断用户能否使用指定安装包：管理员与审计员不受限，其余只能用自己的上传。
func canUsePackage(u *model.User, pkg *model.Package) bool {
	if u == nil || pkg == nil {
		return false
	}
	if u.Role == model.RoleAdmin || u.Role == model.RoleAuditor {
		return true
	}
	return pkg.UploaderID == u.ID
}

// packageRetentionCutoff 返回保留窗口起点：当天 0 点往前推 packageRetentionDays-1 天（含当天共 3 天）。
func packageRetentionCutoff(now time.Time) time.Time {
	y, m, d := now.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	return start.AddDate(0, 0, -(packageRetentionDays - 1))
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

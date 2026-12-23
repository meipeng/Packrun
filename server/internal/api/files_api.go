package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/pkg/sftp"

	"github.com/packrun/packrun/internal/model"
)

// sftpClient 收敛文件管理用到的 SFTP 能力为薄接口：handler 只依赖它，
// 测试注入 fake 即可覆盖鉴权/审计/错误映射，无需真实 SSH。
type sftpClient interface {
	ReadDir(p string) ([]os.FileInfo, error)
	Stat(p string) (os.FileInfo, error)
	Mkdir(p string) error
	Rename(oldname, newname string) error
	Remove(path string) error
	// OpenReader 打开远端文件读取（下载）；OpenWriter 打开/创建远端文件写入（上传）。
	OpenReader(p string) (io.ReadCloser, error)
	OpenWriter(p string) (io.WriteCloser, error)
	Close() error
}

// realSFTP 包装 *sftp.Client：ReadDir/Stat/Mkdir/Rename/Remove/Close 直接提升，
// 仅文件读写需要显式适配为 io.ReadCloser/io.WriteCloser。
type realSFTP struct{ *sftp.Client }

func (r *realSFTP) OpenReader(p string) (io.ReadCloser, error) { return r.Client.Open(p) }
func (r *realSFTP) OpenWriter(p string) (io.WriteCloser, error) { return r.Client.Create(p) }

// sftpDialOverride 仅测试注入：替换默认的 DialSSH+sftp.NewClient 拨号链路，
// 让 handler 的鉴权/审计/错误映射可在无真实 SSH 的环境下验证。
type sftpDialOverride func(*model.Server) (sftpClient, func(), error)

// fileEditMaxBytes 在线编辑支持的最大文件体积（读取与保存一致）；
// 超过上限请下载后本地编辑再上传。
const fileEditMaxBytes = 256 << 10

// fileEntry 目录列表条目（SFTP 层面的元数据）。
type fileEntry struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"modTime"`
	IsDir   bool      `json:"isDir"`
}

// sanitizeRemotePath SFTP 路径基础校验：拒 NUL、必须绝对路径、Clean 后仍绝对。
// 协议层格式防线；实际越权由 SSH 账号自身的权限边界约束（与登录该服务器等价）。
func sanitizeRemotePath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("路径包含非法字符")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "/"
	}
	if !strings.HasPrefix(raw, "/") {
		return "", errors.New("路径必须是绝对路径")
	}
	cleaned := path.Clean(raw)
	if !strings.HasPrefix(cleaned, "/") {
		return "", errors.New("路径非法")
	}
	return cleaned, nil
}

// requireSSHExecutor 终端/文件能力仅在 SSH 执行器下可用（local 沙箱没有真实主机）。
func (a *App) requireSSHExecutor(c *gin.Context) bool {
	if a.SSH == nil {
		badRequest(c, "该功能仅 SSH 部署模式可用，当前为本地沙箱模式")
		return false
	}
	return true
}

// loadScopedServer 按 :id 加载服务器并校验数据范围；失败时已写出响应。
func (a *App) loadScopedServer(c *gin.Context) (*model.Server, bool) {
	id, _ := strconv.Atoi(c.Param("id"))
	var srv model.Server
	if err := a.DB.First(&srv, id).Error; err != nil {
		notFound(c, "服务器不存在")
		return nil, false
	}
	if !checkServerScope(currentUser(c), srv.ID) {
		forbidden(c, "无权访问该服务器")
		return nil, false
	}
	return &srv, true
}

// verifyFilesOTP 生产环境写操作再认证；非生产环境直接放行。
func (a *App) verifyFilesOTP(c *gin.Context, srv *model.Server, otp string) bool {
	if srv.Env != model.EnvProd {
		return true
	}
	if pass, msg := a.verifyStepUpOTP(currentUser(c), otp); !pass {
		fail(c, http.StatusUnauthorized, CodeOTPRequired, msg)
		return false
	}
	return true
}

// dialServerSFTP 每请求独立拨号（与 ping/probe 一致，不复用长连接）；
// 返回 SFTP 客户端与统一关闭函数。测试可通过 sftpDialOverride 替换拨号链路。
func (a *App) dialServerSFTP(srv *model.Server) (sftpClient, func(), error) {
	if a.sftpDial != nil {
		return a.sftpDial(srv)
	}
	client, err := a.SSH.DialSSH(*srv)
	if err != nil {
		return nil, nil, err
	}
	// UseConcurrentWrites：io.Copy 到远端文件会走 sftp.File.ReadFrom。
	// 默认（不开启）逐包同步写：每 32KiB 等一次 SSH 往返，大文件（几十 MB 的 war/jar）
	// 会把浏览器侧进度停在 100% 很久，看起来像卡死；开启后最多 64 个写请求并发在途，
	// 大文件上传速度提升一个数量级。写入失败时上层会 Remove 远端半截文件，无残留风险。
	sc, err := sftp.NewClient(client, sftp.UseConcurrentWrites(true))
	if err != nil {
		_ = client.Close()
		return nil, nil, err
	}
	return &realSFTP{Client: sc}, func() { _ = sc.Close(); _ = client.Close() }, nil
}

// mapSFTPError 把常见 SFTP 失败转成可读信息；其余原样透出。
func mapSFTPError(err error) (status int, msg string) {
	if errors.Is(err, os.ErrNotExist) {
		return http.StatusNotFound, "路径不存在"
	}
	return http.StatusBadRequest, err.Error()
}

// listServerFiles GET /servers/:id/files?path= — 浏览目录。
func (a *App) listServerFiles(c *gin.Context) {
	srv, okSrv := a.loadScopedServer(c)
	if !okSrv {
		return
	}
	if !a.requireSSHExecutor(c) {
		return
	}
	p, err := sanitizeRemotePath(c.Query("path"))
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	sc, closeSFTP, err := a.dialServerSFTP(srv)
	if err != nil {
		badRequest(c, "SFTP 连接失败："+err.Error())
		return
	}
	defer closeSFTP()

	infos, err := sc.ReadDir(p)
	if err != nil {
		status, msg := mapSFTPError(err)
		fail(c, status, CodeBadRequest, msg)
		return
	}
	entries := make([]fileEntry, 0, len(infos))
	for _, info := range infos {
		entries = append(entries, fileEntry{
			Name:    info.Name(),
			Size:    info.Size(),
			Mode:    info.Mode().String(),
			ModTime: info.ModTime(),
			IsDir:   info.IsDir(),
		})
	}
	ok(c, gin.H{"path": p, "entries": entries})
}

// downloadServerFile GET /servers/:id/files/download?path= — 流式下载。
func (a *App) downloadServerFile(c *gin.Context) {
	srv, okSrv := a.loadScopedServer(c)
	if !okSrv {
		return
	}
	if !a.requireSSHExecutor(c) {
		return
	}
	p, err := sanitizeRemotePath(c.Query("path"))
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	sc, closeSFTP, err := a.dialServerSFTP(srv)
	if err != nil {
		badRequest(c, "SFTP 连接失败："+err.Error())
		return
	}
	defer closeSFTP()

	info, err := sc.Stat(p)
	if err != nil {
		status, msg := mapSFTPError(err)
		fail(c, status, CodeBadRequest, msg)
		return
	}
	if info.IsDir() {
		badRequest(c, "不能下载目录，请打包后再下载")
		return
	}
	rc, err := sc.OpenReader(p)
	if err != nil {
		badRequest(c, "打开远端文件失败："+err.Error())
		return
	}
	defer rc.Close()

	// attachment + nosniff（全局中间件）防内联渲染；UTF-8 文件名走 RFC 5987。
	name := path.Base(p)
	c.Header("Content-Type", "application/octet-stream")
	disp := "attachment; filename=\"" + strings.ReplaceAll(name, "\"", "_") +
		"\"; filename*=UTF-8''" + url.PathEscape(name)
	c.Header("Content-Disposition", disp)
	c.Header("Content-Length", strconv.FormatInt(info.Size(), 10))

	_, copyErr := io.Copy(c.Writer, rc)
	a.audit(c, "file.download", srv.Name+":"+p, map[bool]string{true: "ok", false: "fail"}[copyErr == nil],
		"", "下载文件（"+strconv.FormatInt(info.Size(), 10)+" 字节）", false)
}

// readServerFile GET /servers/:id/files/read?path= — 读取文本文件内容用于在线编辑。
// 仅允许上限内的 UTF-8 文本文件（拒绝 NUL 字节），二进制/超大文件提示走下载。
func (a *App) readServerFile(c *gin.Context) {
	srv, okSrv := a.loadScopedServer(c)
	if !okSrv {
		return
	}
	if !a.requireSSHExecutor(c) {
		return
	}
	p, err := sanitizeRemotePath(c.Query("path"))
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	sc, closeSFTP, err := a.dialServerSFTP(srv)
	if err != nil {
		badRequest(c, "SFTP 连接失败："+err.Error())
		return
	}
	defer closeSFTP()

	info, err := sc.Stat(p)
	if err != nil {
		status, msg := mapSFTPError(err)
		fail(c, status, CodeBadRequest, msg)
		return
	}
	if info.IsDir() {
		badRequest(c, "不能编辑目录")
		return
	}
	if info.Size() > fileEditMaxBytes {
		fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest, "文件超过在线编辑上限 256 KB，请下载后编辑再上传")
		return
	}
	rc, err := sc.OpenReader(p)
	if err != nil {
		badRequest(c, "打开远端文件失败："+err.Error())
		return
	}
	defer rc.Close()

	data, readErr := io.ReadAll(io.LimitReader(rc, fileEditMaxBytes+1))
	if readErr != nil {
		badRequest(c, "读取远端文件失败："+readErr.Error())
		return
	}
	if len(data) > fileEditMaxBytes {
		fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest, "文件超过在线编辑上限 256 KB，请下载后编辑再上传")
		return
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		badRequest(c, "该文件不是文本文件，无法在线编辑")
		return
	}
	a.audit(c, "file.read", srv.Name+":"+p, "ok", "",
		"读取文件内容（"+strconv.Itoa(len(data))+" 字节）", false)
	ok(c, gin.H{"path": p, "content": string(data), "size": len(data)})
}

type fileContentReq struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	OTP     string `json:"otp"`
}

// writeServerFile POST /servers/:id/files/write — 在线编辑保存（整文件覆盖）。
func (a *App) writeServerFile(c *gin.Context) {
	srv, okSrv := a.loadScopedServer(c)
	if !okSrv {
		return
	}
	if !a.requireSSHExecutor(c) {
		return
	}
	var req fileContentReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数不合法")
		return
	}
	if !a.verifyFilesOTP(c, srv, req.OTP) {
		return
	}
	p, err := sanitizeRemotePath(req.Path)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	if len(req.Content) > fileEditMaxBytes {
		fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest, "文件超过在线编辑上限 256 KB，请下载后编辑再上传")
		return
	}
	sc, closeSFTP, err := a.dialServerSFTP(srv)
	if err != nil {
		badRequest(c, "SFTP 连接失败："+err.Error())
		return
	}
	defer closeSFTP()

	wc, err := sc.OpenWriter(p)
	if err != nil {
		badRequest(c, "写入远端文件失败："+err.Error())
		return
	}
	n, writeErr := io.WriteString(wc, req.Content)
	closeErr := wc.Close()
	if writeErr != nil || closeErr != nil {
		msg := "保存失败"
		if writeErr != nil {
			msg = "保存失败：" + writeErr.Error()
		} else if closeErr != nil {
			msg = "保存落盘失败：" + closeErr.Error()
		}
		a.audit(c, "file.edit", srv.Name+":"+p, "fail", "", msg, false)
		fail(c, http.StatusBadRequest, CodeBadRequest, msg)
		return
	}
	a.audit(c, "file.edit", srv.Name+":"+p, "ok", "",
		"在线编辑（"+strconv.Itoa(n)+" 字节）", srv.Env == model.EnvProd)
	ok(c, gin.H{"path": p, "size": n})
}

// uploadServerFile POST /servers/:id/files/upload — multipart 上传。
// 表单字段：path=目标文件的完整绝对路径；file=文件内容；otp=生产环境动态口令。
func (a *App) uploadServerFile(c *gin.Context) {
	srv, okSrv := a.loadScopedServer(c)
	if !okSrv {
		return
	}
	if !a.requireSSHExecutor(c) {
		return
	}
	maxBytes := int64(a.Cfg.Remote.UploadMaxMB) << 20
	if a.Cfg.Remote.UploadMaxMB <= 0 {
		maxBytes = 512 << 20
	}
	// 有 Content-Length 的直接拒绝；chunked 交给 MaxBytesReader 兜底（留 64KiB 表单余量）。
	if c.Request.ContentLength > maxBytes+64<<10 {
		fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest,
			"文件超过单次上传上限 "+strconv.Itoa(a.Cfg.Remote.UploadMaxMB)+" MB")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes+64<<10)
	if err := c.Request.ParseMultipartForm(4 << 20); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "request body too large") ||
			strings.Contains(err.Error(), "MaxBytesReader") {
			fail(c, http.StatusRequestEntityTooLarge, CodeBadRequest,
				"文件超过单次上传上限 "+strconv.Itoa(a.Cfg.Remote.UploadMaxMB)+" MB")
			return
		}
		badRequest(c, "解析上传请求失败："+err.Error())
		return
	}

	if !a.verifyFilesOTP(c, srv, c.PostForm("otp")) {
		return
	}
	dst, err := sanitizeRemotePath(c.PostForm("path"))
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		badRequest(c, "缺少上传文件字段 file")
		return
	}
	defer file.Close()
	// 用 LimitReader 包一层：它携带剩余字节数（N），能让 sftp.File.ReadFrom 识别出文件大小
	// 并启用并发写通道；否则 ≤4MiB 的内存 multipart 文件不暴露 Size/Stat，
	// 即使开启 UseConcurrentWrites 也会退回逐包同步写。
	var src io.Reader = file
	if header != nil && header.Size > 0 {
		src = io.LimitReader(file, header.Size)
	}

	sc, closeSFTP, err := a.dialServerSFTP(srv)
	if err != nil {
		badRequest(c, "SFTP 连接失败："+err.Error())
		return
	}
	defer closeSFTP()

	wc, err := sc.OpenWriter(dst)
	if err != nil {
		badRequest(c, "创建远端文件失败："+err.Error())
		return
	}
	n, copyErr := io.Copy(wc, src)
	closeErr := wc.Close()
	if copyErr != nil || closeErr != nil {
		// 半截文件会污染目标目录，写入失败时删除远端残留。
		_ = sc.Remove(dst)
		msg := "上传失败"
		if copyErr != nil {
			msg = "上传失败：" + copyErr.Error()
		} else if closeErr != nil {
			msg = "上传落盘失败：" + closeErr.Error()
		}
		a.audit(c, "file.upload", srv.Name+":"+dst, "fail", "", msg, false)
		fail(c, http.StatusBadRequest, CodeBadRequest, msg)
		return
	}
	a.audit(c, "file.upload", srv.Name+":"+dst, "ok", "",
		"上传文件（"+strconv.FormatInt(n, 10)+" 字节）", srv.Env == model.EnvProd)
	ok(c, gin.H{"path": dst, "size": n})
}

type fileWriteReq struct {
	Path string `json:"path"`
	OTP  string `json:"otp"`
}

// mkdirServerFile POST /servers/:id/files/mkdir
func (a *App) mkdirServerFile(c *gin.Context) {
	srv, okSrv := a.loadScopedServer(c)
	if !okSrv {
		return
	}
	if !a.requireSSHExecutor(c) {
		return
	}
	var req fileWriteReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数不合法")
		return
	}
	if !a.verifyFilesOTP(c, srv, req.OTP) {
		return
	}
	p, err := sanitizeRemotePath(req.Path)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	sc, closeSFTP, err := a.dialServerSFTP(srv)
	if err != nil {
		badRequest(c, "SFTP 连接失败："+err.Error())
		return
	}
	defer closeSFTP()

	if err := sc.Mkdir(p); err != nil {
		status, msg := mapSFTPError(err)
		a.audit(c, "file.mkdir", srv.Name+":"+p, "fail", "", msg, false)
		fail(c, status, CodeBadRequest, "创建目录失败："+msg)
		return
	}
	a.audit(c, "file.mkdir", srv.Name+":"+p, "ok", "", "创建目录", srv.Env == model.EnvProd)
	ok(c, gin.H{"path": p})
}

type renameReq struct {
	From string `json:"from"`
	To   string `json:"to"`
	OTP  string `json:"otp"`
}

// renameServerFile POST /servers/:id/files/rename
func (a *App) renameServerFile(c *gin.Context) {
	srv, okSrv := a.loadScopedServer(c)
	if !okSrv {
		return
	}
	if !a.requireSSHExecutor(c) {
		return
	}
	var req renameReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数不合法")
		return
	}
	if !a.verifyFilesOTP(c, srv, req.OTP) {
		return
	}
	from, err := sanitizeRemotePath(req.From)
	if err != nil {
		badRequest(c, "原路径"+err.Error())
		return
	}
	to, err := sanitizeRemotePath(req.To)
	if err != nil {
		badRequest(c, "新路径"+err.Error())
		return
	}
	sc, closeSFTP, err := a.dialServerSFTP(srv)
	if err != nil {
		badRequest(c, "SFTP 连接失败："+err.Error())
		return
	}
	defer closeSFTP()

	if err := sc.Rename(from, to); err != nil {
		status, msg := mapSFTPError(err)
		a.audit(c, "file.rename", srv.Name+":"+from, "fail", "", msg, false)
		fail(c, status, CodeBadRequest, "重命名失败："+msg)
		return
	}
	a.audit(c, "file.rename", srv.Name+":"+from, "ok", "",
		"重命名为 "+to, srv.Env == model.EnvProd)
	ok(c, gin.H{"path": to})
}

type deleteReq struct {
	Path      string `json:"path"`
	Recursive bool   `json:"recursive"`
	OTP       string `json:"otp"`
}

// sftpRemoveAll 递归删除：pkg/sftp 未提供 RemoveAll，
// 按 ReadDir 深度优先删除子项后逐层删目录（库内 API 组合，不实现协议）。
func sftpRemoveAll(sc sftpClient, root string) error {
	info, err := sc.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return sc.Remove(root)
	}
	entries, err := sc.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		child := path.Join(root, e.Name())
		if e.IsDir() {
			if err := sftpRemoveAll(sc, child); err != nil {
				return err
			}
		} else if err := sc.Remove(child); err != nil {
			return err
		}
	}
	return sc.Remove(root)
}

// deleteServerFile POST /servers/:id/files/delete — recursive=true 时递归删除。
func (a *App) deleteServerFile(c *gin.Context) {
	srv, okSrv := a.loadScopedServer(c)
	if !okSrv {
		return
	}
	if !a.requireSSHExecutor(c) {
		return
	}
	var req deleteReq
	if err := c.ShouldBindJSON(&req); err != nil {
		badRequest(c, "参数不合法")
		return
	}
	if !a.verifyFilesOTP(c, srv, req.OTP) {
		return
	}
	p, err := sanitizeRemotePath(req.Path)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	if p == "/" {
		badRequest(c, "拒绝删除根目录")
		return
	}
	sc, closeSFTP, err := a.dialServerSFTP(srv)
	if err != nil {
		badRequest(c, "SFTP 连接失败："+err.Error())
		return
	}
	defer closeSFTP()

	var removeErr error
	if req.Recursive {
		removeErr = sftpRemoveAll(sc, p)
	} else {
		removeErr = sc.Remove(p)
	}
	if removeErr != nil {
		status, msg := mapSFTPError(removeErr)
		a.audit(c, "file.delete", srv.Name+":"+p, "fail", "", msg, false)
		fail(c, status, CodeBadRequest, "删除失败："+msg)
		return
	}
	a.audit(c, "file.delete", srv.Name+":"+p, "ok", "",
		map[bool]string{true: "递归删除", false: "删除"}[req.Recursive], srv.Env == model.EnvProd)
	ok(c, gin.H{"deleted": true})
}

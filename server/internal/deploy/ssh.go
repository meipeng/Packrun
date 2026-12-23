package deploy

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/packrun/packrun/internal/model"
)

// HostKeyTrust TOFU 首次信任钩子：由装配层注入，负责把首次握手看到的主机公钥落库并写审计。
// deploy 包不直接访问数据库。
type HostKeyTrust func(srv model.Server, algo, fingerprint, keyBase64 string)

// SecretResolver 可选能力：解密「直接录入」凭据（secret: 前缀的加密存储）。
type SecretResolver interface {
	ResolveSecret(cipher string) (string, error)
}

// SSHDeployer 通过 SSH 把包推送到业务服务器并远程执行脚本。
// 业务服务器无需对公网开放，只要求中控机可达。
type SSHDeployer struct {
	StepDelay  time.Duration
	KnownHosts string // 默认 ~/.ssh/known_hosts
	Insecure   bool   // 仅开发环境：跳过主机指纹校验
	AutoTrust  bool   // TOFU：服务器未登记指纹时，首次连接自动登记
	OnTrust    HostKeyTrust

	// SecretOpener 内置凭据解密函数：装配层注入（secret.Open + 主密钥），
	// 为 nil 时 secret: 凭据不可用。
	SecretOpener func(cipher string) (string, error)
}

// ResolveSecret 实现 SecretResolver 能力（nil 安全）。
func (d *SSHDeployer) ResolveSecret(cipher string) (string, error) {
	if d.SecretOpener == nil {
		return "", errors.New("执行器未配置解密密钥，内置（直接录入）凭据不可用")
	}
	return d.SecretOpener(cipher)
}

// CredentialRefBuiltIn 内置凭据的引用标记：只表示「走加密存储」，不含任何凭据材料。
const CredentialRefBuiltIn = "secret:内置凭据"

// IsBuiltInCredential 判断凭据引用是否指向内置加密存储。
func IsBuiltInCredential(ref string) bool {
	return strings.HasPrefix(strings.TrimSpace(ref), "secret:")
}

// ResolveServerCredential 凭据解析统一入口：secret: 前缀走内置解密，
// 其余走 env:/file: 引用解析。
func ResolveServerCredential(srv model.Server, resolver SecretResolver) (string, error) {
	if IsBuiltInCredential(srv.CredentialRef) {
		if resolver == nil {
			return "", errors.New("当前执行器不支持内置凭据（本地沙箱模式无解密能力）")
		}
		return resolver.ResolveSecret(srv.SecretCipher)
	}
	return ResolveCredential(srv.CredentialRef)
}

func (d *SSHDeployer) Deploy(ctx context.Context, req Request) (retErr error) {
	target, err := NormalizePath(req.Directory.Path)
	if err != nil {
		return err
	}
	if err := checkUnpackedSize(req); err != nil {
		return err
	}

	client, err := d.dial(req.Server)
	if err != nil {
		return err
	}
	defer client.Close()
	// 保活：长耗时步骤（上传/解包/脚本）可能长时间无输出，经 NAT 或 SSH 反向隧道时
	// 空闲连接会被中间设备回收，表现为偶发「远程命令超时」或 EOF。
	stopKeepalive := startSSHKeepalive(client)
	defer stopKeepalive()

	req.Hooks.logf(fmt.Sprintf("已连接 %s@%s:%d", req.Server.Username, req.Server.Host, req.Server.Port))
	remote := &remoteExec{client: client, timeout: 15 * time.Minute}

	var backupPath string
	defer func() {
		if retErr == nil || backupPath == "" {
			return
		}
		req.Hooks.logf("部署失败，正在恢复部署前版本…")
		// 任务取消时原 ctx 已失效，恢复动作使用独立超时，尽量把目标目录还原。
		restoreCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		out, restoreErr := remote.run(restoreCtx, restoreRemoteBackupCommand(target, backupPath))
		if restoreErr != nil {
			msg := strings.TrimSpace(out)
			if msg == "" {
				msg = restoreErr.Error()
			}
			req.Hooks.logf("自动恢复失败：" + msg)
			retErr = fmt.Errorf("%w；自动恢复失败：%v（备份保留在 %s）", retErr, restoreErr, backupPath)
			return
		}
		req.Hooks.logf("已自动恢复部署前版本")
		retErr = fmt.Errorf("%w（已自动恢复部署前版本）", retErr)
	}()

	// 1. 准备目录
	req.beginStep(StepPrepare)
	req.Hooks.stage("prepare", 10)
	if req.skip(StepPrepare) {
		// 续跑：目录上次已就绪；占用阈值也已在首次执行时校验
	} else {
		if out, err := remote.run(ctx, "mkdir -p "+shellQuote(target)); err != nil {
			return fmt.Errorf("创建目录失败: %v %s", err, out)
		}
		req.Hooks.logf("目标目录就绪：" + target)
		if err := pause(ctx, d.StepDelay); err != nil {
			return err
		}

		// 空间阈值：目标目录已占用超过策略上限时，拒绝本次部署
		if req.Directory.MaxSizeMB > 0 {
			out, err := remote.run(ctx, "du -sm "+shellQuote(target)+" 2>/dev/null | cut -f1")
			if err != nil {
				return fmt.Errorf("统计目录占用失败: %v %s", err, out)
			}
			if mb, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil {
				if mb > req.Directory.MaxSizeMB {
					return fmt.Errorf("目标目录已占用 %d MB，超过阈值 %d MB", mb, req.Directory.MaxSizeMB)
				}
				req.Hooks.logf(fmt.Sprintf("目录占用 %d MB / 阈值 %d MB", mb, req.Directory.MaxSizeMB))
			}
		}
	}

	// 2. 前置校验
	if req.PreScript != nil {
		req.beginStep(StepPreCheck)
		req.Hooks.stage("precheck", 15)
		if !req.skip(StepPreCheck) {
			if err := runRemoteScript(ctx, remote, req.Server, target, req.Hooks, req.PreScript); err != nil {
				return err
			}
		}
	}

	// 3. 备份
	req.Hooks.stage("backup", 25)
	switch {
	case req.skip(StepBackup):
		// 续跑：沿用上次执行创建的最近备份，失败自动恢复仍可用
		if out, err := remote.run(ctx, "ls -1dt "+shellQuote(target)+".bak-* 2>/dev/null | head -n1"); err == nil {
			if p := strings.TrimSpace(out); p != "" {
				backupPath = p
				req.Hooks.logf("续跑：沿用最近一次备份 " + filepath.Base(p))
			} else {
				req.Hooks.logf("续跑：无既有备份可沿用（上次执行时目录为空或策略未开启备份）")
			}
		} else {
			req.Hooks.logf("续跑：查询既有备份失败，本次失败时将无法自动恢复")
		}
	case req.Directory.BackupBeforeDeploy:
		req.Hooks.step(StepBackup)
		stamp := time.Now().Format("20060102150405")
		backup := target + ".bak-" + stamp
		cmd := fmt.Sprintf("if [ -n \"$(ls -A %s 2>/dev/null)\" ]; then cp -a %s %s && echo BACKED_UP; else echo EMPTY; fi",
			shellQuote(target), shellQuote(target), shellQuote(backup))
		out, err := remote.run(ctx, cmd)
		if err != nil {
			return fmt.Errorf("备份失败: %v %s", err, out)
		}
		if strings.Contains(out, "BACKED_UP") {
			backupPath = backup
		}
		req.Hooks.logf(strings.TrimSpace(out))
	default:
		req.Hooks.step(StepBackup)
		req.Hooks.logf("目录策略未开启备份，跳过")
	}
	if err := pause(ctx, d.StepDelay); err != nil {
		return err
	}

	// 3. 上传（临时文件按任务号命名，续跑时可复用上次已传完的包）
	req.Hooks.stage("upload", 45)
	safeName := sanitizeName(req.Package.Name)
	if strings.TrimSpace(safeName) == "" || safeName == "." || safeName == ".." {
		return fmt.Errorf("安装包文件名不合法")
	}
	tmp := fmt.Sprintf("/tmp/packrun-%s-%s", sanitizeRef(req.TaskRef, time.Now().Format("20060102150405")), safeName)
	reuseUpload := false
	if req.skip(StepUpload) {
		if out, err := remote.run(ctx, "test -f "+shellQuote(tmp)+" && echo OK || echo MISSING"); err == nil && strings.Contains(out, "OK") {
			reuseUpload = true
			req.Hooks.logf("续跑：安装包在上次尝试中已上传，复用 " + tmp)
		} else {
			req.Hooks.logf("续跑：上次上传的临时包已不存在，重新上传")
		}
	}
	if !reuseUpload {
		req.Hooks.step(StepUpload)
		if err := remote.upload(ctx, req.SourcePath, tmp); err != nil {
			return fmt.Errorf("上传失败: %w", err)
		}
		req.Hooks.logf(fmt.Sprintf("已上传至 %s（%d 字节）", tmp, req.Package.Size))
	}

	// 4. 校验（续跑时也重新执行：确认复用的包文件仍然完整）
	req.Hooks.step(StepVerify)
	req.Hooks.stage("verify", 60)
	out, err := remote.run(ctx, "sha256sum "+shellQuote(tmp))
	if err != nil {
		return fmt.Errorf("校验失败: %v %s", err, out)
	}
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) == 0 {
		return fmt.Errorf("校验失败：远程未返回摘要")
	}
	if fields[0] != req.Package.SHA256 {
		return fmt.Errorf("包校验不一致：期望 %s，实际 %s", req.Package.SHA256, fields[0])
	}
	req.Hooks.logf("SHA256 校验通过")
	if err := pause(ctx, d.StepDelay); err != nil {
		return err
	}

	// 5. 解包/替换
	req.beginStep(StepUnpack)
	req.Hooks.stage("unpack", 75)
	if req.skip(StepUnpack) {
		// 续跑：上次解包已完整完成
	} else if req.Package.Kind == "zip" && req.Directory.PackageMode != model.PackageModeUpload {
		maxBytes, maxEntries := unpackBudget(req)
		// 一次取回完整条目清单：条目数上限、越界路径审查与文件级差异都基于它
		listOut, err := remote.run(ctx, "unzip -Z1 "+shellQuote(tmp))
		if err != nil {
			return fmt.Errorf("读取压缩包条目失败: %v %s", err, listOut)
		}
		entries := splitRemoteEntries(listOut)
		if len(entries) > maxEntries {
			return fmt.Errorf("压缩包条目数 %d 超过上限 %d", len(entries), maxEntries)
		}
		// 拒绝绝对路径与 .. 穿越
		for _, e := range entries {
			if strings.HasPrefix(e, "/") || containsPathTraversal(e) {
				return fmt.Errorf("压缩包内存在越界路径 %s，已拒绝解压", e)
			}
		}
		symlinkCmd := fmt.Sprintf(
			"command -v zipinfo >/dev/null 2>&1 || echo NOZIPINFO; zipinfo -l %s | grep -Eq '^l' && echo SYMLINK || echo SAFE",
			shellQuote(tmp))
		symlinkOut, err := remote.run(ctx, symlinkCmd)
		if err != nil {
			return fmt.Errorf("压缩包符号链接审查失败: %v %s", err, symlinkOut)
		}
		if strings.Contains(symlinkOut, "NOZIPINFO") {
			return fmt.Errorf("目标机缺少 zipinfo，无法完成符号链接安全审查")
		}
		if strings.Contains(symlinkOut, "SYMLINK") {
			return fmt.Errorf("压缩包内不允许符号链接，已拒绝解压")
		}
		// 文件级差异与目录策略约束（收口手册 §21.1）：
		// 「仅新增」对 zip 同样生效；开启「干净替换」时按差异清理包内不存在的旧文件。
		needExisting := req.Manifest != nil || req.Directory.CleanReplace || !req.Directory.AllowOverwrite
		if needExisting {
			existing, ok := listRemoteExistingFiles(ctx, remote, target, req.Hooks)
			switch {
			case !ok && (req.Directory.CleanReplace || !req.Directory.AllowOverwrite):
				return fmt.Errorf("无法列出目标目录现有文件，为避免误删或误判冲突，已拒绝本次发布")
			case ok:
				added, overwritten, stale := diffManifest(existing, entries)
				if !req.Directory.AllowOverwrite && overwritten > 0 {
					return fmt.Errorf("目录策略为「仅新增」，包内 %d 个文件已存在（如 %s），已拒绝解压",
						overwritten, intersectEntries(existing, entries)[0])
				}
				if req.Directory.CleanReplace && len(stale) > 0 {
					if n := removeRemoteFiles(ctx, remote, target, stale, req.Hooks); n > 0 {
						req.Hooks.logf(fmt.Sprintf("干净替换：已清理 %d 个包内不存在的旧文件", n))
					}
				}
				if req.Manifest != nil {
					*req.Manifest = Manifest{
						TotalEntries: len(entries), Added: added, Overwritten: overwritten,
						CleanReplace: req.Directory.CleanReplace,
					}
					req.Manifest.applyManifestLimits(stale)
				}
			default:
				req.Hooks.logf("列出目标目录现有文件失败，本次发布不生成文件差异清单")
			}
		}
		blocks := maxBytes / 1024
		if blocks < 1 {
			blocks = 1
		}
		unzipCmd := fmt.Sprintf("ulimit -f %d; unzip -o -q %s -d %s", blocks, shellQuote(tmp), shellQuote(target))
		out, err := remote.run(ctx, "sh -c "+shellQuote(unzipCmd))
		if err != nil {
			return fmt.Errorf("解压失败: %v %s", err, out)
		}
		// 解压后复核目录占用，ulimit 之外再兜一层。
		if req.Directory.MaxSizeMB > 0 {
			duOut, duErr := remote.run(ctx, "du -sm "+shellQuote(target)+" 2>/dev/null | cut -f1")
			if duErr != nil {
				remote.run(ctx, "rm -f "+shellQuote(tmp))
				return fmt.Errorf("解压后统计目录占用失败: %v %s", duErr, duOut)
			}
			if mb, convErr := strconv.Atoi(strings.TrimSpace(duOut)); convErr == nil && mb > req.Directory.MaxSizeMB {
				remote.run(ctx, "rm -f "+shellQuote(tmp))
				return fmt.Errorf("解压后目录占用 %d MB，超过阈值 %d MB，请人工检查目标目录", mb, req.Directory.MaxSizeMB)
			}
		}
		req.Hooks.logf("已解压到目标目录")
	} else {
		dst := filepath.Join(target, safeName)
		if !req.Directory.AllowOverwrite {
			if out, err := remote.run(ctx, "test -e "+shellQuote(dst)+" && echo EXISTS || echo FREE"); err == nil && strings.Contains(out, "EXISTS") {
				return fmt.Errorf("目标已存在 %s，且目录策略禁止覆盖", dst)
			}
		}
		if out, err := remote.run(ctx, fmt.Sprintf("mv -f %s %s", shellQuote(tmp), shellQuote(dst))); err != nil {
			return fmt.Errorf("替换制品失败: %v %s", err, out)
		}
		if req.Package.Kind == "zip" {
			req.Hooks.logf("已上传压缩包 " + dst)
		} else {
			req.Hooks.logf("已替换制品 " + dst)
		}
	}
	remote.run(ctx, "rm -f "+shellQuote(tmp))

	// 7. 后置脚本
	req.beginStep(StepScript)
	req.Hooks.stage("script", 90)
	switch {
	case req.skip(StepScript):
		// 续跑：上次已执行成功
	case req.Script == nil:
		req.Hooks.logf("未绑定部署后脚本，跳过")
	default:
		if err := runRemoteScript(ctx, remote, req.Server, target, req.Hooks, req.Script); err != nil {
			return err
		}
	}

	// 8. 清理超出保留版本的备份
	if req.Directory.BackupBeforeDeploy {
		keep := req.Directory.KeepReleases
		pruned, err := pruneRemoteBackups(ctx, remote, target, keep)
		switch {
		case err != nil:
			req.Hooks.logf("清理过期备份失败：" + err.Error())
		case pruned > 0:
			req.Hooks.logf(fmt.Sprintf("已清理 %d 个过期备份（保留 %d 版）", pruned, keep))
		}
	}

	req.Hooks.stage("done", 100)
	return nil
}

// runRemoteScript 在目标部署目录内执行脚本：
//   - 脚本先 base64 解码落成临时文件再交给解释器，不再用管道喂给 sh，
//     保留 shebang（bash 脚本不再被 dash 误执行），也避免脚本内读 stdin 吃掉脚本内容；
//   - 无 shebang 时优先 bash（目标机未安装则回退 sh）；
//   - 以登录 shell（bash -l / sh -l）启动，尽量还原人工登录时的 PATH 等环境；
//   - 输出逐行实时回传并实时写库，同时下发 keepalive，长脚本不会看起来像卡死；
//   - 脚本输出落远程日志文件再由 tail 转出，脚本拉起的后台进程不会占住 SSH 会话导致挂起；
//   - 外层等待时间跟随脚本 TimeoutSec（原固定 15 分钟会误杀配置了更长超时的脚本）。
func runRemoteScript(ctx context.Context, remote *remoteExec, srv model.Server, target string, hooks Hooks, script *model.Script) error {
	timeout := script.TimeoutSec
	if timeout <= 0 {
		timeout = 120
	}
	hooks.logf(fmt.Sprintf("执行脚本「%s」v%d，超时 %ds", script.Name, script.Version, timeout))
	for _, line := range strings.Split(strings.TrimSpace(script.Content), "\n") {
		hooks.logf("  | " + line)
	}
	cmd := buildRemoteScriptCommand(script, srv, target, timeout)
	limit := time.Duration(timeout)*time.Second + 30*time.Second
	out, err := remote.runStream(ctx, cmd, limit, func(line string) {
		hooks.logf("  | " + line)
	})
	if err != nil {
		var ee *ssh.ExitError
		if errors.As(err, &ee) {
			switch ee.ExitStatus() {
			case 124:
				return fmt.Errorf("脚本「%s」执行超时（超过 %ds）: %w", script.Name, timeout, err)
			case 127:
				return fmt.Errorf("脚本「%s」执行失败：命令或解释器不存在（退出码 127）: %w%s", script.Name, err, lastOutputHint(out))
			default:
				return fmt.Errorf("脚本「%s」执行失败（退出码 %d）: %w", script.Name, ee.ExitStatus(), err)
			}
		}
		return fmt.Errorf("脚本「%s」执行失败: %w%s", script.Name, err, lastOutputHint(out))
	}
	hooks.logf(fmt.Sprintf("脚本「%s」执行完成", script.Name))
	return nil
}

// lastOutputHint 在错误信息末尾附带一小段末尾输出，任务列表里也能直接看到失败线索。
func lastOutputHint(out string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return ""
	}
	const maxLen = 400
	if len(out) > maxLen {
		out = "…" + out[len(out)-maxLen:]
	}
	return "；输出末尾：" + out
}

// buildRemoteScriptCommand 生成远程执行命令：脚本内容 base64 解码为临时文件后，
// 按 shebang 选择解释器执行；RunAs 与 SSH 用户不同时通过 sudo -n 切换。
func buildRemoteScriptCommand(script *model.Script, srv model.Server, target string, timeout int) string {
	interp := parseScriptInterpreter(script.Content)
	encoded := base64.StdEncoding.EncodeToString([]byte(script.Content))

	mode := "600"
	if script.RunAs != "" && script.RunAs != srv.Username {
		mode = "644"
	}

	var selectShell string
	switch {
	case interp == "":
		// 未声明 shebang：优先 bash（脚本常用 pipefail 等 bash 语法），缺失时回退 sh。
		selectShell = `if command -v bash >/dev/null 2>&1; then PB_BIN="bash -l"; elif command -v sh >/dev/null 2>&1; then PB_BIN="sh"; else echo "目标机未找到 bash/sh 解释器" >&2; rm -f "$SF"; exit 127; fi`
	default:
		// shebang 指定了 /usr/bin/env 时允许缺省查找；显式路径按 basename 用 command -v 查找，
		// 这样不同发行版路径差异（/bin 与 /usr/bin 合并）不会误伤。
		// bash 以登录 shell 启动以加载 profile 中的 PATH；sh 不假设支持非标准的 -l。
		args := ""
		if interp == "bash" {
			args = " -l"
		}
		selectShell = fmt.Sprintf(`command -v %s >/dev/null 2>&1 || { echo "脚本声明需要解释器 %s，但目标机未找到" >&2; rm -f "$SF"; exit 127; }; PB_BIN=%s`,
			shellQuote(interp), interp, shellQuote(interp+args))
	}

	runPrefix := "$PB_BIN"
	if script.RunAs != "" && script.RunAs != srv.Username {
		runPrefix = "sudo -n -u " + shellQuote(script.RunAs) + " $PB_BIN"
	}

	return fmt.Sprintf(`SF=$(mktemp /tmp/packrun-script.XXXXXX) || { echo "创建远程脚本临时文件失败" >&2; exit 1; }
LOG="${SF}.log"
echo %s | base64 -d > "$SF" || { echo "脚本内容解码失败" >&2; rm -f "$SF"; exit 1; }
chmod %s "$SF"
cd %s || { rm -f "$SF"; exit 1; }
%s
# 脚本输出写入远程日志文件，后台子进程（如 update.sh 用 nohup 拉起的 java）只继承日志文件 fd，
# 不再占住 SSH 会话的 stdout/stderr：否则脚本主进程早已结束，会话仍要等到超时才关闭。
case "$(tail --version 2>/dev/null)" in
  *GNU*)
    timeout -k 5 %d %s "$SF" > "$LOG" 2>&1 < /dev/null &
    PB_CHILD=$!
    tail -n +1 -f --pid="$PB_CHILD" "$LOG" 2>/dev/null &
    PB_TAIL=$!
    wait "$PB_CHILD"; rc=$?
    wait "$PB_TAIL" 2>/dev/null
    ;;
  *)
    timeout -k 5 %d %s "$SF" > "$LOG" 2>&1 < /dev/null
    rc=$?
    cat "$LOG" 2>/dev/null
    ;;
esac
rm -f "$SF" "$LOG"
exit $rc`, encoded, mode, shellQuote(target), selectShell,
		timeout, runPrefix, timeout, runPrefix)
}

// parseScriptInterpreter 从 shebang 解析解释器命令名：
//   - "#!/bin/bash" → "bash"；
//   - "#!/usr/bin/env bash" / "#!/usr/bin/env -S bash -e" → "bash"；
//   - 无 shebang（或不是 #! 开头）→ ""，表示由执行器默认选择。
func parseScriptInterpreter(content string) string {
	line := content
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff")) // 去掉可能的 UTF-8 BOM 与 \r
	if !strings.HasPrefix(line, "#!") {
		return ""
	}
	fields := strings.Fields(strings.TrimPrefix(line, "#!"))
	if len(fields) == 0 {
		return ""
	}
	first := filepath.Base(fields[0])
	if first == "env" {
		// 跳过 env 的选项（如 -S）与 KEY=VAL，取第一个像命令名的参数。
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "-") || strings.Contains(f, "=") {
				continue
			}
			return filepath.Base(f)
		}
		return ""
	}
	return first
}

// restoreRemoteBackupCommand 用备份目录换回目标目录。
// 失败现场先改名保留，恢复成功后再删除；恢复失败时现场与备份都保留，便于人工处理。
func restoreRemoteBackupCommand(target, backup string) string {
	failed := target + ".failed-" + time.Now().Format("20060102150405.000000000")
	return fmt.Sprintf(
		"if [ -e %s ]; then mv %s %s; fi; mv %s %s && rm -rf %s",
		shellQuote(target), shellQuote(target), shellQuote(failed),
		shellQuote(backup), shellQuote(target), shellQuote(failed),
	)
}

// pruneRemoteBackups 只保留最近 keep 个 <target>.bak-* 备份，返回清理数量。
func pruneRemoteBackups(ctx context.Context, remote *remoteExec, target string, keep int) (int, error) {
	if keep < 0 {
		keep = 0
	}
	cmd := fmt.Sprintf("ls -1dt %s 2>/dev/null | tail -n +%d | while IFS= read -r p; do rm -rf \"$p\" && echo \"$p\"; done",
		shellQuote(target)+".bak-*", keep+1)
	out, err := remote.run(ctx, cmd)
	if err != nil {
		return 0, err
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return 0, nil
	}
	return len(strings.Split(out, "\n")), nil
}

// DialSSH 建立到目标服务器的 SSH 连接：凭据解析、认证与主机指纹校验复用现有 dial 逻辑。
// 供终端/SFTP 等交互功能复用，调用方负责关闭连接。
func (d *SSHDeployer) DialSSH(srv model.Server) (*ssh.Client, error) {
	return d.dial(srv)
}

func (d *SSHDeployer) dial(srv model.Server) (*ssh.Client, error) {
	credential, err := ResolveServerCredential(srv, d)
	if err != nil {
		return nil, err
	}

	var authMethod ssh.AuthMethod
	if srv.AuthType == "password" {
		authMethod = ssh.Password(credential)
	} else {
		signer, err := ssh.ParsePrivateKey([]byte(credential))
		if err != nil {
			return nil, fmt.Errorf("解析私钥失败: %w", err)
		}
		authMethod = ssh.PublicKeys(signer)
	}

	cfg := &ssh.ClientConfig{
		User:            srv.Username,
		Auth:            []ssh.AuthMethod{authMethod},
		HostKeyCallback: d.hostKeyCallbackFor(srv),
		Timeout:         10 * time.Second,
	}

	addr := net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port))
	return ssh.Dial("tcp", addr, cfg)
}

// hostKeyCallbackFor 按服务器选择主机指纹校验策略：
// 已登记指纹 → 严格比对；未登记且 TOFU 开启 → 首次信任并异步落库；
// 否则回退中控机 known_hosts 文件（存量兼容）。
func (d *SSHDeployer) hostKeyCallbackFor(srv model.Server) ssh.HostKeyCallback {
	if d.Insecure {
		return ssh.InsecureIgnoreHostKey()
	}
	if srv.HostKeyFingerprint != "" {
		expectAlgo, expectFP := srv.HostKeyAlgo, srv.HostKeyFingerprint
		return func(_ string, _ net.Addr, key ssh.PublicKey) error {
			fp := ssh.FingerprintSHA256(key)
			if fp == expectFP && (expectAlgo == "" || key.Type() == expectAlgo) {
				return nil
			}
			return fmt.Errorf("主机指纹不匹配：登记 %s（%s），实际 %s（%s）。服务器可能已重建或存在中间人风险；若确认服务器已重建，请在「服务器管理 → 指纹」中清除后重新检测",
				expectFP, orDefault(expectAlgo, "未知"), fp, key.Type())
		}
	}
	if d.AutoTrust && d.OnTrust != nil {
		return func(_ string, _ net.Addr, key ssh.PublicKey) error {
			algo := key.Type()
			fp := ssh.FingerprintSHA256(key)
			keyB64 := base64.StdEncoding.EncodeToString(key.Marshal())
			go d.OnTrust(srv, algo, fp, keyB64)
			return nil
		}
	}
	return d.knownHostsCallback()
}

// knownHostsCallback 回退到中控机 known_hosts 文件的存量校验方式。
func (d *SSHDeployer) knownHostsCallback() ssh.HostKeyCallback {
	path := d.KnownHosts
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".ssh", "known_hosts")
	}
	cb, err := knownhosts.New(path)
	if err != nil {
		// 无 known_hosts 时拒绝连接，避免静默信任未知主机
		return func(_ string, _ net.Addr, _ ssh.PublicKey) error {
			return fmt.Errorf("无法加载 known_hosts（%s）：%v；请在「服务器管理」中对目标服务器执行检测以自动登记主机指纹，或仅在开发环境设置 PACKRUN_SSH_INSECURE=1", path, err)
		}
	}
	return cb
}

// HostKeyInfo 是一次主机指纹采集的结果。
type HostKeyInfo struct {
	Algo        string `json:"algo"`        // 公钥算法，如 ssh-ed25519
	Fingerprint string `json:"fingerprint"` // SHA256:...
	Pinned      bool   `json:"pinned"`      // 库中是否已登记指纹
	Matched     bool   `json:"matched"`     // 本次采集与登记指纹是否一致（未登记时恒为 true）
}

// ProbeHostKey 与目标机完成一次 SSH 握手并返回其主机公钥指纹。
// 指纹在握手阶段交换、先于认证完成，因此凭据无效时仍能拿到指纹。
// 已登记指纹不匹配时返回 Matched=false 而不是直接报错，便于管理员判断后处置。
func (d *SSHDeployer) ProbeHostKey(_ context.Context, srv model.Server) (*HostKeyInfo, error) {
	var captured *HostKeyInfo
	callback := func(_ string, _ net.Addr, key ssh.PublicKey) error {
		fp := ssh.FingerprintSHA256(key)
		matched := true
		if srv.HostKeyFingerprint != "" {
			matched = fp == srv.HostKeyFingerprint &&
				(srv.HostKeyAlgo == "" || key.Type() == srv.HostKeyAlgo)
		}
		captured = &HostKeyInfo{
			Algo:        key.Type(),
			Fingerprint: fp,
			Pinned:      srv.HostKeyFingerprint != "",
			Matched:     matched,
		}
		return nil
	}

	cfg := &ssh.ClientConfig{
		User:            srv.Username,
		Auth:            []ssh.AuthMethod{}, // 只握手不认证；认证失败不影响指纹采集
		HostKeyCallback: callback,
		Timeout:         10 * time.Second,
	}
	addr := net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port))
	client, dialErr := ssh.Dial("tcp", addr, cfg)
	if client != nil {
		client.Close()
	}
	if captured == nil {
		if dialErr == nil {
			dialErr = errors.New("握手未返回主机公钥")
		}
		return nil, fmt.Errorf("采集主机指纹失败: %w", dialErr)
	}
	return captured, nil
}

// InspectCredential 自检凭据能否被运行时解析：内置凭据验证可解密，
// key 类型额外验证私钥可解析且不带 passphrase。返回可读的检查描述，失败时返回错误。
func InspectCredential(srv model.Server, resolver SecretResolver) (string, error) {
	credential, err := ResolveServerCredential(srv, resolver)
	if err != nil {
		return "", err
	}
	if srv.AuthType == "password" {
		if IsBuiltInCredential(srv.CredentialRef) {
			return "内置口令可解密", nil
		}
		return "口令引用可解析", nil
	}
	signer, err := ssh.ParsePrivateKey([]byte(credential))
	if err != nil {
		var pp *ssh.PassphraseMissingError
		if errors.As(err, &pp) {
			return "", errors.New("私钥已加密（需要 passphrase），中控无交互流程无法使用；请改用无 passphrase 的密钥")
		}
		return "", fmt.Errorf("私钥解析失败: %w", err)
	}
	return fmt.Sprintf("凭据可解析（%s 私钥）", signer.PublicKey().Type()), nil
}

// ResolveCredential 只接受引用，绝不把明文写进数据库。
// 支持 env:NAME 与 file:/abs/or/~/path 两种形式。
func ResolveCredential(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimPrefix(ref, "env:")
		v := os.Getenv(name)
		if v == "" {
			return "", fmt.Errorf("环境变量 %s 为空，无法解析凭据", name)
		}
		return v, nil
	case strings.HasPrefix(ref, "file:"):
		path := strings.TrimPrefix(ref, "file:")
		if strings.HasPrefix(path, "~/") {
			home, _ := os.UserHomeDir()
			path = filepath.Join(home, path[2:])
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("读取凭据文件失败: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	default:
		return "", fmt.Errorf("不支持的凭据引用 %q，请使用 env: 或 file: 前缀", ref)
	}
}

// LocalSSHKey 中控机上可用于 SSH 认证的私钥候选（仅元数据，绝不包含私钥内容）。
type LocalSSHKey struct {
	Ref         string `json:"ref"`         // file:~/.ssh/id_ed25519
	Path        string `json:"path"`        // /home/packrun/.ssh/id_ed25519
	KeyType     string `json:"keyType"`     // ssh-ed25519
	Fingerprint string `json:"fingerprint"` // SHA256:...
	Usable      bool   `json:"usable"`
	Reason      string `json:"reason,omitempty"`
}

// LocalSSHKeyScan 中控机 ~/.ssh 私钥扫描结果。
type LocalSSHKeyScan struct {
	Dir  string        `json:"dir"`
	Keys []LocalSSHKey `json:"keys"`
}

// ScanLocalSSHKeys 扫描 packrund 运行账号的 ~/.ssh，返回可复用的私钥引用。
// 只读取元数据（路径/算法/指纹），不返回私钥内容，也不接受调用方传入任意路径。
func ScanLocalSSHKeys() (LocalSSHKeyScan, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return LocalSSHKeyScan{}, errors.New("无法确定 packrund 运行账号的 home 目录")
	}
	dir := filepath.Join(home, ".ssh")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return LocalSSHKeyScan{Dir: dir, Keys: []LocalSSHKey{}}, nil
		}
		return LocalSSHKeyScan{}, fmt.Errorf("读取 %s 失败: %w", dir, err)
	}

	skipNames := map[string]bool{
		"authorized_keys": true, "config": true,
		"known_hosts": true, "known_hosts.old": true,
	}
	keys := make([]LocalSSHKey, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasSuffix(name, ".pub") || skipNames[name] {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			continue
		}
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		key := LocalSSHKey{Ref: "file:~/.ssh/" + name, Path: path}
		signer, err := ssh.ParsePrivateKey(data)
		if err != nil {
			var pp *ssh.PassphraseMissingError
			if errors.As(err, &pp) {
				key.Usable = false
				key.Reason = "私钥已加密（需要 passphrase），中控无交互流程无法使用"
				keys = append(keys, key)
			}
			continue
		}
		pub := signer.PublicKey()
		key.Usable = true
		key.KeyType = pub.Type()
		key.Fingerprint = ssh.FingerprintSHA256(pub)
		keys = append(keys, key)
	}

	keyRank := func(t string) int {
		switch t {
		case "ssh-ed25519":
			return 0
		case "ssh-ecdsa", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521":
			return 1
		case "ssh-rsa":
			return 2
		default:
			return 3
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Usable != keys[j].Usable {
			return keys[i].Usable
		}
		if keyRank(keys[i].KeyType) != keyRank(keys[j].KeyType) {
			return keyRank(keys[i].KeyType) < keyRank(keys[j].KeyType)
		}
		return keys[i].Path < keys[j].Path
	})
	return LocalSSHKeyScan{Dir: dir, Keys: keys}, nil
}

// ---------- 远程执行辅助 ----------

// keepaliveInterval 部署期间向目标机发送 keepalive 请求的间隔。
var keepaliveInterval = 30 * time.Second

// startSSHKeepalive 在部署期间周期发送 keepalive@openssh.com 全局请求：
// 长步骤（大包上传、长时间无输出的脚本）即使没有业务流量，也能让 NAT / 反向隧道
// 与 sshd 保持连接活跃，避免空闲超时导致「远程命令超时」或连接被重置。
func startSSHKeepalive(client *ssh.Client) func() {
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(keepaliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				// 服务端可能不支持该扩展，返回 false 属正常；只有连接层错误才停止。
				// 不等待本轮请求返回：对端失联导致 SendRequest 阻塞时，由调用方关闭连接解除。
				if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
					return
				}
			}
		}
	}()
	return func() { once.Do(func() { close(stop) }) }
}

type remoteExec struct {
	client  *ssh.Client
	timeout time.Duration
}

// maxRemoteScriptOutput 错误提示与日志缓冲保留的最大远程输出字节数。
const maxRemoteScriptOutput = 64 << 10

// runStream 执行远程命令并把 stdout/stderr 逐行实时回调给 onLine。
// limit 为外层等待上限（<=0 时用 remoteExec.timeout）；超时后会尝试杀死会话并关闭通道。
// 返回的完整输出仅保留头部 maxRemoteScriptOutput 字节，避免超长输出撑爆内存。
func (r *remoteExec) runStream(ctx context.Context, cmd string, limit time.Duration, onLine func(string)) (string, error) {
	if limit <= 0 {
		limit = r.timeout
	}
	session, err := r.client.NewSession()
	if err != nil {
		return "", err
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		_ = session.Close()
		return "", err
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		_ = session.Close()
		return "", err
	}
	if err := session.Start(cmd); err != nil {
		_ = session.Close()
		return "", err
	}

	var mu sync.Mutex
	var out strings.Builder
	appendLine := func(line string) {
		mu.Lock()
		if remain := maxRemoteScriptOutput - out.Len(); remain > 0 {
			if len(line) > remain {
				line = line[:remain]
			}
			out.WriteString(line)
			out.WriteByte('\n')
		}
		mu.Unlock()
		if onLine != nil {
			onLine(line)
		}
	}
	snapshot := func() string {
		mu.Lock()
		defer mu.Unlock()
		return out.String()
	}

	var wg sync.WaitGroup
	readLines := func(rd io.Reader) {
		defer wg.Done()
		sc := bufio.NewScanner(rd)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			appendLine(sc.Text())
		}
		// 读取剩余内容（超长行/非法行），至少保证管道被读完，不阻塞 session 结束。
		_, _ = io.Copy(io.Discard, rd)
	}
	wg.Add(2)
	go readLines(stdout)
	go readLines(stderr)

	done := make(chan error, 1)
	go func() {
		wg.Wait()
		done <- session.Wait()
	}()

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		return snapshot(), ctx.Err()
	case <-timer.C:
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		return snapshot(), fmt.Errorf("远程命令超时（超过 %s）", limit)
	case err := <-done:
		return snapshot(), err
	}
}

func (r *remoteExec) run(ctx context.Context, cmd string) (string, error) {
	session, err := r.client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()

	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := session.CombinedOutput(cmd)
		done <- result{out: out, err: err}
	}()

	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		return "", ctx.Err()
	case <-time.After(r.timeout):
		_ = session.Signal(ssh.SIGKILL)
		return "", fmt.Errorf("远程命令超时")
	case res := <-done:
		return string(res.out), res.err
	}
}

func (r *remoteExec) upload(ctx context.Context, local, remote string) error {
	session, err := r.client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()

	session.Stdin = f
	done := make(chan error, 1)
	go func() {
		done <- session.Run("cat > " + shellQuote(remote))
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func sanitizeName(name string) string {
	name = filepath.Base(name)
	return strings.ReplaceAll(name, " ", "_")
}

func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

var _ Deployer = (*SSHDeployer)(nil)

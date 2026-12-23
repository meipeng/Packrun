package deploy

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/packrun/packrun/internal/model"
)

func TestParseScriptInterpreter(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"bash shebang", "#!/bin/bash\necho hi\n", "bash"},
		{"env bash", "#!/usr/bin/env bash\necho hi\n", "bash"},
		{"env -S bash", "#!/usr/bin/env -S bash -e\necho hi\n", "bash"},
		{"sh shebang", "#!/bin/sh\necho hi\n", "sh"},
		{"python shebang", "#!/usr/bin/python3\nprint(1)\n", "python3"},
		{"crlf bash shebang", "#!/bin/bash\r\necho hi\r\n", "bash"},
		{"no shebang", "echo hi\n", ""},
		{"shebang with leading blank", "\n#!/bin/bash\necho hi\n", ""},
		{"bom then shebang", "\ufeff#!/bin/bash\necho hi\n", "bash"},
		{"env without name", "#!/usr/bin/env\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseScriptInterpreter(tc.content); got != tc.want {
				t.Fatalf("parseScriptInterpreter(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}

func TestBuildRemoteScriptCommand(t *testing.T) {
	srv := model.Server{Username: "deploy"}
	script := &model.Script{Name: "s", Content: "#!/bin/bash\nset -euo pipefail\necho ok\n"}

	cmd := buildRemoteScriptCommand(script, srv, "/opt/app", 90)
	for _, want := range []string{
		"mktemp /tmp/packrun-script.XXXXXX",
		"chmod 600 \"$SF\"",
		"cd '/opt/app'",
		"bash -l",
		"timeout -k 5 90 $PB_BIN \"$SF\" > \"$LOG\" 2>&1 < /dev/null",
		"tail -n +1 -f --pid=\"$PB_CHILD\" \"$LOG\"",
		"rm -f \"$SF\" \"$LOG\"",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("命令缺少片段 %q:\n%s", want, cmd)
		}
	}

	// RunAs 与登录用户不同：通过 sudo -n 切换，临时脚本需可被目标用户读取。
	script.RunAs = "appuser"
	sudoCmd := buildRemoteScriptCommand(script, srv, "/opt/app", 90)
	for _, want := range []string{
		"chmod 644 \"$SF\"",
		"sudo -n -u 'appuser' $PB_BIN",
	} {
		if !strings.Contains(sudoCmd, want) {
			t.Errorf("sudo 命令缺少片段 %q:\n%s", want, sudoCmd)
		}
	}

	// 未声明 shebang 时默认优先 bash，缺失回退 sh。
	script.Content = "echo ok\n"
	script.RunAs = ""
	defaultCmd := buildRemoteScriptCommand(script, srv, "/opt/app", 90)
	if !strings.Contains(defaultCmd, `PB_BIN="bash -l"`) || !strings.Contains(defaultCmd, `PB_BIN="sh"`) {
		t.Errorf("默认解释器应优先 bash 并回退 sh:\n%s", defaultCmd)
	}
}

// TestBuildRemoteScriptCommandExecutesBashSyntax 在具备 timeout/base64 的本机直接执行生成的命令，
// 验证 bash 专属语法（set -o pipefail / [[ ]]）与实时输出回调都能正常工作。
func TestBuildRemoteScriptCommandExecutesBashSyntax(t *testing.T) {
	for _, bin := range []string{"bash", "base64", "mktemp"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("缺少 %s，跳过本机命令执行验证", bin)
		}
	}
	extraPath := ""
	if _, err := exec.LookPath("timeout"); err != nil {
		// macOS 默认无 coreutils timeout：放入一个等价 shim 仅用于校验命令拼装语法。
		shimDir := t.TempDir()
		shim := "#!/bin/sh\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in\n    -k) shift 2 ;;\n    -*) shift ;;\n    *) break ;;\n  esac\ndone\nshift\nexec \"$@\"\n"
		if err := os.WriteFile(shimDir+"/timeout", []byte(shim), 0o755); err != nil {
			t.Fatalf("写入 timeout shim 失败: %v", err)
		}
		extraPath = shimDir + string(os.PathListSeparator) + os.Getenv("PATH")
	}

	dir := t.TempDir()
	srv := model.Server{Username: "tester"}
	script := &model.Script{
		Name:       "bash-only",
		Content:    "#!/bin/bash\nset -euo pipefail\nname=$(basename \"$PWD\")\n[[ \"$name\" == \"$(basename " + shellQuote(dir) + ")\" ]] || exit 3\necho hello-from-script\n",
		TimeoutSec: 10,
	}
	cmd := buildRemoteScriptCommand(script, srv, dir, 10)

	// 本机没有 SSH 服务端，直接用 sh -c 执行同一条远程命令，等价于远端 shell 解析。
	c := exec.Command("sh", "-c", cmd)
	if extraPath != "" {
		c.Env = append(os.Environ(), "PATH="+extraPath)
	}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("执行生成命令失败: %v\n输出: %s\n命令:\n%s", err, out, cmd)
	}
	if !strings.Contains(string(out), "hello-from-script") {
		t.Fatalf("脚本输出缺失，实际输出: %q", out)
	}

	// 典型「重启应用」脚本：update.sh 用后台方式拉起常驻进程且不关闭输出继承时，
	// 旧实现会让 SSH 会话一直挂到超时。这里验证主脚本结束后命令能立即返回。
	bgScript := &model.Script{
		Name:       "restart-app",
		Content:    "#!/bin/bash\necho before-start\nsleep 5 &\necho after-start\n",
		TimeoutSec: 10,
	}
	bgCmd := buildRemoteScriptCommand(bgScript, srv, dir, 10)
	start := time.Now()
	c2 := exec.Command("sh", "-c", bgCmd)
	if extraPath != "" {
		c2.Env = append(os.Environ(), "PATH="+extraPath)
	}
	out2, err := c2.CombinedOutput()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("后台进程脚本执行失败: %v\n输出: %s", err, out2)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("主脚本已结束但命令仍被后台进程挂住，耗时 %s（输出: %s）", elapsed, out2)
	}
	for _, want := range []string{"before-start", "after-start"} {
		if !strings.Contains(string(out2), want) {
			t.Errorf("后台进程脚本输出缺少 %q，实际输出: %q", want, out2)
		}
	}
}

// TestRunStreamStreamsLines 用进程内 fake SSH 服务端验证逐行输出与命令成功返回。
func TestRunStreamStreamsLines(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("缺少 sh")
	}
	srv := startFakeSSHServer(t, "line-1\nline-2\n")
	_, portStr, err := net.SplitHostPort(srv.addr())
	if err != nil {
		t.Fatalf("解析 fake SSH 地址失败: %v", err)
	}
	var port int
	if _, err := fmt.Sscan(portStr, &port); err != nil {
		t.Fatalf("解析 fake SSH 端口失败: %v", err)
	}
	t.Setenv("PACKRUN_FAKE_SSH_PW", "pw")
	d := &SSHDeployer{Insecure: true}
	mdl := newFakeServerModel(port)

	client, err := d.dial(mdl)
	if err != nil {
		t.Fatalf("连接 fake SSH 失败: %v", err)
	}
	defer client.Close()
	remote := &remoteExec{client: client, timeout: 5 * time.Second}
	var lines []string
	out, err := remote.runStream(context.Background(), "echo hi", 5*time.Second, func(l string) {
		lines = append(lines, l)
	})
	if err != nil {
		t.Fatalf("runStream 失败: %v", err)
	}
	if len(lines) != 2 || lines[0] != "line-1" || lines[1] != "line-2" {
		t.Fatalf("实时回调行不符: %#v", lines)
	}
	if !strings.Contains(out, "line-1") {
		t.Fatalf("汇总输出缺失: %q", out)
	}
}

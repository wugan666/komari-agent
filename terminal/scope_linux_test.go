//go:build linux

package terminal

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func init() {
	// 其他测试的结果不该取决于测试进程自己是不是跑在某个 systemd 服务里
	scopeBusFor = func() *scopeBus { return nil }
}

func TestSystemdServicePath(t *testing.T) {
	cases := []struct {
		cgroup string
		want   string
	}{
		{"0::/system.slice/komari-agent.service\n", "/system.slice/komari-agent.service"},
		{
			"0::/user.slice/user-1000.slice/user@1000.service/app.slice/komari-agent.service\n",
			"/user.slice/user-1000.slice/user@1000.service/app.slice/komari-agent.service",
		},
		{
			"12:pids:/system.slice/komari-agent.service\n1:name=systemd:/system.slice/komari-agent.service\n0::/system.slice/komari-agent.service\n",
			"/system.slice/komari-agent.service",
		},
		{"12:pids:/user.slice\n1:name=systemd:/system.slice/komari-agent.service\n", "/system.slice/komari-agent.service"},
		// 手动在登录会话里启动
		{"0::/user.slice/user-0.slice/session-12.scope\n", ""},
		{"0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-foo.scope\n", ""},
		// 已经在终端的 scope 里（被控端不会，但它启动的 shell 会）
		{"0::/system.slice/komari-terminal-1a2b3c4d.scope\n", ""},
		// 容器里（没有 systemd，或 cgroup 命名空间的根）
		{"0::/\n", ""},
		{"0::/docker/0123456789abcdef\n", ""},
		// 只有别的层级提到 .service 不算
		{"12:pids:/system.slice/komari-agent.service\n1:name=systemd:/user.slice/user-0.slice/session-1.scope\n", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := systemdServicePath(c.cgroup); got != c.want {
			t.Errorf("systemdServicePath(%q) = %q, want %q", c.cgroup, got, c.want)
		}
	}
}

func TestScopePreludeIsPOSIXShSyntax(t *testing.T) {
	for _, bus := range []*scopeBus{{busctl: "/usr/bin/busctl"}, {busctl: "/usr/bin/busctl", user: true, uid: 1000}} {
		script := bus.prelude(newScopeName()) + motdShellPrelude
		if output, err := exec.Command("/bin/sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("scope prelude is not valid POSIX sh syntax: %v\n%s\n%s", err, output, script)
		}
	}
}

// 用一个假的 busctl：登记的必须是之后 exec 成目标程序的那个进程；登记不成也照常启动。
func TestScopePreludeRegistersItselfAndFailsOpen(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "calls")
	fake := filepath.Join(dir, "busctl")
	script := "#!/bin/sh\nprintf '%s|%s\\n' \"$XDG_RUNTIME_DIR\" \"$*\" >> '" + record + "'\nexit \"$FAKE_EXIT\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	const unit = "komari-terminal-test.scope"
	run := func(bus *scopeBus, exit string) (pid string, calls []string) {
		t.Helper()
		_ = os.Remove(record)
		cmd := exec.Command("/bin/sh", "-c", bus.prelude(unit)+`exec "$@"`, "komari-scope", "/bin/sh", "-c", "echo $$")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "FAKE_EXIT=" + exit}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("wrapped command failed: %v", err)
		}
		data, _ := os.ReadFile(record)
		return strings.TrimSpace(string(out)), strings.Split(strings.TrimSpace(string(data)), "\n")
	}

	pid, calls := run(&scopeBus{busctl: fake}, "0")
	want := "|--system --timeout=2 call org.freedesktop.systemd1 /org/freedesktop/systemd1" +
		" org.freedesktop.systemd1.Manager StartTransientUnit ssa(sv)a(sa(sv)) " + unit +
		" fail 3 PIDs au 1 " + pid + " Description s Komari terminal CollectMode s inactive-or-failed 0"
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("calls = %q\nwant  [%q]", calls, want)
	}

	// 第一次失败（比如很旧的 systemd 不认识 CollectMode）：去掉它再试一次，仍然失败就照常启动
	pid, calls = run(&scopeBus{busctl: fake}, "1")
	if pid == "" || len(calls) != 2 || !strings.HasSuffix(calls[1], " fail 2 PIDs au 1 "+pid+" Description s Komari terminal 0") {
		t.Fatalf("pid = %q, calls = %q", pid, calls)
	}

	// 非 root：用户管理器，总线在 /run/user/<uid>
	_, calls = run(&scopeBus{busctl: fake, user: true, uid: 4242}, "0")
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "/run/user/4242|--user --timeout=2 call ") {
		t.Fatalf("user calls = %q", calls)
	}

	// busctl 不存在
	if pid, _ = run(&scopeBus{busctl: filepath.Join(dir, "missing")}, "0"); pid == "" {
		t.Fatal("command did not run without busctl")
	}
}

func TestTmuxMayStartServer(t *testing.T) {
	for _, args := range [][]string{{"new-session", "-d", "-s", "x"}, {"-u", "new", "-A"}, {"start-server"}} {
		if !tmuxMayStartServer(args) {
			t.Errorf("%q should count as starting a server", args)
		}
	}
	for _, args := range [][]string{{"list-sessions"}, {"new-window", "-t", "$0:"}, {"kill-session", "-t", "$1"}} {
		if tmuxMayStartServer(args) {
			t.Errorf("%q should not count as starting a server", args)
		}
	}
}

// 真正的场景：在一个 systemd 服务里开终端、在终端里启动 tmux，然后服务的主进程退出。
// 登记了 scope 的 tmux 服务还在；对照组（不登记）被 systemd 连同服务一起清掉。
// 需要 root 和 systemd，其他环境跳过。
func TestTerminalSurvivesServiceStop(t *testing.T) {
	if socket := os.Getenv("KOMARI_SCOPE_TEST_SOCKET"); socket != "" {
		scopeTestChild(t, socket, os.Getenv("KOMARI_SCOPE_TEST_MODE"))
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("systemd is not the init system")
	}
	for _, tool := range []string{"systemd-run", "busctl", "tmux"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	// scope：终端里启动；rpc：客户端的面板让被控端代为新建会话；plain：对照组；
	// hangup：被控端退出时终端还开着，scope 里的 shell 不归 systemd 清理，要靠终端挂断自己退出
	for _, mode := range []string{"scope", "rpc", "plain", "hangup"} {
		t.Run(mode, func(t *testing.T) {
			unit := fmt.Sprintf("komari-agent-scope-test-%s-%d", mode, os.Getpid())
			socket := unit
			home := t.TempDir()
			// 不让 shell 的首次运行向导或个人配置掺进来
			for _, rc := range []string{".zshrc", ".bashrc", ".profile"} {
				if err := os.WriteFile(filepath.Join(home, rc), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			defer func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() }()

			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "systemd-run", "--wait", "--collect", "--quiet", "--pipe", "--unit", unit,
				"--setenv", "KOMARI_SCOPE_TEST_SOCKET="+socket, "--setenv", "KOMARI_SCOPE_TEST_MODE="+mode,
				"--setenv", "HOME="+home, "--setenv", "PATH="+os.Getenv("PATH"),
				os.Args[0], "-test.run", "^TestTerminalSurvivesServiceStop$", "-test.v")
			cmd.WaitDelay = 5 * time.Second
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("service run failed: %v\n%s", err, out)
			}
			if mode == "hangup" {
				data, err := os.ReadFile(filepath.Join(home, "shell.pid"))
				if err != nil {
					t.Fatal(err)
				}
				proc := "/proc/" + strings.TrimSpace(string(data))
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
					if _, err := os.Stat(proc); err != nil {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("shell %s is still running after the service stopped", proc)
					}
				}
			}
			// systemd-run --wait 返回时服务已经结束，它的 cgroup 里剩下的进程都被清掉了
			alive := exec.Command("tmux", "-L", socket, "has-session", "-t", "x").Run() == nil
			if alive != (mode != "plain") {
				t.Fatalf("tmux server alive = %v after the service stopped (mode %s)", alive, mode)
			}
		})
	}
}

// 在临时服务里运行：用真正的启动路径开一个终端，在里面启动 tmux，然后退出。
func scopeTestChild(t *testing.T, socket string, mode string) {
	scoped := mode != "plain"
	if scoped {
		scopeBusFor = detectScopeBus
	}
	if mode == "rpc" {
		reply := runTmux("1", []string{"-L", socket, "-f", "/dev/null", "new-session", "-d", "-s", "x"})
		if reply.Code != 0 {
			t.Fatalf("new-session over the tmux channel: %+v", reply)
		}
		scopeTestCheckServer(t, socket, scoped)
		return
	}
	impl, err := newTerminalImpl(StartOptions{})
	if err != nil {
		t.Fatalf("start terminal: %v", err)
	}
	term := impl.term
	if mode == "hangup" {
		// 等 shell 进了 scope 就直接返回：不关终端，进程退出时主设备关闭，shell 收到 SIGHUP
		pid := strconv.Itoa(term.(*unixTerminal).cmd.Process.Pid)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			cgroup, _ := os.ReadFile("/proc/" + pid + "/cgroup")
			if strings.Contains(string(cgroup), "komari-terminal-") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("shell never entered its scope: %q", cgroup)
			}
		}
		if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "shell.pid"), []byte(pid), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	defer func() { _ = term.Close() }()
	exited := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, term)
		close(exited)
	}()
	if _, err := fmt.Fprintf(term, "tmux -L %s -f /dev/null new-session -d -s x; exit\n", socket); err != nil {
		t.Fatalf("write to terminal: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(45 * time.Second):
		t.Fatal("shell did not exit")
	}
	scopeTestCheckServer(t, socket, scoped)
}

func scopeTestCheckServer(t *testing.T, socket string, scoped bool) {
	t.Helper()
	pid, err := exec.Command("tmux", "-L", socket, "display-message", "-p", "-t", "x", "#{pid}").Output()
	if err != nil {
		t.Fatalf("tmux server did not start: %v", err)
	}
	cgroup, _ := os.ReadFile("/proc/" + strings.TrimSpace(string(pid)) + "/cgroup")
	if inScope := strings.Contains(string(cgroup), "komari-terminal-"); inScope != scoped {
		t.Fatalf("tmux server cgroup = %q, scoped = %v", strings.TrimSpace(string(cgroup)), scoped)
	}
}

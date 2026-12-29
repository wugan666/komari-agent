//go:build linux

package terminal

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 让终端里启动的进程不随被控端一起被结束（OWNED）。
//
// systemd 在服务的主进程退出时，会杀掉这个服务 cgroup 里剩下的全部进程（KillMode=control-group）。
// 终端的 shell 是被控端的子进程，所以被控端自更新或重启时，在终端里启动的 tmux 服务、nohup 的任务
// 都会跟着被结束。sshd 没有这个问题，因为每个登录会话在自己的 scope 里。
//
// 这里照做：shell 启动前，先让它通过 busctl 调 systemd 的 StartTransientUnit，把自己登记成一个独立的
// scope，然后再 exec 成真正的 shell（PID 不变）。scope 里的进程全部退出后由 systemd 自动回收。
// 任何一步失败都照常启动 shell，行为和以前一样；不在 systemd 服务里运行时（手动启动、OpenRC、容器）
// 什么也不做。
//
// root 登记到系统管理器。非 root 没有这个权限，只能登记到自己的用户管理器，而用户管理器在这个用户
// 最后一个登录会话结束时会连同里面的进程一起停掉，除非开了 linger。所以以普通用户运行的系统服务
// 只在 loginctl enable-linger 之后才登记，否则保持原样（"关掉 SSH 后 tmux 没了"比"被控端升级时
// tmux 没了"更难理解）；本身就是用户服务（systemctl --user）的被控端直接登记，寿命和它自己一样。

type scopeBus struct {
	busctl string // busctl 的绝对路径
	user   bool   // 登记到用户管理器，而不是系统管理器
	uid    int
	// 非空时，登记前要求这个文件存在（普通用户的系统服务：/var/lib/systemd/linger/<用户名>）
	lingerFile string
}

var (
	scopeBusOnce sync.Once
	scopeBusInfo *scopeBus

	// scopeBusFor 返回登记 scope 要用的总线；不适用时为 nil。测试里会替换。
	scopeBusFor = detectScopeBus
)

func detectScopeBus() *scopeBus {
	scopeBusOnce.Do(func() {
		data, err := os.ReadFile("/proc/self/cgroup")
		if err != nil {
			return
		}
		unit := systemdServicePath(string(data))
		if unit == "" {
			return
		}
		path, err := exec.LookPath("busctl")
		if err != nil || strings.ContainsAny(path, "'\n") {
			return
		}
		uid := os.Geteuid()
		bus := &scopeBus{busctl: path, user: uid != 0, uid: uid}
		if bus.user && !strings.Contains(unit, "/user@"+strconv.Itoa(uid)+".service/") {
			account, err := user.LookupId(strconv.Itoa(uid))
			if err != nil || account.Username == "" || strings.ContainsAny(account.Username, "/\x00") {
				return
			}
			bus.lingerFile = "/var/lib/systemd/linger/" + account.Username
		}
		scopeBusInfo = bus
	})
	if scopeBusInfo == nil {
		return nil
	}
	if scopeBusInfo.lingerFile != "" {
		// 每次都看：linger 可能是装好被控端之后才打开的
		if _, err := os.Stat(scopeBusInfo.lingerFile); err != nil {
			return nil
		}
	}
	return scopeBusInfo
}

// systemdServicePath 从 /proc/self/cgroup 的内容里取出本进程所在的 systemd 服务的 cgroup 路径；
// 不是某个服务的进程时返回空串。
// cgroup v2 是一行 "0::/system.slice/x.service"；v1 下 systemd 自己的层级叫 name=systemd。
func systemdServicePath(cgroup string) string {
	for _, line := range strings.Split(cgroup, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 || (parts[1] != "" && parts[1] != "name=systemd") {
			continue
		}
		path := strings.TrimRight(parts[2], "/")
		if strings.HasSuffix(path[strings.LastIndex(path, "/")+1:], ".service") {
			return path
		}
	}
	return ""
}

func newScopeName() string {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "komari-terminal-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ".scope"
	}
	return "komari-terminal-" + hex.EncodeToString(raw[:]) + ".scope"
}

// scopePrelude 返回放在 /bin/sh 启动脚本最前面的一段，作用是把这个 sh 进程登记成独立的 scope；
// 不适用时返回空串。后面要接着 exec 真正的程序，这样它和它的子进程都在 scope 里。
func scopePrelude() string {
	bus := scopeBusFor()
	if bus == nil {
		return ""
	}
	return bus.prelude(newScopeName())
}

func (b *scopeBus) prelude(unit string) string {
	call := "'" + b.busctl + "' --system"
	if b.user {
		// 系统服务的环境里没有 XDG_RUNTIME_DIR，用户总线在约定的位置
		call = fmt.Sprintf(`XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/%d}" '%s' --user`, b.uid, b.busctl)
	}
	// CollectMode 让 scope 即使以失败收场也会被回收；很旧的 systemd 不认识它，这时去掉再试一次。
	// StartTransientUnit 返回时迁移通常已经完成，保险起见再确认一下（最多几十毫秒）。
	return `komari_scope() { ` + call + ` --timeout=2 call org.freedesktop.systemd1 /org/freedesktop/systemd1` +
		` org.freedesktop.systemd1.Manager StartTransientUnit 'ssa(sv)a(sa(sv))' ` + unit +
		` fail "$@" 0 </dev/null >/dev/null 2>&1; }; ` +
		`if komari_scope 3 PIDs au 1 "$$" Description s 'Komari terminal' CollectMode s inactive-or-failed` +
		` || komari_scope 2 PIDs au 1 "$$" Description s 'Komari terminal'; then ` +
		`komari_i=0; while [ "$komari_i" -lt 50 ]; do case $(cat "/proc/$$/cgroup" 2>/dev/null) in *` + unit +
		`*) break;; esac; komari_i=$((komari_i+1)); done; fi; `
}

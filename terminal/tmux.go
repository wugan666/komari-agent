package terminal

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// tmux 查询与操作（OWNED，手机客户端的可视化 tmux 面板使用）。
//
// 客户端在终端会话的控制通道里发：
//
//	{"type":"tmux","id":"7","args":["-u","list-sessions","-F","..."]}
//
// 被控端直接执行 tmux <args>（不经过 shell），结果随 meta 帧带回：
//
//	{"type":"meta","meta":{...,"tmux":{"id":"7","code":0,"out":"...","err":"..."}}}
//
// 借用 meta 帧是因为主控只转发被控端发出的 heartbeat / meta，其余类型会被丢弃，
// 这样原版主控也能用。能发控制帧的一方本来就能向 PTY 输入任意命令，这里不增加权限面；
// 好处是不占用屏幕、不依赖前缀键，也不会像 admin:exec 那样每次都记一条任务和审计日志。
const (
	tmuxTimeout     = 5 * time.Second
	tmuxMaxArgs     = 64
	tmuxMaxArgBytes = 8 << 10
	tmuxMaxIDBytes  = 64
	// 主控一帧最多收 1 MiB，超过就断开连接。JSON 转义最多把一个字节变成 6 个
	// （控制字符、非法 UTF-8、< > &），所以输出要留出 6 倍的余量。
	tmuxMaxOutput = 128 << 10
	tmuxMaxStderr = 4 << 10

	// tmuxCodeFailed 表示 tmux 没能运行（未安装、参数不合法、超时、过于频繁）。
	tmuxCodeFailed = -1
)

var (
	tmuxSupported = runtime.GOOS != "windows"
	// 同时运行的 tmux 进程数上限，所有会话共用。
	tmuxSlots = make(chan struct{}, 4)
)

type tmuxReply struct {
	ID   string `json:"id"`
	Code int    `json:"code"`
	Out  string `json:"out"`
	Err  string `json:"err,omitempty"`
}

type tmuxMeta struct {
	TerminalMeta
	Tmux *tmuxReply `json:"tmux"`
}

type tmuxMessage struct {
	Type string   `json:"type"`
	Meta tmuxMeta `json:"meta"`
}

// cappedBuffer 只保留前 limit 字节，其余丢弃，免得异常输出占满内存或超过主控的单帧上限。
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	return strings.ToValidUTF8(b.buf.String(), "\uFFFD")
}

// tmuxEnv 去掉 TMUX / TMUX_PANE：被控端若是从某个 tmux 窗格里手动启动的，
// 这两个变量会让命令指向那个窗格而不是默认服务。
func tmuxEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

func runTmux(id string, args []string) tmuxReply {
	reply := tmuxReply{ID: id, Code: tmuxCodeFailed}
	if !tmuxSupported {
		reply.Err = "tmux is not available on this platform"
		return reply
	}
	if len(args) == 0 || len(args) > tmuxMaxArgs {
		reply.Err = "invalid tmux arguments"
		return reply
	}
	for _, arg := range args {
		if len(arg) > tmuxMaxArgBytes || strings.ContainsRune(arg, 0) {
			reply.Err = "invalid tmux arguments"
			return reply
		}
	}
	path, err := exec.LookPath("tmux")
	if err != nil {
		reply.Err = "tmux: not found"
		return reply
	}

	ctx, cancel := context.WithTimeout(context.Background(), tmuxTimeout)
	defer cancel()
	cmd := tmuxCommand(ctx, path, args)
	cmd.Env = tmuxEnv()
	// 命令行客户端的工作目录是 new-session / new-window 的默认起始目录：用家目录，
	// 而不是被控端自己的安装目录。
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cmd.Dir = home
	} else {
		cmd.Dir = "/"
	}
	stdout := &cappedBuffer{limit: tmuxMaxOutput}
	stderr := &cappedBuffer{limit: tmuxMaxStderr}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second

	err = cmd.Run()
	reply.Out = stdout.String()
	reply.Err = strings.TrimSpace(stderr.String())
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		reply.Code = 0
	case ctx.Err() != nil:
		reply.Err = "tmux timed out"
	case errors.As(err, &exitErr) && exitErr.ExitCode() >= 0:
		reply.Code = exitErr.ExitCode()
	default:
		if reply.Err == "" {
			reply.Err = err.Error()
		}
	}
	return reply
}

// tmuxCommand 构造要执行的命令。可能启动 tmux 服务的命令（new-session、start-server）先登记成独立的
// scope：否则这个服务算在被控端的 systemd 服务里，被控端重启时会被一并结束（见 scope_linux.go）。
func tmuxCommand(ctx context.Context, path string, args []string) *exec.Cmd {
	if tmuxMayStartServer(args) {
		if prelude := scopePrelude(); prelude != "" {
			shArgs := append([]string{"-c", prelude + `exec "$@"`, "komari-scope", path}, args...)
			return exec.CommandContext(ctx, "/bin/sh", shArgs...)
		}
	}
	return exec.CommandContext(ctx, path, args...)
}

func tmuxMayStartServer(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "new-session", "new", "start-server", "start":
			return true
		}
	}
	return false
}

func (s *terminalSession) handleTmux(cmd controlMessage) {
	// 请求号原样带回，过长的不理会（回复要放得进主控的一帧）
	if cmd.ID == "" || len(cmd.ID) > tmuxMaxIDBytes {
		return
	}
	select {
	case tmuxSlots <- struct{}{}:
	default:
		s.replyTmux(tmuxReply{ID: cmd.ID, Code: tmuxCodeFailed, Err: "too many tmux requests"})
		return
	}
	go func() {
		defer func() { <-tmuxSlots }()
		s.replyTmux(runTmux(cmd.ID, cmd.Args))
	}()
}

func (s *terminalSession) replyTmux(reply tmuxReply) {
	s.mu.Lock()
	conn := s.conn
	removed := s.removed
	s.mu.Unlock()
	if conn == nil || removed {
		return
	}
	_ = s.writeJSON(conn, tmuxMessage{
		Type: controlTypeMeta,
		Meta: tmuxMeta{TerminalMeta: s.collectMeta(), Tmux: &reply},
	})
}

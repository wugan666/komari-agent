//go:build !windows

package terminal

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRunTmuxRejectsBadArguments(t *testing.T) {
	if got := runTmux("1", nil); got.Code != tmuxCodeFailed || got.ID != "1" {
		t.Fatalf("empty args: %+v", got)
	}
	if got := runTmux("2", []string{"list-sessions\x00"}); got.Code != tmuxCodeFailed {
		t.Fatalf("NUL in args: %+v", got)
	}
	if got := runTmux("3", make([]string, tmuxMaxArgs+1)); got.Code != tmuxCodeFailed {
		t.Fatalf("too many args: %+v", got)
	}
}

func TestRunTmuxAgainstPrivateServer(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	socket := fmt.Sprintf("komari-agent-test-%d", os.Getpid())
	base := []string{"-L", socket, "-f", "/dev/null"}
	run := func(args ...string) tmuxReply {
		return runTmux("x", append(append([]string{}, base...), args...))
	}
	t.Cleanup(func() { run("kill-server") })

	if got := run("list-sessions"); got.Code == 0 || got.Err == "" {
		t.Fatalf("no server yet, expected an error: %+v", got)
	}
	if got := run("new-session", "-d", "-s", "main", "-x", "80", "-y", "24"); got.Code != 0 {
		t.Fatalf("new-session: %+v", got)
	}
	got := run("-u", "list-sessions", "-F", "S\t#{session_name}", ";", "list-windows", "-a", "-F", "W\t#{window_index}")
	if got.Code != 0 || !strings.Contains(got.Out, "S\tmain\n") || !strings.Contains(got.Out, "W\t0\n") {
		t.Fatalf("list: %+v", got)
	}

	// 回复借用 meta 帧，tmux 结果与普通 meta 字段并列。
	raw, err := json.Marshal(tmuxMessage{
		Type: controlTypeMeta,
		Meta: tmuxMeta{TerminalMeta: TerminalMeta{FgProcess: "tmux: client", Tty: "/dev/pts/3", TmuxRPC: true}, Tmux: &got},
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Type string `json:"type"`
		Meta struct {
			FgProcess string    `json:"fg_process"`
			Tty       string    `json:"tty"`
			TmuxRPC   bool      `json:"tmux_rpc"`
			Tmux      tmuxReply `json:"tmux"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Type != "meta" || decoded.Meta.FgProcess != "tmux: client" || decoded.Meta.Tty != "/dev/pts/3" ||
		!decoded.Meta.TmuxRPC || decoded.Meta.Tmux.ID != "x" || decoded.Meta.Tmux.Out != got.Out {
		t.Fatalf("unexpected frame: %s", raw)
	}
}

// 主控对一帧的上限是 1 MiB：输出再怎么需要转义，回复也不能超过它。
func TestTmuxReplyFitsControllerFrame(t *testing.T) {
	const controllerFrameLimit = 1 << 20
	for _, fill := range []string{"<", "\x01", "\xff"} {
		reply := tmuxReply{
			ID:  strings.Repeat(fill, tmuxMaxIDBytes),
			Out: strings.Repeat(fill, tmuxMaxOutput),
			Err: strings.Repeat(fill, tmuxMaxStderr),
		}
		meta := TerminalMeta{Cwd: strings.Repeat("d", 4096), Cmdline: strings.Repeat("c", 4096), Tty: "/dev/pts/0", TmuxRPC: true}
		data, err := json.Marshal(tmuxMessage{Type: controlTypeMeta, Meta: tmuxMeta{TerminalMeta: meta, Tmux: &reply}})
		if err != nil {
			t.Fatal(err)
		}
		if len(data) >= controllerFrameLimit {
			t.Fatalf("reply filled with %q is %d bytes, over the controller's frame limit", fill, len(data))
		}
	}
}

// 走完整的会话通道：控制帧进来，回复随 meta 帧出去；请求号过长的不理会。
func TestTmuxControlMessageRepliesInMeta(t *testing.T) {
	resetAgentSessions(t)
	setAgentTestTiming(t, 5*time.Second, 5*time.Second, 5*time.Second, time.Second)

	const id = "agent-tmux-rpc"
	seedFakeSession(t, id)
	client, server := newAgentWSPair(t)
	done := make(chan bool, 1)
	go func() { done <- ReattachTerminal(client, id) }()

	socket := fmt.Sprintf("komari-agent-rpc-%d", os.Getpid())
	send := func(reqID string) {
		t.Helper()
		msg := controlMessage{Type: controlTypeTmux, ID: reqID, Args: []string{"-L", socket, "list-sessions"}}
		if err := server.WriteJSON(msg); err != nil {
			t.Fatalf("write tmux request: %v", err)
		}
	}
	send(strings.Repeat("x", tmuxMaxIDBytes+1))
	send("q1")

	deadline := time.Now().Add(10 * time.Second)
	for {
		_ = server.SetReadDeadline(deadline)
		msgType, data, err := server.ReadMessage()
		if err != nil {
			t.Fatalf("no tmux reply: %v", err)
		}
		if msgType != websocket.TextMessage {
			continue
		}
		var frame struct {
			Type string `json:"type"`
			Meta struct {
				TmuxRPC bool       `json:"tmux_rpc"`
				Tmux    *tmuxReply `json:"tmux"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(data, &frame); err != nil || frame.Meta.Tmux == nil {
			continue
		}
		if frame.Type != controlTypeMeta || !frame.Meta.TmuxRPC {
			t.Fatalf("reply frame = %s", data)
		}
		// 没有这个 socket 的服务（或没装 tmux）：命令失败，但回复必须对得上请求号
		if got := frame.Meta.Tmux; got.ID != "q1" || got.Code == 0 || got.Err == "" {
			t.Fatalf("reply = %+v", got)
		}
		break
	}

	if err := server.WriteJSON(controlMessage{Type: controlTypeTerminate}); err != nil {
		t.Fatalf("write terminate: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ReattachTerminal did not exit after terminate")
	}
}

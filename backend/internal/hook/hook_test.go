package hook_test

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/hook"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

// fakeHost accepts one hook connection and returns the HookEvent it receives.
func fakeHost(t *testing.T) (string, <-chan protocol.HookEvent) {
	dir, _ := os.MkdirTemp("/tmp", "awh")
	t.Cleanup(func() { os.RemoveAll(dir) })
	addr := filepath.Join(dir, "h.sock")
	l, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	got := make(chan protocol.HookEvent, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		m, err := protocol.ReadFrame(c)
		if h, ok := m.(protocol.Hello); err != nil || !ok || h.Role != protocol.RoleHook {
			return
		}
		protocol.WriteFrame(c, protocol.HelloAck{Version: 1})
		m, err = protocol.ReadFrame(c)
		if ev, ok := m.(protocol.HookEvent); err == nil && ok {
			got <- ev
		}
	}()
	return addr, got
}

func env(addr string) func(string) string {
	return func(k string) string {
		if k == "AW_HOST_ADDR" {
			return addr
		}
		return ""
	}
}

func dial(addr string, d time.Duration) (net.Conn, error) { return net.DialTimeout("unix", addr, d) }

func compact(s string) string {
	var b bytes.Buffer
	json.Compact(&b, []byte(s))
	return b.String()
}

func TestClaudeStdin(t *testing.T) {
	addr, got := fakeHost(t)
	payload := `{ "hook_event_name": "Stop", "session_id": "x", "last_assistant_message": "<b>héllo</b> & \"bye\"" }`
	if code := hook.Run([]string{"--source", "claude", "--event", "Stop"}, strings.NewReader(payload), env(addr), "", dial); code != 0 {
		t.Fatalf("exit %d", code)
	}
	ev := <-got
	if ev.Source != "claude" || ev.Event != "Stop" || string(ev.Payload) != compact(payload) {
		t.Fatalf("got %+v %s", ev, ev.Payload)
	}
}

func TestCodexArgument(t *testing.T) {
	addr, got := fakeHost(t)
	payload := `{"type":"agent-turn-complete","thread-id":"t1","last-assistant-message":"done"}`
	hook.Run([]string{"--source", "codex", payload}, strings.NewReader(""), env(addr), "", dial)
	ev := <-got
	if ev.Source != "codex" || ev.Event != "agent-turn-complete" || string(ev.Payload) != payload {
		t.Fatalf("got %+v %s", ev, ev.Payload)
	}
}

func TestOversizedPayloadStillSendsEvent(t *testing.T) {
	addr, got := fakeHost(t)
	big := `{"hook_event_name":"Stop","x":"` + strings.Repeat("a", 70<<10) + `"}`
	hook.Run([]string{"--source", "claude", "--event", "Stop"}, strings.NewReader(big), env(addr), "", dial)
	ev := <-got
	if ev.Event != "Stop" || string(ev.Payload) != `{"truncated":true}` {
		t.Fatalf("got %+v %.40s", ev, ev.Payload)
	}
}

func TestUnreachableHostExitsZeroQuickly(t *testing.T) {
	logDir := t.TempDir()
	start := time.Now()
	code := hook.Run([]string{"--source", "claude", "--event", "Stop"}, strings.NewReader(`{}`), env("/tmp/aw-does-not-exist.sock"), logDir, dial)
	if code != 0 || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("exit %d after %v", code, time.Since(start))
	}
	b, _ := os.ReadFile(filepath.Join(logDir, "hook.log"))
	if !strings.Contains(string(b), "hook:") {
		t.Fatalf("no log line: %q", b)
	}
	// A host that accepts but never answers is cut off by the budget.
	dir, _ := os.MkdirTemp("/tmp", "awh")
	defer os.RemoveAll(dir)
	l, _ := net.Listen("unix", filepath.Join(dir, "s"))
	defer l.Close()
	go func() {
		c, _ := l.Accept()
		if c != nil {
			time.Sleep(3 * time.Second)
			c.Close()
		}
	}()
	start = time.Now()
	hook.Run([]string{"--source", "claude"}, strings.NewReader(`{"hook_event_name":"Stop"}`), env(filepath.Join(dir, "s")), logDir, dial)
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("silent host held the hook for %v", d)
	}
}

func TestBadInputExitsZero(t *testing.T) {
	for _, args := range [][]string{{"--source", "vim"}, {"--source", "codex"}, {"--bogus"}} {
		if code := hook.Run(args, strings.NewReader("not json"), env(""), "", dial); code != 0 {
			t.Fatalf("%v: exit %d", args, code)
		}
	}
}

package host_test

import (
	"encoding/binary"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/host"
	"github.com/dhiwarya/the-colony/backend/internal/host/buffer"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

const wait = 5 * time.Second

func TestAttachDetachReattach(t *testing.T) {
	h := startHost(t, hostCfg{})
	daemon := dial(t, h.addr, protocol.RoleControl, "daemon")
	daemon.initial("done", wait) // claude without a prompt is ready

	a := dial(t, h.addr, protocol.RoleClient, "laptop")
	a.send(protocol.Attach{From: 0, Cols: 100, Rows: 30})
	a.waitScreen("stub ready", wait)
	a.send(protocol.Input{Data: []byte("hello there\r")})
	first := a.waitScreen("echo: hello there", wait)
	a.send(protocol.Detach{})
	a.waitEOF(wait)

	daemon.c.Close() // the daemon going away changes nothing

	b := dial(t, h.addr, protocol.RoleClient, "phone")
	if b.ack.Session.State != "done" || b.ack.Session.BufferEnd < uint64(len(first)) {
		t.Fatalf("HelloAck %+v", b.ack.Session)
	}
	b.send(protocol.Attach{From: 0, Cols: 40, Rows: 20})
	replay := b.waitScreen("echo: hello there", wait)
	if !strings.HasPrefix(replay, first) {
		t.Fatalf("replay differs:\n first  %q\n replay %q", first, replay)
	}
	b.send(protocol.Input{Data: []byte("ping 7\r")})
	b.waitScreen("pong 7", wait)

	// Attaching from the end shows only new output.
	c := dial(t, h.addr, protocol.RoleClient, "tablet")
	c.send(protocol.Attach{From: c.ack.Session.BufferEnd, Cols: 80, Rows: 24})
	b.send(protocol.Input{Data: []byte("ping 8\r")})
	if s := c.waitScreen("pong 8", wait); strings.Contains(s, "stub ready") {
		t.Fatalf("attach from the end replayed old output: %q", s)
	}
}

func TestClaudeHookSequence(t *testing.T) {
	h := startHost(t, hostCfg{spec: func(s *session.LaunchSpec) { s.InitialPrompt = "fix the bug" }})
	d := dial(t, h.addr, protocol.RoleControl, "daemon")
	d.initial("running", wait)
	c := dial(t, h.addr, protocol.RoleClient, "laptop")
	c.send(protocol.Attach{Cols: 80, Rows: 24})
	c.send(protocol.Input{Data: []byte("hook Notification\r")})
	d.waitState("waiting:hook:notification", wait)
	c.send(protocol.Input{Data: []byte("hook PostToolUse\r")})
	d.waitState("running:hook:tool", wait)
	c.send(protocol.Input{Data: []byte("hook Stop\r")})
	s := d.waitState("done:hook:stop", wait)
	if s.Turns != 1 || s.Clients != 1 || s.LastInputAt.IsZero() || s.Prev != "running" {
		t.Fatalf("State %+v", s)
	}
}

func TestCodexOSCAndTurnComplete(t *testing.T) {
	h := startHost(t, hostCfg{spec: func(s *session.LaunchSpec) { s.Agent = "codex"; s.InitialPrompt = "go" }})
	d := dial(t, h.addr, protocol.RoleControl, "daemon")
	d.initial("running", wait)
	c := dial(t, h.addr, protocol.RoleClient, "laptop")
	c.send(protocol.Attach{Cols: 80, Rows: 24})
	c.send(protocol.Input{Data: []byte("osc\r")})
	d.waitState("waiting:osc", wait)
	c.send(protocol.Input{Data: []byte("hook agent-turn-complete\r")})
	d.waitState("done:hook:turn-complete", wait)
}

func TestIdleRule(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 10 seconds")
	}
	t.Parallel()
	h := startHost(t, hostCfg{spec: func(s *session.LaunchSpec) { s.Agent = "codex"; s.InitialPrompt = "go" }})
	d := dial(t, h.addr, protocol.RoleControl, "daemon")
	d.initial("running", wait)
	start := time.Now()
	s := d.waitState("waiting:idle", 15*time.Second)
	if el := time.Since(start); el < 9*time.Second {
		t.Fatalf("idle after %v", el)
	}
	_ = s
}

func TestResetAfterOverflow(t *testing.T) {
	h := startHost(t, hostCfg{opts: func(o *host.Options) {
		o.Buffer = buffer.Config{ChunkSize: 4096, MaxChunks: 4, MaxGap: 1024, LineGap: 64}
	}})
	a := dial(t, h.addr, protocol.RoleClient, "laptop")
	a.send(protocol.Attach{Cols: 80, Rows: 24})
	a.send(protocol.Input{Data: []byte("print 1000\r")})
	a.waitScreen("line 000999", wait)

	b := dial(t, h.addr, protocol.RoleClient, "phone")
	if b.ack.Session.BufferStart == 0 {
		t.Fatal("buffer did not overflow")
	}
	b.send(protocol.Attach{From: 0, Cols: 80, Rows: 24})
	msgs := b.waitFor("replay", wait, func(m []protocol.Message, _ error) bool { return strings.Contains(screen(m), "line 000999") })
	if _, ok := msgs[0].(protocol.Reset); !ok {
		t.Fatalf("first message %s, want Reset", msgs[0].Type())
	}
	o := msgs[1].(protocol.Output)
	if o.Offset < b.ack.Session.BufferStart || !strings.HasPrefix(string(o.Data), "line ") {
		t.Fatalf("replay starts at %d with %q", o.Offset, o.Data[:min(20, len(o.Data))])
	}
	if s := screen(msgs); len(s) > 16<<10 {
		t.Fatalf("replayed %d bytes from a 16 KiB buffer", len(s))
	}
}

func TestExitLingerAndClose(t *testing.T) {
	h := startHost(t, hostCfg{opts: func(o *host.Options) { o.Linger = 700 * time.Millisecond }})
	d := dial(t, h.addr, protocol.RoleControl, "daemon")
	a := dial(t, h.addr, protocol.RoleClient, "laptop")
	a.send(protocol.Attach{Cols: 80, Rows: 24})
	a.waitScreen("stub ready", wait)
	a.send(protocol.Input{Data: []byte("exit 3\r")})
	e := d.waitExit(wait)
	if e.Code != 3 || e.Reason != "exit" {
		t.Fatalf("Exit %+v", e)
	}
	d.waitState("failed:exit", wait)
	if a.waitExit(wait).Code != 3 {
		t.Fatal("client did not get Exit")
	}
	rec, err := session.ReadExitRecord(h.runDir, h.spec.ID)
	if err != nil || rec.FinalState != "failed" || rec.Code != 3 || rec.Agent != "claude" {
		t.Fatalf("exit record %+v, %v", rec, err)
	}
	// While lingering, a new client still sees the final screen.
	b := dial(t, h.addr, protocol.RoleClient, "phone")
	b.send(protocol.Attach{Cols: 80, Rows: 24})
	b.send(protocol.Input{Data: []byte("ignored\r")})
	b.waitScreen("stub ready", wait)
	b.waitExit(wait)
	h.waitEnded(3 * time.Second)
	if _, err := os.Stat(h.addr); !os.IsNotExist(err) {
		t.Fatalf("socket left behind: %v", err)
	}
}

func TestKillThenClose(t *testing.T) {
	h := startHost(t, hostCfg{})
	d := dial(t, h.addr, protocol.RoleControl, "daemon")
	d.initial("done", wait)
	d.send(protocol.Kill{})
	d.send(protocol.Kill{}) // repeats are harmless
	e := d.waitExit(wait)
	if e.Reason != "stopped" || e.Signal != "SIGTERM" {
		t.Fatalf("Exit %+v", e)
	}
	d.waitState("exited:stopped", wait)
	d.send(protocol.Close{})
	h.waitEnded(3 * time.Second)
	rec, _ := session.ReadExitRecord(h.runDir, h.spec.ID)
	if rec.FinalState != "exited" || rec.Reason != "stopped" {
		t.Fatalf("exit record %+v", rec)
	}
}

func TestCloseWhileRunningSkipsLinger(t *testing.T) {
	h := startHost(t, hostCfg{})
	d := dial(t, h.addr, protocol.RoleControl, "daemon")
	d.send(protocol.Close{})
	h.waitEnded(3 * time.Second)
}

func TestHandshakeErrors(t *testing.T) {
	h := startHost(t, hostCfg{opts: func(o *host.Options) { o.Handshake = 200 * time.Millisecond }})
	expectError := func(name, code string, send func(net.Conn)) {
		t.Helper()
		c, err := net.Dial("unix", h.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		send(c)
		c.SetReadDeadline(time.Now().Add(wait))
		m, err := protocol.ReadFrame(c)
		if e, ok := m.(protocol.Error); err != nil || !ok || e.Code != code {
			t.Errorf("%s: got %#v, %v; want %s", name, m, err, code)
		}
		if _, err := protocol.ReadFrame(c); err == nil {
			t.Errorf("%s: connection not closed", name)
		}
	}
	expectError("silence", protocol.CodeHandshakeTimeout, func(net.Conn) {})
	expectError("version", protocol.CodeBadVersion, func(c net.Conn) {
		protocol.WriteFrame(c, protocol.Hello{Versions: []int{7}, Role: protocol.RoleClient})
	})
	expectError("not hello", protocol.CodeBadMessage, func(c net.Conn) { protocol.WriteFrame(c, protocol.Kill{}) })
	expectError("huge frame", protocol.CodeTooLarge, func(c net.Conn) {
		hdr := []byte{byte(protocol.TInput), 0, 0, 0, 0}
		binary.BigEndian.PutUint32(hdr[1:], protocol.MaxFrame+1)
		c.Write(hdr)
	})
	// The session is unaffected.
	ok := dial(t, h.addr, protocol.RoleControl, "daemon")
	if ok.ack.Session.ID != h.spec.ID {
		t.Fatal("bad HelloAck")
	}
}

func TestFolderNotFound(t *testing.T) {
	h := startHost(t, hostCfg{noWait: true, spec: func(s *session.LaunchSpec) { s.Folder = "/tmp/aw-no-such-folder" }})
	if err := h.waitEnded(wait); err != nil {
		t.Fatal(err)
	}
	rec, err := session.ReadExitRecord(h.runDir, h.spec.ID)
	if err != nil || rec.FinalState != "failed" || rec.Reason != "folder not found" {
		t.Fatalf("%+v %v", rec, err)
	}
	if _, err := os.Stat(h.addr); !os.IsNotExist(err) {
		t.Fatal("socket created")
	}
}

func TestUnsafeRunDir(t *testing.T) {
	h := startHost(t, hostCfg{noWait: true, opts: func(o *host.Options) {
		os.Chmod(o.RunDir, 0o755)
	}})
	err := h.waitEnded(wait)
	var se *host.SetupError
	if err == nil || !strings.Contains(err.Error(), "open to other users") {
		t.Fatalf("got %v", err)
	}
	_ = se
}

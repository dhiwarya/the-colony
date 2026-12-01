package host_test

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/host"
	"github.com/dhiwarya/the-colony/backend/internal/host/buffer"
	"github.com/dhiwarya/the-colony/backend/internal/launch"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/platform/native"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/session"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

// fakeTerm is an in-memory terminal: the test writes "agent output" to it.
type fakeTerm struct {
	r *io.PipeReader
	w *io.PipeWriter

	mu      sync.Mutex
	sizes   [][2]int
	exit    chan struct{}
	once    sync.Once
	sigName string
}

func newFakeTerm() *fakeTerm {
	r, w := io.Pipe()
	return &fakeTerm{r: r, w: w, exit: make(chan struct{})}
}

func (f *fakeTerm) Read(p []byte) (int, error)  { return f.r.Read(p) }
func (f *fakeTerm) Write(p []byte) (int, error) { return len(p), nil }
func (f *fakeTerm) Close() error                { f.w.Close(); return nil }
func (f *fakeTerm) Pid() int                    { return 1 }
func (f *fakeTerm) Resize(c, r int) error {
	f.mu.Lock()
	f.sizes = append(f.sizes, [2]int{c, r})
	f.mu.Unlock()
	return nil
}
func (f *fakeTerm) end(sig string) error {
	f.once.Do(func() { f.sigName = sig; f.w.Close(); close(f.exit) })
	return nil
}
func (f *fakeTerm) Terminate() error { return f.end("SIGTERM") }
func (f *fakeTerm) Kill() error      { return f.end("SIGKILL") }
func (f *fakeTerm) Wait() (int, string, error) {
	<-f.exit
	return -1, f.sigName, nil
}
func (f *fakeTerm) Sizes() [][2]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]int(nil), f.sizes...)
}

type fakePlatform struct {
	platform.Platform
	term *fakeTerm
}

func (p fakePlatform) StartTerminal(launch.Command, int, int) (platform.Terminal, error) {
	return p.term, nil
}

func startFake(t testing.TB, buf buffer.Config, agent string) (*running, *fakeTerm) {
	ft := newFakeTerm()
	h := startHost(t, hostCfg{
		plat: fakePlatform{Platform: native.New(), term: ft},
		spec: func(s *session.LaunchSpec) { s.Agent = agent },
		opts: func(o *host.Options) { o.Buffer = buf },
	})
	return h, ft
}

// rawConn is a handshaken connection read synchronously.
func rawConn(t *rapid.T, addr string, role protocol.Role) net.Conn {
	c, err := net.Dial("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteFrame(c, protocol.Hello{Versions: []int{1}, Role: role, Client: "p"}); err != nil {
		t.Fatal(err)
	}
	if m, err := protocol.ReadFrame(c); err != nil || m.Type() != protocol.THelloAck {
		t.Fatalf("handshake: %v %v", m, err)
	}
	return c
}

// P17: for any role and message type, the host accepts the message exactly
// when the role table allows it; otherwise it sends not_allowed (bad_message
// for unknown types) and closes. A hook connection closes after one HookEvent.
func TestPropRoleTable(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		h, _ := startFake(t, buffer.Config{}, "claude")
		defer h.stop()
		role := testgen.Role().Draw(rt, "role")
		c := rawConn(rt, h.addr, role)
		defer c.Close()
		var ty protocol.Type
		if rapid.IntRange(0, 9).Draw(rt, "kind") == 0 {
			ty = protocol.Type(rapid.ByteRange(0x40, 0xff).Draw(rt, "unknown"))
			c.Write([]byte{byte(ty), 0, 0, 0, 2, '{', '}'})
		} else {
			m := testgen.Message().Draw(rt, "msg")
			ty = m.Type()
			if err := protocol.WriteFrame(c, m); err != nil {
				rt.Fatal(err)
			}
		}
		// Probe: Hello is never allowed after the handshake.
		protocol.WriteFrame(c, protocol.Hello{Versions: []int{1}, Role: role})
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var got *protocol.Error
		for {
			m, err := protocol.ReadFrame(c)
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					rt.Fatal("no answer")
				}
				break // closed
			}
			if e, ok := m.(protocol.Error); ok {
				got = &e
				break
			}
		}
		allowed := ty.Known() && protocol.Allowed(role, ty)
		switch {
		case !ty.Known():
			if got == nil || got.Code != protocol.CodeBadMessage {
				rt.Fatalf("unknown type 0x%02x: %+v", byte(ty), got)
			}
		case !allowed:
			if got == nil || got.Code != protocol.CodeNotAllowed || !strings.HasPrefix(got.Message, ty.String()+" is not allowed") {
				rt.Fatalf("%s from %s: %+v", ty, role, got)
			}
		case role == protocol.RoleHook:
			if got != nil {
				rt.Fatalf("hook connection answered after HookEvent: %+v", got)
			}
		default:
			if got != nil && !(got.Code == protocol.CodeNotAllowed && strings.HasPrefix(got.Message, "Hello is not allowed")) {
				rt.Fatalf("%s from %s rejected: %+v", ty, role, got)
			}
		}
	})
}

// P19: from any cursor, Output frames carry at most 64 KiB, their offsets
// follow on from each other, and together they equal ReadFrom.
func TestPropClientFrames(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		h, ft := startFake(t, buffer.Config{ChunkSize: 4096, MaxChunks: 128, MaxGap: 1024, LineGap: 64}, "shell")
		defer h.stop()
		data := testgen.Bytes(300<<10).Draw(rt, "data")
		if _, err := ft.w.Write(data); err != nil {
			rt.Fatal(err)
		}
		if len(data) > 0 {
			waitForBufferedOutput(rt, h.addr, len(data))
		}
		from := rapid.Uint64Range(0, uint64(len(data))).Draw(rt, "from")
		c := rawConn(rt, h.addr, protocol.RoleClient)
		defer c.Close()
		protocol.WriteFrame(c, protocol.Attach{From: from, Cols: 80, Rows: 24})
		next := from
		var got []byte
		c.SetReadDeadline(time.Now().Add(10 * time.Second))
		for next < uint64(len(data)) {
			m, err := protocol.ReadFrame(c)
			if err != nil {
				rt.Fatalf("after %d bytes: %v", len(got), err)
			}
			o, ok := m.(protocol.Output)
			if !ok {
				rt.Fatalf("unexpected %s", m.Type())
			}
			if len(o.Data) > protocol.MaxOutputChunk || len(o.Data) == 0 {
				rt.Fatalf("frame of %d bytes", len(o.Data))
			}
			if o.Offset != next {
				rt.Fatalf("frame at %d, want %d", o.Offset, next)
			}
			got = append(got, o.Data...)
			next += uint64(len(o.Data))
		}
		if !bytes.Equal(got, data[from:]) {
			rt.Fatal("frames differ from the output")
		}
	})
}

// The pipe write can return before the host buffers the last bytes it read.
func waitForBufferedOutput(rt *rapid.T, addr string, total int) {
	probe := rawConn(rt, addr, protocol.RoleClient)
	defer probe.Close()
	if err := probe.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		rt.Fatal(err)
	}
	if err := protocol.WriteFrame(probe, protocol.Attach{From: 0, Cols: 80, Rows: 24}); err != nil {
		rt.Fatal(err)
	}
	for received := 0; received < total; {
		m, err := protocol.ReadFrame(probe)
		if err != nil {
			rt.Fatalf("probe after %d of %d bytes: %v", received, total, err)
		}
		o, ok := m.(protocol.Output)
		if !ok {
			rt.Fatalf("probe: unexpected %s", m.Type())
		}
		received += len(o.Data)
	}
}

// The redraw nudge: after a Reset that skips output, the PTY shrinks by one
// row and is restored.
func TestNudgeAfterReset(t *testing.T) {
	h, ft := startFake(t, buffer.Config{ChunkSize: 1024, MaxChunks: 2, MaxGap: 256, LineGap: 16}, "claude")
	ft.w.Write(bytes.Repeat([]byte("0123456789abcde\n"), 400))
	c := dial(t, h.addr, protocol.RoleClient, "phone")
	c.send(protocol.Attach{From: 0, Cols: 90, Rows: 30})
	c.waitFor("Reset", wait, func(m []protocol.Message, _ error) bool { return len(m) > 0 && m[0].Type() == protocol.TReset })
	deadline := time.Now().Add(wait)
	for {
		s := ft.Sizes()
		if len(s) >= 3 && s[0] == [2]int{90, 30} && s[1] == [2]int{90, 29} && s[2] == [2]int{90, 30} {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resizes %v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

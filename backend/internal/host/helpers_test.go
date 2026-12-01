package host_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/host"
	"github.com/dhiwarya/the-colony/backend/internal/launch"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/platform/native"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

var stubBin string

// TestMain builds the stub agent, or uses a prebuilt one from AW_STUB_BIN
// (make test-t490 runs these tests on a machine without Go).
func TestMain(m *testing.M) {
	if p := os.Getenv("AW_STUB_BIN"); p != "" {
		stubBin = p
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "awstub")
	if err != nil {
		panic(err)
	}
	stubBin = filepath.Join(dir, "stubagent")
	if out, err := exec.Command("go", "build", "-o", stubBin, "../testutil/stubagent").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// shortDir is a private folder under /tmp (socket paths must stay short).
func shortDir(t testing.TB) string {
	d, err := os.MkdirTemp("/tmp", "aw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

type running struct {
	t      testing.TB
	spec   session.LaunchSpec
	runDir string
	addr   string
	cancel context.CancelFunc
	errc   chan error

	stopOnce sync.Once
}

type hostCfg struct {
	spec   func(*session.LaunchSpec)
	opts   func(*host.Options)
	env    []string
	plat   platform.Platform
	noWait bool
}

// startHost runs a host for the stub agent (or the given platform's terminal).
func startHost(t testing.TB, cfg hostCfg) *running {
	runDir := shortDir(t)
	spec := session.LaunchSpec{ID: session.NewID(), Agent: "claude", Folder: "/tmp", Cols: 80, Rows: 24, Binary: "/usr/local/bin/agent-workspace"}
	if cfg.spec != nil {
		cfg.spec(&spec)
	}
	addr := session.SocketPath(runDir, spec.ID)
	plat := cfg.plat
	if plat == nil {
		plat = native.New()
	}
	env := append([]string{"PATH=/usr/bin:/bin", "STUB_SOURCE=" + spec.Agent}, cfg.env...)
	o := host.Options{
		Spec: spec, Platform: plat, RunDir: runDir,
		Command: &launch.Command{Path: stubBin, Args: []string{stubBin}, Env: launch.Env(env, spec.ID, addr), Dir: "/tmp"},
		Linger:  time.Hour,
		OnCrash: func() { t.Errorf("host crashed") },
		Logger:  nil,
	}
	if cfg.opts != nil {
		cfg.opts(&o)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{t: t, spec: spec, runDir: runDir, addr: addr, cancel: cancel, errc: make(chan error, 1)}
	go func() { r.errc <- host.Run(ctx, o) }()
	t.Cleanup(func() { r.stop() })
	if !cfg.noWait {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if c, err := net.Dial("unix", addr); err == nil {
				c.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("host did not start")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return r
}

func (r *running) stop() {
	r.stopOnce.Do(func() {
		r.cancel()
		select {
		case err := <-r.errc:
			r.errc <- err
		case <-time.After(10 * time.Second):
			r.t.Errorf("host did not stop")
		}
	})
}

// waitEnded waits for Run to return by itself.
func (r *running) waitEnded(d time.Duration) error {
	select {
	case err := <-r.errc:
		r.errc <- err // for stop()
		return err
	case <-time.After(d):
		r.t.Fatalf("host still running after %v", d)
	}
	return nil
}

// client is a test connection that collects messages.
type client struct {
	t    testing.TB
	c    net.Conn
	ack  protocol.HelloAck
	mu   sync.Mutex
	msgs []protocol.Message
	eof  error
	wake chan struct{}
}

func dial(t testing.TB, addr string, role protocol.Role, id string) *client {
	t.Helper()
	nc, err := net.Dial("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	if err := protocol.WriteFrame(nc, protocol.Hello{Versions: []int{1}, Role: role, Client: id}); err != nil {
		t.Fatal(err)
	}
	m, err := protocol.ReadFrame(nc)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	ack, ok := m.(protocol.HelloAck)
	if !ok {
		t.Fatalf("handshake: got %#v", m)
	}
	c := &client{t: t, c: nc, ack: ack, wake: make(chan struct{}, 1)}
	go func() {
		for {
			m, err := protocol.ReadFrame(nc)
			c.mu.Lock()
			if err != nil {
				c.eof = err
			} else {
				c.msgs = append(c.msgs, m)
			}
			c.mu.Unlock()
			select {
			case c.wake <- struct{}{}:
			default:
			}
			if err != nil {
				return
			}
		}
	}()
	return c
}

func (c *client) send(m protocol.Message) {
	c.t.Helper()
	if err := protocol.WriteFrame(c.c, m); err != nil {
		c.t.Fatalf("send %s: %v", m.Type(), err)
	}
}

// waitFor waits until pred holds for the messages received so far.
func (c *client) waitFor(what string, d time.Duration, pred func([]protocol.Message, error) bool) []protocol.Message {
	c.t.Helper()
	deadline := time.After(d)
	for {
		c.mu.Lock()
		msgs, eof := append([]protocol.Message(nil), c.msgs...), c.eof
		c.mu.Unlock()
		if pred(msgs, eof) {
			return msgs
		}
		if eof != nil && !errors.Is(eof, io.EOF) && !errors.Is(eof, net.ErrClosed) {
			c.t.Fatalf("waiting for %s: %v", what, eof)
		}
		select {
		case <-c.wake:
		case <-deadline:
			c.t.Fatalf("timed out waiting for %s; got %s", what, describe(msgs))
		}
	}
}

func describe(msgs []protocol.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch v := m.(type) {
		case protocol.Output:
			b.WriteString("Output(" + strings.ReplaceAll(string(v.Data), "\r\n", "|") + ") ")
		case protocol.State:
			b.WriteString("State(" + v.State + "," + v.Reason + ") ")
		default:
			b.WriteString(m.Type().String() + " ")
		}
	}
	return b.String()
}

// screen returns the concatenated Output data.
func screen(msgs []protocol.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		if o, ok := m.(protocol.Output); ok {
			b.Write(o.Data)
		}
	}
	return b.String()
}

func (c *client) waitScreen(sub string, d time.Duration) string {
	c.t.Helper()
	return screen(c.waitFor("output "+sub, d, func(m []protocol.Message, _ error) bool { return strings.Contains(screen(m), sub) }))
}

// states returns the State messages as "state:reason".
func states(msgs []protocol.Message) []string {
	var out []string
	for _, m := range msgs {
		if s, ok := m.(protocol.State); ok {
			out = append(out, s.State+":"+s.Reason)
		}
	}
	return out
}

// initial waits until the session is in state st, accepting the HelloAck
// state for changes that happened before the connection was made.
func (c *client) initial(st string, d time.Duration) {
	c.t.Helper()
	if c.ack.Session.State == st {
		return
	}
	c.waitFor("state "+st, d, func(m []protocol.Message, _ error) bool {
		for _, x := range m {
			if s, ok := x.(protocol.State); ok && s.State == st {
				return true
			}
		}
		return false
	})
}

func (c *client) waitState(want string, d time.Duration) protocol.State {
	c.t.Helper()
	msgs := c.waitFor("state "+want, d, func(m []protocol.Message, _ error) bool {
		for _, x := range m {
			if s, ok := x.(protocol.State); ok && s.State+":"+s.Reason == want {
				return true
			}
		}
		return false
	})
	for _, x := range msgs {
		if s, ok := x.(protocol.State); ok && s.State+":"+s.Reason == want {
			return s
		}
	}
	return protocol.State{}
}

func (c *client) waitExit(d time.Duration) protocol.Exit {
	c.t.Helper()
	msgs := c.waitFor("Exit", d, func(m []protocol.Message, _ error) bool {
		for _, x := range m {
			if _, ok := x.(protocol.Exit); ok {
				return true
			}
		}
		return false
	})
	for _, x := range msgs {
		if e, ok := x.(protocol.Exit); ok {
			return e
		}
	}
	return protocol.Exit{}
}

func (c *client) waitEOF(d time.Duration) {
	c.t.Helper()
	c.waitFor("close", d, func(_ []protocol.Message, err error) bool { return err != nil })
}

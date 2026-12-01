package sessions_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/sessions"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/store"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/platform/native"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

var bin, stub string

// TestMain builds the binary and the stub agent, or uses AW_TEST_BIN and
// AW_STUB_BIN (make test-t490).
func TestMain(m *testing.M) {
	bin, stub = os.Getenv("AW_TEST_BIN"), os.Getenv("AW_STUB_BIN")
	var dir string
	if bin == "" || stub == "" {
		var err error
		dir, err = os.MkdirTemp("", "awsess")
		if err != nil {
			panic(err)
		}
		bin, stub = filepath.Join(dir, "agent-workspace"), filepath.Join(dir, "stubagent")
		for out, pkg := range map[string]string{bin: "../../../cmd/agent-workspace", stub: "../../testutil/stubagent"} {
			if b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
				panic(string(b))
			}
		}
	}
	code := m.Run()
	if dir != "" {
		os.RemoveAll(dir)
	}
	os.Exit(code)
}

type recorder struct {
	mu      sync.Mutex
	changes []api.SessionSummary
	ended   []api.SessionRecord
	live    []int
}

func (r *recorder) hooks() sessions.Hooks {
	return sessions.Hooks{
		Changed: func(s api.SessionSummary) { r.mu.Lock(); r.changes = append(r.changes, s); r.mu.Unlock() },
		Ended: func(_ api.SessionSummary, rec api.SessionRecord) {
			r.mu.Lock()
			r.ended = append(r.ended, rec)
			r.mu.Unlock()
		},
		Live: func(n int) { r.mu.Lock(); r.live = append(r.live, n); r.mu.Unlock() },
	}
}

func (r *recorder) waitState(t *testing.T, id, state string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		for _, c := range r.changes {
			if c.ID == id && c.State == state {
				r.mu.Unlock()
				return
			}
		}
		r.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("session %s never reached %s", id, state)
}

func (r *recorder) waitEnded(t *testing.T, n int) []api.SessionRecord {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		if len(r.ended) >= n {
			out := append([]api.SessionRecord(nil), r.ended...)
			r.mu.Unlock()
			return out
		}
		r.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("fewer than %d sessions ended", n)
	return nil
}

type env struct {
	t     *testing.T
	paths platform.Paths
	st    *store.Store
	rec   *recorder
	fake  string // a fake login shell that runs the stub agent
	work  string
}

func newEnv(t *testing.T) *env {
	run, err := os.MkdirTemp("/tmp", "aws")
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(run, 0o700)
	t.Setenv("AW_RUNTIME_DIR", run)
	t.Setenv("AW_NO_SCOPE", "1")
	t.Setenv("STUB_QUIET", "")
	paths := platform.Paths{Run: run, Logs: filepath.Join(run, "logs")}
	st, _ := store.Open(filepath.Join(run, "data"))
	// The fake login shell ignores -l -i -c and runs the stub agent, so an
	// agent session can be tested without claude or codex.
	fake := filepath.Join(run, "fakeshell")
	os.WriteFile(fake, []byte("#!/bin/sh\nexec "+stub+"\n"), 0o700)
	work := filepath.Join(run, "work")
	os.Mkdir(work, 0o700)
	e := &env{t: t, paths: paths, st: st, rec: &recorder{}, fake: fake, work: work}
	t.Cleanup(func() {
		ents, _ := os.ReadDir(run)
		for _, de := range ents {
			if id, ok := strings.CutSuffix(de.Name(), ".sock"); ok {
				exec.Command(bin, "dev", "kill", "--close", id).Run()
			}
		}
		time.Sleep(300 * time.Millisecond)
		os.RemoveAll(run)
	})
	return e
}

func (e *env) manager(max int) *sessions.Manager {
	m := sessions.New(sessions.Options{
		Platform: native.New(), Paths: e.paths, Binary: bin,
		Uploads: func(id string) (string, error) {
			d := filepath.Join(e.paths.Run, "up", id)
			return d, os.MkdirAll(d, 0o700)
		},
		History:     e.st,
		Installed:   func(context.Context, string) bool { return true },
		CheckFolder: func(f string) error { _, err := os.Stat(f); return err },
		Project:     func(string) (api.Project, bool, error) { return api.Project{}, false, nil },
		Hooks:       e.rec.hooks(),
		MaxSessions: max,
	})
	e.t.Cleanup(m.Close)
	return m
}

func (e *env) spec(agent string) api.SessionSpec {
	s := api.SessionSpec{Agent: agent, Folder: e.work, Shell: e.fake, Cols: 80, Rows: 24}
	if agent != "shell" {
		s.Prompt = "go"
	}
	return s
}

// terminal attaches a fake browser and collects the screen.
type terminal struct {
	b    *fakeBrowser
	done chan error
}

func attach(t *testing.T, m *sessions.Manager, id string, from uint64) *terminal {
	b := &fakeBrowser{in: make(chan []byte, 16), closed: make(chan struct{})}
	tm := &terminal{b: b, done: make(chan error, 1)}
	go func() { tm.done <- m.Attach(context.Background(), id, from, 100, 30, b) }()
	return tm
}

func (tm *terminal) send(m protocol.Message) { f, _ := protocol.Encode(m); tm.b.in <- f }

func (tm *terminal) screen() string {
	tm.b.mu.Lock()
	defer tm.b.mu.Unlock()
	var s strings.Builder
	for _, f := range tm.b.out {
		if m, err := protocol.Decode(protocol.Type(f[0]), f[5:]); err == nil {
			if o, ok := m.(protocol.Output); ok {
				s.Write(o.Data)
			}
		}
	}
	return s.String()
}

func (tm *terminal) wait(t *testing.T, sub string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(tm.screen(), sub) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q on screen: %q", sub, tm.screen())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartAttachStopAndHistory(t *testing.T) {
	e := newEnv(t)
	m := e.manager(20)
	s, err := m.Start(context.Background(), "me@example.com", e.spec("claude"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Agent != "claude" || s.Owner != "me@example.com" || len(m.List()) != 1 {
		t.Fatalf("%+v %v", s, m.List())
	}
	if _, err := os.Stat(filepath.Join(e.paths.Run, "up", s.ID)); err != nil {
		t.Fatal("no uploads folder")
	}
	tm := attach(t, m, s.ID, 0)
	tm.wait(t, "stub ready")
	tm.send(protocol.Input{Data: []byte("ping 1\r")})
	tm.wait(t, "pong 1")
	tm.send(protocol.Input{Data: []byte("hook Stop\r")})
	e.rec.waitState(t, s.ID, "done")
	tm.send(protocol.Kill{}) // not allowed from a browser
	if err := <-tm.done; err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if tm.b.code != sessions.CloseNotAllowed {
		t.Fatalf("close code %d", tm.b.code)
	}
	if stopping, err := m.Stop(s.ID); !stopping || err != nil {
		t.Fatalf("stop: %v %v", stopping, err)
	}
	e.rec.waitState(t, s.ID, "exited")
	if stopping, err := m.Stop(s.ID); stopping || err != nil { // lingering: Close
		t.Fatalf("close: %v %v", stopping, err)
	}
	recs := e.rec.waitEnded(t, 1)
	if recs[0].ID != s.ID || recs[0].FinalState != "exited" || recs[0].Reason != "stopped" {
		t.Fatalf("%+v", recs[0])
	}
	h, _ := e.st.History(10)
	if len(h) != 1 || h[0].ID != s.ID {
		t.Fatalf("history %+v", h)
	}
	if _, err := os.Stat(filepath.Join(e.paths.Run, s.ID+".exit.json")); !os.IsNotExist(err) {
		t.Fatal("exit record not removed after import")
	}
	if _, err := m.Stop(s.ID); api.AsError(err).Code != api.CodeNotFound {
		t.Fatalf("%v", err)
	}
}

func TestRestartAdoptsAndImports(t *testing.T) {
	e := newEnv(t)
	m1 := e.manager(20)
	a, err := m1.Start(context.Background(), "", e.spec("shell"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := m1.Start(context.Background(), "", e.spec("shell"))
	if err != nil {
		t.Fatal(err)
	}
	tm := attach(t, m1, a.ID, 0)
	tm.send(protocol.Input{Data: []byte("echo before-restart\r")})
	tm.wait(t, "echo: echo before-restart")
	tm.b.Close(1000, "")
	m1.Close() // the daemon stops; hosts keep running
	exec.Command(bin, "dev", "kill", "--close", b.ID).Run()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(e.paths.Run, b.ID+".sock")); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("b did not end")
		}
		time.Sleep(50 * time.Millisecond)
	}
	m2 := e.manager(20)
	if err := m2.Rediscover(); err != nil {
		t.Fatal(err)
	}
	list := m2.List()
	if len(list) != 1 || list[0].ID != a.ID {
		t.Fatalf("adopted %+v", list)
	}
	h, _ := e.st.History(10)
	if len(h) != 1 || h[0].ID != b.ID {
		t.Fatalf("b's exit record not imported: %+v", h)
	}
	tm2 := attach(t, m2, a.ID, 0)
	tm2.wait(t, "echo: echo before-restart") // replay through the new daemon
}

func TestLimitAndErrors(t *testing.T) {
	e := newEnv(t)
	m := e.manager(1)
	if _, err := m.Start(context.Background(), "", e.spec("shell")); err != nil {
		t.Fatal(err)
	}
	_, err := m.Start(context.Background(), "", e.spec("shell"))
	if api.AsError(err).Code != api.CodeTooManySessions {
		t.Fatalf("second session: %v", err)
	}
	bad := e.spec("shell")
	bad.Folder = "relative"
	if _, err := m.Start(context.Background(), "", bad); api.AsError(err).Code != api.CodeBadRequest {
		t.Fatalf("%v", err)
	}
	if err := m.Attach(context.Background(), "aaaaaaaaaa", 0, 80, 24, newBrowser(nil)); api.AsError(err).Code != api.CodeNotFound {
		t.Fatalf("%v", err)
	}
}

package main_test

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/session"
)

var bin string

// TestMain builds the binary, or uses a prebuilt one from AW_TEST_BIN
// (make test-t490 runs these tests on a machine without Go).
func TestMain(m *testing.M) {
	if p := os.Getenv("AW_TEST_BIN"); p != "" {
		bin = p
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "awbin")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "agent-workspace")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type env struct {
	t    *testing.T
	run  string
	home string
}

func newEnv(t *testing.T) *env {
	run, err := os.MkdirTemp("/tmp", "awe")
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(run, 0o700)
	home := t.TempDir()
	e := &env{t: t, run: run, home: home}
	t.Cleanup(func() {
		// Stop anything still running, then remove the folder.
		ents, _ := os.ReadDir(run)
		for _, de := range ents {
			if id, ok := strings.CutSuffix(de.Name(), ".sock"); ok {
				e.cmd("dev", "kill", "--close", id).Run()
			}
		}
		time.Sleep(200 * time.Millisecond)
		os.RemoveAll(run)
	})
	return e
}

func (e *env) cmd(args ...string) *exec.Cmd {
	c := exec.Command(bin, args...)
	c.Env = []string{"AW_RUNTIME_DIR=" + e.run, "HOME=" + e.home, "PATH=/usr/bin:/bin", "SHELL=/bin/sh", "LANG=en_US.UTF-8"}
	c.Dir = "/tmp"
	return c
}

func (e *env) output(args ...string) string {
	e.t.Helper()
	out, err := e.cmd(args...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return string(out)
}

// attach runs dev attach with a pipe as the keyboard.
type attached struct {
	cmd   *exec.Cmd
	in    io.WriteCloser
	mu    sync.Mutex
	out   bytes.Buffer
	errb  bytes.Buffer
	exitc chan error
}

func (e *env) attach(id string) *attached {
	e.t.Helper()
	a := &attached{cmd: e.cmd("dev", "attach", id), exitc: make(chan error, 1)}
	a.in, _ = a.cmd.StdinPipe()
	a.cmd.Stdout = writerFunc(func(p []byte) (int, error) { a.mu.Lock(); defer a.mu.Unlock(); return a.out.Write(p) })
	a.cmd.Stderr = &a.errb
	if err := a.cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	go func() { a.exitc <- a.cmd.Wait() }()
	return a
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func (a *attached) waitOutput(t *testing.T, sub string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		a.mu.Lock()
		s := a.out.String()
		a.mu.Unlock()
		if strings.Contains(s, sub) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %q in output:\n%q", sub, s)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (a *attached) waitExit(t *testing.T) {
	t.Helper()
	select {
	case err := <-a.exitc:
		if err != nil {
			t.Fatalf("attach exited with %v: %s", err, a.errb.String())
		}
	case <-time.After(5 * time.Second):
		a.cmd.Process.Kill()
		t.Fatal("attach did not exit")
	}
}

var startedRE = regexp.MustCompile(`Started session ([a-z2-7]{10}) `)

func TestDevRunAttachDetachReattachKill(t *testing.T) {
	e := newEnv(t)
	out := e.output("dev", "run", "--agent", "shell", "--shell", "/bin/sh", "--dir", "/tmp", "--size", "100x30")
	m := startedRE.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("dev run printed %q", out)
	}
	id := m[1]

	a := e.attach(id)
	a.in.Write([]byte("echo hi-$((40+2))\n"))
	a.waitOutput(t, "hi-42")
	a.in.Write([]byte{0x1c}) // Ctrl-\ detaches
	a.waitExit(t)
	if !strings.Contains(a.errb.String(), "detached; the session keeps running") {
		t.Fatalf("stderr %q", a.errb.String())
	}

	if ls := e.output("dev", "ls"); !strings.Contains(ls, id) || !strings.Contains(ls, "running") {
		t.Fatalf("dev ls after detach:\n%s", ls)
	}

	b := e.attach(id)
	b.waitOutput(t, "hi-42") // replayed
	b.in.Write([]byte("stty size\n"))
	b.waitOutput(t, "24 80") // a client without a terminal reports 80x24 and is the newest
	b.in.Write([]byte{0x1c})
	b.waitExit(t)

	// An interactive shell ignores SIGTERM, so this also covers the SIGKILL after the grace period.
	e.output("dev", "kill", "--close", id)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(session.SocketPath(e.run, id)); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session did not end")
		}
		time.Sleep(50 * time.Millisecond)
	}
	ls := e.output("dev", "ls")
	if !strings.Contains(ls, id) || !strings.Contains(ls, "exited (ended: stopped)") {
		t.Fatalf("dev ls after kill:\n%s", ls)
	}
	logb, _ := os.ReadFile(filepath.Join(e.run, "logs", "host-"+id+".log"))
	if !strings.Contains(string(logb), `"msg":"agent exited"`) || strings.Contains(string(logb), "hi-") {
		t.Fatalf("host log missing the exit or contains terminal content:\n%s", logb)
	}
}

func TestDevRunErrors(t *testing.T) {
	e := newEnv(t)
	out, err := e.cmd("dev", "run", "--agent", "shell", "--shell", "/bin/sh", "--dir", "/tmp/aw-no-such-dir").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "failed: folder not found") {
		t.Fatalf("missing folder: %v %s", err, out)
	}
	out, err = e.cmd("dev", "run", "--agent", "vim").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "unknown agent") {
		t.Fatalf("bad agent: %v %s", err, out)
	}
	out, err = e.cmd("dev", "attach", "aaaaaaaaaa").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "is not running") {
		t.Fatalf("attach to nothing: %v %s", err, out)
	}
}

func TestHostRejectsBadSpec(t *testing.T) {
	e := newEnv(t)
	c := e.cmd("host", "--id", "aaaaaaaaaa")
	c.Stdin = strings.NewReader(`{"id":"aaaaaaaaaa","agent":"claude","folder":"relative"}`)
	out, err := c.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 || !strings.Contains(string(out), "not an absolute path") {
		t.Fatalf("got %v %s", err, out)
	}
}

func TestHookAlwaysExitsZero(t *testing.T) {
	e := newEnv(t)
	c := e.cmd("hook", "--source", "claude", "--event", "Stop")
	c.Stdin = strings.NewReader(`{"hook_event_name":"Stop"}`)
	out, err := c.CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("hook without a host: %v %q", err, out)
	}
}

func TestHelp(t *testing.T) {
	e := newEnv(t)
	out := e.output("--help")
	if strings.Contains(out, "dev") {
		t.Fatalf("dev commands must be hidden from --help:\n%s", out)
	}
	if !strings.Contains(e.output("dev", "--help"), "dev attach ID") {
		t.Fatal("dev --help does not list the commands")
	}
}

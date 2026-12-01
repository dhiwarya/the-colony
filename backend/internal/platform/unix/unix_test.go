//go:build darwin || linux

package unix_test

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/launch"
	"github.com/dhiwarya/the-colony/backend/internal/platform/unix"
)

// shortDir returns a private folder with a short path; t.TempDir() on macOS
// can exceed the socket path limit.
func shortDir(t *testing.T) string {
	d, err := os.MkdirTemp("/tmp", "aw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestSocketPathLimit(t *testing.T) {
	p := unix.New()
	dir := shortDir(t)
	// 103, 104, 105 bytes on macOS; 107, 108, 109 on Linux.
	for _, n := range []int{unix.MaxSocketPath, unix.MaxSocketPath + 1, unix.MaxSocketPath + 2} {
		name := strings.Repeat("s", n-len(dir)-1)
		addr := filepath.Join(dir, name)
		if len(addr) != n {
			t.Fatalf("built a %d-byte path", len(addr))
		}
		l, err := p.Listen(addr)
		if n <= unix.MaxSocketPath {
			if err != nil {
				t.Fatalf("%d bytes: %v", n, err)
			}
			l.Close()
		} else if err == nil || !strings.Contains(err.Error(), fmt.Sprintf(" allows %d: ", unix.MaxSocketPath)) {
			t.Fatalf("%d bytes: want a clear error, got %v", n, err)
		}
	}
}

func TestListenModesAndPeerCheck(t *testing.T) {
	p := unix.New()
	dir := shortDir(t)
	addr := filepath.Join(dir, "x.sock")
	l, err := p.Listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	fi, _ := os.Stat(addr)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %04o", fi.Mode().Perm())
	}
	go func() {
		c, err := p.Dial(addr, time.Second)
		if err == nil {
			c.Write([]byte("hi"))
			c.Close()
		}
	}()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	uid, err := unix.PeerUID(c)
	if err != nil || uid != os.Getuid() {
		t.Fatalf("peer uid %d, %v", uid, err)
	}
	b, _ := io.ReadAll(c)
	if string(b) != "hi" {
		t.Fatalf("read %q", b)
	}
	// A second host on the same address is refused; a stale socket is replaced.
	if _, err := p.Listen(addr); err == nil {
		t.Fatal("listened twice on one address")
	}
	l.Close()
	if l2, err := p.Listen(addr); err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	} else {
		l2.Close()
	}
}

func TestPrivateDir(t *testing.T) {
	p := unix.New()
	dir := filepath.Join(shortDir(t), "run")
	if err := p.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o755)
	if err := p.EnsurePrivateDir(dir); err == nil {
		t.Fatal("accepted a folder open to others")
	}
	if _, err := p.Listen(filepath.Join(dir, "x.sock")); err == nil {
		t.Fatal("listened in a folder open to others")
	}
}

func TestTerminal(t *testing.T) {
	p := unix.New()
	term, err := p.StartTerminal(launch.Command{
		Path: "/bin/sh",
		Args: []string{"/bin/sh", "-c", `stty size; read line; echo "got:$line"; exit 3`},
		Env:  []string{"PATH=/usr/bin:/bin"},
		Dir:  "/tmp",
	}, 91, 27)
	if err != nil {
		t.Fatal(err)
	}
	term.Write([]byte("hello\n"))
	out := make(chan string)
	go func() { b, _ := io.ReadAll(term); out <- string(b) }()
	code, sig, err := term.Wait()
	if code != 3 || sig != "" || err != nil {
		t.Fatalf("exit %d %q %v", code, sig, err)
	}
	var s string
	select {
	case s = <-out:
	case <-time.After(2 * time.Second):
		term.Close()
		s = <-out
	}
	if !strings.Contains(s, "27 91") || !strings.Contains(s, "got:hello") {
		t.Fatalf("output %q", s)
	}
}

func TestTerminateGroup(t *testing.T) {
	p := unix.New()
	term, err := p.StartTerminal(launch.Command{
		Path: "/bin/sh", Args: []string{"/bin/sh", "-c", "sleep 30 & wait"}, Env: []string{"PATH=/usr/bin:/bin"}, Dir: "/tmp",
	}, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, term)
	time.Sleep(100 * time.Millisecond)
	if err := term.Terminate(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var sig string
	go func() { _, sig, _ = term.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		term.Kill()
		t.Fatal("SIGTERM did not stop the group")
	}
	if sig != "SIGTERM" {
		t.Fatalf("signal %q", sig)
	}
	term.Close()
}

func TestPasswdShell(t *testing.T) {
	passwd := []byte("root:x:0:0:root:/root:/bin/bash\ndhiwa:x:1000:1000:,,,:/home/dhiwa:/bin/bash\nagent:x:1001:1001::/home/agent:/bin/bash\nbad line\n")
	if got := unix.PasswdShell(passwd, 1001); got != "/bin/bash" {
		t.Fatalf("got %q", got)
	}
	if got := unix.PasswdShell(passwd, 42); got != "" {
		t.Fatalf("unknown uid: %q", got)
	}
	t.Setenv("SHELL", "")
	if s := unix.LoginShell(); !strings.HasPrefix(s, "/") {
		t.Fatalf("LoginShell without $SHELL: %q", s)
	}
}

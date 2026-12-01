//go:build darwin || linux

// Package unix implements the platform layer on macOS and Linux. The two
// differ only in the peer check and the socket path limit (peer_*.go).
package unix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/dhiwarya/the-colony/backend/internal/launch"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"golang.org/x/sys/unix"
)

// Platform is the macOS and Linux implementation.
type Platform struct{}

// New returns the platform.
func New() Platform { return Platform{} }

var _ platform.Platform = Platform{}

// MaxAddrLen implements platform.Platform.
func (Platform) MaxAddrLen() int { return MaxSocketPath }

// terminal is a program on a PTY.
type terminal struct {
	*os.File
	cmd *exec.Cmd

	mu     sync.Mutex // orders Resize (raw fd use) against Close
	closed bool
}

// StartTerminal implements platform.Platform. pty starts the program with
// Setsid and Setctty, so it leads its own session and process group.
func (Platform) StartTerminal(c launch.Command, cols, rows int) (platform.Terminal, error) {
	cmd := &exec.Cmd{Path: c.Path, Args: c.Args, Env: c.Env, Dir: c.Dir}
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, err
	}
	return &terminal{File: f, cmd: cmd}, nil
}

func (t *terminal) Resize(cols, rows int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return os.ErrClosed
	}
	return pty.Setsize(t.File, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

func (t *terminal) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	return t.File.Close()
}

func (t *terminal) Pid() int { return t.cmd.Process.Pid }

func (t *terminal) Terminate() error { return t.group(syscall.SIGTERM) }

func (t *terminal) Kill() error { return t.group(syscall.SIGKILL) }

func (t *terminal) group(sig syscall.Signal) error {
	err := syscall.Kill(-t.cmd.Process.Pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (t *terminal) Wait() (int, string, error) {
	err := t.cmd.Wait()
	ps := t.cmd.ProcessState
	if ps == nil {
		return -1, "", err
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -1, unix.SignalName(ws.Signal()), nil
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return ps.ExitCode(), "", err
	}
	return ps.ExitCode(), "", nil
}

// peerListener drops connections from other users.
type peerListener struct {
	net.Listener
	uid int
}

func (l peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uid, err := PeerUID(c)
		if err == nil && uid == l.uid {
			return c, nil
		}
		c.Close()
	}
}

// Listen implements platform.Platform: a 0600 socket in a private folder.
func (p Platform) Listen(addr string) (net.Listener, error) {
	if len(addr) > MaxSocketPath {
		return nil, fmt.Errorf("socket path is %d bytes; %s allows %d: %s", len(addr), osName, MaxSocketPath, addr)
	}
	if err := p.checkPrivate(filepath.Dir(addr)); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(addr); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", addr)
		}
		if c, err := net.DialTimeout("unix", addr, 200*time.Millisecond); err == nil {
			c.Close()
			return nil, fmt.Errorf("%s is in use", addr)
		}
		os.Remove(addr) // stale socket from a crashed host
	}
	old := syscall.Umask(0o177)
	l, err := net.Listen("unix", addr)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(addr, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	return peerListener{Listener: l, uid: os.Getuid()}, nil
}

// Dial implements platform.Platform.
func (Platform) Dial(addr string, timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout("unix", addr, timeout)
}

// StartDetached implements platform.Platform.
func (Platform) StartDetached(path string, args []string, stdin []byte, logPath string) (*os.Process, error) {
	logf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	cmd := exec.Command(path, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout = nil // /dev/null
	cmd.Stderr = logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Process, nil
}

// Shells implements platform.Platform.
func (Platform) Shells() []string { return Shells() }

// LoginShell implements platform.Platform.
func (Platform) LoginShell() string { return LoginShell() }

// RunLogin implements platform.Platform.
func (Platform) RunLogin(ctx context.Context, timeout time.Duration, script string, args ...string) ([]byte, int, error) {
	r := RunLogin(ctx, timeout, script, args...)
	return r.Stdout, r.ExitCode, r.Err
}

// ScopedCommand implements platform.Platform.
func (Platform) ScopedCommand(unit, path string, args []string) (string, []string) {
	return ScopeCommand(unit, path, args)
}

// Paths implements platform.Platform. AW_RUNTIME_DIR replaces the run folder
// (tests), with logs inside it.
func (Platform) Paths() (platform.Paths, error) {
	if d := os.Getenv("AW_RUNTIME_DIR"); d != "" {
		return platform.Paths{Run: d, Logs: filepath.Join(d, "logs")}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return platform.Paths{}, err
	}
	root := filepath.Join(home, ".agent-workspace")
	return platform.Paths{Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}, nil
}

// EnsurePrivateDir implements platform.Platform.
func (p Platform) EnsurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return p.checkPrivate(dir)
}

func (Platform) checkPrivate(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s belongs to another user", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is open to other users (mode %04o); it must be 0700", dir, fi.Mode().Perm())
	}
	return nil
}

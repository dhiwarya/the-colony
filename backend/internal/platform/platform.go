// Package platform keeps everything OS-specific behind one interface (C2).
// Only this package and its subpackages import OS-specific code.
package platform

import (
	"context"
	"io"
	"net"
	"os"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/launch"
)

// Terminal is a running program attached to a pseudo-terminal.
type Terminal interface {
	io.ReadWriteCloser // the terminal's master side
	Resize(cols, rows int) error
	Pid() int
	// Terminate asks the program's process group to stop; Kill forces it.
	Terminate() error
	Kill() error
	// Wait waits for the program to exit. signal is empty unless a signal ended it.
	Wait() (code int, signal string, err error)
}

// Paths are the runtime locations.
type Paths struct {
	Run  string // sockets and exit records
	Logs string
}

// Platform is the set of OS services the session host needs.
type Platform interface {
	// StartTerminal starts cmd as a session leader with the terminal as its
	// controlling terminal.
	StartTerminal(cmd launch.Command, cols, rows int) (Terminal, error)
	// Listen opens a local channel that only the current user can use. Accept
	// drops connections from other users.
	Listen(addr string) (net.Listener, error)
	// Dial connects to a local channel.
	Dial(addr string, timeout time.Duration) (net.Conn, error)
	// StartDetached starts a program in its own session, with stdin fed from
	// the given bytes, stdout discarded and stderr appended to logPath.
	StartDetached(path string, args []string, stdin []byte, logPath string) (*os.Process, error)
	// ScopedCommand wraps a command so the process gets its own process tree
	// that survives the daemon's service being stopped (on Linux under
	// systemd: a systemd user scope). Elsewhere it returns its input.
	ScopedCommand(unit, path string, args []string) (string, []string)
	// Shells returns the login shells installed (absolute paths).
	Shells() []string
	// LoginShell returns the user's login shell.
	LoginShell() string
	// RunLogin runs script through the login shell (so PATH matches a
	// terminal) with a timeout and returns its stdout and exit code. err is
	// set for a timeout or a start failure.
	RunLogin(ctx context.Context, timeout time.Duration, script string, args ...string) (stdout []byte, exitCode int, err error)
	// Paths returns the runtime folders (not created).
	Paths() (Paths, error)
	// EnsurePrivateDir creates dir (mode 0700) or checks that an existing one
	// belongs to the current user and is not open to others.
	EnsurePrivateDir(dir string) error
	// MaxAddrLen is the longest local channel address.
	MaxAddrLen() int
}

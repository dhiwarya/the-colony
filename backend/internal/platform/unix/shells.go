//go:build darwin || linux

package unix

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ParseShells returns the absolute paths listed in an /etc/shells file, in
// order, without duplicates, keeping only those for which exists is true.
func ParseShells(content []byte, exists func(string) bool) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(content))
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" || !filepath.IsAbs(line) || strings.ContainsAny(line, " \t") {
			continue
		}
		if slices.Contains(out, line) || !exists(line) {
			continue
		}
		out = append(out, line)
	}
	return out
}

// Shells reads /etc/shells and returns the shells that exist.
func Shells() []string {
	b, err := os.ReadFile("/etc/shells")
	if err != nil {
		return nil
	}
	return ParseShells(b, func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
	})
}

// LoginShell returns $SHELL, or the user's shell from the user database
// (a daemon started by launchd or systemd may have no $SHELL), or /bin/sh.
func LoginShell() string {
	if s := os.Getenv("SHELL"); filepath.IsAbs(s) {
		return s
	}
	if s := userDBShell(); filepath.IsAbs(s) {
		return s
	}
	return "/bin/sh"
}

// PasswdShell returns the shell field of uid's line in an /etc/passwd file.
func PasswdShell(passwd []byte, uid int) string {
	sc := bufio.NewScanner(bytes.NewReader(passwd))
	for sc.Scan() {
		f := strings.Split(sc.Text(), ":")
		if len(f) == 7 && f[2] == strconv.Itoa(uid) {
			return strings.TrimSpace(f[6])
		}
	}
	return ""
}

func userDBShell() string {
	switch runtime.GOOS {
	case "linux":
		b, err := os.ReadFile("/etc/passwd")
		if err != nil {
			return ""
		}
		return PasswdShell(b, os.Getuid())
	case "darwin":
		u, err := user.Current()
		if err != nil {
			return ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/usr/bin/dscl", ".", "-read", "/Users/"+u.Username, "UserShell").Output()
		if err != nil {
			return ""
		}
		_, v, _ := strings.Cut(strings.TrimSpace(string(out)), ":")
		return strings.TrimSpace(v)
	}
	return ""
}

// Result is the outcome of a command run through the login shell.
type Result struct {
	Stdout   []byte
	ExitCode int
	Err      error // timeout or start failure; nil if the command ran
}

// RunLogin runs script with `$SHELL -l -i -c`, so the PATH matches a Terminal
// session. Stdin is empty; stderr is discarded. The process group is killed
// on timeout.
func RunLogin(ctx context.Context, timeout time.Duration, script string, args ...string) Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	shell := LoginShell()
	cmd := exec.CommandContext(ctx, shell, append([]string{"-l", "-i", "-c", script, "aw"}, args...)...)
	cmd.Stdin = nil
	var out bytes.Buffer
	cmd.Stdout = &limited{w: &out, n: 256 << 10}
	cmd.Stderr = nil
	cmd.SysProcAttr = groupAttr()
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	r := Result{Stdout: out.Bytes()}
	if ctx.Err() != nil {
		r.Err = ctx.Err()
		return r
	}
	if ee, ok := err.(*exec.ExitError); ok {
		r.ExitCode = ee.ExitCode()
		return r
	}
	r.Err = err
	return r
}

type limited struct {
	w *bytes.Buffer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.n - l.w.Len(); room > 0 {
		l.w.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

//go:build darwin || linux

package unix

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// ScopeCommand returns the program and arguments that start path in its own
// systemd user scope, when this process runs under a systemd user manager on
// Linux (design 4.2). Otherwise it returns path and args unchanged.
//
// A session host started this way is outside the daemon service's control
// group, so stopping or restarting the service doesn't kill it (checked on
// the T490 on 2026-11-23).
func ScopeCommand(unit, path string, args []string) (string, []string) {
	if !UnderSystemd() {
		return path, args
	}
	run, err := exec.LookPath("systemd-run")
	if err != nil {
		return path, args
	}
	full := append([]string{"--user", "--scope", "--quiet", "--collect", "--unit=" + unit, "--", path}, args...)
	return run, full
}

// UnderSystemd reports whether this process is a systemd user service on
// Linux: INVOCATION_ID is set by systemd for every unit it starts, and
// XDG_RUNTIME_DIR points at the user manager's bus.
func UnderSystemd() bool {
	if runtime.GOOS != "linux" || os.Getenv("INVOCATION_ID") == "" {
		return false
	}
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(rt, "systemd"))
	return err == nil && os.Getenv("AW_NO_SCOPE") != "1"
}

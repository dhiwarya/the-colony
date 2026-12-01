package power

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// DarwinControls runs caffeinate and pmset on macOS.
type DarwinControls struct {
	// RulePath is the admin rule file (default /etc/sudoers.d/agent-workspace).
	RulePath string
}

// StartCaffeinate implements Controls: `caffeinate -i -w <daemon pid>`.
func (d DarwinControls) StartCaffeinate() (func(), error) {
	cmd := exec.Command("/usr/bin/caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go cmd.Wait()
	return func() { cmd.Process.Kill() }, nil
}

// SetDisableSleep implements Controls through the narrow sudo rule.
func (d DarwinControls) SetDisableSleep(on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/sudo", "-n", "/usr/bin/pmset", "-a", "disablesleep", v).CombinedOutput()
	if err != nil {
		return &pmsetError{err: err, out: string(out)}
	}
	return nil
}

// AdminRule implements Controls.
func (d DarwinControls) AdminRule() bool {
	p := d.RulePath
	if p == "" {
		p = "/etc/sudoers.d/agent-workspace"
	}
	_, err := os.Stat(p)
	return err == nil
}

type pmsetError struct {
	err error
	out string
}

func (e *pmsetError) Error() string { return "pmset: " + e.err.Error() + ": " + e.out }

// Package catalog knows which agents and shells the machine has, and whether
// the agents are signed in (C10, design 1.9). The launch commands themselves
// are built by internal/launch (unit 1).
package catalog

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// Result is a command's outcome (see platform/unix.Result).
type Result struct {
	Stdout   []byte
	ExitCode int
	Err      error // timeout or start failure
}

// Runner runs a script through the login shell.
type Runner func(ctx context.Context, timeout time.Duration, script string, args ...string) Result

// Timing.
const (
	CommandTimeout = 10 * time.Second
	StatusTTL      = 5 * time.Minute
)

// SignedInFromClaude maps `claude auth status` output: JSON with loggedIn.
func SignedInFromClaude(r Result) string {
	if r.Err != nil {
		return api.SignedInUnknown
	}
	var v struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal(r.Stdout, &v) == nil && v.LoggedIn != nil {
		if *v.LoggedIn && r.ExitCode == 0 {
			return api.SignedInYes
		}
		return api.SignedInNo
	}
	if r.ExitCode == 0 {
		return api.SignedInUnknown // unexpected output
	}
	return api.SignedInNo
}

// SignedInFromCodex maps `codex login status`: exit 0 is a stored login.
func SignedInFromCodex(r Result) string {
	switch {
	case r.Err != nil:
		return api.SignedInUnknown
	case r.ExitCode == 0:
		return api.SignedInYes
	}
	return api.SignedInNo
}

// Catalog caches agent detection and sign-in status.
type Catalog struct {
	run      Runner
	now      func() time.Time
	headless bool // no desktop: show device-code logins (the T490)

	mu      sync.Mutex
	agents  []api.AgentStatus
	checked time.Time
	shells  func() []string
	login   func() string
}

// New returns a catalog. shells lists /etc/shells entries that exist; login
// returns the login shell.
func New(run Runner, shells func() []string, login func() string, headless bool) *Catalog {
	return &Catalog{run: run, now: time.Now, shells: shells, login: login, headless: headless}
}

// SetClock replaces the clock (tests).
func (c *Catalog) SetClock(now func() time.Time) { c.now = now }

// Agents returns the cached status, refreshing it when older than 5 minutes
// or when force is set.
func (c *Catalog) Agents(ctx context.Context, force bool) []api.AgentStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.agents != nil && c.now().Sub(c.checked) < StatusTTL {
		return append([]api.AgentStatus(nil), c.agents...)
	}
	c.agents = c.detect(ctx)
	c.checked = c.now()
	return append([]api.AgentStatus(nil), c.agents...)
}

func (c *Catalog) detect(ctx context.Context) []api.AgentStatus {
	paths := map[string]string{}
	r := c.run(ctx, CommandTimeout, `command -v claude; command -v codex; true`)
	for _, line := range strings.Split(string(r.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if filepath.IsAbs(line) {
			paths[filepath.Base(line)] = line
		}
	}
	codexLogin := "codex login"
	if c.headless {
		codexLogin = "codex login --device-auth"
	}
	out := []api.AgentStatus{
		{Kind: session.AgentClaude, Path: paths["claude"], LoginCommand: "claude auth login", SignedIn: api.SignedInUnknown},
		{Kind: session.AgentCodex, Path: paths["codex"], LoginCommand: codexLogin, SignedIn: api.SignedInUnknown},
	}
	for i := range out {
		a := &out[i]
		a.Installed = a.Path != ""
		if !a.Installed {
			a.SignedIn = api.SignedInNo
			continue
		}
		switch a.Kind {
		case session.AgentClaude:
			a.SignedIn = SignedInFromClaude(c.run(ctx, CommandTimeout, `exec "$1" auth status --json`, a.Path))
		case session.AgentCodex:
			a.SignedIn = SignedInFromCodex(c.run(ctx, CommandTimeout, `exec "$1" login status`, a.Path))
		}
	}
	return out
}

// Installed reports whether an agent kind can be started (shells always can).
func (c *Catalog) Installed(ctx context.Context, kind string) bool {
	if kind == session.AgentShell {
		return true
	}
	for _, a := range c.Agents(ctx, false) {
		if a.Kind == kind {
			return a.Installed
		}
	}
	return false
}

// Shells returns the machine's shells, the login shell marked as default.
func (c *Catalog) Shells() []api.Shell {
	def := c.login()
	var out []api.Shell
	found := false
	for _, p := range c.shells() {
		s := api.Shell{Path: p, Name: filepath.Base(p), Default: p == def}
		found = found || s.Default
		out = append(out, s)
	}
	if !found && def != "" {
		out = append([]api.Shell{{Path: def, Name: filepath.Base(def), Default: true}}, out...)
	}
	return out
}

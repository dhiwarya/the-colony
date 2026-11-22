// Package launch turns a LaunchSpec into the command that runs in the
// session's terminal (design 1.4).
package launch

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// Script is the fixed shell script for agents: the agent and its arguments
// arrive as $0 and $@, never as shell text.
const Script = `exec "$0" "$@"`

// DefaultShell is used when neither the spec nor the environment names one.
const DefaultShell = "/bin/zsh"

// ClaudeHooks are the hook events registered for Claude sessions.
var ClaudeHooks = []string{"UserPromptSubmit", "PostToolUse", "Notification", "Stop"}

// Command is a program to start in the PTY.
type Command struct {
	Path string   // absolute path of the program (the login shell)
	Args []string // full argv, Args[0] included
	Env  []string
	Dir  string
}

// Build returns the command for spec. env is the starter's environment;
// hostAddr is the session socket path.
func Build(spec session.LaunchSpec, hostAddr string, env []string) (Command, error) {
	if err := spec.Validate(); err != nil {
		return Command{}, err
	}
	shell := spec.Shell
	if shell == "" {
		shell = lookup(env, "SHELL")
	}
	if shell == "" || !strings.HasPrefix(shell, "/") {
		shell = DefaultShell
	}
	cmd := Command{Path: shell, Dir: spec.Folder, Env: Env(env, spec.ID, hostAddr)}
	switch spec.Agent {
	case session.AgentShell:
		cmd.Args = []string{shell, "-l", "-i"}
		return cmd, nil
	case session.AgentClaude:
		settings, err := ClaudeSettings(spec.Binary)
		if err != nil {
			return Command{}, err
		}
		args := []string{"claude", "--settings", settings}
		for _, d := range spec.ExtraDirs {
			args = append(args, "--add-dir", d)
		}
		if spec.InitialPrompt != "" {
			args = append(args, "--", spec.InitialPrompt) // --add-dir takes several values; -- ends them
		}
		cmd.Args = append([]string{shell, "-l", "-i", "-c", Script}, args...)
	case session.AgentCodex:
		args := []string{"codex"}
		for _, c := range CodexConfig(spec.Binary) {
			args = append(args, "-c", c)
		}
		for _, d := range spec.ExtraDirs {
			args = append(args, "--add-dir", d)
		}
		if spec.InitialPrompt != "" {
			args = append(args, "--", spec.InitialPrompt)
		}
		cmd.Args = append([]string{shell, "-l", "-i", "-c", Script}, args...)
	default:
		return Command{}, fmt.Errorf("unknown agent %q", spec.Agent)
	}
	return cmd, nil
}

// Env returns the agent's environment: the starter's, plus the session
// variables, terminal type and a UTF-8 locale if none is set.
func Env(env []string, id, hostAddr string) []string {
	set := map[string]string{
		"AW_SESSION_ID": id,
		"AW_HOST_ADDR":  hostAddr,
		"TERM":          "xterm-256color",
		"COLORTERM":     "truecolor",
	}
	if !hasUTF8Locale(env) {
		set["LANG"] = "en_US.UTF-8"
	}
	out := make([]string, 0, len(env)+len(set))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, replaced := set[k]; !replaced {
			out = append(out, kv)
		}
	}
	for _, k := range []string{"AW_SESSION_ID", "AW_HOST_ADDR", "TERM", "COLORTERM", "LANG"} {
		if v, ok := set[k]; ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// hasUTF8Locale reports whether the effective character locale
// (LC_ALL, then LC_CTYPE, then LANG) is UTF-8.
func hasUTF8Locale(env []string) bool {
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := lookup(env, k); v != "" {
			v = strings.ToLower(v)
			return strings.Contains(v, "utf-8") || strings.Contains(v, "utf8")
		}
	}
	return false
}

func lookup(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val // the last one wins, as in exec
		}
	}
	return v
}

// ShellQuote quotes s for a POSIX shell.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// HookCommand is the shell command Claude runs for a hook event.
func HookCommand(binary, event string) string {
	return ShellQuote(binary) + " hook --source claude --event " + event
}

type claudeHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type claudeMatcher struct {
	Hooks []claudeHook `json:"hooks"`
}

// ClaudeSettingsDoc is the shape of the --settings JSON.
type ClaudeSettingsDoc struct {
	Hooks map[string][]claudeMatcher `json:"hooks"`
}

// ClaudeSettings returns the --settings JSON with the session's hooks.
func ClaudeSettings(binary string) (string, error) {
	doc := ClaudeSettingsDoc{Hooks: map[string][]claudeMatcher{}}
	for _, ev := range ClaudeHooks {
		doc.Hooks[ev] = []claudeMatcher{{Hooks: []claudeHook{{Type: "command", Command: HookCommand(binary, ev)}}}}
	}
	b, err := json.Marshal(doc)
	return string(b), err
}

// ParseClaudeSettings returns event -> command from a --settings document.
func ParseClaudeSettings(s string) (map[string]string, error) {
	var doc ClaudeSettingsDoc
	if err := json.Unmarshal([]byte(s), &doc); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for ev, ms := range doc.Hooks {
		if len(ms) != 1 || len(ms[0].Hooks) != 1 || ms[0].Hooks[0].Type != "command" {
			return nil, fmt.Errorf("unexpected hook layout for %s", ev)
		}
		out[ev] = ms[0].Hooks[0].Command
	}
	return out, nil
}

// CodexNotifyArgs is the program Codex runs on agent-turn-complete; Codex
// appends the event JSON as the last argument.
func CodexNotifyArgs(binary string) []string {
	return []string{binary, "hook", "--source", "codex"}
}

// CodexConfig returns the -c values for a Codex session: the notify program,
// and TUI notifications (OSC 9) for approval prompts only.
func CodexConfig(binary string) []string {
	parts := make([]string, 0, 4)
	for _, a := range CodexNotifyArgs(binary) {
		parts = append(parts, TOMLString(a))
	}
	return []string{
		"notify=[" + strings.Join(parts, ",") + "]",
		`tui.notifications=["approval-requested"]`,
		`tui.notification_method="osc9"`,
		`tui.notification_condition="always"`,
	}
}

// TOMLString returns s as a TOML basic string.
func TOMLString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

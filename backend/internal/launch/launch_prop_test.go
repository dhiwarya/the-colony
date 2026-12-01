package launch_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/launch"
	"github.com/dhiwarya/the-colony/backend/internal/session"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	toml "github.com/pelletier/go-toml/v2"
	"pgregory.net/rapid"
)

func genEnv() *rapid.Generator[[]string] {
	return rapid.Custom(func(t *rapid.T) []string {
		env := []string{"HOME=/Users/me", "PATH=/usr/bin:/bin"}
		for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
			if v := rapid.SampledFrom([]string{"", "en_US.UTF-8", "C", "POSIX", "de_DE.utf8", "ja_JP.eucJP"}).Draw(t, k); v != "" {
				env = append(env, k+"="+v)
			}
		}
		if rapid.Bool().Draw(t, "shellvar") {
			env = append(env, "SHELL="+rapid.SampledFrom([]string{"/bin/zsh", "/bin/bash"}).Draw(t, "shell"))
		}
		if rapid.Bool().Draw(t, "term") {
			env = append(env, "TERM=dumb")
		}
		return env
	})
}

func envValue(env []string, k string) (string, int) {
	v, n := "", 0
	for _, kv := range env {
		if key, val, _ := strings.Cut(kv, "="); key == k {
			v, n = val, n+1
		}
	}
	return v, n
}

// P10: argument structure for any launch spec and environment.
func TestPropBuild(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		spec := testgen.LaunchSpec().Draw(t, "spec")
		env := genEnv().Draw(t, "env")
		cmd, err := launch.Build(spec, "/Users/me/.agent-workspace/run/x.sock", env)
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Args[0] != cmd.Path || cmd.Args[1] != "-l" || cmd.Args[2] != "-i" || cmd.Dir != spec.Folder {
			t.Fatalf("not a login shell in the folder: %q", cmd.Args)
		}
		if spec.Agent == session.AgentShell {
			if len(cmd.Args) != 3 {
				t.Fatalf("shell args %q", cmd.Args)
			}
		} else {
			if cmd.Args[3] != "-c" || cmd.Args[4] != launch.Script || cmd.Args[5] != spec.Agent {
				t.Fatalf("agent not passed as $0 of the fixed script: %q", cmd.Args)
			}
			args := cmd.Args[6:]
			if spec.InitialPrompt != "" {
				if args[len(args)-1] != spec.InitialPrompt || args[len(args)-2] != "--" {
					t.Fatalf("prompt is not the last argument after --: %q", args)
				}
				args = args[:len(args)-2]
			} else if slices.Contains(args, "--") {
				t.Fatalf("-- without a prompt: %q", args)
			}
			var dirs []string
			for i := 0; i < len(args); i++ {
				if args[i] == "--add-dir" && i+1 < len(args) {
					dirs = append(dirs, args[i+1])
					i++
				}
			}
			if !slices.Equal(dirs, spec.ExtraDirs) && !(len(dirs) == 0 && len(spec.ExtraDirs) == 0) {
				t.Fatalf("--add-dir %q, want %q", dirs, spec.ExtraDirs)
			}
			if spec.Agent == session.AgentCodex && !slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "notify=[") }) {
				t.Fatalf("codex without notify: %q", args)
			}
			if spec.Agent == session.AgentClaude && args[0] != "--settings" {
				t.Fatalf("claude without --settings: %q", args)
			}
		}
		// Environment.
		if v, n := envValue(cmd.Env, "AW_SESSION_ID"); v != spec.ID || n != 1 {
			t.Fatalf("AW_SESSION_ID %q x%d", v, n)
		}
		if v, n := envValue(cmd.Env, "TERM"); v != "xterm-256color" || n != 1 {
			t.Fatalf("TERM %q x%d", v, n)
		}
		eff := ""
		for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
			if v, _ := envValue(env, k); v != "" {
				eff = strings.ToLower(v)
				break
			}
		}
		utf8 := strings.Contains(eff, "utf-8") || strings.Contains(eff, "utf8")
		lang, _ := envValue(cmd.Env, "LANG")
		orig, _ := envValue(env, "LANG")
		if utf8 && lang != orig {
			t.Fatalf("LANG changed although a UTF-8 locale is set (%q -> %q)", orig, lang)
		}
		if !utf8 && lang != "en_US.UTF-8" {
			t.Fatalf("LANG %q although no UTF-8 locale is set", lang)
		}
	})
}

// P10 end to end: a real login-free /bin/sh runs the fixed script and the
// program receives exactly the arguments, prompt included.
func TestPropScriptPassesArgs(t *testing.T) {
	echoArgs, err := filepath.Abs(filepath.Join(t.TempDir(), "echoargs"))
	if err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
for a do printf '%s\0' "$a"; done
`
	if err := os.WriteFile(echoArgs, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(t *rapid.T) {
		args := rapid.SliceOfN(testgen.UTF8Text(), 0, 4).Draw(t, "args")
		cmd := exec.Command("/bin/sh", append([]string{"-c", launch.Script, echoArgs}, args...)...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if len(args) == 0 {
			if len(out) != 0 {
				t.Fatalf("output %q", out)
			}
			return
		}
		var got []string
		if len(out) > 0 {
			got = strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
		}
		if !reflect.DeepEqual(got, args) {
			t.Fatalf("got %q, want %q", got, args)
		}
	})
}

// P11: the Claude settings JSON parses back to the same hooks.
func TestPropClaudeSettings(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bin := testgen.AbsPath().Draw(t, "bin")
		s, err := launch.ClaudeSettings(bin)
		if err != nil {
			t.Fatal(err)
		}
		got, err := launch.ParseClaudeSettings(s)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{}
		for _, ev := range launch.ClaudeHooks {
			want[ev] = launch.HookCommand(bin, ev)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
}

// P12: /bin/sh splits the hook command back into the exact path and arguments.
func TestPropHookCommandQuoting(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bin := testgen.AbsPath().Draw(t, "bin")
		ev := rapid.SampledFrom(launch.ClaudeHooks).Draw(t, "event")
		script := `set -- ` + launch.HookCommand(bin, ev) + `; printf '%s\0' "$@"`
		out, err := exec.Command("/bin/sh", "-c", script).Output()
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
		want := []string{bin, "hook", "--source", "claude", "--event", ev}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

// P13: a TOML parser reads the Codex notify value back as the argument list.
func TestPropCodexNotifyTOML(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bin := rapid.OneOf(testgen.AbsPath(), rapid.Map(rapid.String(), func(s string) string { return "/" + s })).Draw(t, "bin")
		if !utf8Valid(bin) {
			t.Skip("not UTF-8")
		}
		found := false
		for _, c := range launch.CodexConfig(bin) {
			var doc map[string]any
			if err := toml.Unmarshal([]byte(c), &doc); err != nil {
				t.Fatalf("-c %q is not TOML: %v", c, err)
			}
			if strings.HasPrefix(c, "notify=") {
				raw := doc["notify"].([]any)
				got := make([]string, len(raw))
				for i, v := range raw {
					got[i] = v.(string)
				}
				found = true
				if !reflect.DeepEqual(got, launch.CodexNotifyArgs(bin)) {
					t.Fatalf("got %q, want %q", got, launch.CodexNotifyArgs(bin))
				}
			}
		}
		if !found {
			t.Fatal("no notify= entry")
		}
	})
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "\uFFFD") == s }

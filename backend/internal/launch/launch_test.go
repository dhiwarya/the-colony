package launch_test

import (
	"slices"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/launch"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

func TestConcreteCommands(t *testing.T) {
	base := session.LaunchSpec{ID: "abcde23456", Folder: "/Users/me/proj", Cols: 80, Rows: 24, Binary: "/opt/aw/agent-workspace"}
	env := []string{"SHELL=/bin/zsh", "LANG=en_US.UTF-8"}

	sh := base
	sh.Agent = "shell"
	c, _ := launch.Build(sh, "/run/x.sock", env)
	if !slices.Equal(c.Args, []string{"/bin/zsh", "-l", "-i"}) || c.Dir != "/Users/me/proj" {
		t.Fatalf("shell: %q in %s", c.Args, c.Dir)
	}

	cx := base
	cx.Agent, cx.InitialPrompt, cx.ExtraDirs = "codex", "fix it", []string{"/up"}
	c, _ = launch.Build(cx, "/run/x.sock", env)
	want := []string{"/bin/zsh", "-l", "-i", "-c", `exec "$0" "$@"`, "codex",
		"-c", `notify=["/opt/aw/agent-workspace","hook","--source","codex"]`,
		"-c", `tui.notifications=["approval-requested"]`,
		"-c", `tui.notification_method="osc9"`,
		"-c", `tui.notification_condition="always"`,
		"--add-dir", "/up", "--", "fix it"}
	if !slices.Equal(c.Args, want) {
		t.Fatalf("codex:\n got  %q\n want %q", c.Args, want)
	}

	cl := base
	cl.Agent = "claude"
	c, _ = launch.Build(cl, "/run/x.sock", env)
	if len(c.Args) != 8 || c.Args[5] != "claude" || c.Args[6] != "--settings" {
		t.Fatalf("claude: %q", c.Args)
	}
	if got := launch.HookCommand("/opt/a b/it's", "Stop"); got != `'/opt/a b/it'\''s' hook --source claude --event Stop` {
		t.Fatalf("hook command %s", got)
	}
}

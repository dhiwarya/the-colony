package catalog_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/catalog"
	"github.com/dhiwarya/the-colony/backend/internal/platform/unix"
	"pgregory.net/rapid"
)

// D19: parsing /etc/shells equals the model: absolute, existing, no
// duplicates, file order.
func TestPropShells(t *testing.T) {
	seeds := []string{}
	for _, f := range []string{"/etc/shells"} {
		if b, err := os.ReadFile(f); err == nil {
			seeds = append(seeds, string(b))
		}
	}
	seeds = append(seeds, "# /etc/shells: valid login shells\n/bin/sh\n/usr/bin/sh\n/bin/bash\n/usr/bin/bash\n/bin/rbash\n/usr/bin/dash\n") // the T490's file
	rapid.Check(t, func(t *rapid.T) {
		paths := []string{"/bin/sh", "/bin/bash", "/bin/zsh", "/opt/homebrew/bin/fish", "/usr/bin/dash"}
		existing := rapid.SliceOfNDistinct(rapid.SampledFrom(paths), 0, len(paths), rapid.ID[string]).Draw(t, "existing")
		var content string
		if rapid.IntRange(0, 3).Draw(t, "seed") == 0 {
			content = rapid.SampledFrom(seeds).Draw(t, "file")
		} else {
			lines := rapid.SliceOfN(rapid.OneOf(rapid.SampledFrom(paths), rapid.SampledFrom([]string{"", "# comment", "  /bin/sh  ", "/bin/zsh # inline", "relative/sh", "/bin/a b", "\t", "/bin/sh\r"})), 0, 12).Draw(t, "lines")
			content = strings.Join(lines, "\n")
		}
		got := unix.ParseShells([]byte(content), func(p string) bool { return slices.Contains(existing, p) })
		var want []string
		for _, l := range strings.Split(content, "\n") {
			if i := strings.Index(l, "#"); i >= 0 {
				l = l[:i]
			}
			l = strings.TrimSpace(l)
			if !strings.HasPrefix(l, "/") || strings.ContainsAny(l, " \t") || !slices.Contains(existing, l) || slices.Contains(want, l) {
				continue
			}
			want = append(want, l)
		}
		if !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("ParseShells(%q) = %v, model %v", content, got, want)
		}
	})
}

func TestSignedInMapping(t *testing.T) {
	cases := []struct {
		r      catalog.Result
		claude string
		codex  string
	}{
		{catalog.Result{Stdout: []byte(`{"loggedIn": true, "email": "x"}`)}, api.SignedInYes, api.SignedInYes},
		{catalog.Result{Stdout: []byte(`{"loggedIn": false}`), ExitCode: 1}, api.SignedInNo, api.SignedInNo},
		{catalog.Result{Stdout: []byte("Not logged in"), ExitCode: 1}, api.SignedInNo, api.SignedInNo},
		{catalog.Result{Stdout: []byte("something new"), ExitCode: 0}, api.SignedInUnknown, api.SignedInYes},
		{catalog.Result{Err: context.DeadlineExceeded}, api.SignedInUnknown, api.SignedInUnknown},
	}
	for i, c := range cases {
		if got := catalog.SignedInFromClaude(c.r); got != c.claude {
			t.Errorf("%d claude: %s, want %s", i, got, c.claude)
		}
		if got := catalog.SignedInFromCodex(c.r); got != c.codex {
			t.Errorf("%d codex: %s, want %s", i, got, c.codex)
		}
	}
}

func TestCatalogCacheAndDetection(t *testing.T) {
	var calls atomic.Int32
	run := func(_ context.Context, _ time.Duration, script string, args ...string) catalog.Result {
		calls.Add(1)
		switch {
		case strings.HasPrefix(script, "command -v"):
			return catalog.Result{Stdout: []byte("/home/agent/.local/bin/claude\n")} // codex missing
		case strings.Contains(script, "auth status"):
			return catalog.Result{Stdout: []byte(`{"loggedIn":true}`)}
		}
		return catalog.Result{Err: errors.New("unexpected")}
	}
	now := time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)
	c := catalog.New(run, func() []string { return []string{"/bin/sh", "/bin/bash"} }, func() string { return "/bin/bash" }, true)
	c.SetClock(func() time.Time { return now })
	a := c.Agents(context.Background(), false)
	if a[0].Kind != "claude" || !a[0].Installed || a[0].SignedIn != "yes" || a[1].Installed || a[1].SignedIn != "no" || a[1].LoginCommand != "codex login --device-auth" {
		t.Fatalf("%+v", a)
	}
	n := calls.Load()
	now = now.Add(4 * time.Minute)
	c.Agents(context.Background(), false)
	if calls.Load() != n {
		t.Fatal("refreshed inside the 5-minute cache")
	}
	now = now.Add(2 * time.Minute)
	c.Agents(context.Background(), false)
	if calls.Load() == n {
		t.Fatal("not refreshed after 5 minutes")
	}
	n = calls.Load()
	c.Agents(context.Background(), true)
	if calls.Load() == n {
		t.Fatal("force did not refresh")
	}
	if !c.Installed(context.Background(), "shell") || c.Installed(context.Background(), "codex") {
		t.Fatal("Installed")
	}
	sh := c.Shells()
	if len(sh) != 2 || !sh[1].Default || sh[0].Default {
		t.Fatalf("%+v", sh)
	}
}

func TestRunLoginReal(t *testing.T) {
	r := unix.RunLogin(context.Background(), 10*time.Second, `printf '%s|' "$@"; exit 3`, "a b", "c")
	if r.Err != nil || r.ExitCode != 3 || !strings.HasSuffix(string(r.Stdout), "a b|c|") {
		t.Fatalf("%+v %q", r, r.Stdout)
	}
	start := time.Now()
	r = unix.RunLogin(context.Background(), 500*time.Millisecond, `sleep 30`)
	if r.Err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout not applied: %+v after %v", r, time.Since(start))
	}
}

package install_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/server"
	"github.com/dhiwarya/the-colony/backend/internal/install"
)

// fakeRunner records commands; fail makes the first matching command fail.
type fakeRunner struct {
	cmds []string
	out  map[string]string
	fail map[string]bool
}

func (f *fakeRunner) Run(name string, args ...string) (string, error) {
	c := filepath.Base(name) + " " + strings.Join(args, " ")
	f.cmds = append(f.cmds, c)
	for prefix := range f.fail {
		if strings.HasPrefix(c, prefix) {
			return "boom", errors.New("exit status 1")
		}
	}
	for prefix, out := range f.out {
		if strings.HasPrefix(c, prefix) {
			return out, nil
		}
	}
	return "", nil
}

func (f *fakeRunner) Interactive(name string, args ...string) error {
	_, err := f.Run(name, args...)
	return err
}

func (f *fakeRunner) has(prefix string) bool {
	for _, c := range f.cmds {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func env(t *testing.T, osName string) (*install.Env, *fakeRunner, *bytes.Buffer) {
	home := t.TempDir()
	bin := filepath.Join(t.TempDir(), "agent-workspace")
	os.WriteFile(bin, []byte("binary"), 0o755)
	r := &fakeRunner{out: map[string]string{}, fail: map[string]bool{}}
	out := &bytes.Buffer{}
	var owner string
	e := &install.Env{OS: osName, Home: home, User: "agent", UID: 1001, Binary: bin, Root: filepath.Join(home, ".agent-workspace"), Run: r, Out: out,
		Status: func() (server.Status, error) { return server.Status{URL: "https://t490.tailcbfa77.ts.net:8443"}, nil },
		AskFolders: func() ([]server.FolderResult, error) {
			return []server.FolderResult{{Folder: "Documents", OK: true}}, nil
		},
		SetOwner: func(o string) error { owner = o; return nil },
		Groups:   func() []string { return []string{"agent", "users", "docker"} },
		Wait:     time.Second}
	t.Cleanup(func() { _ = owner })
	return e, r, out
}

func TestInstallLinux(t *testing.T) {
	e, r, out := env(t, "linux")
	r.out["loginctl show-user"] = "yes\n"
	if err := install.Install(e, install.Options{Owner: "dhewarya@gmail.com"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(e.Dest()); string(b) != "binary" {
		t.Fatal("binary not installed")
	}
	unit, _ := os.ReadFile(e.UnitPath())
	if !strings.Contains(string(unit), `ExecStart="`+e.Dest()+`" "daemon"`) {
		t.Fatalf("unit:\n%s", unit)
	}
	for _, c := range []string{"systemctl --user daemon-reload", "systemctl --user enable agent-workspace.service", "systemctl --user restart agent-workspace.service"} {
		if !r.has(c) {
			t.Errorf("missing %q in %v", c, r.cmds)
		}
	}
	if !strings.Contains(out.String(), "docker group") || !strings.Contains(out.String(), "https://t490.tailcbfa77.ts.net:8443") {
		t.Fatalf("output:\n%s", out)
	}
	if strings.Contains(out.String(), "enable-linger") {
		t.Fatal("linger warning although lingering is on")
	}
}

func TestInstallDarwinSignsAndLoads(t *testing.T) {
	e, r, out := env(t, "darwin")
	r.out["security find-identity"] = `  1) ABCDEF "agent-workspace local signing"` + "\n"
	if err := install.Install(e, install.Options{LidClosedRule: true}); err != nil {
		t.Fatal(err)
	}
	if !r.has(`codesign --force --sign agent-workspace local signing --identifier dev.agent-workspace.daemon`) {
		t.Fatalf("not signed with the local identity: %v", r.cmds)
	}
	if r.has("openssl") {
		t.Fatal("recreated an existing identity")
	}
	if !r.has("launchctl bootstrap gui/1001 "+e.PlistPath()) || !r.has("sudo /usr/sbin/visudo -c -f") || !r.has("sudo /usr/bin/install -m 0440 -o root -g wheel") {
		t.Fatalf("%v", r.cmds)
	}
	plist, _ := os.ReadFile(e.PlistPath())
	if !strings.Contains(string(plist), "<string>"+e.Dest()+"</string>") || !strings.Contains(string(plist), "AbandonProcessGroup") {
		t.Fatalf("plist:\n%s", plist)
	}
	if !strings.Contains(out.String(), "Documents: allowed") {
		t.Fatalf("output:\n%s", out)
	}
	// A second install doesn't ask for folders again.
	out.Reset()
	install.Install(e, install.Options{})
	if strings.Contains(out.String(), "Asking macOS") {
		t.Fatal("asked for folders twice")
	}
}

func TestSigningFallsBackToAdHoc(t *testing.T) {
	e, r, out := env(t, "darwin")
	r.fail["openssl req"] = true
	install.Install(e, install.Options{})
	if !r.has("codesign --force --sign - --identifier") || !strings.Contains(out.String(), "signing ad hoc") {
		t.Fatalf("%v\n%s", r.cmds, out)
	}
}

func TestUninstall(t *testing.T) {
	e, r, _ := env(t, "linux")
	install.Install(e, install.Options{})
	if err := install.Uninstall(e, install.UninstallOptions{Purge: true}, 2); err != install.ErrSessionsRunning {
		t.Fatalf("purge with live sessions: %v", err)
	}
	if err := install.Uninstall(e, install.UninstallOptions{Purge: true, Force: true}, 2); err != nil {
		t.Fatal(err)
	}
	if !r.has("systemctl --user disable --now agent-workspace.service") || !r.has("systemctl --user stop aw-host-*.scope") {
		t.Fatalf("%v", r.cmds)
	}
	if _, err := os.Stat(e.Root); !os.IsNotExist(err) {
		t.Fatal("root not removed")
	}
}

package install

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/server"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// Runner runs system commands. Tests use a fake.
type Runner interface {
	// Run runs a command and returns its combined output.
	Run(name string, args ...string) (string, error)
	// Interactive runs a command attached to the terminal (password prompts).
	Interactive(name string, args ...string) error
}

// Env is the machine the installer works on.
type Env struct {
	OS     string // darwin or linux
	Home   string
	User   string
	UID    int
	Binary string // the running agent-workspace (the source to install)
	Root   string // ~/.agent-workspace
	Run    Runner
	Out    io.Writer
	// Status polls the daemon's admin socket.
	Status func() (server.Status, error)
	// AskFolders asks the running daemon to open Documents, Desktop, Downloads.
	AskFolders func() ([]server.FolderResult, error)
	// SetOwner stores the owner login in the daemon's settings.
	SetOwner func(owner string) error
	// Groups returns the user's groups.
	Groups func() []string
	// Wait is how long to wait for the daemon to answer (default 90 s).
	Wait time.Duration
}

// Options for install.
type Options struct {
	Owner         string
	LidClosedRule bool
	AskFolders    bool // ask again even if asked before
}

// Dest is where the binary is installed.
func (e *Env) Dest() string { return filepath.Join(e.Root, "bin", "agent-workspace") }

// PlistPath is the LaunchAgent file.
func (e *Env) PlistPath() string {
	return filepath.Join(e.Home, "Library", "LaunchAgents", LaunchLabel+".plist")
}

// UnitPath is the systemd user unit file.
func (e *Env) UnitPath() string { return filepath.Join(e.Home, ".config", "systemd", "user", UnitName) }

func (e *Env) printf(format string, a ...any) { fmt.Fprintf(e.Out, format, a...) }

// Install installs or upgrades the daemon (design 4.1, 4.2).
func Install(e *Env, o Options) error {
	if e.OS != "darwin" && e.OS != "linux" {
		return fmt.Errorf("install on %s comes in a later version", e.OS)
	}
	for _, d := range []string{e.Root, filepath.Join(e.Root, "bin"), filepath.Join(e.Root, "logs"), filepath.Join(e.Root, "data")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		os.Chmod(d, 0o700)
	}
	if o.Owner != "" {
		if err := e.SetOwner(o.Owner); err != nil {
			return err
		}
	}
	if err := e.placeBinary(); err != nil {
		return err
	}
	var err error
	if e.OS == "darwin" {
		err = e.installDarwin(o)
	} else {
		err = e.installLinux()
	}
	if err != nil {
		return err
	}
	st, err := e.waitDaemon()
	switch {
	case err != nil:
		e.printf("The daemon did not answer yet (%v). Check %s.\n", err, filepath.Join(e.Root, "logs"))
	case st.Problem != "":
		e.printf("The daemon is running but not serving yet: %s\n", st.Problem)
	default:
		e.printf("The daemon is running. Open %s\n", st.URL)
	}
	if e.OS == "darwin" {
		e.folders(o.AskFolders)
		if o.LidClosedRule {
			if err := e.addRule(); err != nil {
				return err
			}
		}
	}
	return nil
}

// placeBinary copies the running binary next to the destination, signs it
// on macOS, and renames it into place, so running hosts keep the old file.
func (e *Env) placeBinary() error {
	dest := e.Dest()
	if same(e.Binary, dest) {
		return nil
	}
	b, err := os.ReadFile(e.Binary)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(dest), ".agent-workspace-*") // never the source's own name
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	_, werr := f.Write(b)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if e.OS == "darwin" {
		e.sign(tmp)
	}
	return os.Rename(tmp, dest)
}

func same(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// sign signs path with the local signing identity, creating it once
// (Q6 = B); if that fails, it signs ad hoc and says so (Q6 = A fallback).
func (e *Env) sign(path string) {
	if err := e.ensureIdentity(); err != nil {
		e.printf("Could not set up the signing certificate (%v); signing ad hoc. macOS will ask for folder access again after each upgrade.\n", err)
	} else if _, err := e.Run.Run("/usr/bin/codesign", "--force", "--sign", SignName, "--identifier", LaunchLabel, path); err == nil {
		return
	} else {
		e.printf("Signing with %q failed (%v); signing ad hoc.\n", SignName, err)
	}
	e.Run.Run("/usr/bin/codesign", "--force", "--sign", "-", "--identifier", LaunchLabel, path)
}

func (e *Env) ensureIdentity() error {
	out, _ := e.Run.Run("/usr/bin/security", "find-identity", "-v", "-p", "codesigning")
	if strings.Contains(out, `"`+SignName+`"`) {
		return nil
	}
	e.printf("Creating a local code-signing certificate (once). macOS asks for your password to trust it.\n")
	dir, err := os.MkdirTemp("", "awsign")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	key, cert, p12 := filepath.Join(dir, "key.pem"), filepath.Join(dir, "cert.pem"), filepath.Join(dir, "id.p12")
	kc := filepath.Join(e.Home, "Library", "Keychains", "login.keychain-db")
	steps := [][]string{
		{"/usr/bin/openssl", "req", "-x509", "-newkey", "rsa:2048", "-keyout", key, "-out", cert, "-days", "3650", "-nodes",
			"-subj", "/CN=" + SignName, "-addext", "keyUsage=critical,digitalSignature", "-addext", "extendedKeyUsage=critical,codeSigning"},
		{"/usr/bin/openssl", "pkcs12", "-export", "-inkey", key, "-in", cert, "-out", p12, "-passout", "pass:aw", "-name", SignName},
		{"/usr/bin/security", "import", p12, "-k", kc, "-P", "aw", "-T", "/usr/bin/codesign"},
	}
	for _, s := range steps {
		if out, err := e.Run.Run(s[0], s[1:]...); err != nil {
			return fmt.Errorf("%s: %v: %s", filepath.Base(s[0]), err, strings.TrimSpace(out))
		}
	}
	return e.Run.Interactive("/usr/bin/security", "add-trusted-cert", "-p", "codeSign", "-k", kc, cert)
}

func (e *Env) installDarwin(o Options) error {
	plist := Plist([]string{e.Dest(), "daemon"}, filepath.Join(e.Root, "logs", "daemon.stderr"))
	if err := os.MkdirAll(filepath.Dir(e.PlistPath()), 0o755); err != nil {
		return err
	}
	if err := session.WriteFileAtomic(e.PlistPath(), []byte(plist)); err != nil {
		return err
	}
	os.Chmod(e.PlistPath(), 0o644)
	domain := "gui/" + strconv.Itoa(e.UID)
	e.Run.Run("/bin/launchctl", "bootout", domain+"/"+LaunchLabel) // not loaded yet is fine
	if out, err := e.Run.Run("/bin/launchctl", "bootstrap", domain, e.PlistPath()); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(out))
	}
	return nil
}

func (e *Env) installLinux() error {
	unit, err := Unit([]string{e.Dest(), "daemon"})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.UnitPath()), 0o755); err != nil {
		return err
	}
	if err := session.WriteFileAtomic(e.UnitPath(), []byte(unit)); err != nil {
		return err
	}
	os.Chmod(e.UnitPath(), 0o644)
	for _, args := range [][]string{{"--user", "daemon-reload"}, {"--user", "enable", UnitName}, {"--user", "restart", UnitName}} {
		if out, err := e.Run.Run("systemctl", args...); err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(out))
		}
	}
	if out, _ := e.Run.Run("loginctl", "show-user", e.User, "-p", "Linger", "--value"); strings.TrimSpace(out) != "yes" {
		e.printf("Lingering is off, so the daemon won't start at boot. From an admin account run: sudo loginctl enable-linger %s\n", e.User)
	}
	if slices.Contains(e.Groups(), "docker") {
		e.printf("Note: %s is in the docker group, which is root-equivalent on this machine; a session here can become root.\n", e.User)
	}
	return nil
}

func (e *Env) waitDaemon() (server.Status, error) {
	wait := e.Wait
	if wait == 0 {
		wait = 90 * time.Second
	}
	deadline := time.Now().Add(wait)
	var st server.Status
	var err error
	for time.Now().Before(deadline) {
		st, err = e.Status()
		if err == nil && st.Problem == "" {
			return st, nil
		}
		time.Sleep(time.Second)
	}
	return st, err
}

func (e *Env) folders(force bool) {
	marker := filepath.Join(e.Root, "data", ".folders-asked")
	if _, err := os.Stat(marker); err == nil && !force {
		return
	}
	e.printf("Asking macOS for access to Documents, Desktop and Downloads. Click Allow on each prompt.\n")
	res, err := e.AskFolders()
	if err != nil {
		e.printf("Could not ask the daemon (%v). Run `agent-workspace install --ask-folders` later.\n", err)
		return
	}
	missing := false
	for _, r := range res {
		if r.OK {
			e.printf("  %s: allowed\n", r.Folder)
		} else {
			missing = true
			e.printf("  %s: not allowed (%s)\n", r.Folder, r.Error)
		}
	}
	if missing {
		e.printf("If no prompt appeared, give agent-workspace Full Disk Access in System Settings > Privacy & Security.\n")
		e.Run.Run("/usr/bin/open", "x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles")
	}
	os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

func (e *Env) addRule() error {
	rule, err := SudoRule(e.User)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "aw-rule")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	f.WriteString(rule)
	f.Close()
	e.printf("Adding the lid-closed admin rule (it allows only `pmset -a disablesleep 0|1`). sudo asks for your password.\n")
	if err := e.Run.Interactive("/usr/bin/sudo", "/usr/sbin/visudo", "-c", "-f", f.Name()); err != nil {
		return fmt.Errorf("the rule did not pass visudo: %w", err)
	}
	return e.Run.Interactive("/usr/bin/sudo", "/usr/bin/install", "-m", "0440", "-o", "root", "-g", "wheel", f.Name(), RulePath)
}

// UninstallOptions for uninstall.
type UninstallOptions struct {
	Purge bool // also delete ~/.agent-workspace (and the signing certificate)
	Force bool // even while sessions run; on Linux also stop their scopes
}

// ErrSessionsRunning is returned by a purge while sessions run.
var ErrSessionsRunning = errors.New("sessions are still running; stop them first or add --force")

// Uninstall removes the daemon. Live sessions keep running unless Force.
func Uninstall(e *Env, o UninstallOptions, liveSessions int) error {
	if o.Purge && liveSessions > 0 && !o.Force {
		return ErrSessionsRunning
	}
	switch e.OS {
	case "darwin":
		e.Run.Run("/bin/launchctl", "bootout", "gui/"+strconv.Itoa(e.UID)+"/"+LaunchLabel)
		os.Remove(e.PlistPath())
		if _, err := os.Stat(RulePath); err == nil {
			e.printf("Removing the lid-closed admin rule; sudo may ask for your password.\n")
			e.Run.Interactive("/usr/bin/sudo", "/usr/bin/pmset", "-a", "disablesleep", "0")
			e.Run.Interactive("/usr/bin/sudo", "/bin/rm", "-f", RulePath)
		}
		if o.Purge {
			e.Run.Run("/usr/bin/security", "delete-identity", "-c", SignName)
		}
	case "linux":
		e.Run.Run("systemctl", "--user", "disable", "--now", UnitName)
		os.Remove(e.UnitPath())
		e.Run.Run("systemctl", "--user", "daemon-reload")
		if o.Force {
			e.Run.Run("systemctl", "--user", "stop", "aw-host-*.scope")
		}
	default:
		return fmt.Errorf("uninstall on %s comes in a later version", e.OS)
	}
	os.Remove(e.Dest())
	if o.Purge {
		if err := os.RemoveAll(e.Root); err != nil {
			return err
		}
	}
	e.printf("agent-workspace is uninstalled.\n")
	return nil
}

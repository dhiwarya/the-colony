package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/power"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/server"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/store"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/tsclient"
	"github.com/dhiwarya/the-colony/backend/internal/install"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/platform/native"
)

// root is ~/.agent-workspace, or AW_RUNTIME_DIR (tests).
func root(p platform.Platform) (string, platform.Paths, error) {
	paths, err := p.Paths()
	if err != nil {
		return "", paths, err
	}
	if d := os.Getenv("AW_RUNTIME_DIR"); d != "" {
		return d, paths, nil
	}
	return filepath.Dir(paths.Run), paths, nil
}

// rotatingLog appends to path and keeps 3 old files of at most 10 MB.
type rotatingLog struct {
	path string
	f    *os.File
	n    int64
}

func openLog(path string) (*rotatingLog, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	fi, _ := f.Stat()
	return &rotatingLog{path: path, f: f, n: fi.Size()}, nil
}

func (l *rotatingLog) Write(p []byte) (int, error) {
	if l.n+int64(len(p)) > 10<<20 {
		l.f.Close()
		for i := 2; i >= 1; i-- {
			os.Rename(l.path+"."+strconv.Itoa(i), l.path+"."+strconv.Itoa(i+1))
		}
		os.Rename(l.path, l.path+".1")
		f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return 0, err
		}
		l.f, l.n = f, 0
	}
	n, err := l.f.Write(p)
	l.n += int64(n)
	return n, err
}

func daemonCmd(args []string) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	port := fs.Int("port", 0, "port (default: the stored setting, 8443)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p := native.New()
	rootDir, paths, err := root(p)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workspace daemon:", err)
		return 1
	}
	if err := p.EnsurePrivateDir(paths.Logs); err != nil {
		fmt.Fprintln(os.Stderr, "agent-workspace daemon:", err)
		return 1
	}
	var w io.Writer = os.Stderr
	if lf, err := openLog(filepath.Join(paths.Logs, "daemon.log")); err == nil {
		w = lf
	}
	level := slog.LevelInfo
	if strings.EqualFold(os.Getenv("AW_LOG_LEVEL"), "debug") {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
	bin, err := binary()
	if err != nil {
		log.Error("binary path", "err", err)
		return 1
	}
	home, _ := os.UserHomeDir()
	var ctl power.Controls
	if runtime.GOOS == "darwin" {
		ctl = power.DarwinControls{RulePath: install.RulePath}
	}
	signal.Ignore(syscall.SIGHUP)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	err = daemon.Run(ctx, daemon.Options{Platform: p, Root: rootDir, Paths: paths, Home: home, Binary: bin, Tailnet: tsclient.New(),
		Port: *port, Power: ctl, MacOS: runtime.GOOS == "darwin", Log: log})
	if err != nil {
		log.Error("daemon stopped", "err", err)
		fmt.Fprintln(os.Stderr, "agent-workspace daemon:", err)
		return 1
	}
	return 0
}

func adminClient(p platform.Platform) (*server.Status, error) {
	_, paths, err := root(p)
	if err != nil {
		return nil, err
	}
	st, err := server.GetStatus(server.AdminClient(p.Dial, filepath.Join(paths.Run, "daemon.sock")))
	return &st, err
}

func statusCmd() int {
	st, err := adminClient(native.New())
	if err != nil {
		fmt.Println("The daemon is not running (or not reachable):", err)
		return 1
	}
	fmt.Printf("agent-workspace %s, pid %d, up since %s\n", st.Version, st.PID, st.StartedAt.Local().Format(time.DateTime))
	if st.Problem != "" {
		fmt.Println("Not serving yet:", st.Problem)
	} else {
		fmt.Printf("Serving %s (listening on %s)\n", st.URL, strings.Join(st.Listening, ", "))
	}
	fmt.Printf("Owner: %s\n", st.Owner)
	return 0
}

type execRunner struct{}

func (execRunner) Run(name string, args ...string) (string, error) {
	out, err := execCommand(name, args...).CombinedOutput()
	return string(out), err
}

func (execRunner) Interactive(name string, args ...string) error {
	c := execCommand(name, args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

func installEnv() (*install.Env, error) {
	p := native.New()
	rootDir, paths, err := root(p)
	if err != nil {
		return nil, err
	}
	bin, err := binary()
	if err != nil {
		return nil, err
	}
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	uid, _ := strconv.Atoi(u.Uid)
	admin := server.AdminClient(p.Dial, filepath.Join(paths.Run, "daemon.sock"))
	return &install.Env{OS: runtime.GOOS, Home: u.HomeDir, User: u.Username, UID: uid, Binary: bin, Root: rootDir, Run: execRunner{}, Out: os.Stdout,
		Status:     func() (server.Status, error) { return server.GetStatus(admin) },
		AskFolders: func() ([]server.FolderResult, error) { return server.AskFolders(admin) },
		SetOwner: func(owner string) error {
			st, err := store.Open(filepath.Join(rootDir, "data"))
			if err != nil {
				return err
			}
			s, ok, err := st.Settings()
			if err != nil {
				return err
			}
			if !ok {
				s = api.Settings{Port: api.DefaultPort, TrustedTags: daemon.DefaultTrustedTags}
			}
			s.Owner = owner
			return st.PutSettings(s)
		},
		Groups: func() []string {
			ids, _ := u.GroupIds()
			var names []string
			for _, id := range ids {
				if g, err := user.LookupGroupId(id); err == nil {
					names = append(names, g.Name)
				}
			}
			return names
		},
	}, nil
}

func installCmd(args []string) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	owner := fs.String("owner", "", "your Tailscale login (needed on a tagged machine such as a server)")
	rule := fs.Bool("lid-closed-rule", false, "macOS: add the admin rule for lid-closed mode (asks for your password)")
	ask := fs.Bool("ask-folders", false, "macOS: ask for Documents, Desktop and Downloads access again")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := installEnv()
	if err == nil {
		err = install.Install(e, install.Options{Owner: *owner, LidClosedRule: *rule, AskFolders: *ask})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workspace install:", err)
		return 1
	}
	return 0
}

func uninstallCmd(args []string) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	purge := fs.Bool("purge", false, "also delete ~/.agent-workspace (settings, history, uploads)")
	force := fs.Bool("force", false, "even while sessions run (Linux: also stop them)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := installEnv()
	if err == nil {
		live := 0
		if st, serr := adminClient(native.New()); serr == nil {
			live = st.Sessions
		}
		err = install.Uninstall(e, install.UninstallOptions{Purge: *purge, Force: *force}, live)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent-workspace uninstall:", err)
		return 1
	}
	return 0
}

// Command agent-workspace runs AI coding agents and shells in sessions that
// outlive the browser. Later units add the daemon, install and uninstall
// commands; this one provides the session host, the hook reporter and the
// developer commands.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dhiwarya/the-colony/backend/internal/dev"
	"github.com/dhiwarya/the-colony/backend/internal/hook"
	"github.com/dhiwarya/the-colony/backend/internal/host"
	"github.com/dhiwarya/the-colony/backend/internal/platform/native"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

const usage = `Usage: agent-workspace <command>

Commands:
  install    install or upgrade the daemon on this machine
             [--owner LOGIN] [--lid-closed-rule] [--ask-folders]
  uninstall  remove the daemon [--purge] [--force]
  status     show what the daemon is doing
  daemon     run the daemon in the foreground (the service does this)

Internal commands (started by agent-workspace itself):
  host     run one session (reads its launch spec on stdin)
  hook     report an agent event to its session
`

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "host":
		return hostCmd(args[1:])
	case "hook":
		p := native.New()
		logDir := ""
		if paths, err := p.Paths(); err == nil && p.EnsurePrivateDir(paths.Logs) == nil {
			logDir = paths.Logs
		}
		return hook.Run(args[1:], os.Stdin, os.Getenv, logDir, p.Dial)
	case "daemon":
		return daemonCmd(args[1:])
	case "status":
		return statusCmd()
	case "install":
		return installCmd(args[1:])
	case "uninstall":
		return uninstallCmd(args[1:])
	case "dev":
		bin, err := binary()
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent-workspace:", err)
			return 1
		}
		return dev.Main(dev.Env{Platform: native.New(), Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Binary: bin}, args[1:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "agent-workspace: unknown command %q\n\n%s", args[0], usage)
	return 2
}

func binary() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func hostCmd(args []string) int {
	fs := flag.NewFlagSet("host", flag.ContinueOnError)
	id := fs.String("id", "", "session ID")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "agent-workspace host:", err)
		return 2
	}
	in, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return fail(err)
	}
	spec, err := session.DecodeSpec(in)
	if err != nil {
		return fail(err)
	}
	if spec.ID != *id {
		return fail(fmt.Errorf("--id %q does not match the launch spec %q", *id, spec.ID))
	}
	p := native.New()
	paths, err := p.Paths()
	if err != nil {
		return fail(err)
	}
	if err := p.EnsurePrivateDir(paths.Logs); err != nil {
		return fail(err)
	}
	logf, err := os.OpenFile(filepath.Join(paths.Logs, "host-"+spec.ID+".log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fail(err)
	}
	defer logf.Close()
	level := slog.LevelInfo
	if strings.EqualFold(os.Getenv("AW_LOG_LEVEL"), "debug") {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewJSONHandler(logf, &slog.HandlerOptions{Level: level}))

	// The host lives in its own session; a closing terminal must not end it.
	signal.Ignore(syscall.SIGHUP)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	err = host.Run(ctx, host.Options{Spec: spec, Platform: p, RunDir: paths.Run, Env: os.Environ(), Logger: logger})
	var se *host.SetupError
	if errors.As(err, &se) {
		logger.Error("setup failed", "err", err)
		return fail(err)
	}
	if err != nil {
		logger.Error("host failed", "err", err)
		return 1
	}
	return 0
}

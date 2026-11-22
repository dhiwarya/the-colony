// Package dev implements the hidden developer commands (design 1.9):
// dev run, dev ls, dev attach and dev kill.
package dev

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/session"
	"golang.org/x/term"
)

// DetachKey is Ctrl-\.
const DetachKey = 0x1c

// ReadyTimeout is how long `dev run` waits for the host to answer.
const ReadyTimeout = 5 * time.Second

// Env is what the commands need from the process.
type Env struct {
	Platform platform.Platform
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	Binary   string // absolute path of agent-workspace
}

const usage = `Developer commands (not part of the product interface):

  agent-workspace dev run [--agent claude|codex|shell] [--dir DIR] [--prompt TEXT] [--size COLSxROWS] [--shell PATH]
  agent-workspace dev ls
  agent-workspace dev attach ID      (Ctrl-\ detaches; the session keeps running)
  agent-workspace dev kill ID [--close]
`

// Main runs `agent-workspace dev ...` and returns the exit code.
func Main(e Env, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(e.Stdout, usage)
		return 0
	}
	paths, err := e.Platform.Paths()
	if err != nil {
		fmt.Fprintln(e.Stderr, "agent-workspace:", err)
		return 1
	}
	var code int
	switch args[0] {
	case "run":
		code, err = run(e, paths, args[1:])
	case "ls":
		code, err = ls(e, paths)
	case "attach":
		code, err = attachCmd(e, paths, args[1:])
	case "kill":
		code, err = kill(e, paths, args[1:])
	default:
		fmt.Fprint(e.Stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(e.Stderr, "agent-workspace:", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

func flags(name string, e Env) *flag.FlagSet {
	fs := flag.NewFlagSet("dev "+name, flag.ContinueOnError)
	fs.SetOutput(e.Stderr)
	return fs
}

func run(e Env, paths platform.Paths, args []string) (int, error) {
	fs := flags("run", e)
	agent := fs.String("agent", session.AgentShell, "claude, codex or shell")
	dir := fs.String("dir", ".", "working folder")
	prompt := fs.String("prompt", "", "initial prompt (agents only)")
	sz := fs.String("size", "", "terminal size COLSxROWS (default: this terminal's, or 120x40)")
	shell := fs.String("shell", "", "login shell to use instead of $SHELL")
	if err := fs.Parse(args); err != nil {
		return 2, nil
	}
	folder, err := filepath.Abs(*dir)
	if err != nil {
		return 1, err
	}
	cols, rows, err := parseSize(*sz)
	if err != nil {
		return 2, err
	}
	spec := session.LaunchSpec{ID: session.NewID(), Agent: *agent, Shell: *shell, Folder: folder, InitialPrompt: *prompt,
		Cols: cols, Rows: rows, Binary: e.Binary}
	if err := spec.Validate(); err != nil {
		return 2, err
	}
	info, err := Start(e.Platform, paths, e.Binary, spec)
	if err != nil {
		return 1, err
	}
	fmt.Fprintf(e.Stdout, "Started session %s (%s, %s) in %s\nAttach with: %s dev attach %s\n", info.ID, info.Agent, info.State, info.Folder, e.Binary, info.ID)
	return 0, nil
}

func parseSize(s string) (int, int, error) {
	if s == "" {
		if c, r, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
			return min(max(c, session.MinCols), session.MaxCols), min(max(r, session.MinRows), session.MaxRows), nil
		}
		return 120, 40, nil
	}
	a, b, ok := strings.Cut(strings.ToLower(s), "x")
	c, err1 := strconv.Atoi(a)
	r, err2 := strconv.Atoi(b)
	if !ok || err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("bad size %q, want COLSxROWS", s)
	}
	return c, r, nil
}

// Start launches a detached session host and waits until it answers.
func Start(p platform.Platform, paths platform.Paths, binary string, spec session.LaunchSpec) (protocol.SessionInfo, error) {
	if err := p.EnsurePrivateDir(paths.Run); err != nil {
		return protocol.SessionInfo{}, err
	}
	if err := p.EnsurePrivateDir(paths.Logs); err != nil {
		return protocol.SessionInfo{}, err
	}
	in, err := session.EncodeSpec(spec)
	if err != nil {
		return protocol.SessionInfo{}, err
	}
	logPath := filepath.Join(paths.Logs, "host-"+spec.ID+".stderr")
	proc, err := p.StartDetached(binary, []string{"host", "--id", spec.ID}, in, logPath)
	if err != nil {
		return protocol.SessionInfo{}, err
	}
	exited := make(chan struct{})
	go func() { proc.Wait(); close(exited) }()
	addr := session.SocketPath(paths.Run, spec.ID)
	deadline := time.Now().Add(ReadyTimeout)
	for {
		if info, err := hello(p, addr, protocol.RoleControl); err == nil {
			return info, nil
		}
		select {
		case <-exited:
			if r, err := session.ReadExitRecord(paths.Run, spec.ID); err == nil {
				return protocol.SessionInfo{}, fmt.Errorf("session %s %s: %s", spec.ID, r.FinalState, r.Reason)
			}
			msg, _ := os.ReadFile(logPath)
			return protocol.SessionInfo{}, fmt.Errorf("session host exited: %s", strings.TrimSpace(string(msg)))
		default:
		}
		if time.Now().After(deadline) {
			return protocol.SessionInfo{}, fmt.Errorf("session host did not answer within %v (see %s)", ReadyTimeout, logPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// hello connects, handshakes and returns the session summary.
func hello(p platform.Platform, addr string, role protocol.Role) (protocol.SessionInfo, error) {
	c, err := handshake(p, addr, role)
	if err != nil {
		return protocol.SessionInfo{}, err
	}
	c.Close()
	return c.info, nil
}

type hostConn struct {
	net.Conn
	info protocol.SessionInfo
	mu   sync.Mutex
}

func (c *hostConn) send(m protocol.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return protocol.WriteFrame(c.Conn, m)
}

func handshake(p platform.Platform, addr string, role protocol.Role) (*hostConn, error) {
	nc, err := p.Dial(addr, time.Second)
	if err != nil {
		return nil, err
	}
	nc.SetDeadline(time.Now().Add(2 * time.Second))
	if err := protocol.WriteFrame(nc, protocol.Hello{Versions: protocol.Supported, Role: role, Client: fmt.Sprintf("dev-%d", os.Getpid())}); err != nil {
		nc.Close()
		return nil, err
	}
	m, err := protocol.ReadFrame(nc)
	if err != nil {
		nc.Close()
		return nil, err
	}
	ack, ok := m.(protocol.HelloAck)
	if !ok {
		nc.Close()
		if e, isErr := m.(protocol.Error); isErr {
			return nil, fmt.Errorf("host refused: %s", e.Message)
		}
		return nil, fmt.Errorf("unexpected %s", m.Type())
	}
	nc.SetDeadline(time.Time{})
	return &hostConn{Conn: nc, info: ack.Session}, nil
}

func ls(e Env, paths platform.Paths) (int, error) {
	ents, err := os.ReadDir(paths.Run)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(e.Stdout, "No sessions.")
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	type row struct {
		id, agent, st, folder string
		at                    time.Time
	}
	var rows []row
	for _, de := range ents {
		name := de.Name()
		switch {
		case strings.HasSuffix(name, ".sock"):
			id := strings.TrimSuffix(name, ".sock")
			info, err := hello(e.Platform, filepath.Join(paths.Run, name), protocol.RoleControl)
			if err != nil {
				continue // stale socket
			}
			if _, err := os.Stat(session.ExitPath(paths.Run, id)); err == nil {
				info.State += " (lingering)"
			}
			rows = append(rows, row{info.ID, info.Agent, info.State, info.Folder, info.StartedAt})
		case strings.HasSuffix(name, ".exit.json"):
			id := strings.TrimSuffix(name, ".exit.json")
			if _, err := os.Stat(session.SocketPath(paths.Run, id)); err == nil {
				continue // listed above while it lingers
			}
			r, err := session.ReadExitRecord(paths.Run, id)
			if err != nil {
				continue
			}
			st := r.FinalState + " (ended"
			if r.Reason != "" && r.Reason != "exit" {
				st += ": " + r.Reason
			}
			rows = append(rows, row{r.ID, r.Agent, st + ")", r.Folder, r.StartedAt})
		}
	}
	if len(rows) == 0 {
		fmt.Fprintln(e.Stdout, "No sessions.")
		return 0, nil
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].at.Before(rows[j].at) })
	tw := tabwriter.NewWriter(e.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAGENT\tSTATE\tSTARTED\tFOLDER")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.id, r.agent, r.st, r.at.Local().Format("Jan 2 15:04:05"), r.folder)
	}
	tw.Flush()
	return 0, nil
}

func sessionAddr(paths platform.Paths, args []string) (string, string, error) {
	if len(args) != 1 || !session.ValidID(args[0]) {
		return "", "", errors.New("give one session ID (see dev ls)")
	}
	return args[0], session.SocketPath(paths.Run, args[0]), nil
}

func kill(e Env, paths platform.Paths, args []string) (int, error) {
	fs := flags("kill", e)
	closeIt := fs.Bool("close", false, "end the session without the 30-minute linger")
	if err := fs.Parse(args); err != nil {
		return 2, nil
	}
	id, addr, err := sessionAddr(paths, fs.Args())
	if err != nil {
		return 2, err
	}
	c, err := handshake(e.Platform, addr, protocol.RoleControl)
	if err != nil {
		return 1, fmt.Errorf("session %s is not running: %v", id, err)
	}
	defer c.Close()
	var m protocol.Message = protocol.Kill{}
	what := "Stopping"
	if *closeIt {
		m, what = protocol.Close{}, "Closing"
	}
	if err := c.send(m); err != nil {
		return 1, err
	}
	fmt.Fprintf(e.Stdout, "%s session %s\n", what, id)
	return 0, nil
}

// Terminal sequences used by attach.
const (
	clearScreen = "\x1bc" // full reset: replays start from a clean terminal
	// Undo modes an agent may have left on: alternate screen, hidden cursor,
	// mouse reporting, bracketed paste, colors.
	restoreModes = "\x1b[?1049l\x1b[?25h\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?2004l\x1b[0m"
)

func attachCmd(e Env, paths platform.Paths, args []string) (int, error) {
	id, addr, err := sessionAddr(paths, args)
	if err != nil {
		return 2, err
	}
	c, err := handshake(e.Platform, addr, protocol.RoleClient)
	if err != nil {
		return 1, fmt.Errorf("session %s is not running: %v", id, err)
	}
	defer c.Close()

	inFile, inTTY := e.Stdin.(*os.File)
	inTTY = inTTY && term.IsTerminal(int(inFile.Fd()))
	outFile, outTTY := e.Stdout.(*os.File)
	outTTY = outTTY && term.IsTerminal(int(outFile.Fd()))
	cols, rows := 80, 24
	if outTTY {
		if w, h, err := term.GetSize(int(outFile.Fd())); err == nil {
			cols, rows = w, h
		}
	}
	if inTTY {
		old, err := term.MakeRaw(int(inFile.Fd()))
		if err != nil {
			return 1, err
		}
		defer term.Restore(int(inFile.Fd()), old)
	}
	if outTTY {
		io.WriteString(e.Stdout, clearScreen)
	}
	if err := c.send(protocol.Attach{From: 0, Cols: cols, Rows: rows}); err != nil {
		return 1, err
	}

	done := make(chan string, 3)
	go func() { // host -> terminal
		for {
			m, err := protocol.ReadFrame(c)
			if err != nil {
				done <- "connection to the session closed"
				return
			}
			switch v := m.(type) {
			case protocol.Output:
				e.Stdout.Write(v.Data)
			case protocol.Reset:
				if outTTY {
					io.WriteString(e.Stdout, clearScreen)
				}
			case protocol.Exit:
				msg := fmt.Sprintf("session ended (code %d", v.Code)
				if v.Signal != "" {
					msg += ", " + v.Signal
				}
				done <- msg + ")"
				return
			case protocol.Error:
				done <- "host error: " + v.Message
				return
			}
		}
	}()
	go func() { // keyboard -> host
		b := make([]byte, 4096)
		for {
			n, err := e.Stdin.Read(b)
			if n > 0 {
				p := b[:n]
				k := indexByte(p, DetachKey)
				if k >= 0 {
					p = p[:k]
				}
				if len(p) > 0 && c.send(protocol.Input{Data: append([]byte(nil), p...)}) != nil {
					done <- "connection to the session closed"
					return
				}
				if k >= 0 {
					c.send(protocol.Detach{})
					done <- "detached; the session keeps running"
					return
				}
			}
			if err != nil {
				c.send(protocol.Detach{})
				done <- "detached (end of input)"
				return
			}
		}
	}()
	winch := make(chan os.Signal, 1)
	if outTTY {
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
	}
	var msg string
loop:
	for {
		select {
		case msg = <-done:
			break loop
		case <-winch:
			if w, h, err := term.GetSize(int(outFile.Fd())); err == nil {
				c.send(protocol.Resize{Cols: w, Rows: h})
			}
		}
	}
	if outTTY {
		io.WriteString(e.Stdout, restoreModes)
	}
	fmt.Fprintf(e.Stderr, "\r\n[agent-workspace] %s: %s\r\n", id, msg)
	return 0, nil
}

func indexByte(p []byte, b byte) int {
	for i, c := range p {
		if c == b {
			return i
		}
	}
	return -1
}

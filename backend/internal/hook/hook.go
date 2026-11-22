// Package hook implements `agent-workspace hook`, which Claude and Codex run
// on their events. It forwards one HookEvent to the session host and always
// exits 0 without output, so it can never block or fail the agent.
package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

// Budget is the total time allowed to reach the host.
const Budget = time.Second

// MaxPayload is the largest event payload forwarded. Larger payloads are
// replaced by {"truncated":true}; the event itself is still sent.
const MaxPayload = protocol.MaxJSON - 1024

// Dialer connects to the host.
type Dialer func(addr string, timeout time.Duration) (net.Conn, error)

// Run is the command. It returns the exit code (always 0).
func Run(args []string, stdin io.Reader, getenv func(string) string, logDir string, dial Dialer) int {
	if err := run(args, stdin, getenv, dial); err != nil && logDir != "" {
		logLine(logDir, err)
	}
	return 0
}

func run(args []string, stdin io.Reader, getenv func(string) string, dial Dialer) error {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	source := fs.String("source", "", "claude or codex")
	event := fs.String("event", "", "event name (Claude)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var raw []byte
	var err error
	switch *source {
	case "claude":
		raw, err = io.ReadAll(io.LimitReader(stdin, MaxPayload+1))
		if err != nil {
			return err
		}
	case "codex":
		if fs.NArg() == 0 {
			return errors.New("codex hook without an event argument")
		}
		raw = []byte(fs.Arg(fs.NArg() - 1))
	default:
		return fmt.Errorf("unknown source %q", *source)
	}
	ev, err := Event(*source, *event, raw)
	if err != nil {
		return err
	}
	addr := getenv("AW_HOST_ADDR")
	if addr == "" {
		return errors.New("AW_HOST_ADDR is not set")
	}
	return Send(dial, addr, ev)
}

// Event builds the HookEvent from the raw payload. The event name comes from
// --event, else hook_event_name (Claude) or type (Codex).
func Event(source, name string, raw []byte) (protocol.HookEvent, error) {
	ev := protocol.HookEvent{Source: source, Event: name}
	var c bytes.Buffer
	switch {
	case len(raw) > MaxPayload:
		ev.Payload = json.RawMessage(`{"truncated":true}`)
	case len(bytes.TrimSpace(raw)) == 0:
		ev.Payload = json.RawMessage(`{}`)
	case json.Compact(&c, raw) == nil:
		ev.Payload = c.Bytes()
	default:
		return ev, errors.New("payload is not JSON")
	}
	if ev.Event == "" {
		var probe struct {
			HookEventName string `json:"hook_event_name"`
			Type          string `json:"type"`
		}
		json.Unmarshal(ev.Payload, &probe)
		ev.Event = probe.HookEventName
		if ev.Event == "" {
			ev.Event = probe.Type
		}
	}
	if ev.Event == "" {
		return ev, errors.New("no event name")
	}
	return ev, nil
}

// Send delivers one event within Budget.
func Send(dial Dialer, addr string, ev protocol.HookEvent) error {
	deadline := time.Now().Add(Budget)
	c, err := dial(addr, Budget)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(deadline)
	if err := protocol.WriteFrame(c, protocol.Hello{Versions: protocol.Supported, Role: protocol.RoleHook}); err != nil {
		return err
	}
	m, err := protocol.ReadFrame(c)
	if err != nil {
		return err
	}
	if e, ok := m.(protocol.Error); ok {
		return fmt.Errorf("host refused: %s", e.Code)
	}
	if err := protocol.WriteFrame(c, ev); err != nil {
		return err
	}
	// Wait for the host to close, so the event is processed before the agent continues.
	io.Copy(io.Discard, c)
	return nil
}

func logLine(dir string, err error) {
	f, ferr := os.OpenFile(filepath.Join(dir, "hook.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if ferr != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s hook: %v\n", time.Now().UTC().Format(time.RFC3339), err)
}

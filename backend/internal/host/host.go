// Package host is the session host: one process per session that owns the
// agent's terminal, its output buffer and state, and serves the local
// protocol to the daemon, attached clients and the hook reporter (C16 to C20).
package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/host/buffer"
	"github.com/dhiwarya/the-colony/backend/internal/host/size"
	"github.com/dhiwarya/the-colony/backend/internal/host/state"
	"github.com/dhiwarya/the-colony/backend/internal/launch"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// Defaults (design 1.3, 1.5, 1.6).
const (
	DefaultLinger     = 30 * time.Minute
	DefaultKillGrace  = 5 * time.Second
	DefaultHandshake  = 5 * time.Second
	DefaultNudgeDelay = 50 * time.Millisecond
	controlQueue      = 256
	readSize          = 32 << 10
)

// Options configure a host. Zero durations use the defaults.
type Options struct {
	Spec     session.LaunchSpec
	Platform platform.Platform
	RunDir   string
	Env      []string        // environment for the agent's login shell
	Command  *launch.Command // replaces the built launch command (tests)
	Logger   *slog.Logger

	Linger, KillGrace, Handshake, NudgeDelay time.Duration
	Buffer                                   buffer.Config
	OnCrash                                  func() // default: exit the process with code 70
}

// SetupError means the host could not start; `host` exits with code 2.
type SetupError struct{ Err error }

func (e *SetupError) Error() string { return e.Err.Error() }
func (e *SetupError) Unwrap() error { return e.Err }

// Host is one running session.
type Host struct {
	o         Options
	log       *slog.Logger
	addr      string
	ln        net.Listener
	term      platform.Terminal
	buf       *buffer.Buffer
	arb       *size.Arbiter
	startedAt time.Time

	mu        sync.Mutex
	tr        *state.Tracker
	idle      *time.Timer
	conns     map[*conn]struct{}
	controls  map[*conn]struct{}
	exit      *protocol.Exit
	killing   bool
	closing   bool
	lastNudge time.Time
	nextID    int

	exitedCh   chan struct{}
	readerDone chan struct{}
	done       chan struct{}
	doneOnce   sync.Once
}

// Run starts the session and serves it until it ends.
func Run(ctx context.Context, o Options) error {
	h, err := start(o)
	if err != nil || h == nil {
		return err
	}
	select {
	case <-h.done:
	case <-ctx.Done():
		h.Close()
		<-h.done
	}
	h.cleanup()
	return nil
}

func start(o Options) (*Host, error) {
	if o.Linger == 0 {
		o.Linger = DefaultLinger
	}
	if o.KillGrace == 0 {
		o.KillGrace = DefaultKillGrace
	}
	if o.Handshake == 0 {
		o.Handshake = DefaultHandshake
	}
	if o.NudgeDelay == 0 {
		o.NudgeDelay = DefaultNudgeDelay
	}
	if o.OnCrash == nil {
		o.OnCrash = func() { os.Exit(70) }
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	spec := o.Spec
	if err := spec.Validate(); err != nil {
		return nil, &SetupError{fmt.Errorf("invalid launch spec: %w", err)}
	}
	h := &Host{
		o: o, log: o.Logger.With("session", spec.ID), startedAt: time.Now().UTC(),
		buf: buffer.New(o.Buffer), arb: size.New(size.Size{Cols: spec.Cols, Rows: spec.Rows}),
		tr: state.New(spec.Agent, spec.InitialPrompt != ""), conns: map[*conn]struct{}{}, controls: map[*conn]struct{}{},
		exitedCh: make(chan struct{}), readerDone: make(chan struct{}), done: make(chan struct{}),
	}
	if err := o.Platform.EnsurePrivateDir(o.RunDir); err != nil {
		return nil, &SetupError{fmt.Errorf("run folder: %w", err)}
	}
	h.addr = session.SocketPath(o.RunDir, spec.ID)
	if n, max := len(h.addr), o.Platform.MaxAddrLen(); n > max {
		return nil, &SetupError{fmt.Errorf("socket path is %d bytes, the limit is %d: %s", n, max, h.addr)}
	}
	if fi, err := os.Stat(spec.Folder); err != nil || !fi.IsDir() {
		h.log.Error("folder not found", "folder", spec.Folder)
		h.writeRecord(-1, "", state.Failed, "folder not found")
		return nil, nil
	}
	ln, err := o.Platform.Listen(h.addr)
	if err != nil {
		return nil, &SetupError{fmt.Errorf("listen: %w", err)}
	}
	h.ln = ln
	cmd := o.Command
	if cmd == nil {
		c, err := launch.Build(spec, h.addr, o.Env)
		if err != nil {
			ln.Close()
			return nil, &SetupError{err}
		}
		cmd = &c
	}
	term, err := o.Platform.StartTerminal(*cmd, spec.Cols, spec.Rows)
	if err != nil {
		h.log.Error("start failed", "err", err)
		h.writeRecord(-1, "", state.Failed, "could not start: "+err.Error())
		ln.Close()
		os.Remove(h.addr)
		return nil, nil
	}
	h.term = term
	h.log.Info("started", "agent", spec.Agent, "pid", term.Pid(), "cols", spec.Cols, "rows", spec.Rows)
	go h.readLoop()
	go h.waitLoop()
	go h.acceptLoop()
	return h, nil
}

func (h *Host) cleanup() {
	h.ln.Close()
	os.Remove(h.addr)
	h.mu.Lock()
	conns := make([]*conn, 0, len(h.conns))
	for c := range h.conns {
		conns = append(conns, c)
	}
	if h.idle != nil {
		h.idle.Stop()
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
	h.term.Close()
	h.log.Info("host exiting")
}

func (h *Host) shutdown() { h.doneOnce.Do(func() { close(h.done) }) }

// guard turns a panic in a goroutine into a recorded crash (design 1.10).
func (h *Host) guard(where string) {
	r := recover()
	if r == nil {
		return
	}
	h.log.Error("panic", "where", where, "panic", fmt.Sprint(r))
	h.writeRecord(-1, "", state.Failed, "session host crashed")
	if h.term != nil {
		h.term.Kill()
		h.term.Close()
	}
	os.Remove(h.addr)
	h.o.OnCrash()
}

// --- agent output, timers and exit ---

func (h *Host) readLoop() {
	defer h.guard("reader")
	defer close(h.readerDone)
	b := make([]byte, readSize)
	for {
		n, err := h.term.Read(b)
		if n > 0 {
			h.output(b[:n])
		}
		if err != nil {
			return
		}
	}
}

func (h *Host) output(p []byte) {
	notes := h.buf.Append(p)
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.emit(h.tr.Output(now))
	for range notes {
		h.emit(h.tr.Notify(now))
	}
	h.armIdle(now)
}

// armIdle (re)schedules the idle check. Called with mu held.
func (h *Host) armIdle(now time.Time) {
	d := h.tr.NextDeadline()
	if d.IsZero() {
		if h.idle != nil {
			h.idle.Stop()
		}
		return
	}
	wait := d.Sub(now)
	if h.idle == nil {
		h.idle = time.AfterFunc(wait, h.tick)
	} else {
		h.idle.Reset(wait)
	}
}

func (h *Host) tick() {
	defer h.guard("idle timer")
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.emit(h.tr.Tick(now))
	h.armIdle(now)
}

// emit reports a state change to control connections. Called with mu held.
func (h *Host) emit(c *state.Change) {
	if c == nil {
		return
	}
	h.log.Info("state", "state", c.State, "prev", c.Prev, "reason", c.Reason, "turns", c.Turns)
	m := protocol.State{State: c.State, Prev: c.Prev, Reason: c.Reason, At: c.At.UTC(), LastInputAt: h.tr.LastInput().UTC(), Clients: h.arb.Clients(), Turns: c.Turns}
	if h.tr.LastInput().IsZero() {
		m.LastInputAt = time.Time{}
	}
	h.broadcast(m)
}

func (h *Host) broadcast(m protocol.Message) {
	for c := range h.controls {
		c.enqueue(m)
	}
}

func (h *Host) waitLoop() {
	defer h.guard("waiter")
	code, sig, err := h.term.Wait()
	if err != nil {
		h.log.Error("wait", "err", err)
	}
	select { // let the reader drain what the agent wrote last
	case <-h.readerDone:
	case <-time.After(500 * time.Millisecond):
	}
	now := time.Now()
	h.mu.Lock()
	c := h.tr.Exit(now, code, sig != "")
	reason := "exit"
	if c != nil {
		reason = c.Reason
	}
	h.writeRecord(code, sig, h.tr.State(), reason)
	e := protocol.Exit{Code: code, Signal: sig, At: now.UTC(), Reason: reason}
	h.exit = &e
	close(h.exitedCh)
	h.emit(c)
	h.broadcast(e)
	if h.idle != nil {
		h.idle.Stop()
	}
	closing := h.closing
	h.mu.Unlock()
	h.log.Info("agent exited", "code", code, "signal", sig, "reason", reason)
	if closing {
		h.shutdown()
		return
	}
	time.AfterFunc(h.o.Linger, h.shutdown)
}

func (h *Host) writeRecord(code int, sig, final, reason string) {
	s := h.o.Spec
	r := session.ExitRecord{ID: s.ID, Agent: s.Agent, Folder: s.Folder, Owner: s.Owner, StartedAt: h.startedAt,
		EndedAt: time.Now().UTC(), Code: code, Signal: sig, FinalState: final, Reason: reason}
	if err := session.WriteExitRecord(h.o.RunDir, r); err != nil {
		h.log.Error("exit record", "err", err)
	}
}

// Kill stops the agent: SIGTERM to its process group, SIGKILL after the grace period.
func (h *Host) Kill() {
	h.mu.Lock()
	if h.exit != nil || h.killing {
		h.mu.Unlock()
		return
	}
	h.killing = true
	h.tr.Kill()
	h.mu.Unlock()
	h.log.Info("kill requested")
	h.term.Terminate()
	time.AfterFunc(h.o.KillGrace, func() {
		select {
		case <-h.exitedCh:
		default:
			h.log.Warn("agent ignored SIGTERM; sending SIGKILL")
			h.term.Kill()
		}
	})
}

// Close ends the session without lingering.
func (h *Host) Close() {
	h.mu.Lock()
	h.closing = true
	exited := h.exit != nil
	h.mu.Unlock()
	if exited {
		h.shutdown()
		return
	}
	h.Kill()
}

func (h *Host) info() protocol.SessionInfo {
	s := h.o.Spec
	start, end := h.buf.Window()
	sz := h.arb.Current()
	return protocol.SessionInfo{ID: s.ID, Agent: s.Agent, Folder: s.Folder, Owner: s.Owner, State: h.tr.State(),
		StartedAt: h.startedAt, Turns: h.tr.Turns(), Cols: sz.Cols, Rows: sz.Rows, BufferStart: start, BufferEnd: end}
}

func (h *Host) resize(sz size.Size, changed bool) {
	if !changed {
		return
	}
	select {
	case <-h.exitedCh:
		return
	default:
	}
	if err := h.term.Resize(sz.Cols, sz.Rows); err != nil {
		h.log.Warn("resize", "err", err)
	}
}

// nudge makes the agent redraw after a replay that started mid-stream:
// shrink by one row, restore after NudgeDelay. At most once a second.
func (h *Host) nudge() {
	h.mu.Lock()
	if h.exit != nil || time.Since(h.lastNudge) < time.Second {
		h.mu.Unlock()
		return
	}
	h.lastNudge = time.Now()
	h.mu.Unlock()
	sz := h.arb.Current()
	rows := sz.Rows - 1
	if rows < session.MinRows {
		rows = sz.Rows + 1
	}
	h.term.Resize(sz.Cols, rows)
	time.AfterFunc(h.o.NudgeDelay, func() {
		cur := h.arb.Current()
		h.term.Resize(cur.Cols, cur.Rows)
	})
}

// --- connections ---

type conn struct {
	net.Conn
	role protocol.Role
	key  string // unique per connection (size arbiter key)

	wmu       sync.Mutex
	out       chan protocol.Message // control connections only
	closeOnce sync.Once
	closed    chan struct{}

	// client state, guarded by Host.mu
	attached bool
	stop     chan struct{}
}

func (c *conn) send(m protocol.Message) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return protocol.WriteFrame(c.Conn, m)
}

func (c *conn) close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.Conn.Close()
	})
}

// enqueue queues a message for a control connection. A connection that
// falls 256 messages behind is dropped; the daemon reconnects.
func (c *conn) enqueue(m protocol.Message) {
	select {
	case c.out <- m:
	default:
		c.close()
	}
}

func (h *Host) acceptLoop() {
	defer h.guard("accept")
	for {
		nc, err := h.ln.Accept()
		if err != nil {
			select {
			case <-h.done:
			default:
				if !errors.Is(err, net.ErrClosed) {
					h.log.Error("accept", "err", err)
				}
			}
			return
		}
		go h.serve(nc)
	}
}

func (h *Host) fail(c *conn, code, msg string) {
	h.log.Info("protocol error", "role", c.role, "code", code, "msg", msg)
	c.Conn.SetWriteDeadline(time.Now().Add(time.Second))
	c.send(protocol.Error{Code: code, Message: msg})
	c.close()
}

func (h *Host) failErr(c *conn, err error) {
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		c.close()
		return
	}
	code := protocol.CodeOf(err)
	if code == "" {
		c.close() // connection error
		return
	}
	h.fail(c, code, err.Error())
}

func notAllowed(r protocol.Role, t protocol.Type) string {
	return fmt.Sprintf("%s is not allowed for role %s", t, r)
}

func (h *Host) serve(nc net.Conn) {
	defer h.guard("connection")
	c := &conn{Conn: nc, closed: make(chan struct{})}
	defer c.close()
	nc.SetReadDeadline(time.Now().Add(h.o.Handshake))
	m, err := protocol.ReadFrame(nc)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			h.fail(c, protocol.CodeHandshakeTimeout, "no Hello within the handshake time")
			return
		}
		h.failErr(c, err)
		return
	}
	hello, ok := m.(protocol.Hello)
	if !ok {
		h.fail(c, protocol.CodeBadMessage, "the first message must be Hello, got "+m.Type().String())
		return
	}
	v, err := protocol.Negotiate(protocol.Supported, hello.Versions)
	if err != nil {
		h.failErr(c, err)
		return
	}
	nc.SetReadDeadline(time.Time{})
	c.role = hello.Role
	h.mu.Lock()
	select {
	case <-h.done:
		h.mu.Unlock()
		return
	default:
	}
	h.nextID++
	c.key = fmt.Sprintf("%s#%d", hello.Client, h.nextID)
	h.conns[c] = struct{}{}
	ack := protocol.HelloAck{Version: v, Session: h.info()}
	if c.role == protocol.RoleControl {
		c.out = make(chan protocol.Message, controlQueue)
		c.out <- ack
		if h.exit != nil {
			c.out <- *h.exit
		}
		h.controls[c] = struct{}{}
		go h.controlWriter(c)
	}
	h.mu.Unlock()
	h.log.Info("connected", "role", c.role, "client", hello.Client)
	defer h.disconnect(c)
	if c.role != protocol.RoleControl {
		if err := c.send(ack); err != nil {
			return
		}
	}
	switch c.role {
	case protocol.RoleHook:
		nc.SetReadDeadline(time.Now().Add(2 * time.Second))
		m, err := protocol.ReadFrame(nc)
		if err != nil {
			h.failErr(c, err)
			return
		}
		if !protocol.Allowed(c.role, m.Type()) {
			h.fail(c, protocol.CodeNotAllowed, notAllowed(c.role, m.Type()))
			return
		}
		h.hookEvent(m.(protocol.HookEvent))
	default:
		for {
			m, err := protocol.ReadFrame(nc)
			if err != nil {
				h.failErr(c, err)
				return
			}
			if !protocol.Allowed(c.role, m.Type()) {
				h.fail(c, protocol.CodeNotAllowed, notAllowed(c.role, m.Type()))
				return
			}
			if !h.handle(c, m) {
				return
			}
		}
	}
}

func (h *Host) controlWriter(c *conn) {
	defer h.guard("control writer")
	for {
		select {
		case m := <-c.out:
			if err := c.send(m); err != nil {
				c.close()
				return
			}
		case <-c.closed:
			return
		}
	}
}

func (h *Host) disconnect(c *conn) {
	h.mu.Lock()
	delete(h.conns, c)
	delete(h.controls, c)
	var sz size.Size
	var changed bool
	if c.attached {
		c.attached = false
		close(c.stop)
		sz, changed = h.arb.Detach(c.key)
	}
	h.mu.Unlock()
	h.resize(sz, changed)
	if c.role != "" {
		h.log.Info("disconnected", "role", c.role)
	}
}

// handle processes one allowed message. It returns false to end the connection.
func (h *Host) handle(c *conn, m protocol.Message) bool {
	switch v := m.(type) {
	case protocol.Kill:
		h.Kill()
	case protocol.Close:
		h.Close()
	case protocol.Attach:
		h.mu.Lock()
		if c.attached {
			close(c.stop) // re-attach: restart the writer from the new offset
		}
		c.attached = true
		c.stop = make(chan struct{})
		stop := c.stop
		sz, changed := h.arb.Attach(c.key, size.Size{Cols: v.Cols, Rows: v.Rows})
		h.mu.Unlock()
		h.resize(sz, changed)
		go h.clientWriter(c, v.From, stop)
	case protocol.Input:
		if !h.live() || !c.attached {
			return true
		}
		h.input(c, v.Data)
	case protocol.Resize:
		if h.live() && c.attached {
			h.resize(h.arb.Resize(c.key, size.Size{Cols: v.Cols, Rows: v.Rows}))
		}
	case protocol.Active:
		if c.attached {
			h.resize(h.arb.Active(c.key))
		}
	case protocol.Detach:
		return false
	}
	return true
}

func (h *Host) live() bool {
	select {
	case <-h.exitedCh:
		return false
	default:
		return true
	}
}

func (h *Host) input(c *conn, data []byte) {
	now := time.Now()
	enter := false
	for _, b := range data {
		if b == '\r' || b == '\n' {
			enter = true
			break
		}
	}
	h.mu.Lock()
	h.emit(h.tr.Input(now, enter))
	sz, changed := h.arb.Active(c.key)
	h.mu.Unlock()
	h.resize(sz, changed)
	if _, err := h.term.Write(data); err != nil {
		h.log.Warn("write to terminal", "err", err)
	}
}

func (h *Host) hookEvent(ev protocol.HookEvent) {
	if ev.Source != h.o.Spec.Agent {
		h.log.Info("hook from another agent ignored", "source", ev.Source, "event", ev.Event)
		return
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log.Info("hook", "source", ev.Source, "event", ev.Event)
	h.emit(h.tr.Hook(now, ev.Event))
	h.armIdle(now)
}

// clientWriter streams output from the buffer to one client, at its own pace.
func (h *Host) clientWriter(c *conn, from uint64, stop chan struct{}) {
	defer h.guard("client writer")
	cursor := from
	exited := (<-chan struct{})(h.exitedCh)
	for {
		changed := h.buf.Changed()
		data, at, reset := h.buf.Read(cursor, protocol.MaxOutputChunk)
		if reset {
			h.log.Info("reset", "from", cursor, "to", at)
			if c.send(protocol.Reset{}) != nil {
				return
			}
			if at > 0 {
				go h.nudge()
			}
		}
		cursor = at
		if len(data) > 0 {
			if c.send(protocol.Output{Offset: at, Data: data}) != nil {
				return
			}
			cursor = at + uint64(len(data))
			continue
		}
		if exited != nil {
			select {
			case <-exited:
				h.mu.Lock()
				e := *h.exit
				h.mu.Unlock()
				if c.send(e) != nil {
					return
				}
				exited = nil
				continue
			default:
			}
		}
		select {
		case <-changed:
		case <-exited:
		case <-stop:
			return
		case <-c.closed:
			return
		}
	}
}

// Package sessions is the Session Manager (C6) and host client (C7): it
// starts session hosts, keeps one control connection per host, bridges
// browser terminals, finds hosts again after a restart and records history
// (design 1.7).
package sessions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// Hooks are called outside the manager's lock.
type Hooks struct {
	Created func(api.SessionSummary)
	Changed func(api.SessionSummary)
	Ended   func(api.SessionSummary, api.SessionRecord)
	Live    func(n int) // number of live sessions (not exited or failed)
}

// History is where finished sessions go.
type History interface {
	AppendHistory(api.SessionRecord) error
}

// Options configure a Manager.
type Options struct {
	Platform     platform.Platform
	Paths        platform.Paths
	Binary       string // absolute path of agent-workspace
	Uploads      func(id string) (string, error)
	History      History
	Installed    func(ctx context.Context, kind string) bool
	CheckFolder  func(folder string) error
	Project      func(id string) (api.Project, bool, error)
	Hooks        Hooks
	Log          *slog.Logger
	MaxSessions  int
	ReadyTimeout time.Duration
	Now          func() time.Time
}

type entry struct {
	sum  api.SessionSummary
	addr string
	ctrl *hostConn
}

// Manager is safe for concurrent use.
type Manager struct {
	o      Options
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	sessions map[string]*entry
}

// New returns a manager. Call Rediscover, then use it; Close at shutdown.
func New(o Options) *Manager {
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.MaxSessions == 0 {
		o.MaxSessions = api.MaxSessions
	}
	if o.ReadyTimeout == 0 {
		o.ReadyTimeout = 5 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{o: o, ctx: ctx, cancel: cancel, sessions: map[string]*entry{}}
}

func final(state string) bool { return state == "exited" || state == "failed" }

func (m *Manager) liveCount() int {
	n := 0
	for _, e := range m.sessions {
		if !final(e.sum.State) {
			n++
		}
	}
	return n
}

func (m *Manager) notifyLive() {
	if m.o.Hooks.Live == nil {
		return
	}
	m.mu.Lock()
	n := m.liveCount()
	m.mu.Unlock()
	m.o.Hooks.Live(n)
}

// List returns all sessions, oldest first.
func (m *Manager) List() []api.SessionSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]api.SessionSummary, 0, len(m.sessions))
	for _, e := range m.sessions {
		out = append(out, e.sum)
	}
	slices.SortFunc(out, func(a, b api.SessionSummary) int { return a.StartedAt.Compare(b.StartedAt) })
	return out
}

// Get returns one session.
func (m *Manager) Get(id string) (api.SessionSummary, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.sessions[id]
	if !ok {
		return api.SessionSummary{}, false
	}
	return e.sum, true
}

// Live reports the number of live sessions.
func (m *Manager) Live() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.liveCount()
}

func notFound(id string) error { return api.Errorf(404, api.CodeNotFound, "no session %s", id) }

// Start starts a session for owner (design 1.7).
func (m *Manager) Start(ctx context.Context, owner string, spec api.SessionSpec) (api.SessionSummary, error) {
	if err := api.ValidateSpec(&spec); err != nil {
		return api.SessionSummary{}, err
	}
	folder := spec.Folder
	if spec.ProjectID != "" {
		p, ok, err := m.o.Project(spec.ProjectID)
		if err != nil {
			return api.SessionSummary{}, err
		}
		if !ok {
			return api.SessionSummary{}, api.Errorf(404, api.CodeNotFound, "no project %s", spec.ProjectID)
		}
		folder = p.Path
	}
	if !m.o.Installed(ctx, spec.Agent) {
		return api.SessionSummary{}, api.Errorf(409, api.CodeAgentMissing, "%s is not installed on this machine", spec.Agent)
	}
	if err := m.o.CheckFolder(folder); err != nil {
		return api.SessionSummary{}, err
	}
	m.mu.Lock()
	if m.liveCount() >= m.o.MaxSessions {
		m.mu.Unlock()
		return api.SessionSummary{}, api.Errorf(429, api.CodeTooManySessions, "at most %d sessions run at once", m.o.MaxSessions)
	}
	m.mu.Unlock()

	id := session.NewID()
	up, err := m.o.Uploads(id)
	if err != nil {
		return api.SessionSummary{}, err
	}
	shell := spec.Shell
	if shell == "" {
		shell = m.o.Platform.LoginShell() // the daemon may have no $SHELL (launchd, systemd)
	}
	ls := session.LaunchSpec{ID: id, Agent: spec.Agent, Shell: shell, Folder: folder, InitialPrompt: spec.Prompt,
		ExtraDirs: []string{up}, Owner: owner, Cols: spec.Cols, Rows: spec.Rows, Binary: m.o.Binary}
	if spec.Agent == session.AgentShell {
		ls.ExtraDirs = nil
	}
	if err := ls.Validate(); err != nil {
		return api.SessionSummary{}, api.Errorf(400, api.CodeBadRequest, "%v", err)
	}
	in, _ := session.EncodeSpec(ls)
	for _, d := range []string{m.o.Paths.Run, m.o.Paths.Logs} {
		if err := m.o.Platform.EnsurePrivateDir(d); err != nil {
			return api.SessionSummary{}, err
		}
	}
	logPath := filepath.Join(m.o.Paths.Logs, "host-"+id+".stderr")
	path, args := m.o.Platform.ScopedCommand("aw-host-"+id, m.o.Binary, []string{"host", "--id", id})
	proc, err := m.o.Platform.StartDetached(path, args, in, logPath)
	if err != nil {
		return api.SessionSummary{}, api.Errorf(500, api.CodeStartFailed, "start host: %v", err)
	}
	exited := make(chan struct{})
	go func() { proc.Wait(); close(exited) }() // reap, so the host never lingers as a zombie

	addr := session.SocketPath(m.o.Paths.Run, id)
	deadline := time.Now().Add(m.o.ReadyTimeout)
	var c *hostConn
	for {
		c, err = dialHost(m.o.Platform, addr, protocol.RoleControl, "daemon", time.Second)
		if err == nil {
			break
		}
		select {
		case <-exited:
			if r, rerr := session.ReadExitRecord(m.o.Paths.Run, id); rerr == nil {
				m.importRecord(r)
				if r.Reason == "folder not found" {
					return api.SessionSummary{}, api.Errorf(400, api.CodeFolderNotFound, "%s does not exist", folder)
				}
				return api.SessionSummary{}, api.Errorf(500, api.CodeStartFailed, "session %s: %s", r.FinalState, r.Reason)
			}
			msg, _ := os.ReadFile(logPath)
			return api.SessionSummary{}, api.Errorf(500, api.CodeStartFailed, "session host exited: %s", strings.TrimSpace(string(msg)))
		default:
		}
		if time.Now().After(deadline) {
			return api.SessionSummary{}, api.Errorf(500, api.CodeStartFailed, "session host did not answer within %v (log: %s)", m.o.ReadyTimeout, logPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
	e := m.adopt(c, addr)
	m.o.Log.Info("session started", "session", id, "agent", spec.Agent)
	if m.o.Hooks.Created != nil {
		m.o.Hooks.Created(e)
	}
	m.notifyLive()
	return e, nil
}

// adopt registers a host from its control connection and starts watching it.
func (m *Manager) adopt(c *hostConn, addr string) api.SessionSummary {
	info := c.ack.Session
	sum := api.SessionSummary{ID: info.ID, Agent: info.Agent, Folder: info.Folder, Owner: info.Owner, State: info.State,
		Turns: info.Turns, StartedAt: info.StartedAt, ChangedAt: m.o.Now().UTC()}
	e := &entry{sum: sum, addr: addr, ctrl: c}
	m.mu.Lock()
	m.sessions[info.ID] = e
	m.mu.Unlock()
	m.wg.Add(1)
	go m.watch(e)
	return sum
}

// watch reads the control connection, redials it with backoff while the
// host lives, and records the end when the host is gone.
func (m *Manager) watch(e *entry) {
	defer m.wg.Done()
	attempt := 0
	for {
		m.mu.Lock()
		c := e.ctrl
		m.mu.Unlock()
		if c != nil {
			m.readControl(e, c)
			attempt = 0
			m.mu.Lock()
			e.ctrl = nil
			m.mu.Unlock()
		}
		if m.ctx.Err() != nil {
			return
		}
		if socketGone(m.o.Platform, e.addr) {
			m.ended(e)
			return
		}
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(Backoff(attempt)):
		}
		attempt++
		nc, err := dialHost(m.o.Platform, e.addr, protocol.RoleControl, "daemon", time.Second)
		if err != nil {
			continue
		}
		m.mu.Lock()
		e.ctrl = nc
		e.sum.State, e.sum.Turns = nc.ack.Session.State, nc.ack.Session.Turns
		m.mu.Unlock()
	}
}

func (m *Manager) readControl(e *entry, c *hostConn) {
	go func() { <-m.ctx.Done(); c.Close() }()
	defer c.Close()
	for {
		msg, err := protocol.ReadFrame(c)
		if err != nil {
			return
		}
		var changed bool
		m.mu.Lock()
		switch v := msg.(type) {
		case protocol.State:
			e.sum.Prev, e.sum.State, e.sum.Reason = v.Prev, v.State, v.Reason
			e.sum.ChangedAt, e.sum.LastInputAt = v.At, v.LastInputAt
			e.sum.Clients, e.sum.Turns = v.Clients, v.Turns
			changed = true
		case protocol.Exit:
			code := v.Code
			e.sum.Code, e.sum.Signal, e.sum.EndedAt = &code, v.Signal, v.At
			changed = true
		}
		sum := e.sum
		m.mu.Unlock()
		if changed {
			if m.o.Hooks.Changed != nil {
				m.o.Hooks.Changed(sum)
			}
			if _, isState := msg.(protocol.State); isState {
				m.notifyLive()
			}
		}
	}
}

// ended records a session whose host is gone.
func (m *Manager) ended(e *entry) {
	m.mu.Lock()
	sum := e.sum
	delete(m.sessions, sum.ID)
	m.mu.Unlock()
	r, err := session.ReadExitRecord(m.o.Paths.Run, sum.ID)
	if err != nil {
		r = session.ExitRecord{ID: sum.ID, Agent: sum.Agent, Folder: sum.Folder, Owner: sum.Owner, StartedAt: sum.StartedAt,
			EndedAt: m.o.Now().UTC(), Code: -1, FinalState: "failed", Reason: "session host lost"}
		if final(sum.State) {
			r.FinalState, r.Reason = sum.State, sum.Reason
			if sum.Code != nil {
				r.Code = *sum.Code
			}
		}
	}
	if !final(sum.State) && m.o.Hooks.Changed != nil { // the end was missed: report the final state once
		sum.Prev, sum.State, sum.Reason, sum.ChangedAt = sum.State, r.FinalState, r.Reason, r.EndedAt
		m.o.Hooks.Changed(sum)
	}
	m.importRecord(r)
	sum.EndedAt = r.EndedAt
	if m.o.Hooks.Ended != nil {
		m.o.Hooks.Ended(sum, r)
	}
	m.notifyLive()
	m.o.Log.Info("session ended", "session", sum.ID, "state", r.FinalState)
}

// importRecord appends a record to the history and deletes the exit record.
func (m *Manager) importRecord(r session.ExitRecord) {
	if err := m.o.History.AppendHistory(r); err != nil {
		m.o.Log.Error("history", "session", r.ID, "err", err)
		return
	}
	os.Remove(session.ExitPath(m.o.Paths.Run, r.ID))
}

// Stop sends Kill to a live session (stopping=true) or Close to one that
// has already ended (stopping=false).
func (m *Manager) Stop(id string) (stopping bool, err error) {
	m.mu.Lock()
	e, ok := m.sessions[id]
	var c *hostConn
	var state string
	if ok {
		c, state = e.ctrl, e.sum.State
	}
	m.mu.Unlock()
	if !ok {
		return false, notFound(id)
	}
	if c == nil {
		nc, err := dialHost(m.o.Platform, e.addr, protocol.RoleControl, "daemon-stop", time.Second)
		if err != nil {
			return false, api.Errorf(503, api.CodeInternal, "session %s is not reachable: %v", id, err)
		}
		defer nc.Close()
		c = nc
	}
	if final(state) {
		return false, c.send(protocol.Close{})
	}
	return true, c.send(protocol.Kill{})
}

// Attach bridges a browser terminal to the session from offset from.
func (m *Manager) Attach(ctx context.Context, id string, from uint64, cols, rows int, b Browser) error {
	m.mu.Lock()
	e, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return notFound(id)
	}
	var rnd [6]byte
	rand.Read(rnd[:])
	c, err := dialHost(m.o.Platform, e.addr, protocol.RoleClient, "web-"+hex.EncodeToString(rnd[:]), 2*time.Second)
	if err != nil {
		return api.Errorf(503, api.CodeInternal, "session %s is not reachable: %v", id, err)
	}
	cols, rows = session.ClampSize(cols, rows)
	if err := c.send(protocol.Attach{From: from, Cols: cols, Rows: rows}); err != nil {
		c.Close()
		return err
	}
	return Bridge(ctx, b, c)
}

// Rediscover adopts running hosts and imports the exit records of hosts
// that ended while the daemon was down (design 1.7, S7).
func (m *Manager) Rediscover() error {
	if err := m.o.Platform.EnsurePrivateDir(m.o.Paths.Run); err != nil {
		return err
	}
	ents, err := os.ReadDir(m.o.Paths.Run)
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, de := range ents {
		id, ok := strings.CutSuffix(de.Name(), ".sock")
		if !ok || !session.ValidID(id) {
			continue
		}
		addr := filepath.Join(m.o.Paths.Run, de.Name())
		c, err := dialHost(m.o.Platform, addr, protocol.RoleControl, "daemon", time.Second)
		if err != nil {
			if socketGone(m.o.Platform, addr) {
				m.o.Log.Info("removed stale socket", "session", id)
			}
			continue
		}
		live[id] = true
		sum := m.adopt(c, addr)
		m.o.Log.Info("adopted session", "session", id, "state", sum.State)
		if m.o.Hooks.Changed != nil {
			m.o.Hooks.Changed(sum) // the notifier catches up on anything not yet notified
		}
	}
	for _, de := range ents {
		id, ok := strings.CutSuffix(de.Name(), ".exit.json")
		if !ok || live[id] || !session.ValidID(id) {
			continue
		}
		r, err := session.ReadExitRecord(m.o.Paths.Run, id)
		if err != nil {
			continue
		}
		sum := api.SessionSummary{ID: r.ID, Agent: r.Agent, Folder: r.Folder, Owner: r.Owner, State: r.FinalState, Reason: r.Reason,
			StartedAt: r.StartedAt, ChangedAt: r.EndedAt, EndedAt: r.EndedAt, Code: &r.Code, Signal: r.Signal}
		if m.o.Hooks.Changed != nil {
			m.o.Hooks.Changed(sum)
		}
		m.importRecord(r)
		if m.o.Hooks.Ended != nil {
			m.o.Hooks.Ended(sum, r)
		}
	}
	m.notifyLive()
	return nil
}

// Close stops watching the hosts. The hosts keep running.
func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
}

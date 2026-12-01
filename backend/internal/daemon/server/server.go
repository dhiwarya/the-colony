// Package server is the daemon's HTTP side (C3): the access middleware,
// every route of API v1, the terminal WebSocket, the event stream, the
// placeholder page and the local admin socket (design 1.3 to 1.6, 1.13).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/access"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/catalog"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/events"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/notify"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/power"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/sessions"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/store"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/tsclient"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/uploads"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

// Version is the daemon's version string (set at build time).
var Version = "0.1.0-dev"

// Options are the server's dependencies.
type Options struct {
	Guard      *access.Guard
	Tailnet    tsclient.Tailnet
	Sessions   *sessions.Manager
	Hub        *events.Hub
	Notifier   *notify.Notifier
	Store      *store.Store
	Uploads    *uploads.Store
	Power      *power.Manager
	Catalog    *catalog.Catalog
	Machine    func() (name, dnsName string)
	Port       int
	PeerClient *http.Client // for peers/join (trusts the peers' certificates)
	UI         http.Handler // the web UI; nil serves the placeholder page
	Log        *slog.Logger
	Now        func() time.Time
}

// Server is the HTTP handler.
type Server struct {
	o   Options
	mux *http.ServeMux

	whoisMu sync.Mutex
	whois   map[string]whoisEntry
}

type whoisEntry struct {
	c   access.Caller
	exp time.Time
}

// WhoIsTTL is how long a WhoIs answer is cached per address.
var WhoIsTTL = time.Minute

// New returns the server.
func New(o Options) *Server {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{o: o, mux: http.NewServeMux(), whois: map[string]whoisEntry{}}
	s.routes()
	return s
}

type ctxKey int

const callerKey ctxKey = 0

func callerOf(r *http.Request) access.Caller {
	c, _ := r.Context().Value(callerKey).(access.Caller)
	return c
}

// caller returns the WhoIs answer for the request's remote address.
func (s *Server) caller(ctx context.Context, remote string) (access.Caller, error) {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	now := s.o.Now()
	s.whoisMu.Lock()
	if e, ok := s.whois[host]; ok && now.Before(e.exp) {
		s.whoisMu.Unlock()
		return e.c, nil
	}
	s.whoisMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := s.o.Tailnet.WhoIs(ctx, remote)
	if err != nil {
		return access.Caller{}, err
	}
	s.whoisMu.Lock()
	s.whois[host] = whoisEntry{c: c, exp: now.Add(WhoIsTTL)}
	if len(s.whois) > 1024 {
		for k, e := range s.whois {
			if now.After(e.exp) {
				delete(s.whois, k)
			}
		}
	}
	s.whoisMu.Unlock()
	return c, nil
}

// statusRecorder captures the status for the request log.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) { w.status = code; w.ResponseWriter.WriteHeader(code) }
func (w *statusRecorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ServeHTTP applies the middleware in the order of design 3.2: panic
// recovery, Host check and access decision (with WhoIs), CORS, request log.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := s.o.Now()
	rec := &statusRecorder{ResponseWriter: w, status: 200}
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			s.o.Log.Error("panic in handler", "path", r.URL.Path, "panic", fmt.Sprint(p))
			writeError(rec, api.Errorf(500, api.CodeInternal, "internal error"))
		}
	}()
	origin, hasOrigin := r.Header.Get("Origin"), len(r.Header.Values("Origin")) > 0
	req := access.Request{Host: r.Host, Origin: origin, HasOrigin: hasOrigin, Method: r.Method, Class: access.ClassOf(r.URL.Path)}
	if r.Method != http.MethodOptions {
		c, err := s.caller(r.Context(), r.RemoteAddr)
		if err != nil {
			s.o.Log.Info("whois failed", "remote", r.RemoteAddr, "err", err)
			writeError(rec, api.Errorf(403, api.CodeForbidden, "unknown caller"))
			return
		}
		req.Caller = c
	}
	switch s.o.Guard.Decide(req) {
	case access.Deny:
		s.o.Log.Info("refused", "login", req.Caller.Login, "node", req.Caller.Node, "path", r.URL.Path, "origin", origin)
		writeError(rec, api.Errorf(403, api.CodeForbidden, "not allowed"))
		return
	case access.Preflight:
		h := rec.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Last-Event-ID")
		h.Set("Access-Control-Max-Age", "600")
		h.Add("Vary", "Origin")
		rec.WriteHeader(http.StatusNoContent)
		return
	}
	if hasOrigin {
		rec.Header().Set("Access-Control-Allow-Origin", origin)
		rec.Header().Add("Vary", "Origin")
	}
	ctx := context.WithValue(r.Context(), callerKey, req.Caller)
	s.mux.ServeHTTP(rec, r.WithContext(ctx))
	if r.URL.Path != "/api/v1/events" && !strings.HasSuffix(r.URL.Path, "/terminal") {
		s.o.Log.Debug("request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "ms", s.o.Now().Sub(start).Milliseconds())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	e := api.AsError(err)
	if e.Status >= 500 {
		e.Message = strings.TrimSpace(e.Message)
	}
	writeJSON(w, e.Status, api.ErrorBody{Error: *e})
}

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /api/v1/machine", s.getMachine)
	m.HandleFunc("PUT /api/v1/machine/name", s.putName)
	m.HandleFunc("GET /api/v1/sessions", s.listSessions)
	m.HandleFunc("POST /api/v1/sessions", s.startSession)
	m.HandleFunc("DELETE /api/v1/sessions/{id}", s.stopSession)
	m.HandleFunc("GET /api/v1/sessions/{id}/terminal", s.terminal)
	m.HandleFunc("POST /api/v1/sessions/{id}/uploads", s.upload)
	m.HandleFunc("GET /api/v1/history", s.history)
	m.HandleFunc("GET /api/v1/projects", s.listProjects)
	m.HandleFunc("PUT /api/v1/projects/{id}", s.putProject)
	m.HandleFunc("DELETE /api/v1/projects/{id}", s.deleteProject)
	m.HandleFunc("PUT /api/v1/settings/lid-closed", s.lidClosed)
	m.HandleFunc("POST /api/v1/agents/refresh", s.refreshAgents)
	m.HandleFunc("GET /api/v1/events", func(w http.ResponseWriter, r *http.Request) { s.o.Hub.ServeSSE(w, r) })
	m.HandleFunc("GET /api/v1/push/key", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"publicKey": s.o.Notifier.PublicKey()})
	})
	m.HandleFunc("PUT /api/v1/push/subscriptions/{deviceId}", s.putSubscription)
	m.HandleFunc("DELETE /api/v1/push/subscriptions/{deviceId}", s.deleteSubscription)
	m.HandleFunc("POST /api/v1/push/test", s.pushTest)
	m.HandleFunc("POST /api/v1/peers/join", s.join)
	m.HandleFunc("GET /api/v1/peers/key", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, s.o.Notifier.Keys()) })
	m.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, api.Errorf(404, api.CodeNotFound, "no such endpoint"))
	})
	ui := s.o.UI
	if ui == nil {
		ui = http.HandlerFunc(placeholder)
	}
	m.Handle("/", ui)
}

// Info returns this machine's MachineInfo.
func (s *Server) Info(ctx context.Context) api.MachineInfo {
	name, dns := s.o.Machine()
	return api.MachineInfo{
		Name: name, DNSName: dns, OS: runtime.GOOS, Arch: runtime.GOARCH, Version: Version,
		APIVersions: []int{api.Version}, ProtocolVersions: protocol.Supported, Port: s.o.Port,
		Owner: s.o.Guard.Policy().Owner, Agents: s.o.Catalog.Agents(ctx, false), Shells: s.o.Catalog.Shells(),
		Power: s.o.Power.Status(),
	}
}

func (s *Server) machineChanged(ctx context.Context) {
	s.o.Hub.Publish(events.MachineStatus, s.Info(ctx))
}

func (s *Server) getMachine(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Info(r.Context()))
}

func (s *Server) putName(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := api.DecodeBody(r.Body, &body); err != nil {
		writeError(w, err)
		return
	}
	if !api.ValidName(body.Name) {
		writeError(w, api.Errorf(400, api.CodeBadRequest, "a name is 1 to 64 bytes without control characters"))
		return
	}
	st, _, err := s.o.Store.Settings()
	if err != nil {
		writeError(w, api.Errorf(500, api.CodeStoreFailed, "%v", err))
		return
	}
	st.Name = body.Name
	if err := s.o.Store.PutSettings(st); err != nil {
		writeError(w, api.Errorf(500, api.CodeStoreFailed, "%v", err))
		return
	}
	s.machineChanged(r.Context())
	writeJSON(w, 200, s.Info(r.Context()))
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.o.Sessions.List())
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request) {
	var spec api.SessionSpec
	if err := api.DecodeBody(r.Body, &spec); err != nil {
		writeError(w, err)
		return
	}
	sum, err := s.o.Sessions.Start(r.Context(), callerOf(r).Login, spec)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 201, sum)
}

func (s *Server) stopSession(w http.ResponseWriter, r *http.Request) {
	stopping, err := s.o.Sessions.Stop(r.PathValue("id"))
	switch {
	case err != nil:
		writeError(w, err)
	case stopping:
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// Terminal WebSocket timing (design 1.5).
var (
	PingEvery   = 30 * time.Second
	PongTimeout = 60 * time.Second
)

// wsBrowser adapts a WebSocket to sessions.Browser.
type wsBrowser struct{ c *websocket.Conn }

func (b wsBrowser) Read(ctx context.Context) ([]byte, error) {
	typ, msg, err := b.c.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, errors.New("text message")
	}
	return msg, nil
}

func (b wsBrowser) Write(ctx context.Context, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, PongTimeout)
	defer cancel()
	return b.c.Write(ctx, websocket.MessageBinary, msg)
}

func (b wsBrowser) Close(code int, reason string) error {
	return b.c.Close(websocket.StatusCode(code), reason)
}

func (s *Server) terminal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.o.Sessions.Get(id); !ok {
		writeError(w, api.Errorf(404, api.CodeNotFound, "no session %s", id))
		return
	}
	q := r.URL.Query()
	from, _ := strconv.ParseUint(q.Get("from"), 10, 64)
	cols, _ := strconv.Atoi(q.Get("cols"))
	rows, _ := strconv.Atoi(q.Get("rows"))
	if cols == 0 && rows == 0 {
		cols, rows = 80, 24
	}
	// The origin was checked by the middleware; the library's own check would
	// refuse the cross-origin web app.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	c.SetReadLimit(protocol.MaxFrame + 5)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() { // keep-alive: a browser that doesn't answer a ping within 60 s is dropped
		t := time.NewTicker(PingEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, PongTimeout)
				err := c.Ping(pctx)
				pcancel()
				if err != nil {
					c.CloseNow()
					cancel()
					return
				}
			}
		}
	}()
	if err := s.o.Sessions.Attach(ctx, id, from, cols, rows, wsBrowser{c}); err != nil {
		e := api.AsError(err)
		c.Close(websocket.StatusInternalError, e.Code)
	}
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.o.Sessions.Get(id); !ok {
		writeError(w, api.Errorf(404, api.CodeNotFound, "no session %s", id))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, api.MaxUpload+1<<20)
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "multipart/form-data" {
		writeError(w, api.Errorf(400, api.CodeBadRequest, "send multipart/form-data with one file"))
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, api.Errorf(400, api.CodeBadRequest, "%v", err))
		return
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			writeError(w, api.Errorf(400, api.CodeBadRequest, "no file in the request"))
			return
		}
		if err != nil {
			writeError(w, api.Errorf(400, api.CodeBadRequest, "%v", err))
			return
		}
		if part.FileName() == "" {
			part.Close()
			continue
		}
		path, err := s.o.Uploads.Save(id, part.FileName(), part)
		part.Close()
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			err = api.Errorf(413, api.CodeTooLarge, "uploads are limited to %d MiB", api.MaxUpload>>20)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 201, map[string]string{"path": path})
		return
	}
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	n, err := api.ParseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeError(w, err)
		return
	}
	recs, err := s.o.Store.History(n)
	if err != nil {
		writeError(w, api.Errorf(500, api.CodeStoreFailed, "%v", err))
		return
	}
	if recs == nil {
		recs = []api.SessionRecord{}
	}
	writeJSON(w, 200, recs)
}

func (s *Server) projects(w http.ResponseWriter) {
	ps, err := s.o.Store.Projects()
	if err != nil {
		writeError(w, api.Errorf(500, api.CodeStoreFailed, "%v", err))
		return
	}
	if ps == nil {
		ps = []api.Project{}
	}
	writeJSON(w, 200, ps)
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) { s.projects(w) }

func (s *Server) putProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var p api.Project
	if err := api.DecodeBody(r.Body, &p); err != nil {
		writeError(w, err)
		return
	}
	if !api.ValidProjectID(id) || (p.ID != "" && p.ID != id) {
		writeError(w, api.Errorf(400, api.CodeBadRequest, "bad project id"))
		return
	}
	if !api.ValidName(p.Name) {
		writeError(w, api.Errorf(400, api.CodeBadRequest, "a name is 1 to 64 bytes without control characters"))
		return
	}
	path, err := api.CleanPath(p.Path)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.o.Store.PutProject(api.Project{ID: id, Name: p.Name, Path: path}); err != nil {
		writeError(w, api.Errorf(500, api.CodeStoreFailed, "%v", err))
		return
	}
	s.projects(w)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	if _, err := s.o.Store.DeleteProject(r.PathValue("id")); err != nil {
		writeError(w, api.Errorf(500, api.CodeStoreFailed, "%v", err))
		return
	}
	s.projects(w)
}

func (s *Server) lidClosed(w http.ResponseWriter, r *http.Request) {
	var body struct {
		On bool `json:"on"`
	}
	if err := api.DecodeBody(r.Body, &body); err != nil {
		writeError(w, err)
		return
	}
	if err := s.o.Power.SetMode(body.On); err != nil {
		writeError(w, err)
		return
	}
	st, _, _ := s.o.Store.Settings()
	st.LidClosedMode = body.On
	if err := s.o.Store.PutSettings(st); err != nil {
		writeError(w, api.Errorf(500, api.CodeStoreFailed, "%v", err))
		return
	}
	s.machineChanged(r.Context())
	writeJSON(w, 200, s.o.Power.Status())
}

func (s *Server) refreshAgents(w http.ResponseWriter, r *http.Request) {
	a := s.o.Catalog.Agents(r.Context(), true)
	s.machineChanged(r.Context())
	writeJSON(w, 200, a)
}

func (s *Server) putSubscription(w http.ResponseWriter, r *http.Request) {
	var sub api.Subscription
	if err := api.DecodeBody(r.Body, &sub); err != nil {
		writeError(w, err)
		return
	}
	sub.DeviceID = r.PathValue("deviceId")
	if err := s.o.Notifier.PutSubscription(sub); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteSubscription(w http.ResponseWriter, r *http.Request) {
	if err := s.o.Notifier.DeleteSubscription(r.PathValue("deviceId")); err != nil {
		writeError(w, api.Errorf(500, api.CodeStoreFailed, "%v", err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) pushTest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	writeJSON(w, 200, map[string]int{"sent": s.o.Notifier.Test(ctx)})
}

func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Peer string `json:"peer"`
	}
	if err := api.DecodeBody(r.Body, &body); err != nil {
		writeError(w, err)
		return
	}
	peer := strings.TrimRight(body.Peer, "/")
	if !s.o.Guard.OriginAllowed(peer) {
		writeError(w, api.Errorf(400, api.CodeBadRequest, "%s is not one of your machines", body.Peer))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.o.Notifier.JoinFrom(ctx, peer, s.o.PeerClient); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func placeholder(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>agent-workspace</title>
<style>body{font:16px system-ui;margin:3em;max-width:40em}</style>
<h1>agent-workspace</h1><p>The daemon is running. The web app arrives in a later version.</p>
<p>API: <a href="/api/v1/machine">/api/v1/machine</a></p>`)
}

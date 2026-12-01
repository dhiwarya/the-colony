// Package daemon wires the daemon together and runs it (design 1.13, 3.2).
package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/access"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/catalog"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/events"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/folders"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/notify"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/power"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/server"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/sessions"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/store"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/tsclient"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/uploads"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
)

// DefaultTrustedTags are trusted for daemon-to-daemon calls (Q2 = A).
var DefaultTrustedTags = []string{"tag:agentbox"}

// Timing (design 1.13).
var (
	AddressEvery  = 10 * time.Second
	OriginsEvery  = 60 * time.Second
	RenewEvery    = time.Hour
	SweepEvery    = 24 * time.Hour
	CertTimeout   = 3 * time.Minute
	tailnetFast   = 2 * time.Second
	tailnetSlow   = 30 * time.Second
	tailnetFastUp = 30 * time.Second
)

// Options configure the daemon.
type Options struct {
	Platform   platform.Platform
	Root       string         // data and uploads live under it
	Paths      platform.Paths // run and logs
	Home       string
	Binary     string
	Tailnet    tsclient.Tailnet
	Owner      string // overrides the stored owner (install --owner)
	Port       int    // 0: stored setting or 8443
	Power      power.Controls
	MacOS      bool
	PeerClient *http.Client
	PushClient *http.Client
	UI         http.Handler
	Log        *slog.Logger
	// Run replaces the login-shell runner used for agent detection (tests).
	Run catalog.Runner
	// Ready is called once the daemon serves (tests).
	Ready func(server.Status)
}

type state struct {
	mu        sync.Mutex
	st        server.Status
	listeners []net.Listener
}

func (s *state) set(f func(*server.Status)) {
	s.mu.Lock()
	f(&s.st)
	s.mu.Unlock()
}

func (s *state) get() server.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	st.Listening = append([]string(nil), st.Listening...)
	return st
}

func defaultName() string {
	h, err := os.Hostname()
	if err != nil {
		return "machine"
	}
	h, _, _ = strings.Cut(h, ".")
	if !api.ValidName(h) {
		return "machine"
	}
	return h
}

// Run runs the daemon until ctx ends. Session hosts keep running afterwards.
func Run(ctx context.Context, o Options) error {
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.PeerClient == nil {
		o.PeerClient = &http.Client{Timeout: 30 * time.Second}
	}
	if o.PushClient == nil {
		o.PushClient = &http.Client{Timeout: 20 * time.Second}
	}
	for _, d := range []string{o.Root, o.Paths.Run, o.Paths.Logs} {
		if err := o.Platform.EnsurePrivateDir(d); err != nil {
			return err
		}
	}
	st, err := store.Open(filepath.Join(o.Root, "data"))
	if err != nil {
		return err
	}
	settings, ok, err := st.Settings()
	if err != nil {
		return err
	}
	if !ok {
		settings = api.Settings{Name: defaultName(), Port: api.DefaultPort, TrustedTags: DefaultTrustedTags}
	}
	if o.Owner != "" {
		settings.Owner = o.Owner
	}
	if o.Port > 0 {
		settings.Port = o.Port
	}
	if settings.Port == 0 {
		settings.Port = api.DefaultPort
	}

	var pw *power.Manager
	if o.Power != nil {
		pw = power.New(o.Power, settings.LidClosedMode)
	} else {
		pw = power.Unsupported()
	}
	defer pw.Close()

	s := &state{st: server.Status{Version: server.Version, PID: os.Getpid(), StartedAt: time.Now().UTC(), Port: settings.Port, Problem: "waiting for Tailscale"}}

	// Admin socket first, so `agent-workspace status` works while waiting.
	adminAddr := filepath.Join(o.Paths.Run, "daemon.sock")
	adminLn, err := o.Platform.Listen(adminAddr)
	if err != nil {
		return fmt.Errorf("admin socket: %w (is another daemon running?)", err)
	}
	adminSrv := &http.Server{Handler: server.AdminHandler(s.get, o.Home), ReadHeaderTimeout: 10 * time.Second}
	go adminSrv.Serve(adminLn)
	defer func() { adminSrv.Close(); os.Remove(adminAddr) }()

	self, nodes, err := waitTailnet(ctx, o.Tailnet, log, s)
	if err != nil {
		return err
	}
	if settings.Owner == "" {
		if self.Login == "" {
			return errors.New("this machine is a tagged Tailscale device and has no owner login; install with --owner <your Tailscale login>")
		}
		settings.Owner = self.Login
	}
	if err := st.PutSettings(settings); err != nil {
		return err
	}
	guard := access.NewGuard(access.Policy{Owner: settings.Owner, TrustedTags: settings.TrustedTags}, self.DNSName, settings.Port)
	guard.SetNodes(nodes)
	s.set(func(x *server.Status) {
		x.DNSName, x.Owner = self.DNSName, settings.Owner
		x.URL = "https://" + self.DNSName + ":" + strconv.Itoa(settings.Port)
	})

	var cert atomic.Pointer[tls.Certificate]
	domain := self.DNSName
	if len(self.CertDomains) > 0 {
		domain = self.CertDomains[0]
	}
	c, err := waitCert(ctx, o.Tailnet, domain, log, s)
	if err != nil {
		return err
	}
	cert.Store(c)

	hub := events.New(events.DefaultRing)
	machine := func() (string, string) {
		cur, _, _ := st.Settings()
		name := cur.Name
		if name == "" {
			name = defaultName()
		}
		return name, self.DNSName
	}
	nt, err := notify.New(notify.Options{Store: st, Machine: machine, Subscriber: "mailto:" + settings.Owner, Send: notify.WebPushSender(o.PushClient), Log: log})
	if err != nil {
		return err
	}
	run := func(ctx context.Context, timeout time.Duration, script string, args ...string) catalog.Result {
		out, code, err := o.Platform.RunLogin(ctx, timeout, script, args...)
		return catalog.Result{Stdout: out, ExitCode: code, Err: err}
	}
	if o.Run != nil {
		run = o.Run
	}
	cat := catalog.New(run, o.Platform.Shells, o.Platform.LoginShell, !o.MacOS)
	fc := folders.New(o.Home, o.MacOS)
	up, err := uploads.New(filepath.Join(o.Root, "uploads"))
	if err != nil {
		return err
	}
	mgr := sessions.New(sessions.Options{
		Platform: o.Platform, Paths: o.Paths, Binary: o.Binary, Uploads: up.Dir, History: st,
		Installed: cat.Installed, CheckFolder: fc.Check,
		Project: func(id string) (api.Project, bool, error) {
			ps, err := st.Projects()
			for _, p := range ps {
				if p.ID == id {
					return p, true, err
				}
			}
			return api.Project{}, false, err
		},
		Hooks: sessions.Hooks{
			Created: func(x api.SessionSummary) { hub.Publish(events.SessionCreated, x) },
			Changed: func(x api.SessionSummary) { hub.Publish(events.SessionState, x); nt.OnChange(x) },
			Ended:   func(x api.SessionSummary, _ api.SessionRecord) { hub.Publish(events.SessionEnded, x); nt.Forget(x.ID) },
			Live:    func(n int) { pw.SetSessions(n); s.set(func(x *server.Status) { x.Sessions = n }) },
		},
		Log: log,
	})
	defer mgr.Close()
	if err := mgr.Rediscover(); err != nil {
		log.Error("rediscover", "err", err)
	}

	srv := server.New(server.Options{Guard: guard, Tailnet: o.Tailnet, Sessions: mgr, Hub: hub, Notifier: nt, Store: st,
		Uploads: up, Power: pw, Catalog: cat, Machine: machine, Port: settings.Port, PeerClient: o.PeerClient, UI: o.UI, Log: log})
	httpSrv := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert.Load(), nil }},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	ips := self.IPs
	if err := listen(httpSrv, s, ips, settings.Port, log); err != nil {
		return err
	}
	s.set(func(x *server.Status) { x.Problem = "" })
	log.Info("serving", "url", s.get().URL, "owner", settings.Owner)

	go nt.Run(ctx)
	go func() { // housekeeping: the uploads sweep
		for {
			sweep(up, mgr, st, log)
			select {
			case <-ctx.Done():
				return
			case <-time.After(SweepEvery):
			}
		}
	}()
	go func() { // Tailscale watcher (design 1.13 step 5)
		addr, orig, renew := time.NewTicker(AddressEvery), time.NewTicker(OriginsEvery), time.NewTicker(RenewEvery)
		defer addr.Stop()
		defer orig.Stop()
		defer renew.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-addr.C:
				cur, nodes, err := o.Tailnet.Self(ctx)
				if err != nil || len(cur.IPs) == 0 {
					continue
				}
				if tsclient.AddressesChanged(ips, cur.IPs) {
					log.Info("tailscale addresses changed; rebuilding listeners", "old", ips, "new", cur.IPs)
					if err := listen(httpSrv, s, cur.IPs, settings.Port, log); err == nil {
						ips = cur.IPs
					}
					guard.SetNodes(nodes)
				}
			case <-orig.C:
				if _, nodes, err := o.Tailnet.Self(ctx); err == nil {
					guard.SetNodes(nodes)
				}
			case <-renew.C:
				if tsclient.NeedsRenewal(cert.Load(), time.Now()) {
					cctx, cancel := context.WithTimeout(ctx, CertTimeout)
					c, err := o.Tailnet.Certificate(cctx, domain)
					cancel()
					if err == nil {
						cert.Store(c)
						log.Info("certificate renewed")
					} else {
						log.Warn("certificate renewal failed", "err", err)
					}
				}
			}
		}
	}()
	if o.Ready != nil {
		o.Ready(s.get())
	}

	<-ctx.Done()
	log.Info("stopping")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	httpSrv.Shutdown(sctx)
	return nil
}

// listen replaces the server's listeners with one per address.
func listen(srv *http.Server, s *state, ips []netip.Addr, port int, log *slog.Logger) error {
	var fresh []net.Listener
	var names []string
	for _, ip := range ips {
		addr := net.JoinHostPort(ip.String(), strconv.Itoa(port))
		l, err := net.Listen("tcp", addr)
		if err != nil {
			log.Warn("listen", "addr", addr, "err", err)
			continue
		}
		fresh = append(fresh, tls.NewListener(l, srv.TLSConfig))
		names = append(names, addr)
	}
	if len(fresh) == 0 {
		return fmt.Errorf("could not listen on any Tailscale address (%v) port %d", ips, port)
	}
	s.mu.Lock()
	old := s.listeners
	s.listeners = fresh
	s.st.Listening = names
	s.mu.Unlock()
	for _, l := range old {
		l.Close()
	}
	for _, l := range fresh {
		go srv.Serve(l)
	}
	return nil
}

func waitTailnet(ctx context.Context, t tsclient.Tailnet, log *slog.Logger, s *state) (tsclient.Self, []access.Node, error) {
	start := time.Now()
	var lastLog time.Time
	for {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		self, nodes, err := t.Self(cctx)
		cancel()
		if err == nil && len(self.IPs) > 0 {
			return self, nodes, nil
		}
		msg := "waiting for Tailscale"
		if err != nil {
			msg += ": " + err.Error()
		}
		s.set(func(x *server.Status) { x.Problem = msg })
		if time.Since(lastLog) > time.Minute {
			log.Warn(msg)
			lastLog = time.Now()
		}
		wait := tailnetFast
		if time.Since(start) > tailnetFastUp {
			wait = tailnetSlow
		}
		select {
		case <-ctx.Done():
			return tsclient.Self{}, nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func waitCert(ctx context.Context, t tsclient.Tailnet, domain string, log *slog.Logger, s *state) (*tls.Certificate, error) {
	for {
		cctx, cancel := context.WithTimeout(ctx, CertTimeout)
		c, err := t.Certificate(cctx, domain)
		cancel()
		if err == nil {
			return c, nil
		}
		msg := "no HTTPS certificate yet: " + err.Error()
		if strings.Contains(err.Error(), "access denied") {
			name := os.Getenv("USER")
			if u, err := user.Current(); err == nil {
				name = u.Username
			}
			msg = "Tailscale refused the certificate. Run once, from an admin account: sudo tailscale set --operator=" + name
		}
		s.set(func(x *server.Status) { x.Problem = msg })
		log.Warn(msg)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(tailnetSlow):
		}
	}
}

func sweep(up *uploads.Store, mgr *sessions.Manager, st *store.Store, log *slog.Logger) {
	live := map[string]bool{}
	for _, x := range mgr.List() {
		live[x.ID] = true
	}
	ended := map[string]time.Time{}
	if recs, err := st.HistoryIDs(); err == nil {
		for id, r := range recs {
			ended[id] = r.EndedAt
		}
	}
	if del, err := up.Sweep(live, ended, time.Now()); err != nil {
		log.Warn("uploads sweep", "err", err)
	} else if len(del) > 0 {
		log.Info("uploads removed", "sessions", len(del))
	}
}

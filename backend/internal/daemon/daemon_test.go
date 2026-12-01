package daemon_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dhiwarya/the-colony/backend/internal/daemon"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/access"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/catalog"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/server"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/tsclient"
	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/platform/native"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
)

const owner = "owner@example.com"

var bin, stub string

func TestMain(m *testing.M) {
	bin, stub = os.Getenv("AW_TEST_BIN"), os.Getenv("AW_STUB_BIN")
	var dir string
	if bin == "" || stub == "" {
		var err error
		dir, err = os.MkdirTemp("", "awd")
		if err != nil {
			panic(err)
		}
		bin, stub = filepath.Join(dir, "agent-workspace"), filepath.Join(dir, "stubagent")
		for out, pkg := range map[string]string{bin: "../../cmd/agent-workspace", stub: "../testutil/stubagent"} {
			if b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
				panic(string(b))
			}
		}
	}
	server.WhoIsTTL = 0 // tests change the caller
	code := m.Run()
	if dir != "" {
		os.RemoveAll(dir)
	}
	os.Exit(code)
}

// pool trusts every fake certificate made by the tests.
var pool = x509.NewCertPool()
var poolMu sync.Mutex

// resolver maps fake DNS names to 127.0.0.1 ports.
var resolver sync.Map

func dialer(ctx context.Context, network, addr string) (net.Conn, error) {
	if real, ok := resolver.Load(addr); ok {
		addr = real.(string)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func client() *http.Client {
	poolMu.Lock()
	defer poolMu.Unlock()
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: dialer, TLSClientConfig: &tls.Config{RootCAs: pool}}}
}

func freePort(t testing.TB) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// machine is one daemon under test.
type machine struct {
	t      testing.TB
	name   string
	port   int
	url    string
	root   string
	work   string
	fake   *tsclient.Fake
	cancel context.CancelFunc
	done   chan error
	push   *http.Client
}

var lo = netip.MustParseAddr("127.0.0.1")

func newMachine(t testing.TB, name string, push *http.Client, extra ...access.Node) *machine {
	return newMachineAt(t, name, lo, freePort(t), push, extra...)
}

// newMachineAt runs a daemon on ip:port. Two machines can share a port on
// 127.0.0.1 and ::1, as all machines use 8443 in production.
func newMachineAt(t testing.TB, name string, ip netip.Addr, port int, push *http.Client, extra ...access.Node) *machine {
	root, err := os.MkdirTemp("/tmp", "awd")
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(root, 0o700)
	m := &machine{t: t, name: name, port: port, root: root, work: filepath.Join(root, "work"), push: push}
	os.Mkdir(m.work, 0o700)
	m.fake = tsclient.NewFake(name, owner, ip)
	m.fake.SetCaller("127.0.0.1", access.Caller{Login: owner, Node: "laptop"})
	m.fake.SetCaller("::1", access.Caller{Login: owner, Node: "laptop"})
	for _, n := range extra {
		m.fake.AddNode(n)
	}
	poolMu.Lock()
	pool.AddCert(m.fake.Leaf)
	poolMu.Unlock()
	m.url = fmt.Sprintf("https://%s:%d", name, m.port)
	resolver.Store(fmt.Sprintf("%s:%d", name, m.port), net.JoinHostPort(ip.String(), fmt.Sprint(m.port)))
	t.Cleanup(func() {
		m.stop()
		ents, _ := os.ReadDir(root)
		for _, de := range ents {
			if id, ok := strings.CutSuffix(de.Name(), ".sock"); ok && id != "daemon" {
				m.cli("dev", "kill", "--close", id).Run()
			}
		}
		time.Sleep(300 * time.Millisecond)
		os.RemoveAll(root)
	})
	m.start()
	return m
}

// fakeShell is a "login shell" that runs the stub agent whatever it's asked.
func (m *machine) fakeShell() string {
	p := filepath.Join(m.root, "fakeshell")
	os.WriteFile(p, []byte("#!/bin/sh\nexec "+stub+"\n"), 0o700)
	return p
}

func (m *machine) cli(args ...string) *exec.Cmd {
	c := exec.Command(bin, args...)
	c.Env = append(os.Environ(), "AW_RUNTIME_DIR="+m.root, "AW_NO_SCOPE=1")
	return c
}

func (m *machine) start() {
	m.t.Setenv("AW_RUNTIME_DIR", m.root) // hosts started by this daemon use the same folder
	m.t.Setenv("AW_NO_SCOPE", "1")
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel, m.done = cancel, make(chan error, 1)
	ready := make(chan struct{})
	run := func(_ context.Context, _ time.Duration, script string, args ...string) catalog.Result {
		switch {
		case strings.HasPrefix(script, "command -v"):
			return catalog.Result{Stdout: []byte(stub + "/claude\n")} // claude "installed", codex not
		case strings.Contains(script, "auth status"):
			return catalog.Result{Stdout: []byte(`{"loggedIn":true}`)}
		}
		return catalog.Result{ExitCode: 1}
	}
	go func() {
		m.done <- daemon.Run(ctx, daemon.Options{
			Platform: native.New(), Root: m.root, Paths: platform.Paths{Run: m.root, Logs: filepath.Join(m.root, "logs")},
			Home: m.root, Binary: bin, Tailnet: m.fake, Port: m.port, PeerClient: client(), PushClient: m.push, Run: run,
			Ready: func(server.Status) { close(ready) },
		})
	}()
	select {
	case <-ready:
	case err := <-m.done:
		m.t.Fatalf("daemon exited: %v", err)
	case <-time.After(15 * time.Second):
		m.t.Fatal("daemon did not start")
	}
}

func (m *machine) stop() {
	if m.cancel == nil {
		return
	}
	m.cancel()
	select {
	case <-m.done:
	case <-time.After(10 * time.Second):
		m.t.Error("daemon did not stop")
	}
	m.cancel = nil
}

func (m *machine) do(method, path string, body any, hdr map[string]string) (*http.Response, []byte) {
	m.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, m.url+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := client().Do(req)
	if err != nil {
		m.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (m *machine) json(method, path string, body, out any) int {
	m.t.Helper()
	resp, b := m.do(method, path, body, nil)
	if out != nil && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			m.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return resp.StatusCode
}

func (m *machine) startSession(agent string) api.SessionSummary {
	m.t.Helper()
	var s api.SessionSummary
	spec := api.SessionSpec{Agent: agent, Folder: m.work, Shell: m.fakeShell(), Cols: 80, Rows: 24}
	if agent != "shell" {
		spec.Prompt = "go"
	}
	if code := m.json("POST", "/api/v1/sessions", spec, &s); code != 201 {
		m.t.Fatalf("start: %d %+v", code, s)
	}
	return s
}

// term is a terminal WebSocket.
type term struct {
	t  testing.TB
	c  *websocket.Conn
	mu sync.Mutex
	sb strings.Builder
	cl chan struct{}
}

func (m *machine) attach(id string, from uint64) *term {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, fmt.Sprintf("%s/api/v1/sessions/%s/terminal?from=%d&cols=80&rows=24", m.url, id, from),
		&websocket.DialOptions{HTTPClient: client(), HTTPHeader: http.Header{"Origin": {m.url}}})
	if err != nil {
		m.t.Fatalf("websocket: %v", err)
	}
	c.SetReadLimit(2 << 20)
	tm := &term{t: m.t, c: c, cl: make(chan struct{})}
	go func() {
		defer close(tm.cl)
		for {
			_, msg, err := c.Read(context.Background())
			if err != nil {
				return
			}
			if mm, err := protocol.Decode(protocol.Type(msg[0]), msg[5:]); err == nil {
				if o, ok := mm.(protocol.Output); ok {
					tm.mu.Lock()
					tm.sb.Write(o.Data)
					tm.mu.Unlock()
				}
			}
		}
	}()
	return tm
}

func (tm *term) send(m protocol.Message) {
	f, _ := protocol.Encode(m)
	if err := tm.c.Write(context.Background(), websocket.MessageBinary, f); err != nil {
		tm.t.Fatalf("send: %v", err)
	}
}

func (tm *term) wait(sub string) {
	tm.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		tm.mu.Lock()
		s := tm.sb.String()
		tm.mu.Unlock()
		if strings.Contains(s, sub) {
			return
		}
		if time.Now().After(deadline) {
			tm.t.Fatalf("no %q in %q", sub, s)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// sse collects the event stream.
type sse struct {
	mu     sync.Mutex
	events []map[string]any
	cancel context.CancelFunc
}

func (m *machine) events() *sse {
	ctx, cancel := context.WithCancel(context.Background())
	s := &sse{cancel: cancel}
	req, _ := http.NewRequestWithContext(ctx, "GET", m.url+"/api/v1/events", nil)
	c := client()
	c.Timeout = 0
	resp, err := c.Do(req)
	if err != nil {
		m.t.Fatal(err)
	}
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var e map[string]any
				json.Unmarshal([]byte(d), &e)
				s.mu.Lock()
				s.events = append(s.events, e)
				s.mu.Unlock()
			}
		}
	}()
	m.t.Cleanup(cancel)
	return s
}

func (s *sse) waitState(t *testing.T, id, state string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, e := range s.events {
			d, _ := e["data"].(map[string]any)
			if e["type"] == "session.state" && d["id"] == id && d["state"] == state {
				s.mu.Unlock()
				return
			}
		}
		s.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no session.state %s for %s", state, id)
}

// fakePush records push requests.
type fakePush struct {
	mu  sync.Mutex
	got []string
}

func (f *fakePush) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.got = append(f.got, r.URL.Path+" urgency="+r.Header.Get("Urgency"))
	f.mu.Unlock()
	w.WriteHeader(201)
}

func (f *fakePush) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.got) }

func TestDaemonEndToEnd(t *testing.T) {
	fp := &fakePush{}
	ps := httptest.NewTLSServer(fp)
	defer ps.Close()
	m := newMachine(t, "mac.tailnet.ts.net", ps.Client(), access.Node{DNSName: "t490.tailnet.ts.net.", Login: "tagged-devices", Tags: []string{"tag:agentbox"}})

	var info api.MachineInfo
	if code := m.json("GET", "/api/v1/machine", nil, &info); code != 200 || info.Owner != owner || info.Port != m.port || !info.Agents[0].Installed || info.Agents[1].Installed {
		t.Fatalf("machine: %d %+v", code, info)
	}

	// Access: a foreign origin is refused, a tagged peer's origin is allowed with CORS.
	if resp, _ := m.do("POST", "/api/v1/sessions", api.SessionSpec{}, map[string]string{"Origin": "https://evil.example.com"}); resp.StatusCode != 403 {
		t.Fatalf("foreign origin: %d", resp.StatusCode)
	}
	resp, _ := m.do("GET", "/api/v1/machine", nil, map[string]string{"Origin": fmt.Sprintf("https://t490.tailnet.ts.net:%d", m.port)})
	if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") == "" {
		t.Fatalf("allowed origin: %d %v", resp.StatusCode, resp.Header)
	}
	m.fake.SetCaller("127.0.0.1", access.Caller{Login: "stranger@example.com"})
	if resp, _ := m.do("GET", "/api/v1/machine", nil, nil); resp.StatusCode != 403 {
		t.Fatalf("non-owner: %d", resp.StatusCode)
	}
	m.fake.SetCaller("127.0.0.1", access.Caller{Login: owner})

	// Push subscription for the notification checks.
	sub := testgen.RealSubscription(ps.URL + "/push/dev1")
	if code := m.json("PUT", "/api/v1/push/subscriptions/dev1", sub, nil); code != 204 {
		t.Fatalf("subscription: %d", code)
	}
	var sent map[string]int
	if m.json("POST", "/api/v1/push/test", nil, &sent); sent["sent"] != 1 || fp.count() != 1 {
		t.Fatalf("push test: %v, service got %d", sent, fp.count())
	}

	ev := m.events()
	s := m.startSession("claude")
	tm := m.attach(s.ID, 0)
	tm.wait("stub ready")
	tm.send(protocol.Input{Data: []byte("ping 1\r")})
	tm.wait("pong 1")
	tm.send(protocol.Input{Data: []byte("hook Notification\r")}) // while typing: no notification
	ev.waitState(t, s.ID, "waiting")
	tm.send(protocol.Input{Data: []byte("after 1500 hook Stop\r")})
	time.Sleep(200 * time.Millisecond)
	tm.c.Close(websocket.StatusNormalClosure, "")
	ev.waitState(t, s.ID, "done") // nobody attached: notified
	deadline := time.Now().Add(10 * time.Second)
	for fp.count() < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	fp.mu.Lock()
	got := append([]string(nil), fp.got...)
	fp.mu.Unlock()
	if len(got) != 2 || !strings.Contains(got[1], "urgency=normal") {
		t.Fatalf("pushes %v (want the test push and one for done)", got)
	}

	// Upload.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "../shot.png")
	fw.Write([]byte("png"))
	mw.Close()
	req, _ := http.NewRequest("POST", m.url+"/api/v1/sessions/"+s.ID+"/uploads", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	uresp, err := client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var up map[string]string
	json.NewDecoder(uresp.Body).Decode(&up)
	uresp.Body.Close()
	if uresp.StatusCode != 201 || up["path"] != filepath.Join(m.root, "uploads", s.ID, "shot.png") {
		t.Fatalf("upload: %d %v", uresp.StatusCode, up)
	}

	// Reattach from an offset shows only new output.
	var list []api.SessionSummary
	m.json("GET", "/api/v1/sessions", nil, &list)
	if len(list) != 1 || list[0].State != "done" {
		t.Fatalf("sessions %+v", list)
	}

	// Restart the daemon: the session is adopted and replays through the new daemon.
	m.stop()
	m.start()
	m.json("GET", "/api/v1/sessions", nil, &list)
	if len(list) != 1 || list[0].ID != s.ID {
		t.Fatalf("after restart: %+v", list)
	}
	tm2 := m.attach(s.ID, 0)
	tm2.wait("pong 1")
	tm2.c.Close(websocket.StatusNormalClosure, "")

	// Stop (Kill), then Close; the history gets the record.
	if resp, _ := m.do("DELETE", "/api/v1/sessions/"+s.ID, nil, nil); resp.StatusCode != 202 {
		t.Fatalf("stop: %d", resp.StatusCode)
	}
	ev2 := m.events()
	deadline = time.Now().Add(10 * time.Second)
	for {
		m.json("GET", "/api/v1/sessions", nil, &list)
		if len(list) == 1 && list[0].State == "exited" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not exited: %+v", list)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if resp, _ := m.do("DELETE", "/api/v1/sessions/"+s.ID, nil, nil); resp.StatusCode != 204 {
		t.Fatalf("close: %d", resp.StatusCode)
	}
	_ = ev2
	var hist []api.SessionRecord
	deadline = time.Now().Add(10 * time.Second)
	for {
		m.json("GET", "/api/v1/history?limit=5", nil, &hist)
		if len(hist) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("history %+v", hist)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hist[0].ID != s.ID || hist[0].FinalState != "exited" || hist[0].Reason != "stopped" {
		t.Fatalf("record %+v", hist[0])
	}

	// A session that ends while the daemon is down is imported at the next start.
	b := m.startSession("shell")
	m.stop()
	if out, err := m.cli("dev", "kill", "--close", b.ID).CombinedOutput(); err != nil {
		t.Fatalf("dev kill: %v %s", err, out)
	}
	deadline = time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(m.root, b.ID+".sock")); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("b did not end")
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.start()
	m.json("GET", "/api/v1/history", nil, &hist)
	if len(hist) != 2 || hist[0].ID != b.ID {
		t.Fatalf("history after restart: %+v", hist)
	}
}

func TestJoinCopiesKey(t *testing.T) {
	port := freePort(t)
	if l, err := net.Listen("tcp", net.JoinHostPort("::1", fmt.Sprint(port))); err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	} else {
		l.Close()
	}
	a := newMachineAt(t, "a.tailnet.ts.net", lo, port, nil)
	b := newMachineAt(t, "b.tailnet.ts.net", netip.MustParseAddr("::1"), port, nil)
	var ka, kb map[string]string
	a.json("GET", "/api/v1/push/key", nil, &ka)
	b.json("GET", "/api/v1/push/key", nil, &kb)
	if ka["publicKey"] == kb["publicKey"] {
		t.Fatal("keys already equal")
	}
	// b isn't one of a's machines yet: refused.
	if code := a.json("POST", "/api/v1/peers/join", map[string]string{"peer": b.url}, nil); code != 400 {
		t.Fatalf("join with a stranger: %d", code)
	}
	// From a page, the key endpoint is refused.
	if resp, _ := b.do("GET", "/api/v1/peers/key", nil, map[string]string{"Origin": b.url}); resp.StatusCode != 403 {
		t.Fatalf("key with Origin: %d", resp.StatusCode)
	}
	a.fake.AddNode(access.Node{DNSName: "b.tailnet.ts.net.", Login: owner})
	a.stop()
	a.start() // origins are refreshed at start (and every minute)
	if code := a.json("POST", "/api/v1/peers/join", map[string]string{"peer": b.url}, nil); code != 204 {
		t.Fatalf("join: %d", code)
	}
	a.json("GET", "/api/v1/push/key", nil, &ka)
	if ka["publicKey"] != kb["publicKey"] {
		t.Fatal("key not copied")
	}
}

func TestSessionLimit(t *testing.T) {
	m := newMachine(t, "lim.tailnet.ts.net", nil)
	for i := range api.MaxSessions {
		_ = i
		m.startSession("shell")
	}
	var e api.ErrorBody
	spec := api.SessionSpec{Agent: "shell", Folder: m.work, Shell: m.fakeShell()}
	if code := m.json("POST", "/api/v1/sessions", spec, &e); code != 429 || e.Error.Code != api.CodeTooManySessions {
		t.Fatalf("21st session: %d %+v", code, e)
	}
}

package notify_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/notify"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/store"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

// model is the rule list of design 1.8, written independently of Decide.
type model struct{ last map[string]string }

func (m *model) step(s api.SessionSummary) bool {
	notifyState := s.State == "waiting" || s.State == "done" || s.State == "failed"
	if !notifyState {
		delete(m.last, s.ID)
		return false
	}
	if m.last[s.ID] == s.State {
		return false
	}
	m.last[s.ID] = s.State
	if s.Agent == "shell" || s.Reason == "stopped" {
		return false
	}
	active := s.Clients > 0 && !s.LastInputAt.IsZero() && s.ChangedAt.Before(s.LastInputAt.Add(30*time.Second))
	return !active
}

// D5: for any sequence of changes and restarts, notifications are sent
// exactly when the rules say; restarts reload the handled states from disk.
func TestPropNotifyRules(t *testing.T) {
	base, _ := os.MkdirTemp("", "awnotify")
	defer os.RemoveAll(base)
	rapid.Check(t, func(t *rapid.T) {
		dir, _ := os.MkdirTemp(base, "n")
		st, _ := store.Open(dir)
		m := &model{last: map[string]string{}}
		handled, _ := st.Notified()
		for i, step := range testgen.NotifySteps().Draw(t, "steps") {
			if step.Restart {
				handled, _ = st.Notified()
				continue
			}
			send, changed := notify.Decide(handled, step.Change)
			if changed {
				st.PutNotified(handled)
			}
			if want := m.step(step.Change); send != want {
				t.Fatalf("step %d %+v: send %v, model %v", i, step.Change, send, want)
			}
		}
	})
}

// D6: the payload is valid JSON of at most 2 KiB with the expected fields;
// shortened names are valid UTF-8 and end in … exactly when cut.
func TestPropPayload(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		name := testgen.NotifyName().Draw(t, "name")
		s := testgen.SessionSummary().Draw(t, "s")
		s.Folder = testgen.NotifyFolder().Draw(t, "folder")
		s.State = rapid.SampledFrom([]string{"waiting", "done", "failed"}).Draw(t, "state")
		p := notify.Build(name, "t490.tailcbfa77.ts.net", s)
		b := p.Encode()
		if len(b) > notify.MaxPayload || !json.Valid(b) {
			t.Fatalf("payload of %d bytes (valid %v)", len(b), json.Valid(b))
		}
		var back notify.Payload
		json.Unmarshal(b, &back)
		if back != p {
			t.Fatalf("decoded %+v, built %+v", back, p)
		}
		for _, part := range strings.SplitN(p.Title, " · ", 2) {
			if !utf8.ValidString(part) || len(part) > 64 {
				t.Fatalf("title part %q", part)
			}
		}
		short := notify.Shorten(name, 64)
		valid := strings.ToValidUTF8(name, "\uFFFD")
		if len(valid) <= 64 {
			if short != valid {
				t.Fatalf("Shorten(%q) = %q, want it unchanged", name, short)
			}
		} else if !strings.HasSuffix(short, "…") || len(short) > 64 || !utf8.ValidString(short) || !strings.HasPrefix(valid, strings.TrimSuffix(short, "…")) {
			t.Fatalf("Shorten(%q) = %q, want a prefix plus …", name, short)
		}
		agent := notify.AgentName(s.Agent)
		if !strings.HasPrefix(p.Body, agent+" ") || strings.Contains(p.Body, s.Folder) && s.Folder != "/" {
			t.Fatalf("body %q", p.Body)
		}
	})
}

func TestBodies(t *testing.T) {
	code := 3
	cases := map[string]string{
		notify.Body("claude", "waiting", nil, ""):      "Claude is waiting for input",
		notify.Body("codex", "done", nil, ""):          "Codex finished",
		notify.Body("claude", "failed", &code, ""):     "Claude stopped with an error (code 3)",
		notify.Body("codex", "failed", nil, "SIGKILL"): "Codex stopped with an error (SIGKILL)",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	p := notify.Build("T490", "t490.tailcbfa77.ts.net", api.SessionSummary{ID: "abcde23456", Agent: "claude", Folder: "/home/agent/the-colony/", State: "waiting"})
	if p.Title != "T490 · the-colony" || p.Tag != "abcde23456" || p.URL != "/?machine=t490.tailcbfa77.ts.net&session=abcde23456" {
		t.Fatalf("%+v", p)
	}
}

// fakePush is a push service that records requests and answers with a status.
type fakePush struct {
	mu     sync.Mutex
	status int
	got    []http.Header
}

func (f *fakePush) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, r.Header.Clone())
	w.WriteHeader(f.status)
}

func newNotifier(t *testing.T, client *http.Client) (*notify.Notifier, *store.Store) {
	st, _ := store.Open(t.TempDir())
	n, err := notify.New(notify.Options{Store: st, Machine: func() (string, string) { return "T490", "t490.tailcbfa77.ts.net" },
		Subscriber: "mailto:" + testgen.Owner, Send: notify.WebPushSender(client), Retries: []time.Duration{10 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	return n, st
}

// A real webpush-go send against a fake push service: VAPID header, TTL,
// urgency, and removal of a subscription the service says is gone.
func TestSendToFakePushService(t *testing.T) {
	fp := &fakePush{status: http.StatusCreated}
	srv := httptest.NewTLSServer(fp)
	defer srv.Close()
	n, st := newNotifier(t, srv.Client())
	sub := testgen.RealSubscription(srv.URL + "/push/abc")
	if err := n.PutSubscription(sub); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)
	n.OnChange(api.SessionSummary{ID: "abcde23456", Agent: "claude", Folder: "/x", State: "waiting", ChangedAt: time.Now()})
	deadline := time.Now().Add(5 * time.Second)
	for {
		fp.mu.Lock()
		got := len(fp.got)
		fp.mu.Unlock()
		if got == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no push request")
		}
		time.Sleep(10 * time.Millisecond)
	}
	h := fp.got[0]
	if !strings.HasPrefix(h.Get("Authorization"), "vapid t=") || h.Get("TTL") != "3600" || h.Get("Urgency") != "high" || h.Get("Content-Encoding") != "aes128gcm" {
		t.Fatalf("headers %v", h)
	}
	fp.mu.Lock()
	fp.status = http.StatusGone
	fp.mu.Unlock()
	if sent := n.Test(context.Background()); sent != 0 {
		t.Fatalf("sent %d", sent)
	}
	if subs, _ := st.Subscriptions(); len(subs) != 0 {
		t.Fatalf("gone subscription kept: %v", subs)
	}
}

func TestJoinCopiesKeyAndClearsSubscriptions(t *testing.T) {
	peerKeys := testgen.RealKeys()
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/peers/key" || r.Header.Get("Origin") != "" {
			http.Error(w, "no", 403)
			return
		}
		json.NewEncoder(w).Encode(peerKeys)
	}))
	defer peer.Close()
	n, st := newNotifier(t, peer.Client())
	n.PutSubscription(testgen.RealSubscription("https://web.push.apple.com/x"))
	if err := n.JoinFrom(context.Background(), peer.URL, peer.Client()); err != nil {
		t.Fatal(err)
	}
	if n.PublicKey() != peerKeys.PublicKey {
		t.Fatal("key not copied")
	}
	if subs, _ := st.Subscriptions(); len(subs) != 0 {
		t.Fatal("subscriptions not cleared")
	}
	n.PutSubscription(testgen.RealSubscription("https://web.push.apple.com/y"))
	n.JoinFrom(context.Background(), peer.URL, peer.Client()) // same key again: nothing changes (D21)
	if subs, _ := st.Subscriptions(); len(subs) != 1 {
		t.Fatal("a join with the same key cleared subscriptions")
	}
}

// Package notify is the Notifier (C9): when to notify, what the
// notification says, the shared VAPID key, subscriptions and sending
// (design 1.8).
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/SherClockHolmes/webpush-go"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/store"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// ActiveWindow: a change within this long after your last input, while a
// device is attached, is not notified (Q4 = B).
const ActiveWindow = 30 * time.Second

// MaxPayload is the largest notification payload.
const MaxPayload = 2 << 10

// maxLabel is how long the machine and folder names may be in a notification.
const maxLabel = 64

// IsNotifyState reports whether a state can be notified.
func IsNotifyState(s string) bool { return s == "waiting" || s == "done" || s == "failed" }

// Decide applies the rules of design 1.8 to one session change. handled maps
// a session to the last notify-state that was handled (sent or deliberately
// skipped); Decide updates it. It reports whether to send, and whether
// handled changed.
func Decide(handled map[string]string, s api.SessionSummary) (send, changed bool) {
	if !IsNotifyState(s.State) {
		if _, ok := handled[s.ID]; ok {
			delete(handled, s.ID)
			return false, true
		}
		return false, false
	}
	if handled[s.ID] == s.State {
		return false, false // already handled this state
	}
	handled[s.ID] = s.State
	switch {
	case s.Agent == session.AgentShell: // shells never notify (session-host Q1 = A)
		return false, true
	case s.Reason == "stopped":
		return false, true
	case s.Clients >= 1 && !s.LastInputAt.IsZero() && s.ChangedAt.Sub(s.LastInputAt) < ActiveWindow:
		return false, true
	}
	return true, true
}

// Payload is the JSON sent to the service worker.
type Payload struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	Machine   string `json:"machine"`
	SessionID string `json:"sessionId"`
	State     string `json:"state"`
	URL       string `json:"url"`
	Tag       string `json:"tag"`
}

// Shorten cuts s to at most n bytes on a UTF-8 boundary, adding "…" when cut.
func Shorten(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= n {
		return s
	}
	cut := n - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

var agentNames = map[string]string{session.AgentClaude: "Claude", session.AgentCodex: "Codex", session.AgentShell: "Shell"}

// AgentName returns the display name of an agent kind.
func AgentName(kind string) string {
	if n, ok := agentNames[kind]; ok {
		return n
	}
	return "The agent"
}

// Body returns the notification text for a state.
func Body(agent, state string, code *int, signal string) string {
	a := AgentName(agent)
	switch state {
	case "waiting":
		return a + " is waiting for input"
	case "done":
		return a + " finished"
	case "failed":
		switch {
		case signal != "":
			return a + " stopped with an error (" + signal + ")"
		case code != nil:
			return fmt.Sprintf("%s stopped with an error (code %d)", a, *code)
		}
		return a + " stopped with an error"
	}
	return a + " changed state"
}

// Build returns the payload for a session change on this machine.
func Build(machineName, machineDNS string, s api.SessionSummary) Payload {
	folder := path.Base(strings.TrimRight(s.Folder, "/"))
	if folder == "." || folder == "/" || folder == "" {
		folder = "/"
	}
	return Payload{
		Title:     Shorten(machineName, maxLabel) + " · " + Shorten(folder, maxLabel),
		Body:      Body(s.Agent, s.State, s.Code, s.Signal),
		Machine:   machineDNS,
		SessionID: s.ID,
		State:     s.State,
		URL:       "/?machine=" + machineDNS + "&session=" + s.ID,
		Tag:       s.ID,
	}
}

// Encode returns the payload JSON; it is always at most MaxPayload bytes
// because the names are shortened.
func (p Payload) Encode() []byte {
	b, _ := json.Marshal(p)
	return b
}

// Sender delivers one push message. It returns the push service's HTTP status.
type Sender func(ctx context.Context, payload []byte, sub api.Subscription, keys api.PushKeys, subscriber, urgency string) (int, error)

// WebPushSender sends with webpush-go (VAPID, aes128gcm).
func WebPushSender(client *http.Client) Sender {
	return func(ctx context.Context, payload []byte, sub api.Subscription, keys api.PushKeys, subscriber, urgency string) (int, error) {
		resp, err := webpush.SendNotificationWithContext(ctx, payload,
			&webpush.Subscription{Endpoint: sub.Endpoint, Keys: webpush.Keys{Auth: sub.Keys.Auth, P256dh: sub.Keys.P256dh}},
			&webpush.Options{HTTPClient: client, Subscriber: subscriber, VAPIDPublicKey: keys.PublicKey, VAPIDPrivateKey: keys.PrivateKey,
				TTL: 3600, Urgency: webpush.Urgency(urgency)})
		if err != nil {
			return 0, err
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return resp.StatusCode, nil
	}
}

// Options configure a Notifier.
type Options struct {
	Store      *store.Store
	Machine    func() (name, dnsName string)
	Subscriber string // "mailto:<owner>" for the VAPID claim
	Send       Sender
	Log        *slog.Logger
	Retries    []time.Duration // default 2 s, 10 s
	Now        func() time.Time
}

// Notifier sends notifications. Create it with New and run Run.
type Notifier struct {
	o       Options
	mu      sync.Mutex
	keys    api.PushKeys
	handled map[string]string
	queue   chan job
}

type job struct {
	payload []byte
	urgency string
}

// New loads (or creates) the push keys and the handled states.
func New(o Options) (*Notifier, error) {
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Retries == nil {
		o.Retries = []time.Duration{2 * time.Second, 10 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	n := &Notifier{o: o, queue: make(chan job, 256)}
	keys, ok, err := o.Store.Keys()
	if err != nil {
		return nil, err
	}
	if !ok {
		priv, pub, err := webpush.GenerateVAPIDKeys()
		if err != nil {
			return nil, err
		}
		_, dns := o.Machine()
		keys = api.PushKeys{PublicKey: pub, PrivateKey: priv, CreatedAt: o.Now().UTC(), Source: dns}
		if err := o.Store.PutKeys(keys); err != nil {
			return nil, err
		}
	}
	n.keys = keys
	if n.handled, err = o.Store.Notified(); err != nil {
		return nil, err
	}
	return n, nil
}

// PublicKey returns the shared VAPID public key.
func (n *Notifier) PublicKey() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.keys.PublicKey
}

// Keys returns the key pair for a peer (the peer rule is checked by the server).
func (n *Notifier) Keys() api.PushKeys {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.keys
}

// OnChange handles a session change: decide, remember, queue.
func (n *Notifier) OnChange(s api.SessionSummary) {
	n.mu.Lock()
	send, changed := Decide(n.handled, s)
	var snapshot map[string]string
	if changed {
		snapshot = make(map[string]string, len(n.handled))
		for k, v := range n.handled {
			snapshot[k] = v
		}
	}
	n.mu.Unlock()
	if changed {
		if err := n.o.Store.PutNotified(snapshot); err != nil {
			n.o.Log.Error("store notified", "err", err)
		}
	}
	if !send {
		return
	}
	name, dns := n.o.Machine()
	urgency := "normal"
	if s.State == "waiting" {
		urgency = "high"
	}
	select {
	case n.queue <- job{payload: Build(name, dns, s).Encode(), urgency: urgency}:
	default:
		n.o.Log.Warn("notification queue full; dropped", "session", s.ID)
	}
}

// Forget drops a session that has ended and been recorded.
func (n *Notifier) Forget(id string) {
	n.mu.Lock()
	_, ok := n.handled[id]
	delete(n.handled, id)
	snapshot := make(map[string]string, len(n.handled))
	for k, v := range n.handled {
		snapshot[k] = v
	}
	n.mu.Unlock()
	if ok {
		n.o.Store.PutNotified(snapshot)
	}
}

// Run sends queued notifications until ctx ends.
func (n *Notifier) Run(ctx context.Context) {
	for {
		select {
		case j := <-n.queue:
			n.sendAll(ctx, j)
		case <-ctx.Done():
			return
		}
	}
}

// sendAll sends to every subscription and returns how many succeeded.
func (n *Notifier) sendAll(ctx context.Context, j job) int {
	subs, err := n.o.Store.Subscriptions()
	if err != nil {
		n.o.Log.Error("load subscriptions", "err", err)
		return 0
	}
	keys := n.Keys()
	ok := 0
	for _, sub := range subs {
		if n.sendOne(ctx, j, sub, keys) {
			ok++
		}
	}
	return ok
}

func (n *Notifier) sendOne(ctx context.Context, j job, sub api.Subscription, keys api.PushKeys) bool {
	for attempt := 0; ; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		status, err := n.o.Send(cctx, j.payload, sub, keys, n.o.Subscriber, j.urgency)
		cancel()
		switch {
		case err == nil && status >= 200 && status < 300:
			sub.LastOKAt = n.o.Now().UTC()
			n.o.Store.PutSubscription(sub)
			return true
		case err == nil && (status == http.StatusNotFound || status == http.StatusGone):
			n.o.Log.Info("push subscription gone; removed", "device", sub.DeviceID, "status", status)
			n.o.Store.DeleteSubscription(sub.DeviceID)
			return false
		}
		if attempt >= len(n.o.Retries) {
			n.o.Log.Warn("push failed", "device", sub.DeviceID, "status", status, "err", err)
			return false
		}
		select {
		case <-time.After(n.o.Retries[attempt]):
		case <-ctx.Done():
			return false
		}
	}
}

// Test sends a test notification to every subscription now.
func (n *Notifier) Test(ctx context.Context) int {
	name, dns := n.o.Machine()
	p := Payload{Title: Shorten(name, maxLabel), Body: "Test notification", Machine: dns, State: "test", URL: "/", Tag: "test"}
	return n.sendAll(ctx, job{payload: p.Encode(), urgency: "normal"})
}

// PutSubscription stores a device's subscription.
func (n *Notifier) PutSubscription(sub api.Subscription) error {
	if !strings.HasPrefix(sub.Endpoint, "https://") || sub.Keys.P256dh == "" || sub.Keys.Auth == "" || sub.DeviceID == "" {
		return api.Errorf(400, api.CodeBadRequest, "subscription needs an https endpoint and keys")
	}
	if sub.CreatedAt.IsZero() {
		sub.CreatedAt = n.o.Now().UTC()
	}
	return n.o.Store.PutSubscription(sub)
}

// DeleteSubscription removes a device's subscription.
func (n *Notifier) DeleteSubscription(deviceID string) error {
	return n.o.Store.DeleteSubscription(deviceID)
}

// JoinFrom copies the shared key from another daemon. If the key changes,
// this machine's subscriptions are cleared, because they were made with the
// old key; the web UI registers again after the join.
func (n *Notifier) JoinFrom(ctx context.Context, peer string, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(peer, "/")+"/api/v1/peers/key", nil)
	if err != nil {
		return api.Errorf(400, api.CodeBadRequest, "peer: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return api.Errorf(502, api.CodePeerUnreachable, "%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return api.Errorf(502, api.CodePeerUnreachable, "peer answered %s", resp.Status)
	}
	var k api.PushKeys
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&k); err != nil || k.PublicKey == "" || k.PrivateKey == "" {
		return api.Errorf(502, api.CodePeerUnreachable, "peer sent no key")
	}
	return n.adopt(k)
}

func (n *Notifier) adopt(k api.PushKeys) error {
	n.mu.Lock()
	same := n.keys.PublicKey == k.PublicKey && n.keys.PrivateKey == k.PrivateKey
	n.mu.Unlock()
	if same {
		return nil
	}
	if err := n.o.Store.PutKeys(k); err != nil {
		return err
	}
	if err := n.o.Store.ClearSubscriptions(); err != nil {
		return err
	}
	n.mu.Lock()
	n.keys = k
	n.mu.Unlock()
	return nil
}

// ErrNoKey is returned when the store has no key (should not happen after New).
var ErrNoKey = errors.New("no push key")

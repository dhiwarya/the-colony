package testgen

import (
	"crypto/ecdh"
	"crypto/rand"
	"strings"
	"time"

	"github.com/SherClockHolmes/webpush-go"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"pgregory.net/rapid"
)

// NotifyStep is one session change or a daemon restart.
type NotifyStep struct {
	Restart bool
	Change  api.SessionSummary
}

// NotifySteps returns sequences of changes over 1 to 3 sessions, with
// clients 0 to 3, input times around the 30-second edge, the reason
// "stopped", shells, and restarts.
func NotifySteps() *rapid.Generator[[]NotifyStep] {
	return rapid.Custom(func(t *rapid.T) []NotifyStep {
		ids := []string{"aaaaaaaaaa", "bbbbbbbbbb", "cccccccccc"}[:rapid.IntRange(1, 3).Draw(t, "sessions")]
		agents := map[string]string{}
		for _, id := range ids {
			agents[id] = rapid.SampledFrom([]string{"claude", "codex", "shell"}).Draw(t, "agent")
		}
		now := Clock()
		var out []NotifyStep
		for range rapid.IntRange(1, 30).Draw(t, "n") {
			if rapid.IntRange(0, 7).Draw(t, "restart") == 0 {
				out = append(out, NotifyStep{Restart: true})
				continue
			}
			now = now.Add(time.Duration(rapid.IntRange(0, 120).Draw(t, "gap")) * time.Second)
			id := rapid.SampledFrom(ids).Draw(t, "id")
			s := api.SessionSummary{ID: id, Agent: agents[id], ChangedAt: now,
				State:   rapid.SampledFrom([]string{"running", "waiting", "done", "failed", "waiting", "done"}).Draw(t, "state"),
				Reason:  rapid.SampledFrom([]string{"idle", "hook:stop", "osc", "stopped", "exit"}).Draw(t, "reason"),
				Clients: rapid.IntRange(0, 3).Draw(t, "clients")}
			if rapid.Bool().Draw(t, "typed") {
				ago := rapid.SampledFrom([]time.Duration{0, 29900 * time.Millisecond, 30 * time.Second, 30100 * time.Millisecond, 5 * time.Minute}).Draw(t, "ago")
				s.LastInputAt = now.Add(-ago)
			}
			out = append(out, NotifyStep{Change: s})
		}
		return out
	})
}

// NotifyName returns machine names: empty, 64 and 65 bytes, 1 KiB, non-ASCII, emoji.
func NotifyName() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"", "T490", strings.Repeat("m", 64), strings.Repeat("m", 65), strings.Repeat("é", 33), strings.Repeat("👩‍💻", 20), strings.Repeat("x", 1024), "bad\xffname", "ends…"}),
		Name(),
	)
}

// NotifyFolder returns folders ending in "/", the root, long base names.
func NotifyFolder() *rapid.Generator[string] {
	return rapid.OneOf(rapid.SampledFrom([]string{"/", "/home/agent/the-colony/", "/x/" + strings.Repeat("長", 40), "/a/b c/d"}), AbsPath())
}

// RealKeys returns a VAPID key pair from webpush-go.
func RealKeys() api.PushKeys {
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		panic(err)
	}
	return api.PushKeys{PublicKey: pub, PrivateKey: priv, CreatedAt: time.Now().UTC(), Source: "peer"}
}

// RealSubscription returns a subscription with valid browser keys, so
// webpush-go can encrypt to it.
func RealSubscription(endpoint string) api.Subscription {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	auth := make([]byte, 16)
	rand.Read(auth)
	return api.Subscription{DeviceID: "dev-" + b64(auth[:6]), Endpoint: endpoint, Keys: api.SubscriptionKeys{P256dh: b64(k.PublicKey().Bytes()), Auth: b64(auth)}}
}

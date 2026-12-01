// Package events is the daemon's event hub (C8): a ring of recent events
// with boot-scoped IDs, fan-out to subscribers, and a Server-Sent Events
// writer (design 1.6).
package events

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// Event types.
const (
	SessionCreated = "session.created"
	SessionState   = "session.state"
	SessionEnded   = "session.ended"
	MachineStatus  = "machine.status"
	Reset          = "reset"
)

// DefaultRing is the number of events kept for replay.
const DefaultRing = 256

// Event is one published event.
type Event struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	At   time.Time       `json:"at"`
	Data json.RawMessage `json:"data"`
}

// NewBoot returns a boot ID: 8 characters of the session-ID alphabet.
func NewBoot() string {
	var b [8]byte
	rand.Read(b[:])
	id := session.IDFromBits(uint64(b[0])<<42 | uint64(b[1])<<34 | uint64(b[2])<<26 | uint64(b[3])<<18 | uint64(b[4])<<10 | uint64(b[5])<<2 | uint64(b[6])>>6)
	return id[:8]
}

// FormatID formats an event ID.
func FormatID(boot string, n uint64) string { return boot + "-" + strconv.FormatUint(n, 10) }

// ParseID parses an event ID. ok is false for anything that isn't
// "<8 alphabet characters>-<decimal number>".
func ParseID(s string) (boot string, n uint64, ok bool) {
	b, num, found := strings.Cut(s, "-")
	if !found || len(b) != 8 || strings.Trim(b, "abcdefghijklmnopqrstuvwxyz234567") != "" {
		return "", 0, false
	}
	if num == "" || strings.Trim(num, "0123456789") != "" || (len(num) > 1 && num[0] == '0') {
		return "", 0, false
	}
	n, err := strconv.ParseUint(num, 10, 64)
	if err != nil {
		return "", 0, false
	}
	return b, n, true
}

// Hub publishes events to subscribers and keeps the last ones for replay.
type Hub struct {
	boot string
	size int
	now  func() time.Time

	mu   sync.Mutex
	next uint64 // number of the next event (first is 1)
	ring []Event
	subs map[chan Event]struct{}
}

// New returns a hub with a new boot ID.
func New(size int) *Hub {
	if size <= 0 {
		size = DefaultRing
	}
	return &Hub{boot: NewBoot(), size: size, now: time.Now, next: 1, subs: map[chan Event]struct{}{}}
}

// SetClock replaces the clock (tests).
func (h *Hub) SetClock(now func() time.Time) { h.now = now }

// Boot returns this hub's boot ID.
func (h *Hub) Boot() string { return h.boot }

// Publish adds an event and sends it to every subscriber. A subscriber whose
// queue is full is dropped; it reconnects and replays.
func (h *Hub) Publish(typ string, data any) Event {
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte("null")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := Event{ID: FormatID(h.boot, h.next), Type: typ, At: h.now().UTC(), Data: raw}
	h.next++
	h.ring = append(h.ring, e)
	if len(h.ring) > h.size {
		h.ring = h.ring[len(h.ring)-h.size:]
	}
	for c := range h.subs {
		select {
		case c <- e:
		default:
			delete(h.subs, c)
			close(c)
		}
	}
	return e
}

// Since returns the events after lastID, or reset=true if they can't be
// replayed (another boot, unparseable, too old, or in the future).
func (h *Hub) Since(lastID string) (events []Event, reset bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.since(lastID)
}

func (h *Hub) since(lastID string) ([]Event, bool) {
	if lastID == "" {
		return nil, false
	}
	boot, n, ok := ParseID(lastID)
	if !ok || boot != h.boot || n >= h.next {
		return nil, true
	}
	first := h.next - uint64(len(h.ring)) // number of ring[0]
	if n+1 < first {
		return nil, true
	}
	return append([]Event(nil), h.ring[n+1-first:]...), false
}

// Subscribe returns the replay for lastID and a channel of new events. The
// channel is closed if the subscriber falls behind or cancel is called.
func (h *Hub) Subscribe(lastID string) (replay []Event, reset bool, ch <-chan Event, cancel func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	replay, reset = h.since(lastID)
	c := make(chan Event, 64)
	h.subs[c] = struct{}{}
	return replay, reset, c, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := h.subs[c]; ok {
			delete(h.subs, c)
			close(c)
		}
	}
}

// KeepAlive is the interval of SSE comment lines.
var KeepAlive = 25 * time.Second

// ServeSSE streams events to w until the request ends or the subscriber is
// dropped.
func (h *Hub) ServeSSE(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	replay, reset, ch, cancel := h.Subscribe(r.Header.Get("Last-Event-ID"))
	defer cancel()
	if reset {
		writeEvent(w, Event{ID: FormatID(h.boot, 0), Type: Reset, At: h.now().UTC(), Data: json.RawMessage("{}")})
	}
	for _, e := range replay {
		writeEvent(w, e)
	}
	fl.Flush()
	tick := time.NewTicker(KeepAlive)
	defer tick.Stop()
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return
			}
			writeEvent(w, e)
			fl.Flush()
		case <-tick.C:
			fmt.Fprint(w, ": keep-alive\n\n")
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func writeEvent(w http.ResponseWriter, e Event) {
	body, _ := json.Marshal(e)
	fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", e.ID, e.Type, body)
}

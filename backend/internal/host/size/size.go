// Package size picks the terminal size of a session from its attached
// clients: the most recently used one wins (design 1.7).
package size

import (
	"sync"

	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// Size is a terminal size.
type Size struct{ Cols, Rows int }

type client struct {
	size       Size
	lastActive uint64 // sequence number of the last Input or Active; 0 = never
	attachedAt uint64
}

// Arbiter tracks attached clients. It is safe for concurrent use.
type Arbiter struct {
	mu      sync.Mutex
	seq     uint64
	clients map[string]*client
	current Size
}

// New returns an arbiter whose size starts at initial (clamped).
func New(initial Size) *Arbiter {
	return &Arbiter{clients: map[string]*client{}, current: clamp(initial)}
}

func clamp(s Size) Size {
	c, r := session.ClampSize(s.Cols, s.Rows)
	return Size{c, r}
}

// Current returns the PTY size.
func (a *Arbiter) Current() Size {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.current
}

// Clients returns the number of attached clients.
func (a *Arbiter) Clients() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.clients)
}

// Attach adds a client (or re-attaches one with the same ID).
func (a *Arbiter) Attach(id string, s Size) (Size, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	c := a.clients[id]
	if c == nil {
		c = &client{}
		a.clients[id] = c
	}
	c.size, c.attachedAt = clamp(s), a.seq
	return a.pick()
}

// Resize updates a client's size.
func (a *Arbiter) Resize(id string, s Size) (Size, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.clients[id]; c != nil {
		c.size = clamp(s)
	}
	return a.pick()
}

// Active marks a client as just used (Input or Active).
func (a *Arbiter) Active(id string) (Size, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	if c := a.clients[id]; c != nil {
		c.lastActive = a.seq
	}
	return a.pick()
}

// Detach removes a client.
func (a *Arbiter) Detach(id string) (Size, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.clients, id)
	return a.pick()
}

// pick applies the rule and reports whether the size changed.
func (a *Arbiter) pick() (Size, bool) {
	var best *client
	for _, c := range a.clients {
		if best == nil || c.lastActive > best.lastActive || (c.lastActive == best.lastActive && c.attachedAt > best.attachedAt) {
			best = c
		}
	}
	if best == nil || best.size == a.current {
		return a.current, false
	}
	a.current = best.size
	return a.current, true
}

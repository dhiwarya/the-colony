package size_test

import (
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/host/size"
	"github.com/dhiwarya/the-colony/backend/internal/session"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

// model is the rule in design 1.7, written as a list in event order.
type modelClient struct {
	id         string
	size       size.Size
	active     int // event index of last use, -1 = never
	attachedAt int
}

func modelClamp(s size.Size) size.Size {
	if s.Cols < session.MinCols {
		s.Cols = session.MinCols
	}
	if s.Cols > session.MaxCols {
		s.Cols = session.MaxCols
	}
	if s.Rows < session.MinRows {
		s.Rows = session.MinRows
	}
	if s.Rows > session.MaxRows {
		s.Rows = session.MaxRows
	}
	return s
}

// P8: after any sequence of attach, resize, active and detach, the PTY size
// is the size of the most recently used client (ties: last attached); stored
// sizes are clamped and in-range sizes are kept.
func TestPropArbiter(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		initial := size.Size{Cols: testgen.Size().Draw(t, "c0"), Rows: testgen.Size().Draw(t, "r0")}
		a := size.New(initial)
		want := modelClamp(initial)
		var clients []*modelClient
		step := 0
		find := func(id string) int {
			for i, c := range clients {
				if c.id == id {
					return i
				}
			}
			return -1
		}
		ids := []string{"a", "b", "c", "d"}
		t.Repeat(map[string]func(*rapid.T){
			"attach": func(t *rapid.T) {
				id := rapid.SampledFrom(ids).Draw(t, "id")
				s := size.Size{Cols: testgen.Size().Draw(t, "cols"), Rows: testgen.Size().Draw(t, "rows")}
				step++
				if i := find(id); i >= 0 {
					clients[i].size, clients[i].attachedAt = modelClamp(s), step
				} else {
					clients = append(clients, &modelClient{id: id, size: modelClamp(s), active: -1, attachedAt: step})
				}
				a.Attach(id, s)
			},
			"resize": func(t *rapid.T) {
				id := rapid.SampledFrom(ids).Draw(t, "id")
				s := size.Size{Cols: testgen.Size().Draw(t, "cols"), Rows: testgen.Size().Draw(t, "rows")}
				if i := find(id); i >= 0 {
					clients[i].size = modelClamp(s)
				}
				a.Resize(id, s)
			},
			"active": func(t *rapid.T) {
				id := rapid.SampledFrom(ids).Draw(t, "id")
				step++
				if i := find(id); i >= 0 {
					clients[i].active = step
				}
				a.Active(id)
			},
			"detach": func(t *rapid.T) {
				id := rapid.SampledFrom(ids).Draw(t, "id")
				if i := find(id); i >= 0 {
					clients = append(clients[:i], clients[i+1:]...)
				}
				a.Detach(id)
			},
			"": func(t *rapid.T) { // checked after every action
				var best *modelClient
				for _, c := range clients {
					if best == nil || c.active > best.active || (c.active == best.active && c.attachedAt > best.attachedAt) {
						best = c
					}
				}
				if best != nil {
					want = best.size
				}
				if got := a.Current(); got != want {
					t.Fatalf("size %v, model %v", got, want)
				}
				if a.Clients() != len(clients) {
					t.Fatalf("%d clients, model %d", a.Clients(), len(clients))
				}
				if got := a.Current(); got.Cols < session.MinCols || got.Cols > session.MaxCols || got.Rows < session.MinRows || got.Rows > session.MaxRows {
					t.Fatalf("size %v out of range", got)
				}
			},
		})
	})
}

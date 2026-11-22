package state_test

import (
	"slices"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/host/state"
	"pgregory.net/rapid"
)

type event struct {
	kind     string // output, osc, input, hook, tick, kill, exit
	enter    bool
	hook     string
	code     int
	signaled bool
}

// row is one line of the table in design 1.3.
type row struct {
	kinds []string // agent kinds the row applies to
	from  []string
	match func(m *model, e event) bool
	to    string
	turns int
}

var agents = []string{"claude", "codex"}
var all = []string{"claude", "codex", "shell"}
var live = []string{state.Starting, state.Running, state.Waiting, state.Done}

var table = []row{
	{agents, []string{state.Starting}, func(m *model, e event) bool { return e.kind == "output" && m.prompt }, state.Running, 0},
	{agents, []string{state.Starting}, func(m *model, e event) bool { return e.kind == "output" && !m.prompt }, state.Done, 0},
	{[]string{"shell"}, []string{state.Starting}, func(m *model, e event) bool { return e.kind == "output" }, state.Running, 0},
	{[]string{"claude"}, []string{state.Running}, func(m *model, e event) bool { return e.kind == "hook" && e.hook == state.HookNotification }, state.Waiting, 0},
	{agents, []string{state.Running}, func(m *model, e event) bool { return e.kind == "osc" }, state.Waiting, 0},
	{agents, []string{state.Running}, func(m *model, e event) bool {
		return e.kind == "tick" && m.now.Sub(m.lastActivity) >= 10*time.Second
	}, state.Waiting, 0},
	{agents, []string{state.Running, state.Waiting}, func(m *model, e event) bool {
		return e.kind == "hook" && (e.hook == state.HookStop || e.hook == state.HookTurnComplete)
	}, state.Done, 1},
	{[]string{"claude"}, []string{state.Waiting, state.Done}, func(m *model, e event) bool {
		return e.kind == "hook" && (e.hook == state.HookUserPromptSubmit || e.hook == state.HookPostToolUse)
	}, state.Running, 0},
	{[]string{"codex"}, []string{state.Waiting, state.Done}, func(m *model, e event) bool { return e.kind == "output" && m.sustained() }, state.Running, 0},
	{all, live, func(m *model, e event) bool { return e.kind == "exit" && (m.killed || (e.code == 0 && !e.signaled)) }, state.Exited, 0},
	{all, live, func(m *model, e event) bool { return e.kind == "exit" && !(m.killed || (e.code == 0 && !e.signaled)) }, state.Failed, 0},
}

type model struct {
	kind         string
	prompt       bool
	st           string
	turns        int
	killed       bool
	now          time.Time
	lastActivity time.Time
	armed        bool
	outputs      []time.Time // output times since arming
}

// sustained: the outputs since arming end in a run with no gap over 300 ms
// that lasts at least 1 s.
func (m *model) sustained() bool {
	if !m.armed || len(m.outputs) == 0 {
		return false
	}
	i := len(m.outputs) - 1
	for i > 0 && m.outputs[i].Sub(m.outputs[i-1]) <= 300*time.Millisecond {
		i--
	}
	return m.outputs[len(m.outputs)-1].Sub(m.outputs[i]) >= time.Second
}

func (m *model) apply(e event) (changed bool) {
	switch e.kind {
	case "output":
		if m.armed {
			m.outputs = append(m.outputs, m.now)
		}
	case "input":
		if m.kind == "codex" && (m.st == state.Waiting || (m.st == state.Done && e.enter)) {
			m.armed, m.outputs = true, nil
		}
	case "kill":
		m.killed = true
	}
	next := m.st
	for _, r := range table {
		if slices.Contains(r.kinds, m.kind) && slices.Contains(r.from, m.st) && r.match(m, e) {
			next = r.to
			m.turns += r.turns
			break
		}
	}
	if e.kind == "output" && m.st != state.Exited && m.st != state.Failed {
		m.lastActivity = m.now
	}
	if next != m.st {
		m.st = next
		m.armed, m.outputs = false, nil
		if next == state.Running {
			m.lastActivity = m.now
		}
		return true
	}
	return false
}

// genSteps returns events with the gap before each. Exit and Kill are rare so
// sequences run long; bursts give runs of output with chosen spacing.
type step struct {
	e   event
	gap time.Duration
}

func genSteps() *rapid.Generator[[]step] {
	one := func(e event) *rapid.Generator[[]step] {
		return rapid.Custom(func(t *rapid.T) []step { return []step{{e, genGap().Draw(t, "gap")}} })
	}
	hook := rapid.Custom(func(t *rapid.T) []step {
		h := rapid.SampledFrom([]string{state.HookUserPromptSubmit, state.HookPostToolUse, state.HookNotification, state.HookStop, state.HookTurnComplete, "SessionStart"}).Draw(t, "hook")
		return []step{{event{kind: "hook", hook: h}, genGap().Draw(t, "gap")}}
	})
	input := rapid.Custom(func(t *rapid.T) []step {
		return []step{{event{kind: "input", enter: rapid.Bool().Draw(t, "enter")}, genGap().Draw(t, "gap")}}
	})
	burst := rapid.Custom(func(t *rapid.T) []step {
		n := rapid.IntRange(1, 15).Draw(t, "n")
		g := rapid.SampledFrom([]time.Duration{50 * time.Millisecond, 250 * time.Millisecond, 300 * time.Millisecond, 301 * time.Millisecond}).Draw(t, "spacing")
		out := make([]step, n)
		for i := range out {
			out[i] = step{event{kind: "output"}, g}
		}
		return out
	})
	exit := rapid.Custom(func(t *rapid.T) []step {
		e := event{kind: "exit", code: rapid.SampledFrom([]int{0, 1, 127, 130}).Draw(t, "code"), signaled: rapid.Bool().Draw(t, "sig")}
		return []step{{e, genGap().Draw(t, "gap")}}
	})
	choice := rapid.Custom(func(t *rapid.T) []step {
		w := rapid.IntRange(0, 99).Draw(t, "w")
		switch {
		case w < 20:
			return one(event{kind: "output"}).Draw(t, "output")
		case w < 35:
			return burst.Draw(t, "burst")
		case w < 42:
			return one(event{kind: "osc"}).Draw(t, "osc")
		case w < 55:
			return input.Draw(t, "input")
		case w < 80:
			return hook.Draw(t, "hook")
		case w < 94:
			return one(event{kind: "tick"}).Draw(t, "tick")
		case w < 97:
			return one(event{kind: "kill"}).Draw(t, "kill")
		}
		return exit.Draw(t, "exit")
	})
	return rapid.Custom(func(t *rapid.T) []step {
		var out []step
		for _, s := range rapid.SliceOfN(choice, 1, 40).Draw(t, "steps") {
			out = append(out, s...)
		}
		return out
	})
}

func genGap() *rapid.Generator[time.Duration] {
	return rapid.OneOf(
		rapid.SampledFrom([]time.Duration{0, 100 * time.Millisecond, 299 * time.Millisecond, 300 * time.Millisecond, 301 * time.Millisecond,
			time.Second, 9900 * time.Millisecond, 10 * time.Second, 10100 * time.Millisecond}),
		rapid.Map(rapid.Int64Range(0, int64(12*time.Second)), func(n int64) time.Duration { return time.Duration(n) }),
	)
}

// P9: the tracker matches the table model after every event, plus the
// invariants listed in design 1.11.
func TestPropTracker(t *testing.T) {
	for _, kind := range all {
		t.Run(kind, func(t *testing.T) { checkTracker(t, kind) })
	}
}

func checkTracker(tt *testing.T, kind string) {
	rapid.Check(tt, func(t *rapid.T) {
		prompt := kind != "shell" && rapid.Bool().Draw(t, "prompt")
		tr := state.New(kind, prompt)
		now := time.Unix(1_800_000_000, 0)
		m := &model{kind: kind, prompt: prompt, st: state.Starting, now: now}
		steps := genSteps().Draw(t, "steps")
		prevTurns := 0
		for i, st := range steps {
			e := st.e
			now = now.Add(st.gap)
			m.now = now
			before := tr.State()
			var c *state.Change
			switch e.kind {
			case "output":
				c = tr.Output(now)
			case "osc":
				c = tr.Notify(now)
			case "input":
				c = tr.Input(now, e.enter)
			case "hook":
				c = tr.Hook(now, e.hook)
			case "tick":
				c = tr.Tick(now)
			case "kill":
				tr.Kill()
			case "exit":
				c = tr.Exit(now, e.code, e.signaled)
			}
			changed := m.apply(e)
			if tr.State() != m.st || tr.Turns() != m.turns {
				t.Fatalf("event %d %+v: tracker %s/%d, model %s/%d", i, e, tr.State(), tr.Turns(), m.st, m.turns)
			}
			if (c != nil) != changed {
				t.Fatalf("event %d %+v: change %+v, model changed %v", i, e, c, changed)
			}
			if c != nil && (c.Prev != before || c.State != tr.State() || !c.At.Equal(now)) {
				t.Fatalf("bad change %+v (before %s)", c, before)
			}
			if c != nil && c.Reason == "idle" && before != state.Running {
				t.Fatalf("idle from %s", before)
			}
			if kind == "shell" && (tr.State() == state.Waiting || tr.State() == state.Done) {
				t.Fatalf("shell reached %s", tr.State())
			}
			if (before == state.Exited || before == state.Failed) && tr.State() != before {
				t.Fatalf("left final state %s", before)
			}
			if tr.Turns() < prevTurns {
				t.Fatal("turns decreased")
			}
			prevTurns = tr.Turns()
		}
	})
}

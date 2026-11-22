// Package state tracks a session's state from hooks, output, input and the
// agent's exit (design 1.3). It has no goroutines or timers: the host feeds
// it events with the current time and calls Tick at NextDeadline.
package state

import (
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// States.
const (
	Starting = "starting"
	Running  = "running"
	Waiting  = "waiting"
	Done     = "done"
	Exited   = "exited"
	Failed   = "failed"
)

// Timing rules.
const (
	IdleAfter    = 10 * time.Second       // running agent with no output becomes waiting
	SustainedFor = time.Second            // Codex: output this long after input means running
	SustainedGap = 300 * time.Millisecond // longest pause inside sustained output
)

// Hook events.
const (
	HookUserPromptSubmit = "UserPromptSubmit"
	HookPostToolUse      = "PostToolUse"
	HookNotification     = "Notification"
	HookStop             = "Stop"
	HookTurnComplete     = "agent-turn-complete"
)

// Change is a state change to report.
type Change struct {
	State, Prev, Reason string
	At                  time.Time
	Turns               int
}

// Tracker is the state machine for one session. It is not safe for
// concurrent use; the host serializes calls.
type Tracker struct {
	kind      string
	hasPrompt bool
	state     string
	turns     int
	killed    bool

	lastActivity time.Time // last output, or when running began
	lastInput    time.Time

	armed      bool      // Codex: input seen, watching for sustained output
	burstStart time.Time // start of the current output burst
	lastOutput time.Time
}

// New returns a tracker for an agent kind (claude, codex or shell).
func New(kind string, hasPrompt bool) *Tracker {
	return &Tracker{kind: kind, hasPrompt: hasPrompt, state: Starting}
}

// State returns the current state.
func (t *Tracker) State() string { return t.state }

// Turns returns the number of finished agent turns.
func (t *Tracker) Turns() int { return t.turns }

// LastInput returns the time of the last input (zero if none).
func (t *Tracker) LastInput() time.Time { return t.lastInput }

// Final reports whether the state can no longer change.
func (t *Tracker) Final() bool { return t.state == Exited || t.state == Failed }

func (t *Tracker) agent() bool { return session.IsAgent(t.kind) }

func (t *Tracker) set(to, reason string, now time.Time) *Change {
	if to == t.state {
		return nil
	}
	c := &Change{State: to, Prev: t.state, Reason: reason, At: now}
	t.state = to
	t.armed = false
	if to == Running {
		t.lastActivity = now
	}
	c.Turns = t.turns
	return c
}

// Output records terminal output.
func (t *Tracker) Output(now time.Time) *Change {
	if t.Final() {
		return nil
	}
	gap := now.Sub(t.lastOutput)
	t.lastOutput = now
	t.lastActivity = now
	if t.state == Starting {
		if t.agent() && !t.hasPrompt {
			return t.set(Done, "ready", now)
		}
		return t.set(Running, "output", now)
	}
	if t.armed {
		if t.burstStart.IsZero() || gap > SustainedGap {
			t.burstStart = now
		}
		if now.Sub(t.burstStart) >= SustainedFor {
			return t.set(Running, "input", now)
		}
	}
	return nil
}

// Notify records a desktop-notification escape in the output.
func (t *Tracker) Notify(now time.Time) *Change {
	if t.agent() && t.state == Running {
		return t.set(Waiting, "osc", now)
	}
	return nil
}

// Input records input from a device. enter is true if it contains Enter.
func (t *Tracker) Input(now time.Time, enter bool) *Change {
	if t.Final() {
		return nil
	}
	t.lastInput = now
	if t.kind == session.AgentCodex && (t.state == Waiting || (t.state == Done && enter)) {
		t.armed = true
		t.burstStart = time.Time{}
	}
	return nil
}

// Hook records an event from the hook reporter.
func (t *Tracker) Hook(now time.Time, event string) *Change {
	if !t.agent() || t.Final() {
		return nil
	}
	switch event {
	case HookNotification:
		if t.kind == session.AgentClaude && t.state == Running {
			return t.set(Waiting, "hook:notification", now)
		}
	case HookStop, HookTurnComplete:
		if t.state == Running || t.state == Waiting {
			t.turns++
			return t.set(Done, "hook:"+hookReason(event), now)
		}
	case HookUserPromptSubmit, HookPostToolUse:
		if t.kind == session.AgentClaude && (t.state == Waiting || t.state == Done) {
			return t.set(Running, "hook:"+hookReason(event), now)
		}
	}
	return nil
}

func hookReason(e string) string {
	switch e {
	case HookStop:
		return "stop"
	case HookTurnComplete:
		return "turn-complete"
	case HookNotification:
		return "notification"
	case HookUserPromptSubmit:
		return "prompt"
	case HookPostToolUse:
		return "tool"
	}
	return e
}

// NextDeadline returns when Tick should be called next (zero: no timer).
func (t *Tracker) NextDeadline() time.Time {
	if t.agent() && t.state == Running {
		return t.lastActivity.Add(IdleAfter)
	}
	return time.Time{}
}

// Tick applies the idle rule.
func (t *Tracker) Tick(now time.Time) *Change {
	if t.agent() && t.state == Running && !now.Before(t.lastActivity.Add(IdleAfter)) {
		return t.set(Waiting, "idle", now)
	}
	return nil
}

// Kill records that a Kill was requested, so the exit counts as stopped.
func (t *Tracker) Kill() { t.killed = true }

// Exit records the agent's exit. signaled is true if a signal ended it.
func (t *Tracker) Exit(now time.Time, code int, signaled bool) *Change {
	if t.Final() {
		return nil
	}
	switch {
	case t.killed:
		return t.set(Exited, "stopped", now)
	case code == 0 && !signaled:
		return t.set(Exited, "exit", now)
	}
	return t.set(Failed, "exit", now)
}

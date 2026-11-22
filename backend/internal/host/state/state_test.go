package state_test

import (
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/host/state"
)

var t0 = time.Unix(1_800_000_000, 0)

func at(d time.Duration) time.Time { return t0.Add(d) }

func expect(t *testing.T, tr *state.Tracker, want string) {
	t.Helper()
	if tr.State() != want {
		t.Fatalf("state %s, want %s", tr.State(), want)
	}
}

func TestClaudeHookSequence(t *testing.T) {
	tr := state.New("claude", true)
	tr.Output(at(0))
	expect(t, tr, state.Running)
	tr.Hook(at(time.Second), state.HookNotification)
	expect(t, tr, state.Waiting)
	tr.Hook(at(2*time.Second), state.HookPostToolUse)
	expect(t, tr, state.Running)
	c := tr.Hook(at(3*time.Second), state.HookStop)
	expect(t, tr, state.Done)
	if c.Reason != "hook:stop" || c.Turns != 1 {
		t.Fatalf("change %+v", c)
	}
	if tr.Hook(at(70*time.Second), state.HookNotification) != nil {
		t.Fatal("the 60-second idle Notification must not change done")
	}
	tr.Hook(at(80*time.Second), state.HookUserPromptSubmit)
	expect(t, tr, state.Running)
}

func TestClaudeNoPromptIsReady(t *testing.T) {
	tr := state.New("claude", false)
	c := tr.Output(at(0))
	expect(t, tr, state.Done)
	if c.Reason != "ready" || tr.Turns() != 0 {
		t.Fatalf("change %+v", c)
	}
	// Typing in Claude's box redraws it; that alone never means running.
	tr.Input(at(time.Second), true)
	for i := range 20 {
		tr.Output(at(time.Second + time.Duration(i)*100*time.Millisecond))
	}
	expect(t, tr, state.Done)
}

func TestIdleRule(t *testing.T) {
	tr := state.New("codex", true)
	tr.Output(at(0))
	tr.Output(at(5 * time.Second))
	if d := tr.NextDeadline(); !d.Equal(at(15 * time.Second)) {
		t.Fatalf("deadline %v", d)
	}
	if tr.Tick(at(14*time.Second)) != nil {
		t.Fatal("idle too early")
	}
	c := tr.Tick(at(15 * time.Second))
	if c == nil || c.State != state.Waiting || c.Reason != "idle" {
		t.Fatalf("change %+v", c)
	}
	if !tr.NextDeadline().IsZero() {
		t.Fatal("no timer outside running")
	}
}

func TestCodexSustainedOutputAfterInput(t *testing.T) {
	tr := state.New("codex", true)
	tr.Output(at(0))
	tr.Hook(at(time.Second), state.HookTurnComplete)
	expect(t, tr, state.Done)
	tr.Input(at(2*time.Second), false) // no Enter: still done
	for i := range 15 {
		tr.Output(at(2*time.Second + time.Duration(i)*100*time.Millisecond))
	}
	expect(t, tr, state.Done)
	tr.Input(at(4*time.Second), true)
	for i := range 9 {
		tr.Output(at(4*time.Second + time.Duration(i)*100*time.Millisecond))
	}
	expect(t, tr, state.Done)                           // 0.8 s so far
	tr.Output(at(5*time.Second + 200*time.Millisecond)) // gap 400 ms restarts the burst
	tr.Output(at(5*time.Second + 400*time.Millisecond))
	expect(t, tr, state.Done)
	for i := 1; i <= 5; i++ {
		tr.Output(at(5*time.Second + 400*time.Millisecond + time.Duration(i)*200*time.Millisecond))
	}
	expect(t, tr, state.Running)
}

func TestOSCNotification(t *testing.T) {
	tr := state.New("codex", true)
	tr.Output(at(0))
	if c := tr.Notify(at(time.Second)); c == nil || c.Reason != "osc" {
		t.Fatalf("change %+v", c)
	}
	sh := state.New("shell", false)
	sh.Output(at(0))
	if sh.Notify(at(time.Second)) != nil || sh.Hook(at(time.Second), state.HookStop) != nil {
		t.Fatal("shells take no notifications or hooks")
	}
	if sh.Tick(at(time.Hour)) != nil {
		t.Fatal("shells have no idle rule")
	}
}

func TestExit(t *testing.T) {
	cases := []struct {
		kill     bool
		code     int
		signaled bool
		want     string
		reason   string
	}{
		{false, 0, false, state.Exited, "exit"},
		{false, 1, false, state.Failed, "exit"},
		{false, -1, true, state.Failed, "exit"},
		{true, -1, true, state.Exited, "stopped"},
		{true, 143, false, state.Exited, "stopped"},
	}
	for _, c := range cases {
		tr := state.New("shell", false)
		tr.Output(at(0))
		if c.kill {
			tr.Kill()
			tr.Kill() // repeats have no effect
		}
		ch := tr.Exit(at(time.Second), c.code, c.signaled)
		if ch == nil || ch.State != c.want || ch.Reason != c.reason {
			t.Errorf("%+v: change %+v", c, ch)
		}
		if tr.Exit(at(2*time.Second), 0, false) != nil || tr.Output(at(3*time.Second)) != nil {
			t.Errorf("%+v: changed after exit", c)
		}
	}
}

func TestEdgeCases(t *testing.T) {
	// Idle counts from entering running, not from the last output.
	tr := state.New("claude", false)
	tr.Output(at(0))
	tr.Hook(at(30*time.Second), state.HookUserPromptSubmit)
	if tr.Tick(at(31*time.Second)) != nil {
		t.Fatal("idle fired one second after the prompt")
	}
	if tr.Tick(at(40*time.Second)) == nil {
		t.Fatal("idle did not fire 10 s after the prompt")
	}
	// Waiting + Stop is done.
	if c := tr.Hook(at(41*time.Second), state.HookStop); c == nil || c.State != state.Done || c.Turns != 1 {
		t.Fatalf("waiting + Stop: %+v", c)
	}

	// Sustained output: exactly 1 s with 300 ms gaps counts; 0.9 s does not.
	cx := state.New("codex", true)
	cx.Output(at(0))
	cx.Notify(at(time.Millisecond))
	cx.Input(at(time.Second), false)
	for _, ms := range []int{1100, 1400, 1700, 2000} {
		cx.Output(at(time.Duration(ms) * time.Millisecond))
	}
	expect(t, cx, state.Waiting) // 0.9 s
	cx.Output(at(2100 * time.Millisecond))
	expect(t, cx, state.Running) // 1.0 s
}

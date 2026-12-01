package power_test

import (
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/power"
	"pgregory.net/rapid"
)

// fake records the system state that the commands would produce.
type fake struct {
	rule      bool
	caffeine  int // running caffeinate processes
	disabled  bool
	writes    int
	failWrite bool
}

func (f *fake) StartCaffeinate() (func(), error) {
	f.caffeine++
	done := false
	return func() {
		if !done {
			done = true
			f.caffeine--
		}
	}, nil
}
func (f *fake) SetDisableSleep(on bool) error {
	f.writes++
	f.disabled = on
	return nil
}
func (f *fake) AdminRule() bool { return f.rule }

// D11: after every step, caffeinate runs exactly while sessions > 0, and
// disablesleep is 1 exactly while the mode is on and sessions > 0. A restart
// (a new manager; the old one gone as if the daemon crashed) reconciles.
func TestPropPower(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		f := &fake{rule: rapid.Bool().Draw(t, "rule")}
		mode := false
		m := power.New(f, mode)
		sessions := 0
		check := func(step string) {
			if (f.caffeine > 0) != (sessions > 0) || f.caffeine > 1 {
				t.Fatalf("%s: caffeinate x%d with %d sessions", step, f.caffeine, sessions)
			}
			if f.disabled != (mode && sessions > 0) {
				t.Fatalf("%s: disablesleep=%v, mode %v, sessions %d", step, f.disabled, mode, sessions)
			}
		}
		check("start")
		for _, op := range rapid.SliceOfN(rapid.IntRange(0, 4), 1, 40).Draw(t, "ops") {
			switch op {
			case 0, 1:
				sessions = rapid.SampledFrom([]int{0, 1, 2, 5, sessions, sessions}).Draw(t, "n")
				m.SetSessions(sessions)
				check("sessions")
			case 2:
				on := rapid.Bool().Draw(t, "on")
				if err := m.SetMode(on); err == nil {
					mode = on
				} else if f.rule || !on {
					t.Fatalf("SetMode(%v) failed with the rule present: %v", on, err)
				}
				check("mode")
			case 3: // crash and restart: caffeinate dies with the daemon; disablesleep stays as it was
				f.caffeine = 0
				m = power.New(f, mode)
				sessions = 0 // the new daemon hasn't rediscovered the sessions yet
				check("restart")
			case 4:
				m.Close()
				f.caffeine = 0
				if f.disabled {
					t.Fatal("Close left disablesleep on")
				}
				m = power.New(f, mode)
				sessions = 0
				check("close")
			}
		}
	})
}

func TestUnsupported(t *testing.T) {
	m := power.Unsupported()
	m.SetSessions(3)
	if err := m.SetMode(true); err != power.ErrUnsupported {
		t.Fatalf("%v", err)
	}
	if st := m.Status(); st.Supported {
		t.Fatalf("%+v", st)
	}
}

func TestRuleMissing(t *testing.T) {
	f := &fake{}
	m := power.New(f, false)
	if err := m.SetMode(true); err != power.ErrAdminRuleMissing {
		t.Fatalf("%v", err)
	}
	m.SetSessions(1)
	if st := m.Status(); !st.IdleSleepHeld || st.LidClosedActive || st.LidClosedAvailable {
		t.Fatalf("%+v", st)
	}
}

func TestNoRedundantWrites(t *testing.T) {
	f := &fake{rule: true}
	m := power.New(f, true)
	w := f.writes
	m.SetSessions(1)
	m.SetSessions(2)
	m.SetSessions(3)
	if f.writes != w+1 {
		t.Fatalf("%d pmset writes for one change", f.writes-w)
	}
}

// Package power keeps the Mac awake while sessions run and applies
// lid-closed mode (C12, design 1.11). On Linux and Windows it does nothing.
package power

import (
	"errors"
	"sync"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
)

// Controls is what the power manager needs from the system. On macOS:
// caffeinate and `sudo -n pmset`. Tests use a fake.
type Controls interface {
	// StartCaffeinate holds an idle-sleep assertion until stop is called or
	// the daemon dies.
	StartCaffeinate() (stop func(), err error)
	// SetDisableSleep runs `pmset -a disablesleep 0|1` through the admin rule.
	SetDisableSleep(on bool) error
	// AdminRule reports whether the lid-closed admin rule is installed.
	AdminRule() bool
}

// ErrAdminRuleMissing is returned when lid-closed mode is switched on without the rule.
var ErrAdminRuleMissing = api.Errorf(409, api.CodeAdminRuleMissing, "lid-closed mode needs the admin rule: run `agent-workspace install --lid-closed-rule` at the Mac")

// ErrUnsupported is returned on systems without power control.
var ErrUnsupported = api.Errorf(409, api.CodeUnsupported, "this machine has no sleep control")

// Manager reconciles the desired power state. It is safe for concurrent use.
type Manager struct {
	c         Controls // nil: unsupported (Linux, Windows)
	mu        sync.Mutex
	sessions  int
	mode      bool
	stopCaff  func()
	disabled  bool // what disablesleep is set to, as far as we know
	reconcile bool // disablesleep must be written even if unchanged (start-up)
	lastErr   error
}

// New returns a manager. mode is the stored lid-closed setting. It
// reconciles at once: caffeinate off, disablesleep written (0 unless mode is
// on and sessions run, which they don't yet).
func New(c Controls, mode bool) *Manager {
	m := &Manager{c: c, mode: mode, reconcile: true}
	m.mu.Lock()
	m.apply()
	m.mu.Unlock()
	return m
}

// SetSessions sets the number of live sessions.
func (m *Manager) SetSessions(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions = max(n, 0)
	m.apply()
}

// SetMode switches lid-closed mode.
func (m *Manager) SetMode(on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.c == nil {
		return ErrUnsupported
	}
	if on && !m.c.AdminRule() {
		return ErrAdminRuleMissing
	}
	m.mode = on
	m.apply()
	return m.lastErr
}

// Mode returns the lid-closed setting.
func (m *Manager) Mode() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mode
}

// Close releases caffeinate and sets disablesleep 0 (daemon shutdown).
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.c == nil {
		return
	}
	if m.stopCaff != nil {
		m.stopCaff()
		m.stopCaff = nil
	}
	if m.disabled {
		if m.c.SetDisableSleep(false) == nil {
			m.disabled = false
		}
	}
}

// Status returns the current state.
func (m *Manager) Status() api.PowerStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.c == nil {
		return api.PowerStatus{}
	}
	return api.PowerStatus{Supported: true, IdleSleepHeld: m.stopCaff != nil, LidClosedAvailable: m.c.AdminRule(),
		LidClosedMode: m.mode, LidClosedActive: m.disabled}
}

// apply makes the system match the desired state. Called with mu held.
func (m *Manager) apply() {
	if m.c == nil {
		return
	}
	var errs []error
	wantCaff := m.sessions > 0
	switch {
	case wantCaff && m.stopCaff == nil:
		stop, err := m.c.StartCaffeinate()
		if err != nil {
			errs = append(errs, err)
		} else {
			m.stopCaff = stop
		}
	case !wantCaff && m.stopCaff != nil:
		m.stopCaff()
		m.stopCaff = nil
	}
	wantOff := m.mode && m.sessions > 0
	if wantOff != m.disabled || m.reconcile {
		if wantOff && !m.c.AdminRule() {
			errs = append(errs, ErrAdminRuleMissing)
		} else if err := m.c.SetDisableSleep(wantOff); err != nil {
			errs = append(errs, err)
		} else {
			m.disabled = wantOff
			m.reconcile = false
		}
	}
	m.lastErr = errors.Join(errs...)
}

// Unsupported returns a manager that does nothing.
func Unsupported() *Manager { return New(nil, false) }

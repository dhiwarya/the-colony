// Package api holds the daemon's HTTP API v1 types, the stored data types,
// error codes and input validation (design sections 1.2 and 1.4).
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// Version is the API version served under /api/v1.
const Version = 1

// Limits (design 1.4).
const (
	MaxBody      = 64 << 10
	MaxUpload    = 50 << 20
	MaxName      = 64
	DefaultLimit = 50
	MaxLimit     = 500
	MaxSessions  = 20
	MaxHistory   = 2000
	DefaultPort  = 8443
)

// Error codes.
const (
	CodeBadRequest       = "bad_request"
	CodeTooLarge         = "too_large"
	CodeForbidden        = "forbidden"
	CodeNotFound         = "not_found"
	CodeAgentMissing     = "agent_missing"
	CodeFolderNotFound   = "folder_not_found"
	CodeFolderPermission = "folder_permission"
	CodeFolderUnreadable = "folder_unreadable"
	CodeTooManySessions  = "too_many_sessions"
	CodeStartFailed      = "start_failed"
	CodeUnsupported      = "unsupported"
	CodeAdminRuleMissing = "admin_rule_missing"
	CodePeerUnreachable  = "peer_unreachable"
	CodeStoreFailed      = "store_failed"
	CodeInternal         = "internal"
)

// Error is an API error with its HTTP status.
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	Grant   string `json:"grant,omitempty"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// Errorf returns an *Error.
func Errorf(status int, code, format string, a ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, a...)}
}

// ErrorBody is the JSON body of an error response.
type ErrorBody struct {
	Error Error `json:"error"`
}

// AgentStatus describes one agent on the machine.
type AgentStatus struct {
	Kind         string `json:"kind"`
	Installed    bool   `json:"installed"`
	Path         string `json:"path,omitempty"`
	SignedIn     string `json:"signedIn"` // yes, no, unknown
	LoginCommand string `json:"loginCommand"`
}

// Sign-in values.
const (
	SignedInYes     = "yes"
	SignedInNo      = "no"
	SignedInUnknown = "unknown"
)

// Shell is a login shell on the machine.
type Shell struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	Default bool   `json:"default"`
}

// PowerStatus describes sleep control (macOS only).
type PowerStatus struct {
	Supported          bool `json:"supported"`
	IdleSleepHeld      bool `json:"idleSleepHeld"`
	LidClosedAvailable bool `json:"lidClosedAvailable"`
	LidClosedMode      bool `json:"lidClosedMode"`
	LidClosedActive    bool `json:"lidClosedActive"`
}

// MachineInfo is GET /api/v1/machine.
type MachineInfo struct {
	Name             string        `json:"name"`
	DNSName          string        `json:"dnsName"`
	OS               string        `json:"os"`
	Arch             string        `json:"arch"`
	Version          string        `json:"version"`
	APIVersions      []int         `json:"apiVersions"`
	ProtocolVersions []int         `json:"protocolVersions"`
	Port             int           `json:"port"`
	Owner            string        `json:"owner"`
	Agents           []AgentStatus `json:"agents"`
	Shells           []Shell       `json:"shells"`
	Power            PowerStatus   `json:"power"`
}

// SessionSpec is the body of POST /api/v1/sessions.
type SessionSpec struct {
	Agent     string `json:"agent"`
	Shell     string `json:"shell,omitempty"`
	Folder    string `json:"folder,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
	Cols      int    `json:"cols,omitempty"`
	Rows      int    `json:"rows,omitempty"`
}

// SessionSummary is one session in GET /api/v1/sessions and in events.
type SessionSummary struct {
	ID          string    `json:"id"`
	Agent       string    `json:"agent"`
	Folder      string    `json:"folder"`
	Owner       string    `json:"owner,omitempty"`
	State       string    `json:"state"`
	Prev        string    `json:"prev,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Turns       int       `json:"turns"`
	Clients     int       `json:"clients"`
	LastInputAt time.Time `json:"lastInputAt,omitzero"`
	StartedAt   time.Time `json:"startedAt"`
	ChangedAt   time.Time `json:"changedAt"`
	EndedAt     time.Time `json:"endedAt,omitzero"`
	Code        *int      `json:"code,omitempty"`
	Signal      string    `json:"signal,omitempty"`
}

// SessionRecord is one history entry; the same shape as the host's exit record.
type SessionRecord = session.ExitRecord

// Project is a registered folder.
type Project struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// Settings are this machine's daemon settings.
type Settings struct {
	Name          string   `json:"name"`
	Port          int      `json:"port"`
	Owner         string   `json:"owner"`
	TrustedTags   []string `json:"trustedTags"`
	LidClosedMode bool     `json:"lidClosedMode"`
}

// PushKeys is the shared VAPID key pair (base64url, unpadded).
type PushKeys struct {
	PublicKey  string    `json:"publicKey"`
	PrivateKey string    `json:"privateKey"`
	CreatedAt  time.Time `json:"createdAt"`
	Source     string    `json:"source"`
}

// SubscriptionKeys are the browser's push encryption keys.
type SubscriptionKeys struct {
	P256dh string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// Subscription is one device's Web Push subscription.
type Subscription struct {
	DeviceID  string           `json:"deviceId"`
	Endpoint  string           `json:"endpoint"`
	Keys      SubscriptionKeys `json:"keys"`
	CreatedAt time.Time        `json:"createdAt"`
	LastOKAt  time.Time        `json:"lastOkAt,omitzero"`
}

// Validation (design 1.4).

var numberRE = regexp.MustCompile(`^[+-]?[0-9]+$`)

// ParseLimit reads the history limit: missing means 50, below 1 means 1,
// above 500 means 500, anything that isn't a whole number is bad_request.
func ParseLimit(text string) (int, error) {
	if text == "" {
		return DefaultLimit, nil
	}
	if !numberRE.MatchString(text) {
		return 0, Errorf(400, CodeBadRequest, "limit %q is not a whole number", text)
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil { // out of range: the sign decides
		if strings.HasPrefix(text, "-") {
			return 1, nil
		}
		return MaxLimit, nil
	}
	return int(min(max(n, 1), MaxLimit)), nil
}

// ValidProjectID reports whether id is 10 characters of the session-ID alphabet.
func ValidProjectID(id string) bool { return session.ValidID(id) }

// CleanPath checks that p is absolute and returns it cleaned.
func CleanPath(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", Errorf(400, CodeBadRequest, "path %q is not absolute", p)
	}
	if !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
		return "", Errorf(400, CodeBadRequest, "path is not valid text")
	}
	return filepath.Clean(p), nil
}

// ValidName reports whether s is 1 to 64 bytes of UTF-8 without control characters.
func ValidName(s string) bool {
	if len(s) == 0 || len(s) > MaxName || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// DecodeBody reads a JSON body of at most MaxBody bytes. Unknown fields are
// allowed, so a newer web app can talk to an older daemon.
func DecodeBody(r io.Reader, v any) error {
	b, err := io.ReadAll(io.LimitReader(r, MaxBody+1))
	if err != nil {
		return Errorf(400, CodeBadRequest, "read body: %v", err)
	}
	if len(b) > MaxBody {
		return Errorf(413, CodeTooLarge, "body over %d bytes", MaxBody)
	}
	if err := json.Unmarshal(b, v); err != nil {
		return Errorf(400, CodeBadRequest, "body: %v", err)
	}
	return nil
}

// AsError converts any error to an *Error (500 internal if it isn't one).
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		if e.Status == 0 {
			e.Status = 500
		}
		return e
	}
	return &Error{Status: 500, Code: CodeInternal, Message: err.Error()}
}

// ValidateSpec checks a SessionSpec. Folder and project are resolved by the
// caller; here only the shape is checked. Sizes of 0 become 120x40; others
// are clamped.
func ValidateSpec(s *SessionSpec) error {
	switch s.Agent {
	case session.AgentClaude, session.AgentCodex, session.AgentShell:
	default:
		return Errorf(400, CodeBadRequest, "unknown agent %q", s.Agent)
	}
	if (s.Folder == "") == (s.ProjectID == "") {
		return Errorf(400, CodeBadRequest, "give exactly one of folder and projectId")
	}
	if s.Folder != "" {
		p, err := CleanPath(s.Folder)
		if err != nil {
			return err
		}
		s.Folder = p
	}
	if s.ProjectID != "" && !ValidProjectID(s.ProjectID) {
		return Errorf(400, CodeBadRequest, "bad project id")
	}
	if s.Shell != "" && !filepath.IsAbs(s.Shell) {
		return Errorf(400, CodeBadRequest, "shell must be an absolute path")
	}
	if s.Agent == session.AgentShell && s.Prompt != "" {
		return Errorf(400, CodeBadRequest, "a shell session takes no prompt")
	}
	if !utf8.ValidString(s.Prompt) || strings.ContainsRune(s.Prompt, 0) || len(s.Prompt) > 32<<10 {
		return Errorf(400, CodeBadRequest, "prompt must be UTF-8 text of at most 32 KiB")
	}
	if s.Cols == 0 && s.Rows == 0 {
		s.Cols, s.Rows = 120, 40
	}
	s.Cols, s.Rows = session.ClampSize(s.Cols, s.Rows)
	return nil
}

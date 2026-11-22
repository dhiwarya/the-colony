// Package session holds the types shared by the session host and the
// daemon: session IDs, the launch spec and the exit record.
package session

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// IDLen is the length of a session ID.
const IDLen = 10

const idAlphabet = "abcdefghijklmnopqrstuvwxyz234567"

// IDFromBits encodes the low 50 bits of b as a session ID.
func IDFromBits(b uint64) string {
	var s [IDLen]byte
	for i := IDLen - 1; i >= 0; i-- {
		s[i] = idAlphabet[b&31]
		b >>= 5
	}
	return string(s[:])
}

// BitsFromID decodes a session ID.
func BitsFromID(id string) (uint64, error) {
	if len(id) != IDLen {
		return 0, fmt.Errorf("session id %q: want %d characters", id, IDLen)
	}
	var b uint64
	for i := 0; i < IDLen; i++ {
		k := strings.IndexByte(idAlphabet, id[i])
		if k < 0 {
			return 0, fmt.Errorf("session id %q: bad character %q", id, id[i])
		}
		b = b<<5 | uint64(k)
	}
	return b, nil
}

// ValidID reports whether id is a well-formed session ID.
func ValidID(id string) bool { _, err := BitsFromID(id); return err == nil }

// NewID returns a random session ID.
func NewID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return IDFromBits(binary.BigEndian.Uint64(b[:]) & (1<<50 - 1))
}

// Agent kinds.
const (
	AgentClaude = "claude"
	AgentCodex  = "codex"
	AgentShell  = "shell"
)

// IsAgent reports whether kind is an AI agent (not a plain shell).
func IsAgent(kind string) bool { return kind == AgentClaude || kind == AgentCodex }

// Terminal size limits (design 1.7).
const (
	MinCols, MaxCols = 2, 1000
	MinRows, MaxRows = 2, 500
)

// ClampSize limits a terminal size to the supported range.
func ClampSize(cols, rows int) (int, int) {
	return min(max(cols, MinCols), MaxCols), min(max(rows, MinRows), MaxRows)
}

// LaunchSpec is what the starter tells `agent-workspace host` on stdin.
type LaunchSpec struct {
	ID            string   `json:"id"`
	Agent         string   `json:"agent"`
	Shell         string   `json:"shell,omitempty"`
	Folder        string   `json:"folder"`
	InitialPrompt string   `json:"initialPrompt,omitempty"`
	ExtraDirs     []string `json:"extraDirs,omitempty"`
	Owner         string   `json:"owner,omitempty"`
	Cols          int      `json:"cols"`
	Rows          int      `json:"rows"`
	Binary        string   `json:"binary"`
}

// Validate checks a launch spec. It does not touch the file system.
func (s LaunchSpec) Validate() error {
	var errs []error
	if !ValidID(s.ID) {
		errs = append(errs, fmt.Errorf("bad id %q", s.ID))
	}
	switch s.Agent {
	case AgentClaude, AgentCodex, AgentShell:
	default:
		errs = append(errs, fmt.Errorf("unknown agent %q", s.Agent))
	}
	if s.Shell != "" && !filepath.IsAbs(s.Shell) {
		errs = append(errs, fmt.Errorf("shell %q is not an absolute path", s.Shell))
	}
	if !filepath.IsAbs(s.Folder) {
		errs = append(errs, fmt.Errorf("folder %q is not an absolute path", s.Folder))
	}
	if !filepath.IsAbs(s.Binary) {
		errs = append(errs, fmt.Errorf("binary %q is not an absolute path", s.Binary))
	}
	for _, d := range s.ExtraDirs {
		if !filepath.IsAbs(d) {
			errs = append(errs, fmt.Errorf("extra folder %q is not an absolute path", d))
		}
	}
	if s.Agent == AgentShell && s.InitialPrompt != "" {
		errs = append(errs, errors.New("a shell session takes no initial prompt"))
	}
	for _, v := range append([]string{s.Folder, s.InitialPrompt, s.Shell, s.Binary, s.Owner}, s.ExtraDirs...) {
		if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			errs = append(errs, errors.New("text fields must be UTF-8 without NUL"))
			break
		}
	}
	if s.Cols < MinCols || s.Cols > MaxCols || s.Rows < MinRows || s.Rows > MaxRows {
		errs = append(errs, fmt.Errorf("size %dx%d out of range", s.Cols, s.Rows))
	}
	return errors.Join(errs...)
}

// EncodeSpec and DecodeSpec are the stdin format of `host`.
func EncodeSpec(s LaunchSpec) ([]byte, error) { return json.Marshal(s) }

// DecodeSpec parses and validates a launch spec.
func DecodeSpec(b []byte) (LaunchSpec, error) {
	var s LaunchSpec
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("launch spec: %w", err)
	}
	return s, s.Validate()
}

// ExitRecord is written when the agent exits (design 1.8).
type ExitRecord struct {
	ID         string    `json:"id"`
	Agent      string    `json:"agent"`
	Folder     string    `json:"folder"`
	Owner      string    `json:"owner,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
	EndedAt    time.Time `json:"endedAt"`
	Code       int       `json:"code"`
	Signal     string    `json:"signal,omitempty"`
	FinalState string    `json:"finalState"`
	Reason     string    `json:"reason,omitempty"`
}

// ExitPath returns the exit record path for id in the run folder.
func ExitPath(runDir, id string) string { return filepath.Join(runDir, id+".exit.json") }

// SocketPath returns the socket path for id in the run folder.
func SocketPath(runDir, id string) string { return filepath.Join(runDir, id+".sock") }

// WriteExitRecord writes r atomically (temporary file, then rename), mode 0600.
func WriteExitRecord(runDir string, r ExitRecord) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(ExitPath(runDir, r.ID), append(b, '\n'))
}

// ReadExitRecord reads the exit record for id.
func ReadExitRecord(runDir, id string) (ExitRecord, error) {
	var r ExitRecord
	b, err := os.ReadFile(ExitPath(runDir, id))
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(b, &r)
	return r, err
}

// WriteFileAtomic writes data to path through a temporary file in the same folder.
func WriteFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

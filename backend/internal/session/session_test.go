package session_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/session"
)

func validSpec() session.LaunchSpec {
	return session.LaunchSpec{ID: "abcde23456", Agent: "claude", Folder: "/tmp", Cols: 80, Rows: 24, Binary: "/usr/local/bin/agent-workspace"}
}

func TestValidate(t *testing.T) {
	if err := validSpec().Validate(); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	cases := map[string]func(*session.LaunchSpec){
		"bad id":          func(s *session.LaunchSpec) { s.ID = "ABC" },
		"unknown agent":   func(s *session.LaunchSpec) { s.Agent = "vim" },
		"relative folder": func(s *session.LaunchSpec) { s.Folder = "proj" },
		"relative binary": func(s *session.LaunchSpec) { s.Binary = "agent-workspace" },
		"relative extra":  func(s *session.LaunchSpec) { s.ExtraDirs = []string{"up"} },
		"shell prompt":    func(s *session.LaunchSpec) { s.Agent = "shell"; s.InitialPrompt = "hi" },
		"nul in prompt":   func(s *session.LaunchSpec) { s.InitialPrompt = "a\x00b" },
		"too small":       func(s *session.LaunchSpec) { s.Cols = 1 },
		"too tall":        func(s *session.LaunchSpec) { s.Rows = 501 },
	}
	for name, mod := range cases {
		s := validSpec()
		mod(&s)
		if s.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestIDs(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		id := session.NewID()
		if !session.ValidID(id) || seen[id] {
			t.Fatalf("bad or repeated id %q", id)
		}
		seen[id] = true
	}
	for _, bad := range []string{"", "abcde2345", "abcde234567", "abcde2345A", "abcde23450"} {
		if session.ValidID(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestClampSize(t *testing.T) {
	cases := [][4]int{{0, 0, 2, 2}, {80, 24, 80, 24}, {5000, 900, 1000, 500}, {-3, 2, 2, 2}}
	for _, c := range cases {
		if a, b := session.ClampSize(c[0], c[1]); a != c[2] || b != c[3] {
			t.Errorf("ClampSize(%d,%d) = %d,%d", c[0], c[1], a, b)
		}
	}
}

func TestExitRecordAtomicMode(t *testing.T) {
	dir := t.TempDir()
	r := session.ExitRecord{ID: "abcde23456", Agent: "shell", Folder: "/tmp", FinalState: "exited"}
	if err := session.WriteExitRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(session.ExitPath(dir, r.ID))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", fi.Mode(), err)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temporary file left: %s", filepath.Join(dir, e.Name()))
		}
	}
}

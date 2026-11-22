package testgen

import (
	"path/filepath"

	"github.com/dhiwarya/the-colony/backend/internal/session"
	"pgregory.net/rapid"
)

// IDBits returns 50-bit values with 0, 1 and 2^50-1 always reachable.
func IDBits() *rapid.Generator[uint64] {
	return rapid.OneOf(rapid.SampledFrom([]uint64{0, 1, 1<<50 - 1}), rapid.Uint64Range(0, 1<<50-1))
}

// PathPart returns one path element with spaces, quotes, shell metacharacters and non-ASCII.
func PathPart() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"project", "My Project", "it's", `say "hi"`, "$HOME", "a;b", "日本", "café", "e\u0301", "👩‍💻", "-rf", "--x", "back\\slash", "new\nline"}),
		rapid.StringOfN(rapid.SampledFrom([]rune("abcXYZ019 '\"$`;|&()*?!#~-_.日é👍")), 1, 16, -1),
	)
}

// AbsPath returns an absolute path built from PathPart elements.
func AbsPath() *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		parts := rapid.SliceOfN(PathPart(), 1, 4).Draw(t, "parts")
		p := "/" + filepath.Join(parts...)
		if p == "/" || p == "/." || p == "/.." {
			p = "/tmp/x"
		}
		return p
	})
}

// UTF8Text is Text limited to valid UTF-8 without NUL (what a launch spec accepts).
func UTF8Text() *rapid.Generator[string] {
	return rapid.Map(Text(), func(s string) string {
		out := make([]rune, 0, len(s))
		for _, r := range s {
			if r != 0 && r != 0xFFFD {
				out = append(out, r)
			}
		}
		return string(out)
	})
}

// LaunchSpec returns valid launch specs for every agent kind.
func LaunchSpec() *rapid.Generator[session.LaunchSpec] {
	return rapid.Custom(func(t *rapid.T) session.LaunchSpec {
		agent := rapid.SampledFrom([]string{session.AgentClaude, session.AgentCodex, session.AgentShell}).Draw(t, "agent")
		s := session.LaunchSpec{
			ID:     session.IDFromBits(IDBits().Draw(t, "id")),
			Agent:  agent,
			Folder: AbsPath().Draw(t, "folder"),
			Owner:  rapid.SampledFrom([]string{"", "me@example.com"}).Draw(t, "owner"),
			Cols:   rapid.OneOf(rapid.SampledFrom([]int{session.MinCols, session.MaxCols}), rapid.IntRange(session.MinCols, session.MaxCols)).Draw(t, "cols"),
			Rows:   rapid.OneOf(rapid.SampledFrom([]int{session.MinRows, session.MaxRows}), rapid.IntRange(session.MinRows, session.MaxRows)).Draw(t, "rows"),
			Binary: AbsPath().Draw(t, "binary"),
		}
		if rapid.Bool().Draw(t, "hasShell") {
			s.Shell = rapid.SampledFrom([]string{"/bin/zsh", "/bin/bash", "/opt/homebrew/bin/fish"}).Draw(t, "shell")
		}
		if agent != session.AgentShell {
			s.InitialPrompt = UTF8Text().Draw(t, "prompt")
			s.ExtraDirs = rapid.SliceOfN(AbsPath(), 0, 3).Draw(t, "extra")
		}
		return s
	})
}

// ExitRecord returns exit records with every final state and edge timestamps.
func ExitRecord() *rapid.Generator[session.ExitRecord] {
	return rapid.Custom(func(t *rapid.T) session.ExitRecord {
		return session.ExitRecord{
			ID:         session.IDFromBits(IDBits().Draw(t, "id")),
			Agent:      rapid.SampledFrom([]string{session.AgentClaude, session.AgentCodex, session.AgentShell}).Draw(t, "agent"),
			Folder:     AbsPath().Draw(t, "folder"),
			Owner:      rapid.SampledFrom([]string{"", "me@example.com"}).Draw(t, "owner"),
			StartedAt:  Time().Draw(t, "start"),
			EndedAt:    Time().Draw(t, "end"),
			Code:       rapid.IntRange(-1, 255).Draw(t, "code"),
			Signal:     rapid.SampledFrom([]string{"", "SIGTERM", "SIGKILL", "SIGSEGV"}).Draw(t, "sig"),
			FinalState: rapid.SampledFrom([]string{"exited", "failed"}).Draw(t, "final"),
			Reason:     rapid.SampledFrom([]string{"", "stopped", "folder not found", "session host crashed"}).Draw(t, "reason"),
		}
	})
}

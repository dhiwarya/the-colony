package buffer_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/host/buffer"
)

func TestOverflowResetsToCleanPoint(t *testing.T) {
	b := buffer.New(buffer.Config{ChunkSize: 16, MaxChunks: 2, MaxGap: 64, LineGap: 1})
	b.Append([]byte("line one\nline two\n")) // 18 bytes, clean points at 9 and 18
	b.Append([]byte("line three\nfour\n"))   // 34 bytes total, window drops the first chunk
	start, end := b.Window()
	if start != 16 || end != 34 {
		t.Fatalf("window [%d,%d)", start, end)
	}
	data, at, reset := b.ReadFrom(0)
	if !reset || at != 18 || string(data) != "line three\nfour\n" {
		t.Fatalf("reset %v at %d data %q", reset, at, data)
	}
}

func TestReadInsideWindow(t *testing.T) {
	b := buffer.New(buffer.DefaultConfig())
	b.Append([]byte("hello "))
	b.Append([]byte("world"))
	data, at, reset := b.ReadFrom(6)
	if reset || at != 6 || string(data) != "world" {
		t.Fatalf("got %q at %d reset %v", data, at, reset)
	}
	if data, _, reset := b.ReadFrom(11); reset || len(data) != 0 {
		t.Fatalf("read at end: %q %v", data, reset)
	}
	if _, at, reset := b.ReadFrom(99); !reset || at != 0 {
		t.Fatalf("offset past the end: at %d reset %v", at, reset)
	}
}

func TestNoCleanPointInsideEscape(t *testing.T) {
	b := buffer.New(buffer.Config{ChunkSize: 1024, MaxChunks: 4, MaxGap: 4, LineGap: 1})
	b.Append([]byte("ab\x1b]0;" + strings.Repeat("t", 20) + "\a\xe2\x9c\x93\n"))
	for _, p := range b.CleanPoints() {
		if p > 2 && p < 27 {
			t.Fatalf("clean point %d inside the OSC", p)
		}
		if p == 28 || p == 29 {
			t.Fatalf("clean point %d inside the UTF-8 check mark", p)
		}
	}
}

func TestNotificationKinds(t *testing.T) {
	cases := map[string]int{
		"\x1b]9;Approval needed\a":     1,
		"\x1b]9;done\x1b\\":            1,
		"\x1b]9;4;1;50\a":              0, // progress
		"\x1b]9;5 files\a":             1,
		"\x1b]777;notify;Codex;Turn\a": 1,
		"\x1b]777;preexec\a":           0,
		"\x1b]0;title\a":               0,
		"\x1b]9;cut\x1b[0m":            0, // interrupted by another escape
		"\x1b]9;a\a\x1b]9;b\a":         2,
		"plain 9;text\a":               0,
	}
	for in, want := range cases {
		b := buffer.New(buffer.DefaultConfig())
		if got := b.Append([]byte(in)); got != want {
			t.Errorf("%q: %d notifications, want %d", in, got, want)
		}
	}
}

func TestLargeOutputKeepsLastWindow(t *testing.T) {
	b := buffer.New(buffer.Config{ChunkSize: 1 << 10, MaxChunks: 4, MaxGap: 256, LineGap: 64})
	line := []byte(strings.Repeat("x", 99) + "\n")
	var all []byte
	for range 200 {
		b.Append(line)
		all = append(all, line...)
	}
	data, at, reset := b.ReadFrom(0)
	if !reset || !bytes.Equal(data, all[at:]) || len(data) > 4<<10 {
		t.Fatalf("at %d len %d reset %v", at, len(data), reset)
	}
	if at > 0 && all[at-1] != '\n' {
		t.Fatalf("replay starts mid-line at %d", at)
	}
}

func TestChangedWakesReaders(t *testing.T) {
	b := buffer.New(buffer.DefaultConfig())
	ch := b.Changed()
	select {
	case <-ch:
		t.Fatal("closed before any append")
	default:
	}
	b.Append([]byte("x"))
	<-ch
}

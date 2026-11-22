package buffer_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/host/buffer"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

// refScan is a separate reference parser, written as a scanner over the whole
// stream rather than a byte-at-a-time state machine. It returns, for each
// position 0..len(b), whether it is a boundary (ground state, not inside
// UTF-8), and the end positions of desktop notifications.
func refScan(b []byte) (boundary []bool, notes []int) {
	boundary = make([]bool, len(b)+1)
	boundary[0] = true
	i := 0
	for i < len(b) {
		c := b[i]
		if c == 0x1b {
			i = refEscape(b, i+1, &notes)
			if i <= len(b) && refGroundAfter {
				boundary[i] = true
			}
			continue
		}
		k := utf8Len(c)
		j := i + 1
		for j < len(b) && j < i+1+k && b[j] >= 0x80 && b[j] <= 0xbf {
			j++
		}
		// Only a complete sequence ends on a boundary. After a cut-off one the
		// position is still inside it; the next byte then starts fresh.
		if j == i+1+k {
			boundary[j] = true
		}
		i = j
	}
	return boundary, notes
}

func utf8Len(c byte) int {
	switch {
	case c >= 0xc2 && c <= 0xdf:
		return 1
	case c >= 0xe0 && c <= 0xef:
		return 2
	case c >= 0xf0 && c <= 0xf4:
		return 3
	}
	return 0
}

// refGroundAfter is set by refEscape: whether the sequence ended in ground
// state (false when the stream ended inside it).
var refGroundAfter bool

// refEscape scans an escape sequence whose ESC was just before position i. It
// returns the position after the sequence. If the sequence is interrupted by
// another ESC, it returns the position after that ESC's sequence.
func refEscape(b []byte, i int, notes *[]int) int {
	refGroundAfter = false
	if i >= len(b) {
		return len(b)
	}
	c := b[i]
	switch {
	case c == '[': // CSI: until a final byte
		for j := i + 1; j < len(b); j++ {
			switch d := b[j]; {
			case d == 0x1b:
				return refEscape(b, j+1, notes)
			case d == 0x18 || d == 0x1a || (d >= 0x40 && d <= 0x7e):
				refGroundAfter = true
				return j + 1
			}
		}
		return len(b)
	case c == ']': // OSC: until BEL or ESC '\'
		start := i + 1
		for j := start; j < len(b); j++ {
			switch b[j] {
			case 0x07:
				refNote(b[start:j], j+1, notes)
				refGroundAfter = true
				return j + 1
			case 0x18, 0x1a:
				refGroundAfter = true
				return j + 1
			case 0x1b:
				if j+1 < len(b) && b[j+1] == '\\' {
					refNote(b[start:j], j+2, notes)
					refGroundAfter = true
					return j + 2
				}
				return refEscape(b, j+1, notes)
			}
		}
		return len(b)
	case c == 'P' || c == 'X' || c == '^' || c == '_': // strings: until ESC '\'
		for j := i + 1; j < len(b); j++ {
			switch b[j] {
			case 0x18, 0x1a:
				refGroundAfter = true
				return j + 1
			case 0x1b:
				if j+1 < len(b) && b[j+1] == '\\' {
					refGroundAfter = true
					return j + 2
				}
				return refEscape(b, j+1, notes)
			}
		}
		return len(b)
	case c == 0x1b:
		return refEscape(b, i+1, notes)
	case c >= 0x20 && c <= 0x2f: // intermediates, then a final byte
		for j := i + 1; j < len(b); j++ {
			switch d := b[j]; {
			case d == 0x1b:
				return refEscape(b, j+1, notes)
			case d == 0x18 || d == 0x1a || (d >= 0x30 && d <= 0x7e):
				refGroundAfter = true
				return j + 1
			}
		}
		return len(b)
	}
	refGroundAfter = true // any other byte ends a two-byte escape
	return i + 1
}

func refNote(payload []byte, end int, notes *[]int) {
	if len(payload) > 256 {
		payload = payload[:256]
	}
	if bytes.HasPrefix(payload, []byte("777;notify")) && (len(payload) == 10 || payload[10] == ';') {
		*notes = append(*notes, end)
		return
	}
	if !bytes.HasPrefix(payload, []byte("9;")) || len(payload) == 2 {
		return
	}
	rest := payload[2:]
	d := 0
	for d < len(rest) && rest[d] >= '0' && rest[d] <= '9' {
		d++
	}
	if d > 0 && (d == len(rest) || rest[d] == ';') {
		return // ConEmu sub-command such as 9;4;1;50
	}
	*notes = append(*notes, end)
}

func smallConfig(t *rapid.T) buffer.Config {
	return buffer.Config{
		ChunkSize: rapid.IntRange(1, 64).Draw(t, "chunk"),
		MaxChunks: rapid.IntRange(1, 6).Draw(t, "chunks"),
		MaxGap:    rapid.IntRange(1, 48).Draw(t, "maxgap"),
		LineGap:   rapid.IntRange(1, 16).Draw(t, "linegap"),
	}
}

// P5 and P6: command sequences of appends, reads and client cursor reads
// against a model holding everything ever appended.
func TestPropBufferModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cfg := smallConfig(t)
		b := buffer.New(cfg)
		var model []byte
		var lastStart, lastEnd uint64
		cursors := make([]uint64, 3)
		check := func() {
			start, end := b.Window()
			if start < lastStart || end < lastEnd {
				t.Fatalf("window went backwards: [%d,%d) after [%d,%d)", start, end, lastStart, lastEnd)
			}
			if end != uint64(len(model)) {
				t.Fatalf("end %d, appended %d", end, len(model))
			}
			if end-start > uint64(b.Capacity()) {
				t.Fatalf("window %d over capacity %d", end-start, b.Capacity())
			}
			lastStart, lastEnd = start, end
		}
		t.Repeat(map[string]func(*rapid.T){
			"append": func(t *rapid.T) {
				p := testgen.TermStream(6).Draw(t, "data")
				b.Append(p)
				model = append(model, p...)
				check()
			},
			"read": func(t *rapid.T) {
				start, end := b.Window()
				from := rapid.Uint64Range(0, end+8).Draw(t, "from")
				data, at, reset := b.ReadFrom(from)
				inside := from >= start && from <= end
				if reset == inside {
					t.Fatalf("from %d window [%d,%d): reset %v", from, start, end, reset)
				}
				if inside && at != from {
					t.Fatalf("at %d, want %d", at, from)
				}
				if !inside {
					pts := b.CleanPoints()
					want := start
					if len(pts) > 0 {
						want = pts[0]
					}
					if at != want || at < start {
						t.Fatalf("reset to %d, want first clean point %d (start %d)", at, want, start)
					}
				}
				if !bytes.Equal(data, model[at:]) {
					t.Fatalf("data from %d differs from the model", at)
				}
			},
			"client": func(t *rapid.T) {
				i := rapid.IntRange(0, len(cursors)-1).Draw(t, "client")
				n := rapid.IntRange(1, 100).Draw(t, "max")
				data, at, reset := b.Read(cursors[i], n)
				start, _ := b.Window()
				if reset != (cursors[i] < start) {
					t.Fatalf("cursor %d start %d reset %v", cursors[i], start, reset)
				}
				if !reset && at != cursors[i] {
					t.Fatalf("read at %d, cursor %d", at, cursors[i])
				}
				// With no clean point left in the window, Read falls back to the start.
				if pts := b.CleanPoints(); reset && (at < start || !(slices.Contains(pts, at) || (len(pts) == 0 && at == start))) {
					t.Fatalf("reset to %d, not a clean point at or after %d", at, start)
				}
				if len(data) > n || !bytes.Equal(data, model[at:at+uint64(len(data))]) {
					t.Fatalf("client read at %d differs", at)
				}
				cursors[i] = at + uint64(len(data))
			},
		})
	})
}

// P7: clean points are boundaries according to the reference parser, offset
// 0 is one while it is in the window, and the first boundary at or past
// MaxGap after a clean point is itself a clean point.
func TestPropCleanPoints(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cfg := smallConfig(t)
		cfg.MaxChunks = 1 << 20 // keep everything so all points are visible
		b := buffer.New(cfg)
		stream := testgen.TermStream(30).Draw(t, "stream")
		for _, c := range testgen.Chunk(stream, testgen.Splits(t, len(stream), "cuts")) {
			b.Append(c)
		}
		boundary, _ := refScan(stream)
		pts := b.CleanPoints()
		if len(pts) == 0 || pts[0] != 0 {
			t.Fatalf("offset 0 is not a clean point: %v", pts)
		}
		for i, p := range pts {
			if !boundary[p] {
				t.Fatalf("clean point %d is not a boundary", p)
			}
			next := uint64(len(stream)) + 1
			if i+1 < len(pts) {
				next = pts[i+1]
			}
			for q := p + uint64(cfg.MaxGap); q <= uint64(len(stream)); q++ {
				if boundary[q] {
					if q != next && q < next {
						t.Fatalf("boundary %d is %d past clean point %d but not a clean point (next %d)", q, cfg.MaxGap, p, next)
					}
					break
				}
			}
		}
	})
}

// P18: the notification detector matches the reference parser for any split.
func TestPropNotifications(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		stream := testgen.TermStream(30).Draw(t, "stream")
		_, notes := refScan(stream)
		b := buffer.New(buffer.Config{ChunkSize: 64, MaxChunks: 4, MaxGap: 32, LineGap: 8})
		pos := 0
		total := 0
		for _, c := range testgen.Chunk(stream, testgen.Splits(t, len(stream), "cuts")) {
			want := 0
			for _, e := range notes {
				if e > pos && e <= pos+len(c) {
					want++
				}
			}
			if got := b.Append(c); got != want {
				t.Fatalf("chunk at %d (%q): %d notifications, want %d", pos, c, got, want)
			}
			pos += len(c)
			total += want
		}
		if total != len(notes) {
			t.Fatalf("total %d, want %d", total, len(notes))
		}
	})
}

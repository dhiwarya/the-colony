// Package testgen holds the rapid generators shared by the property tests
// (design 1.11, PBT-07). It is imported only from tests.
package testgen

import (
	"encoding/json"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"pgregory.net/rapid"
)

// Time returns UTC times from 1970 to 2100 with zero, ordinary and maximal nanoseconds.
func Time() *rapid.Generator[time.Time] {
	return rapid.Custom(func(t *rapid.T) time.Time {
		sec := rapid.Int64Range(0, 4102444800).Draw(t, "sec")
		ns := rapid.OneOf(rapid.Just(int64(0)), rapid.Just(int64(999999999)), rapid.Int64Range(0, 999999999)).Draw(t, "ns")
		return time.Unix(sec, ns).UTC()
	})
}

// OptionalTime is Time or the zero time.
func OptionalTime() *rapid.Generator[time.Time] {
	return rapid.OneOf(rapid.Just(time.Time{}), Time())
}

// Offset returns valid offsets, edge values included.
func Offset() *rapid.Generator[uint64] {
	return rapid.OneOf(
		rapid.Just(uint64(0)), rapid.Just(uint64(protocol.MaxOffset-1)),
		rapid.Uint64Range(0, 1<<20), rapid.Uint64Range(0, protocol.MaxOffset-1),
	)
}

// Size returns terminal sizes inside, at and outside the clamp limits.
func Size() *rapid.Generator[int] {
	return rapid.OneOf(rapid.SampledFrom([]int{-1, 0, 1, 2, 80, 500, 501, 1000, 1001}), rapid.IntRange(-10, 1200))
}

// Bytes returns binary data from empty up to max bytes, biased small.
func Bytes(max int) *rapid.Generator[[]byte] {
	return rapid.OneOf(
		rapid.SliceOfN(rapid.Byte(), 0, 64),
		rapid.SliceOfN(rapid.Byte(), 0, max),
		rapid.Custom(func(t *rapid.T) []byte { // large, cheap to generate
			n := rapid.IntRange(0, max).Draw(t, "n")
			b := make([]byte, n)
			seed := rapid.Byte().Draw(t, "fill")
			for i := range b {
				b[i] = seed + byte(i*31)
			}
			return b
		}),
	)
}

// Text returns strings with ASCII, shell metacharacters, newlines and non-ASCII.
func Text() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"", " ", "'", "\"", "$HOME", "`id`", "a b", "line1\nline2", "héllo", "日本語", "👩‍💻", "e\u0301", "\\", "-x", "--", ";|&<>(){}*?!#~"}),
		rapid.String(),
		rapid.StringOf(rapid.SampledFrom([]rune(" '\"$`\\\n\t;|&<>(){}*?!#~ab-日👍"))),
	)
}

// JSONValue returns a compact JSON document (an object, as hook payloads are).
func JSONValue() *rapid.Generator[json.RawMessage] {
	return rapid.Custom(func(t *rapid.T) json.RawMessage {
		m := rapid.MapOfN(rapid.StringN(1, 12, -1), anyValue(2), 0, 6).Draw(t, "obj")
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	})
}

func anyValue(depth int) *rapid.Generator[any] {
	leaves := []*rapid.Generator[any]{
		rapid.Map(rapid.String(), func(s string) any { return s }),
		rapid.Map(rapid.Int64Range(-1<<53, 1<<53), func(i int64) any { return float64(i) }),
		rapid.Map(rapid.Bool(), func(b bool) any { return b }),
		rapid.Just[any](nil),
	}
	if depth == 0 {
		return rapid.OneOf(leaves...)
	}
	return rapid.OneOf(append(leaves,
		rapid.Map(rapid.SliceOfN(anyValue(depth-1), 0, 3), func(s []any) any { return s }),
		rapid.Map(rapid.MapOfN(rapid.StringN(1, 8, -1), anyValue(depth-1), 0, 3), func(m map[string]any) any { return m }),
	)...)
}

// Versions returns small sets of positive versions, including empty ones.
func Versions() *rapid.Generator[[]int] {
	return rapid.SliceOfNDistinct(rapid.IntRange(1, 6), 0, 4, rapid.ID[int])
}

// Role returns a valid role.
func Role() *rapid.Generator[protocol.Role] { return rapid.SampledFrom(protocol.Roles) }

var stateNames = []string{"starting", "running", "waiting", "done", "exited", "failed"}

// Message returns a valid message of any type.
func Message() *rapid.Generator[protocol.Message] {
	return rapid.OneOf(
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.Hello{
				Versions: rapid.SliceOfN(rapid.IntRange(1, 1000), 1, 4).Draw(t, "versions"),
				Role:     Role().Draw(t, "role"),
				Client:   rapid.StringN(0, 20, -1).Draw(t, "client"),
			}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.HelloAck{Version: rapid.IntRange(1, 9).Draw(t, "v"), Session: protocol.SessionInfo{
				ID: rapid.StringN(0, 10, -1).Draw(t, "id"), Agent: rapid.SampledFrom([]string{"claude", "codex", "shell"}).Draw(t, "agent"),
				Folder: Text().Draw(t, "folder"), Owner: rapid.String().Draw(t, "owner"), State: rapid.SampledFrom(stateNames).Draw(t, "state"),
				StartedAt: Time().Draw(t, "started"), Turns: rapid.IntRange(0, 1<<20).Draw(t, "turns"),
				Cols: Size().Draw(t, "cols"), Rows: Size().Draw(t, "rows"),
				BufferStart: Offset().Draw(t, "bs"), BufferEnd: Offset().Draw(t, "be"),
			}}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.Error{Code: rapid.SampledFrom([]string{protocol.CodeBadFrame, protocol.CodeTooLarge, protocol.CodeBadVersion, protocol.CodeNotAllowed, protocol.CodeBadMessage, protocol.CodeHandshakeTimeout}).Draw(t, "code"), Message: Text().Draw(t, "msg")}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.Attach{From: Offset().Draw(t, "from"), Cols: Size().Draw(t, "cols"), Rows: Size().Draw(t, "rows")}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.Output{Offset: Offset().Draw(t, "off"), Data: Bytes(protocol.MaxOutputChunk).Draw(t, "data")}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.Input{Data: Bytes(protocol.MaxOutputChunk).Draw(t, "data")}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.Resize{Cols: Size().Draw(t, "cols"), Rows: Size().Draw(t, "rows")}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.State{
				State: rapid.SampledFrom(stateNames).Draw(t, "s"), Prev: rapid.SampledFrom(stateNames).Draw(t, "p"),
				Reason: rapid.SampledFrom([]string{"hook:stop", "hook:notification", "idle", "osc", "input", "exit", "output"}).Draw(t, "r"),
				At:     Time().Draw(t, "at"), LastInputAt: OptionalTime().Draw(t, "li"),
				Clients: rapid.IntRange(0, 50).Draw(t, "c"), Turns: rapid.IntRange(0, 1<<20).Draw(t, "turns"),
			}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.Exit{Code: rapid.IntRange(-1, 255).Draw(t, "code"), Signal: rapid.SampledFrom([]string{"", "SIGTERM", "SIGKILL", "SIGHUP"}).Draw(t, "sig"), At: Time().Draw(t, "at"), Reason: rapid.SampledFrom([]string{"", "stopped", "exited", "session host crashed"}).Draw(t, "r")}
		}),
		rapid.Custom(func(t *rapid.T) protocol.Message {
			return protocol.HookEvent{Source: rapid.SampledFrom([]string{"claude", "codex"}).Draw(t, "src"), Event: rapid.SampledFrom([]string{"UserPromptSubmit", "PostToolUse", "Notification", "Stop", "agent-turn-complete"}).Draw(t, "ev"), Payload: JSONValue().Draw(t, "payload")}
		}),
		rapid.SampledFrom([]protocol.Message{protocol.Reset{}, protocol.Active{}, protocol.Detach{}, protocol.Kill{}, protocol.Close{}}),
	)
}

// UnknownFields returns extra JSON members whose names never match a known
// field (encoding/json matches names case-insensitively, so they start with "x_").
func UnknownFields() *rapid.Generator[map[string]any] {
	return rapid.MapOfN(rapid.Map(rapid.StringMatching(`[a-z0-9_]{1,10}`), func(s string) string { return "x_" + s }), anyValue(1), 1, 4)
}

// Splits returns cut points that split a stream of n bytes into chunks.
func Splits(t *rapid.T, n int, label string) []int {
	cuts := rapid.SliceOfN(rapid.IntRange(0, max(n, 0)), 0, 12).Draw(t, label)
	return cuts
}

// Chunk splits b at the given cut points (in any order, duplicates allowed).
func Chunk(b []byte, cuts []int) [][]byte {
	pos := append([]int{0}, cuts...)
	pos = append(pos, len(b))
	sortInts(pos)
	var out [][]byte
	for i := 1; i < len(pos); i++ {
		if pos[i] > pos[i-1] {
			out = append(out, b[pos[i-1]:pos[i]])
		}
	}
	return out
}

func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

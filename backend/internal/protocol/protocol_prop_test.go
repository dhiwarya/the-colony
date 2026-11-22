package protocol_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"slices"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

// P1: decode(encode(m)) == m for every message type; unknown JSON fields are ignored.
func TestPropRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := testgen.Message().Draw(t, "msg")
		f, err := protocol.Encode(m)
		if err != nil {
			t.Fatalf("encode %s: %v", m.Type(), err)
		}
		got, err := protocol.ReadFrame(bytes.NewReader(f))
		if err != nil {
			t.Fatalf("decode %s: %v", m.Type(), err)
		}
		if !protocol.Equal(m, got) {
			t.Fatalf("round trip changed %s:\n in  %#v\n out %#v", m.Type(), m, got)
		}
	})
}

func TestPropUnknownFieldsIgnored(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := testgen.Message().Draw(t, "msg")
		p, err := protocol.EncodePayload(m)
		if err != nil {
			t.Fatal(err)
		}
		if len(p) == 0 || p[0] != '{' {
			t.Skip("not a JSON message")
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(p, &obj); err != nil {
			t.Fatal(err)
		}
		for k, v := range testgen.UnknownFields().Draw(t, "extra") {
			b, _ := json.Marshal(v)
			obj[k] = b
		}
		p2, _ := json.Marshal(obj)
		if len(p2) > protocol.MaxJSON {
			t.Skip("too large after adding fields")
		}
		got, err := protocol.Decode(m.Type(), p2)
		if err != nil {
			t.Fatalf("decode with extra fields: %v", err)
		}
		if !protocol.Equal(m, got) {
			t.Fatalf("extra fields changed the message:\n in  %#v\n out %#v", m, got)
		}
	})
}

// P2: a stream of frames split anywhere reads back as the same sequence.
func TestPropStreamSplit(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		msgs := rapid.SliceOfN(testgen.Message(), 0, 8).Draw(t, "msgs")
		var stream []byte
		for _, m := range msgs {
			f, err := protocol.Encode(m)
			if err != nil {
				t.Fatal(err)
			}
			stream = append(stream, f...)
		}
		r := &chunkReader{chunks: testgen.Chunk(stream, testgen.Splits(t, len(stream), "cuts"))}
		for i, want := range msgs {
			got, err := protocol.ReadFrame(r)
			if err != nil {
				t.Fatalf("message %d: %v", i, err)
			}
			if !protocol.Equal(want, got) {
				t.Fatalf("message %d differs", i)
			}
		}
		if _, err := protocol.ReadFrame(r); err != io.EOF {
			t.Fatalf("want EOF after the last frame, got %v", err)
		}
	})
}

// chunkReader returns at most one chunk per Read, like a socket.
type chunkReader struct{ chunks [][]byte }

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.chunks[0])
	c.chunks[0] = c.chunks[0][n:]
	if len(c.chunks[0]) == 0 {
		c.chunks = c.chunks[1:]
	}
	return n, nil
}

// P3: limits are enforced exactly at their boundaries.
func TestPropLimits(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// Frame size: header claims n bytes.
		n := rapid.OneOf(rapid.Just(protocol.MaxFrame), rapid.Just(protocol.MaxFrame+1), rapid.IntRange(0, 2*protocol.MaxFrame)).Draw(t, "n")
		hdr := make([]byte, 5)
		hdr[0] = byte(protocol.TInput)
		binary.BigEndian.PutUint32(hdr[1:], uint32(n))
		r := io.MultiReader(bytes.NewReader(hdr), io.LimitReader(zeros{}, int64(n)))
		m, err := protocol.ReadFrame(r)
		if n > protocol.MaxFrame {
			if protocol.CodeOf(err) != protocol.CodeTooLarge {
				t.Fatalf("frame of %d accepted (err %v)", n, err)
			}
		} else if err != nil || len(m.(protocol.Input).Data) != n {
			t.Fatalf("frame of %d rejected: %v", n, err)
		}

		// JSON size.
		j := rapid.OneOf(rapid.Just(protocol.MaxJSON), rapid.Just(protocol.MaxJSON+1), rapid.IntRange(16, protocol.MaxJSON+512)).Draw(t, "json")
		pad := j - len(`{"code":"x","message":""}`)
		if pad >= 0 {
			p := []byte(`{"code":"x","message":"` + string(bytes.Repeat([]byte("a"), pad)) + `"}`)
			_, err := protocol.Decode(protocol.TError, p)
			if (j > protocol.MaxJSON) != (protocol.CodeOf(err) == protocol.CodeTooLarge) {
				t.Fatalf("json of %d bytes: err %v", j, err)
			}
			_, err = protocol.Encode(protocol.Error{Code: "x", Message: string(bytes.Repeat([]byte("a"), pad))})
			if (j > protocol.MaxJSON) != (err != nil) {
				t.Fatalf("encode json of %d bytes: err %v", j, err)
			}
		}

		// Offsets.
		off := rapid.OneOf(rapid.Just(uint64(protocol.MaxOffset-1)), rapid.Just(uint64(protocol.MaxOffset)), rapid.Uint64()).Draw(t, "off")
		p := make([]byte, 8)
		binary.BigEndian.PutUint64(p, off)
		_, err = protocol.Decode(protocol.TOutput, p)
		if (off >= protocol.MaxOffset) != (err != nil) {
			t.Fatalf("offset %d: err %v", off, err)
		}
		_, err = protocol.Encode(protocol.Output{Offset: off})
		if (off >= protocol.MaxOffset) != (err != nil) {
			t.Fatalf("encode offset %d: err %v", off, err)
		}
	})
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// P4: Negotiate picks the highest common version or fails with bad_version.
func TestPropNegotiate(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		ours := testgen.Versions().Draw(t, "ours")
		theirs := testgen.Versions().Draw(t, "theirs")
		want := 0
		for _, v := range ours {
			if slices.Contains(theirs, v) {
				want = max(want, v)
			}
		}
		got, err := protocol.Negotiate(ours, theirs)
		if want == 0 {
			if protocol.CodeOf(err) != protocol.CodeBadVersion {
				t.Fatalf("want bad_version, got %d, %v", got, err)
			}
			return
		}
		if err != nil || got != want {
			t.Fatalf("want %d, got %d, %v", want, got, err)
		}
	})
}

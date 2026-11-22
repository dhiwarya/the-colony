package session_test

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/session"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

// P14: LaunchSpec survives the stdin encoding.
func TestPropLaunchSpecRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := testgen.LaunchSpec().Draw(t, "spec")
		if err := s.Validate(); err != nil {
			t.Fatalf("generated spec invalid: %v", err)
		}
		b, err := session.EncodeSpec(s)
		if err != nil {
			t.Fatal(err)
		}
		got, err := session.DecodeSpec(b)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.ExtraDirs) == 0 && len(got.ExtraDirs) == 0 {
			s.ExtraDirs, got.ExtraDirs = nil, nil // empty and absent mean the same
		}
		if !reflect.DeepEqual(s, got) {
			t.Fatalf("round trip changed the spec:\n in  %#v\n out %#v", s, got)
		}
	})
}

// P15: an exit record written and read back is unchanged.
func TestPropExitRecordRoundTrip(t *testing.T) {
	dir, err := os.MkdirTemp("", "aw-exit")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	rapid.Check(t, func(t *rapid.T) {
		r := testgen.ExitRecord().Draw(t, "rec")
		if err := session.WriteExitRecord(dir, r); err != nil {
			t.Fatal(err)
		}
		got, err := session.ReadExitRecord(dir, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !got.StartedAt.Equal(r.StartedAt) || !got.EndedAt.Equal(r.EndedAt) {
			t.Fatalf("times changed: %v %v", got, r)
		}
		got.StartedAt, got.EndedAt = r.StartedAt, r.EndedAt
		if !reflect.DeepEqual(r, got) {
			t.Fatalf("round trip changed the record:\n in  %#v\n out %#v", r, got)
		}
	})
}

// P16: session IDs are 10 characters of a-z2-7 and decode to the same bits.
func TestPropSessionID(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bits := testgen.IDBits().Draw(t, "bits")
		id := session.IDFromBits(bits)
		if len(id) != session.IDLen || strings.Trim(id, "abcdefghijklmnopqrstuvwxyz234567") != "" {
			t.Fatalf("bad id %q", id)
		}
		got, err := session.BitsFromID(id)
		if err != nil || got != bits {
			t.Fatalf("decode %q: %d, %v; want %d", id, got, err, bits)
		}
	})
}

package protocol_test

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

// Example-based tests (PBT-10).

func TestRolesTable(t *testing.T) {
	cases := map[protocol.Role][]protocol.Type{
		protocol.RoleClient:  {protocol.TAttach, protocol.TInput, protocol.TResize, protocol.TActive, protocol.TDetach},
		protocol.RoleControl: {protocol.TKill, protocol.TClose},
		protocol.RoleHook:    {protocol.THookEvent},
	}
	for role, allowed := range cases {
		for _, ty := range protocol.AllTypes {
			if got := protocol.Allowed(role, ty); got != slices.Contains(allowed, ty) {
				t.Errorf("Allowed(%s, %s) = %v", role, ty, got)
			}
		}
	}
}

func TestDecodeErrors(t *testing.T) {
	cases := []struct {
		name string
		ty   protocol.Type
		p    string
		code string
	}{
		{"unknown type", 0x7f, "{}", protocol.CodeBadMessage},
		{"bad json", protocol.TResize, "{", protocol.CodeBadMessage},
		{"hello without versions", protocol.THello, `{"role":"client"}`, protocol.CodeBadMessage},
		{"hello bad role", protocol.THello, `{"versions":[1],"role":"admin"}`, protocol.CodeBadMessage},
		{"short output", protocol.TOutput, "1234567", protocol.CodeBadMessage},
		{"non-empty reset", protocol.TReset, "x", protocol.CodeBadMessage},
		{"hook without payload", protocol.THookEvent, `{"source":"claude","event":"Stop"}`, protocol.CodeBadMessage},
	}
	for _, c := range cases {
		_, err := protocol.Decode(c.ty, []byte(c.p))
		if protocol.CodeOf(err) != c.code {
			t.Errorf("%s: got %v, want %s", c.name, err, c.code)
		}
	}
}

func TestTruncated(t *testing.T) {
	f, _ := protocol.Encode(protocol.Input{Data: []byte("hello")})
	if _, err := protocol.ReadFrame(bytes.NewReader(f[:3])); protocol.CodeOf(err) != protocol.CodeBadFrame {
		t.Errorf("truncated header: %v", err)
	}
	if _, err := protocol.ReadFrame(bytes.NewReader(f[:7])); protocol.CodeOf(err) != protocol.CodeBadFrame {
		t.Errorf("truncated payload: %v", err)
	}
	if _, err := protocol.ReadFrame(bytes.NewReader(nil)); !errors.Is(err, io.EOF) {
		t.Errorf("empty stream: %v", err)
	}
}

func TestOutputLayout(t *testing.T) {
	f, err := protocol.Encode(protocol.Output{Offset: 0x0102, Data: []byte("hi")})
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x11, 0, 0, 0, 10, 0, 0, 0, 0, 0, 0, 1, 2, 'h', 'i'}
	if !bytes.Equal(f, want) {
		t.Fatalf("got % x, want % x", f, want)
	}
}

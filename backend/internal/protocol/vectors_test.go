package protocol_test

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

var update = flag.Bool("update", false, "rewrite testdata/vectors.json")

// Vector is one entry of testdata/vectors.json, used by the web-ui codec:
// decode Frame (hex), compare with Message, re-encode to the same bytes.
type Vector struct {
	Name    string          `json:"name"`
	Type    string          `json:"type"`
	Frame   string          `json:"frame"`
	Message json.RawMessage `json:"message"`
}

func vectorMessages() []struct {
	name string
	m    protocol.Message
} {
	at := time.Date(2026, 11, 20, 1, 2, 3, 456789000, time.UTC)
	return []struct {
		name string
		m    protocol.Message
	}{
		{"hello-client", protocol.Hello{Versions: []int{1}, Role: protocol.RoleClient, Client: "dev-1"}},
		{"hello-hook", protocol.Hello{Versions: []int{1}, Role: protocol.RoleHook}},
		{"hello-ack", protocol.HelloAck{Version: 1, Session: protocol.SessionInfo{ID: "abcde23456", Agent: "claude", Folder: "/Users/me/project", Owner: "me@example.com", State: "running", StartedAt: at, Turns: 2, Cols: 120, Rows: 40, BufferStart: 0, BufferEnd: 4096}}},
		{"error", protocol.Error{Code: protocol.CodeNotAllowed, Message: "Input is not allowed for role control"}},
		{"attach", protocol.Attach{From: 1024, Cols: 80, Rows: 24}},
		{"output", protocol.Output{Offset: 1024, Data: []byte("hi \xe2\x9c\x93\r\n\x1b[1mbold\x1b[0m")}},
		{"output-empty", protocol.Output{Offset: 9007199254740991, Data: []byte{}}},
		{"reset", protocol.Reset{}},
		{"input", protocol.Input{Data: []byte("ls\r")}},
		{"resize", protocol.Resize{Cols: 100, Rows: 30}},
		{"active", protocol.Active{}},
		{"detach", protocol.Detach{}},
		{"state", protocol.State{State: "waiting", Prev: "running", Reason: "hook:notification", At: at, LastInputAt: at.Add(-time.Minute), Clients: 1, Turns: 3}},
		{"state-no-input", protocol.State{State: "running", Prev: "starting", Reason: "output", At: at}},
		{"exit", protocol.Exit{Code: 0, At: at, Reason: "exited"}},
		{"exit-signal", protocol.Exit{Code: -1, Signal: "SIGKILL", At: at, Reason: "stopped"}},
		{"kill", protocol.Kill{}},
		{"close", protocol.Close{}},
		{"hook-event", protocol.HookEvent{Source: "claude", Event: "Stop", Payload: json.RawMessage(`{"hook_event_name":"Stop","stop_hook_active":false}`)}},
	}
}

// messageJSON is how a vector shows the decoded message: JSON messages as
// themselves, Output as offset plus hex data, Input as hex data.
func messageJSON(m protocol.Message) json.RawMessage {
	var v any = m
	switch x := m.(type) {
	case protocol.Output:
		v = map[string]any{"offset": x.Offset, "data": hex.EncodeToString(x.Data)}
	case protocol.Input:
		v = map[string]any{"data": hex.EncodeToString(x.Data)}
	case protocol.Reset, protocol.Active, protocol.Detach, protocol.Kill, protocol.Close:
		v = map[string]any{}
	}
	b, _ := json.Marshal(v)
	return b
}

func TestVectors(t *testing.T) {
	var vs []Vector
	seen := map[protocol.Type]bool{}
	for _, c := range vectorMessages() {
		f, err := protocol.Encode(c.m)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		seen[c.m.Type()] = true
		vs = append(vs, Vector{Name: c.name, Type: c.m.Type().String(), Frame: hex.EncodeToString(f), Message: messageJSON(c.m)})
	}
	for _, ty := range protocol.AllTypes {
		if !seen[ty] {
			t.Errorf("no vector for %s", ty)
		}
	}
	want, _ := json.MarshalIndent(vs, "", "  ")
	want = append(want, '\n')
	path := filepath.Join("testdata", "vectors.json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run make vectors)", err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s is out of date; run make vectors and review the diff", path)
	}
	// Each stored frame decodes and re-encodes to the same bytes.
	var stored []Vector
	if err := json.Unmarshal(got, &stored); err != nil {
		t.Fatal(err)
	}
	for _, v := range stored {
		b, _ := hex.DecodeString(v.Frame)
		m, err := protocol.Decode(protocol.Type(b[0]), b[5:])
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		re, _ := protocol.Encode(m)
		if hex.EncodeToString(re) != v.Frame {
			t.Fatalf("%s: re-encoding changed the frame", v.Name)
		}
	}
}

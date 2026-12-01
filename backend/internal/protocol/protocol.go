// Package protocol implements version 1 of the local protocol between a
// session host and its control, client and hook connections.
//
// A frame is a 1-byte message type, a 4-byte big-endian payload length and the
// payload. Output carries an 8-byte big-endian offset and raw bytes, Input
// carries raw bytes, empty messages carry nothing, and the rest carry JSON.
package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Version1 is the only protocol version so far.
const Version1 = 1

// Supported lists the versions this build speaks, newest last.
var Supported = []int{Version1}

// Limits.
const (
	MaxFrame       = 1 << 20  // largest payload of any frame
	MaxJSON        = 64 << 10 // largest JSON payload
	MaxOffset      = 1 << 53  // offsets must be below this (exact in JavaScript)
	MaxOutputChunk = 64 << 10 // largest Output data the host sends in one frame
	headerSize     = 5
)

// Type is a message type code.
type Type byte

// Message types.
const (
	THello     Type = 0x01
	THelloAck  Type = 0x02
	TError     Type = 0x03
	TAttach    Type = 0x10
	TOutput    Type = 0x11
	TReset     Type = 0x12
	TInput     Type = 0x13
	TResize    Type = 0x14
	TActive    Type = 0x15
	TDetach    Type = 0x16
	TState     Type = 0x20
	TExit      Type = 0x21
	TKill      Type = 0x22
	TClose     Type = 0x23
	THookEvent Type = 0x30
)

// AllTypes lists every known message type.
var AllTypes = []Type{THello, THelloAck, TError, TAttach, TOutput, TReset, TInput, TResize, TActive, TDetach, TState, TExit, TKill, TClose, THookEvent}

var typeNames = map[Type]string{
	THello: "Hello", THelloAck: "HelloAck", TError: "Error", TAttach: "Attach", TOutput: "Output",
	TReset: "Reset", TInput: "Input", TResize: "Resize", TActive: "Active", TDetach: "Detach",
	TState: "State", TExit: "Exit", TKill: "Kill", TClose: "Close", THookEvent: "HookEvent",
}

func (t Type) String() string {
	if n, ok := typeNames[t]; ok {
		return n
	}
	return fmt.Sprintf("Type(0x%02x)", byte(t))
}

// Known reports whether t is a version 1 message type.
func (t Type) Known() bool { _, ok := typeNames[t]; return ok }

// Role is the kind of connection.
type Role string

// Connection roles.
const (
	RoleControl Role = "control"
	RoleClient  Role = "client"
	RoleHook    Role = "hook"
)

// Roles lists every role.
var Roles = []Role{RoleControl, RoleClient, RoleHook}

// Valid reports whether r is a known role.
func (r Role) Valid() bool { return r == RoleControl || r == RoleClient || r == RoleHook }

// Allowed reports whether a connection with role r may send messages of type t
// after the handshake (design 1.5, Roles column, "From" the connecting side).
func Allowed(r Role, t Type) bool {
	switch r {
	case RoleClient:
		switch t {
		case TAttach, TInput, TResize, TActive, TDetach:
			return true
		}
	case RoleControl:
		return t == TKill || t == TClose
	case RoleHook:
		return t == THookEvent
	}
	return false
}

// Error codes.
const (
	CodeBadFrame         = "bad_frame"
	CodeTooLarge         = "too_large"
	CodeBadVersion       = "bad_version"
	CodeNotAllowed       = "not_allowed"
	CodeBadMessage       = "bad_message"
	CodeHandshakeTimeout = "handshake_timeout"
)

// ProtoError is a protocol violation with its wire error code.
type ProtoError struct {
	Code string
	Msg  string
}

func (e *ProtoError) Error() string { return e.Code + ": " + e.Msg }

func perr(code, format string, a ...any) error {
	return &ProtoError{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// CodeOf returns the protocol error code of err, or "" if it is not a ProtoError.
func CodeOf(err error) string {
	var pe *ProtoError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// Message is any protocol message.
type Message interface{ Type() Type }

// SessionInfo is the session summary in HelloAck.
type SessionInfo struct {
	ID          string    `json:"id"`
	Agent       string    `json:"agent"`
	Folder      string    `json:"folder"`
	Owner       string    `json:"owner"`
	State       string    `json:"state"`
	StartedAt   time.Time `json:"startedAt"`
	Turns       int       `json:"turns"`
	Cols        int       `json:"cols"`
	Rows        int       `json:"rows"`
	BufferStart uint64    `json:"bufferStart"`
	BufferEnd   uint64    `json:"bufferEnd"`
}

// Hello opens every connection.
type Hello struct {
	Versions []int  `json:"versions"`
	Role     Role   `json:"role"`
	Client   string `json:"client,omitempty"`
}

// HelloAck answers Hello.
type HelloAck struct {
	Version int         `json:"version"`
	Session SessionInfo `json:"session"`
}

// Error reports a protocol error; the host closes the connection after it.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Attach starts output to a client from an offset, with the client's size.
type Attach struct {
	From uint64 `json:"from"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// Output is terminal output starting at an absolute offset.
type Output struct {
	Offset uint64
	Data   []byte
}

// Reset tells a client to clear its screen; the next Output starts at a clean point.
type Reset struct{}

// Input is keyboard input from a client.
type Input struct{ Data []byte }

// Resize reports a client's terminal size.
type Resize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// Active says the device was typed or tapped in.
type Active struct{}

// Detach ends a client's attachment.
type Detach struct{}

// State reports a session state change to control connections.
type State struct {
	State       string    `json:"state"`
	Prev        string    `json:"prev"`
	Reason      string    `json:"reason"`
	At          time.Time `json:"at"`
	LastInputAt time.Time `json:"lastInputAt,omitzero"`
	Clients     int       `json:"clients"`
	Turns       int       `json:"turns"`
}

// Exit reports that the agent exited.
type Exit struct {
	Code   int       `json:"code"`
	Signal string    `json:"signal,omitempty"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

// Kill asks the host to stop the agent.
type Kill struct{}

// Close asks the host to end the session without lingering.
type Close struct{}

// HookEvent is one event from the hook reporter. Payload is compact JSON.
type HookEvent struct {
	Source  string          `json:"source"`
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload"`
}

func (Hello) Type() Type     { return THello }
func (HelloAck) Type() Type  { return THelloAck }
func (Error) Type() Type     { return TError }
func (Attach) Type() Type    { return TAttach }
func (Output) Type() Type    { return TOutput }
func (Reset) Type() Type     { return TReset }
func (Input) Type() Type     { return TInput }
func (Resize) Type() Type    { return TResize }
func (Active) Type() Type    { return TActive }
func (Detach) Type() Type    { return TDetach }
func (State) Type() Type     { return TState }
func (Exit) Type() Type      { return TExit }
func (Kill) Type() Type      { return TKill }
func (Close) Type() Type     { return TClose }
func (HookEvent) Type() Type { return THookEvent }

// EncodePayload returns the payload bytes of m.
func EncodePayload(m Message) ([]byte, error) {
	switch v := m.(type) {
	case Output:
		if v.Offset >= MaxOffset {
			return nil, perr(CodeBadMessage, "offset %d out of range", v.Offset)
		}
		if 8+len(v.Data) > MaxFrame {
			return nil, perr(CodeTooLarge, "output of %d bytes", len(v.Data))
		}
		p := make([]byte, 8+len(v.Data))
		binary.BigEndian.PutUint64(p, v.Offset)
		copy(p[8:], v.Data)
		return p, nil
	case Input:
		if len(v.Data) > MaxFrame {
			return nil, perr(CodeTooLarge, "input of %d bytes", len(v.Data))
		}
		return append([]byte(nil), v.Data...), nil
	case Reset, Active, Detach, Kill, Close:
		return nil, nil
	case Hello, HelloAck, Error, Attach, Resize, State, Exit, HookEvent:
		if a, ok := v.(Attach); ok && a.From >= MaxOffset {
			return nil, perr(CodeBadMessage, "offset %d out of range", a.From)
		}
		if h, ok := v.(HookEvent); ok && !json.Valid(h.Payload) {
			return nil, perr(CodeBadMessage, "hook payload is not JSON")
		}
		p, err := marshalJSON(v)
		if err != nil {
			return nil, perr(CodeBadMessage, "encode %s: %v", m.Type(), err)
		}
		if len(p) > MaxJSON {
			return nil, perr(CodeTooLarge, "%s payload of %d bytes", m.Type(), len(p))
		}
		return p, nil
	}
	return nil, perr(CodeBadMessage, "unknown message %T", m)
}

// Encode returns the whole frame for m.
func Encode(m Message) ([]byte, error) {
	p, err := EncodePayload(m)
	if err != nil {
		return nil, err
	}
	f := make([]byte, headerSize+len(p))
	f[0] = byte(m.Type())
	binary.BigEndian.PutUint32(f[1:], uint32(len(p)))
	copy(f[headerSize:], p)
	return f, nil
}

// WriteFrame writes m to w as one frame.
func WriteFrame(w io.Writer, m Message) error {
	f, err := Encode(m)
	if err != nil {
		return err
	}
	_, err = w.Write(f)
	return err
}

// Decode turns a type and payload into a message.
func Decode(t Type, p []byte) (Message, error) {
	if len(p) > MaxFrame {
		return nil, perr(CodeTooLarge, "payload of %d bytes", len(p))
	}
	switch t {
	case TOutput:
		if len(p) < 8 {
			return nil, perr(CodeBadMessage, "short Output")
		}
		off := binary.BigEndian.Uint64(p)
		if off >= MaxOffset {
			return nil, perr(CodeBadMessage, "offset %d out of range", off)
		}
		return Output{Offset: off, Data: append([]byte{}, p[8:]...)}, nil
	case TInput:
		return Input{Data: append([]byte{}, p...)}, nil
	case TReset, TActive, TDetach, TKill, TClose:
		if len(p) != 0 {
			return nil, perr(CodeBadMessage, "%s must be empty", t)
		}
		switch t {
		case TReset:
			return Reset{}, nil
		case TActive:
			return Active{}, nil
		case TDetach:
			return Detach{}, nil
		case TKill:
			return Kill{}, nil
		}
		return Close{}, nil
	}
	if !t.Known() {
		return nil, perr(CodeBadMessage, "unknown message type 0x%02x", byte(t))
	}
	if len(p) > MaxJSON {
		return nil, perr(CodeTooLarge, "%s payload of %d bytes", t, len(p))
	}
	var m Message
	var err error
	switch t {
	case THello:
		var v Hello
		err = unmarshal(p, &v)
		if err == nil && (len(v.Versions) == 0 || !v.Role.Valid()) {
			err = errors.New("missing versions or unknown role")
		}
		m = v
	case THelloAck:
		var v HelloAck
		err = unmarshal(p, &v)
		m = v
	case TError:
		var v Error
		err = unmarshal(p, &v)
		m = v
	case TAttach:
		var v Attach
		err = unmarshal(p, &v)
		if err == nil && v.From >= MaxOffset {
			err = fmt.Errorf("offset %d out of range", v.From)
		}
		m = v
	case TResize:
		var v Resize
		err = unmarshal(p, &v)
		m = v
	case TState:
		var v State
		err = unmarshal(p, &v)
		m = v
	case TExit:
		var v Exit
		err = unmarshal(p, &v)
		m = v
	case THookEvent:
		var v HookEvent
		err = unmarshal(p, &v)
		if err == nil && len(v.Payload) == 0 {
			err = errors.New("missing payload")
		}
		m = v
	}
	if err != nil {
		return nil, perr(CodeBadMessage, "%s: %v", t, err)
	}
	return m, nil
}

// marshalJSON encodes without HTML escaping, so hook payloads pass through as written.
func marshalJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

func unmarshal(p []byte, v any) error {
	// Unknown fields are ignored on purpose (forward compatibility within version 1).
	return json.Unmarshal(p, v)
}

// ReadFrame reads one frame from r. A payload over MaxFrame is rejected
// before it is read.
func ReadFrame(r io.Reader) (Message, error) {
	var h [headerSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, perr(CodeBadFrame, "truncated header")
		}
		return nil, err // io.EOF between frames is a clean close
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > MaxFrame {
		return nil, perr(CodeTooLarge, "frame of %d bytes", n)
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return nil, perr(CodeBadFrame, "truncated payload: %v", err)
	}
	return Decode(Type(h[0]), p)
}

// ReadRaw reads one frame and returns it whole (header and payload) without
// decoding it. A payload over MaxFrame is rejected before it is read.
func ReadRaw(r io.Reader) ([]byte, error) {
	var h [headerSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, perr(CodeBadFrame, "truncated header")
		}
		return nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > MaxFrame {
		return nil, perr(CodeTooLarge, "frame of %d bytes", n)
	}
	f := make([]byte, headerSize+int(n))
	copy(f, h[:])
	if _, err := io.ReadFull(r, f[headerSize:]); err != nil {
		return nil, perr(CodeBadFrame, "truncated payload: %v", err)
	}
	return f, nil
}

// FrameType returns the type of msg if msg is exactly one well-formed frame.
func FrameType(msg []byte) (Type, bool) {
	if len(msg) < headerSize {
		return 0, false
	}
	n := binary.BigEndian.Uint32(msg[1:headerSize])
	if n > MaxFrame || int(n) != len(msg)-headerSize {
		return 0, false
	}
	return Type(msg[0]), true
}

// Negotiate returns the highest version present in both lists.
func Negotiate(ours, theirs []int) (int, error) {
	best := 0
	for _, a := range ours {
		for _, b := range theirs {
			if a == b && a > best {
				best = a
			}
		}
	}
	if best == 0 {
		return 0, perr(CodeBadVersion, "no common version (ours %v, theirs %v)", ours, theirs)
	}
	return best, nil
}

// Equal reports whether two messages are the same (used by tests and vectors).
func Equal(a, b Message) bool {
	if a == nil || b == nil || a.Type() != b.Type() {
		return a == nil && b == nil
	}
	fa, err1 := Encode(a)
	fb, err2 := Encode(b)
	return err1 == nil && err2 == nil && bytes.Equal(fa, fb)
}

package sessions_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/sessions"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

// fakeBrowser is an in-memory WebSocket.
type fakeBrowser struct {
	in     chan []byte
	mu     sync.Mutex
	out    [][]byte
	code   int
	closed chan struct{}
	once   sync.Once
}

func newBrowser(msgs [][]byte) *fakeBrowser {
	b := &fakeBrowser{in: make(chan []byte, len(msgs)), closed: make(chan struct{})}
	for _, m := range msgs {
		b.in <- m
	}
	return b
}

func (b *fakeBrowser) Read(ctx context.Context) ([]byte, error) {
	select {
	case m := <-b.in:
		return m, nil
	case <-b.closed:
		return nil, errors.New("closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *fakeBrowser) Write(_ context.Context, m []byte) error {
	select {
	case <-b.closed:
		return errors.New("closed")
	default:
	}
	b.mu.Lock()
	b.out = append(b.out, append([]byte(nil), m...))
	b.mu.Unlock()
	return nil
}

func (b *fakeBrowser) Close(code int, _ string) error {
	b.once.Do(func() {
		b.mu.Lock()
		b.code = code
		b.mu.Unlock()
		close(b.closed)
	})
	return nil
}

// browserMsg returns a message from the browser: a frame of any type code,
// or a malformed one (truncated, two frames, wrong length).
func browserMsg() *rapid.Generator[[]byte] {
	return rapid.Custom(func(t *rapid.T) []byte {
		allowed := rapid.SampledFrom([]byte{0x13, 0x14, 0x15, 0x16})
		known := rapid.SampledFrom([]byte{0x01, 0x02, 0x03, 0x10, 0x11, 0x12, 0x20, 0x21, 0x22, 0x23, 0x30}) // every other known type
		ty := rapid.OneOf(allowed, allowed, known, known, rapid.Byte()).Draw(t, "type")
		// Sizes, not random bytes, for large payloads: up to the 1 MiB frame limit.
		n := rapid.OneOf(rapid.IntRange(0, 64), rapid.IntRange(0, 64), rapid.SampledFrom([]int{64 << 10, 1 << 20})).Draw(t, "size")
		payload := bytes.Repeat([]byte{byte(n)}, n)
		f := make([]byte, 5+len(payload))
		f[0] = ty
		binary.BigEndian.PutUint32(f[1:], uint32(len(payload)))
		copy(f[5:], payload)
		switch rapid.IntRange(0, 9).Draw(t, "shape") {
		case 0:
			return f[:rapid.IntRange(0, len(f)-1).Draw(t, "cut")]
		case 1:
			return append(f, f...)
		case 2:
			binary.BigEndian.PutUint32(f[1:], uint32(len(payload)+1))
		}
		return f
	})
}

// modelAllowed is design 1.5 written out: exactly one frame (5-byte header,
// big-endian length equal to the rest, at most 1 MiB) of type Input (0x13),
// Resize (0x14), Active (0x15) or Detach (0x16).
func modelAllowed(m []byte) bool {
	if len(m) < 5 {
		return false
	}
	n := int(m[1])<<24 | int(m[2])<<16 | int(m[3])<<8 | int(m[4])
	if n != len(m)-5 || n > 1<<20 {
		return false
	}
	return m[0] >= 0x13 && m[0] <= 0x16
}

// D9: host frames reach the browser byte-identical and in order; browser
// frames reach the host byte-identical and in order while allowed; the first
// other one closes with 4400 and nothing after it is forwarded.
func TestPropBridge(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		hostMsgs := rapid.SliceOfN(testgen.Message(), 0, 6).Draw(t, "host")
		fromBrowser := rapid.SliceOfN(browserMsg(), 0, 8).Draw(t, "browser")
		var wantToHost [][]byte
		wantToHostBytes := 0
		blocked := false
		for _, m := range fromBrowser {
			if !modelAllowed(m) {
				blocked = true
				break
			}
			wantToHost = append(wantToHost, m)
			wantToHostBytes += len(m)
		}
		daemonSide, hostSide := net.Pipe()
		b := newBrowser(fromBrowser)
		var gotAtHost bytes.Buffer
		hostDone := make(chan struct{})
		hostReceived := make(chan struct{})
		if wantToHostBytes == 0 {
			close(hostReceived)
		}
		go func() { // the host: read what the daemon forwards
			defer close(hostDone)
			buf := make([]byte, 64<<10)
			for {
				n, err := hostSide.Read(buf)
				previousLen := gotAtHost.Len()
				gotAtHost.Write(buf[:n])
				if previousLen < wantToHostBytes && gotAtHost.Len() >= wantToHostBytes {
					close(hostReceived)
				}
				if err != nil {
					return
				}
			}
		}()
		var hostFrames [][]byte
		writeDone := make(chan struct{})
		go func() { // the host: send its frames
			defer close(writeDone)
			for _, m := range hostMsgs {
				f, _ := protocol.Encode(m)
				hostFrames = append(hostFrames, f)
				if _, err := hostSide.Write(f); err != nil {
					return
				}
			}
			if !blocked {
				select {
				case <-hostReceived:
				case <-time.After(5 * time.Second):
				}
				hostSide.Close()
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sessions.Bridge(ctx, b, daemonSide)
		<-writeDone
		hostSide.Close()
		<-hostDone

		var want bytes.Buffer
		for _, f := range wantToHost {
			want.Write(f)
		}
		if !bytes.Equal(gotAtHost.Bytes(), want.Bytes()) {
			t.Fatalf("host got %d bytes, want %d (blocked %v)", gotAtHost.Len(), want.Len(), blocked)
		}
		b.mu.Lock()
		out, code := b.out, b.code
		b.mu.Unlock()
		if blocked && code != sessions.CloseNotAllowed {
			t.Fatalf("close code %d, want 4400", code)
		}
		if !blocked && code == sessions.CloseNotAllowed {
			t.Fatal("closed with 4400 without a disallowed frame")
		}
		if len(out) > len(hostFrames) || (!blocked && len(out) != len(hostFrames)) {
			t.Fatalf("browser got %d frames of %d (blocked %v)", len(out), len(hostFrames), blocked)
		}
		for i := range out {
			if !bytes.Equal(out[i], hostFrames[i]) {
				t.Fatalf("host frame %d changed on the way", i)
			}
		}
	})
}

// D18: the delay is min(2^k, 30) s, never decreases, and is 1 s after a reset.
func TestPropBackoff(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		k := 0
		prev := time.Duration(0)
		for _, reset := range rapid.SliceOfN(rapid.Bool(), 1, 100).Draw(t, "steps") {
			if reset {
				k, prev = 0, 0
				if sessions.Backoff(0) != time.Second {
					t.Fatal("not 1 s after a reset")
				}
				continue
			}
			d := sessions.Backoff(k)
			want := 30 * time.Second
			if k < 5 {
				want = min(time.Duration(1<<k)*time.Second, want)
			}
			if d != want || d < prev {
				t.Fatalf("Backoff(%d) = %v, want %v (previous %v)", k, d, want, prev)
			}
			prev = d
			k++
		}
	})
}

// Every type code, with a correct, a short and a long length field, against
// the independent model (the type space is small enough to cover fully).
func TestAllowedFromBrowserAllTypes(t *testing.T) {
	for ty := 0; ty < 256; ty++ {
		for _, n := range []int{0, 3, 1 << 20} {
			f := make([]byte, 5+n)
			f[0] = byte(ty)
			binary.BigEndian.PutUint32(f[1:], uint32(n))
			for _, msg := range [][]byte{f, f[:len(f)-1], append(append([]byte(nil), f...), 0)} {
				if got, want := sessions.AllowedFromBrowser(msg), modelAllowed(msg); got != want {
					t.Fatalf("type 0x%02x, %d bytes: %v, model %v", ty, len(msg), got, want)
				}
			}
		}
	}
}

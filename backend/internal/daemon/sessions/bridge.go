package sessions

import (
	"context"
	"io"

	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

// CloseNotAllowed is the WebSocket close code for a frame the browser may not send.
const CloseNotAllowed = 4400

// Browser is one terminal WebSocket: one protocol frame per binary message.
type Browser interface {
	Read(ctx context.Context) ([]byte, error)
	Write(ctx context.Context, msg []byte) error
	Close(code int, reason string) error
}

// AllowedFromBrowser reports whether msg is exactly one frame of a type the
// browser may send: Input, Resize, Active or Detach (design 1.5).
func AllowedFromBrowser(msg []byte) bool {
	t, ok := protocol.FrameType(msg)
	if !ok {
		return false
	}
	switch t {
	case protocol.TInput, protocol.TResize, protocol.TActive, protocol.TDetach:
		return true
	}
	return false
}

// Bridge copies frames between a browser and a host client connection
// without re-encoding them, until either side ends. The first browser
// message that isn't allowed closes the WebSocket with 4400; nothing after
// it is forwarded.
func Bridge(ctx context.Context, b Browser, host io.ReadWriteCloser) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 2)
	go func() { // host -> browser
		for {
			f, err := protocol.ReadRaw(host)
			if err != nil {
				done <- nil
				return
			}
			if err := b.Write(ctx, f); err != nil {
				done <- err
				return
			}
		}
	}()
	go func() { // browser -> host
		for {
			msg, err := b.Read(ctx)
			if err != nil {
				done <- nil
				return
			}
			if !AllowedFromBrowser(msg) {
				b.Close(CloseNotAllowed, "not_allowed")
				done <- nil
				return
			}
			if _, err := host.Write(msg); err != nil {
				done <- err
				return
			}
		}
	}()
	err := <-done
	host.Close()
	b.Close(1000, "")
	cancel()
	<-done
	return err
}

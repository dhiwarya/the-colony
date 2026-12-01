package sessions

import (
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/platform"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

// Backoff returns the delay before redial attempt k (0-based): min(2^k, 30) seconds.
func Backoff(k int) time.Duration {
	if k < 0 {
		k = 0
	}
	if k >= 5 {
		return 30 * time.Second
	}
	return min(time.Duration(1<<k)*time.Second, 30*time.Second)
}

// hostConn is the daemon side of the local protocol (C7).
type hostConn struct {
	net.Conn
	ack     protocol.HelloAck
	wmu     sync.Mutex
	version int
}

func (c *hostConn) send(m protocol.Message) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.Conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	defer c.Conn.SetWriteDeadline(time.Time{})
	return protocol.WriteFrame(c.Conn, m)
}

// dialHost connects to a session host and does the handshake.
func dialHost(p platform.Platform, addr string, role protocol.Role, client string, timeout time.Duration) (*hostConn, error) {
	nc, err := p.Dial(addr, timeout)
	if err != nil {
		return nil, err
	}
	nc.SetDeadline(time.Now().Add(timeout + 2*time.Second))
	if err := protocol.WriteFrame(nc, protocol.Hello{Versions: protocol.Supported, Role: role, Client: client}); err != nil {
		nc.Close()
		return nil, err
	}
	m, err := protocol.ReadFrame(nc)
	if err != nil {
		nc.Close()
		return nil, err
	}
	switch v := m.(type) {
	case protocol.HelloAck:
		nc.SetDeadline(time.Time{})
		return &hostConn{Conn: nc, ack: v, version: v.Version}, nil
	case protocol.Error:
		nc.Close()
		return nil, fmt.Errorf("host refused: %s: %s", v.Code, v.Message)
	}
	nc.Close()
	return nil, fmt.Errorf("unexpected %s from host", m.Type())
}

// socketGone reports whether the host's socket file is gone, or is left over
// from a host that no longer listens (it is removed then).
func socketGone(p platform.Platform, addr string) bool {
	if _, err := os.Lstat(addr); errors.Is(err, os.ErrNotExist) {
		return true
	}
	c, err := p.Dial(addr, 500*time.Millisecond)
	if err == nil {
		c.Close()
		return false
	}
	if isRefused(err) {
		os.Remove(addr)
		return true
	}
	return false
}

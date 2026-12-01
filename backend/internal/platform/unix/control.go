//go:build darwin || linux

package unix

import (
	"errors"
	"net"
)

var errNotUnix = errors.New("not a unix socket")

// control runs f with the socket's file descriptor.
func control(c net.Conn, f func(fd int) error) error {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return errNotUnix
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := raw.Control(func(fd uintptr) { ferr = f(int(fd)) }); err != nil {
		return err
	}
	return ferr
}

//go:build linux

package unix

import (
	"net"

	"golang.org/x/sys/unix"
)

// MaxSocketPath is the longest Unix socket path: sun_path holds 108 bytes
// including the terminating NUL.
const MaxSocketPath = 107

const osName = "Linux"

// PeerUID returns the user ID of the process on the other end of a Unix socket.
func PeerUID(c net.Conn) (int, error) {
	uid := -1
	err := control(c, func(fd int) error {
		u, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil {
			uid = int(u.Uid)
		}
		return err
	})
	return uid, err
}

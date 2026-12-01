//go:build darwin

package unix

import (
	"net"

	"golang.org/x/sys/unix"
)

// MaxSocketPath is the longest Unix socket path: sun_path holds 104 bytes
// including the terminating NUL.
const MaxSocketPath = 103

const osName = "macOS"

// PeerUID returns the user ID of the process on the other end of a Unix socket.
func PeerUID(c net.Conn) (int, error) {
	uid := -1
	err := control(c, func(fd int) error {
		x, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if err == nil {
			uid = int(x.Uid)
		}
		return err
	})
	return uid, err
}

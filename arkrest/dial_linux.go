package arkrest

import "syscall"

const (
	// tcpUserTimeout is TCP_USER_TIMEOUT, which package syscall lacks on some
	// architectures.
	tcpUserTimeout = 0x12
	// unackedTimeout is in milliseconds, as long as the keep-alive probes of
	// newTransport take to give up.
	unackedTimeout = 60_000
)

// dialControl ends a connection whose peer has acknowledged nothing for
// unackedTimeout. Linux sends no keep-alive probe while sent data is
// unacknowledged, and repeats that data for about 15 minutes by default.
func dialControl(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		// Without the option the connection works, it only fails later.
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout, unackedTimeout)
	})
}

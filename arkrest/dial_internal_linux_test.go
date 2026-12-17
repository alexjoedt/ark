package arkrest

import (
	"net"
	"net/http/httptest"
	"syscall"
	"testing"
)

func TestOwnTransportBoundsUnacknowledgedData(t *testing.T) {
	srv := httptest.NewServer(nil)
	defer srv.Close()
	conn, err := newTransport().DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var got int
	var optErr error
	if err := raw.Control(func(fd uintptr) {
		got, optErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout)
	}); err != nil {
		t.Fatal(err)
	}
	if optErr != nil || got != unackedTimeout {
		t.Errorf("TCP_USER_TIMEOUT = %d, %v, want %d", got, optErr, unackedTimeout)
	}
}

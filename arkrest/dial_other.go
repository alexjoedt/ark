//go:build !linux

package arkrest

import "syscall"

// dialControl leaves a peer that acknowledges nothing to the retransmission
// limit of the system.
func dialControl(_, _ string, _ syscall.RawConn) error { return nil }

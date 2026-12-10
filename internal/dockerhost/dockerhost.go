// Package dockerhost holds the test for a Docker daemon address that arkprofile
// uses; arkdocker, a separate module, keeps its own copy.
package dockerhost

import "strings"

// IsSSH reports whether the daemon address uses ssh://, which ark refuses.
// Case and surrounding space are ignored.
func IsSSH(addr string) bool {
	addr = strings.TrimSpace(addr)
	return len(addr) >= 6 && strings.EqualFold(addr[:6], "ssh://")
}

//go:build linux || darwin

package arkfs

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// readXattrs returns every extended attribute of path that the process can
// read, never following a symlink as the last component: the walk calls it
// after its lstat, and a link swapped in since must not lend the attributes of
// its target. A symlink in place of a directory above it is followed. A
// filesystem without xattr support, or an attribute in a privileged namespace
// (security.*, trusted.*), yields nothing instead of failing the backup — a
// missing attribute is not worth losing the file over.
//
// The calls come from x/sys/unix rather than stdlib syscall: darwin has no
// xattr wrappers in stdlib.
func readXattrs(path string) (map[string][]byte, error) {
	size, err := unix.Llistxattr(path, nil)
	if err != nil {
		if isXattrSoftError(err) {
			return nil, nil //nolint:nilnil // a nil map is "no attributes"
		}
		return nil, fmt.Errorf("arkfs: list xattrs of %s: %w", path, err)
	}
	if size == 0 {
		return nil, nil //nolint:nilnil // a nil map is "no attributes"
	}

	buf := make([]byte, size)
	size, err = unix.Llistxattr(path, buf)
	if err != nil {
		if isXattrSoftError(err) {
			return nil, nil //nolint:nilnil // a nil map is "no attributes"
		}
		return nil, fmt.Errorf("arkfs: list xattrs of %s: %w", path, err)
	}

	var xattrs map[string][]byte
	for name := range strings.SplitSeq(string(buf[:size]), "\x00") {
		if name == "" {
			continue
		}
		value, ok := getXattr(path, name)
		if !ok {
			continue // unreadable attribute, keep the rest
		}
		if xattrs == nil {
			xattrs = make(map[string][]byte)
		}
		xattrs[name] = value
	}
	return xattrs, nil
}

// getXattr reads one attribute. ok is false when it cannot be read, which is
// routine for security.* and trusted.* without privileges.
func getXattr(path, name string) ([]byte, bool) {
	size, err := unix.Lgetxattr(path, name, nil)
	if err != nil {
		return nil, false
	}
	if size == 0 {
		return []byte{}, true
	}
	buf := make([]byte, size)
	size, err = unix.Lgetxattr(path, name, buf)
	if err != nil {
		return nil, false
	}
	return buf[:size], true
}

// rootXattr reports whether name lies in a namespace only root writes:
// security.* and trusted.* on Linux.
func rootXattr(name string) bool {
	return strings.HasPrefix(name, "security.") || strings.HasPrefix(name, "trusted.")
}

// writeXattrs restores extended attributes of the open file or directory fd
// and notes in u each one it could not set, a target filesystem without
// xattrs included. Without root the attributes only root writes (rootXattr)
// are not tried: like an owner, they are left out of an unprivileged restore.
func writeXattrs(fd int, xattrs map[string][]byte, u *unset) {
	root := os.Geteuid() == 0
	for _, name := range slices.Sorted(maps.Keys(xattrs)) {
		if !root && rootXattr(name) {
			continue
		}
		u.add("xattr "+name, unix.Fsetxattr(fd, name, xattrs[name], 0))
	}
}

// isXattrSoftError reports whether err means "this filesystem or this process
// has no xattrs here", as opposed to a real I/O failure.
func isXattrSoftError(err error) bool {
	return errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.EPERM) ||
		errors.Is(err, unix.EACCES)
}

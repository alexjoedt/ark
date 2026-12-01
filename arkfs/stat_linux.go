package arkfs

import (
	"errors"
	"os"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func changeTime(stat *syscall.Stat_t) time.Time { return time.Unix(stat.Ctim.Unix()) }

// dataless is nil: Linux has no dataless files, so the walk reads no info for
// the cloud check.
var dataless func(os.FileInfo) bool

// mknodAt makes the fifo or device node name in the directory dirfd.
func mknodAt(dirfd int, name, _ string, mode uint32, dev int) error {
	return unix.Mknodat(dirfd, name, mode, dev)
}

// chmodAt sets the mode of name in the directory dirfd, never of what a
// symlink there points at.
func chmodAt(dirfd int, name string, mode uint32) error {
	err := unix.Fchmodat(dirfd, name, mode, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.EOPNOTSUPP) {
		err = chmodPinned(dirfd, name, mode) // Linux before 6.6 has no fchmodat2
	}
	return err
}

// chmodPinned sets the mode of the inode that an O_PATH descriptor of name
// pins, through /proc, as glibc does for a chmod that follows no symlink.
func chmodPinned(dirfd int, name string, mode uint32) error {
	fd, err := openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Chmod("/proc/self/fd/"+strconv.Itoa(fd), mode)
}

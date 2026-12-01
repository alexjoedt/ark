package arkfs

import (
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func changeTime(stat *syscall.Stat_t) time.Time { return time.Unix(stat.Ctimespec.Unix()) }

const sfDataless = 0x40000000 // SF_DATALESS in <sys/stat.h>

func dataless(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Flags&sfDataless != 0
}

// searchOnly opens a directory that the user may search and not read.
const searchOnly = unix.O_SEARCH

// mknodAt makes the fifo or device node name in the directory dirfd, which
// is the parent of path. darwin offers no mknodat through x/sys/unix, so the
// node is made by path, right after the caller opened dirfd component by
// component, and then looked up in dirfd: a node that is not there went
// through a symlink someone put on the path meanwhile. It stays there: a
// removal by path would follow the same symlink, or another one.
func mknodAt(dirfd int, name, path string, mode uint32, dev int) error {
	var err error
	if mode&unix.S_IFMT == unix.S_IFIFO {
		err = unix.Mkfifo(path, mode&^unix.S_IFMT)
	} else {
		err = unix.Mknod(path, mode, dev)
	}
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("the node is not in the directory it was made for: %w", err)
	}
	return nil
}

// chmodAt sets the mode of name in the directory dirfd, never of what a
// symlink there points at.
func chmodAt(dirfd int, name string, mode uint32) error {
	return unix.Fchmodat(dirfd, name, mode, unix.AT_SYMLINK_NOFOLLOW)
}

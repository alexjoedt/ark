package arklocal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// syncfs and sync are the system calls behind syncFS; tests swap them.
var (
	syncfs  = unix.Syncfs
	syncAll = unix.Sync
)

// syncFS flushes the filesystem that holds root. Tests swap it to observe the
// calls. A filesystem without syncfs falls back to the global sync: ENOSYS
// from an old kernel, EOPNOTSUPP or EINVAL from a FUSE or network filesystem
// that answers its sync hook that way. Any other error, EIO at writeback
// included, is returned.
var syncFS = func(root *os.File) error {
	var err error
	conn, cerr := root.SyscallConn()
	if cerr == nil {
		// Control holds a reference on the descriptor, so a Close waits.
		cerr = conn.Control(func(fd uintptr) { err = syncfs(int(fd)) })
	}
	if cerr != nil {
		// poll.ErrFileClosing does not match fs.ErrClosed; Stat reports it.
		if _, serr := root.Stat(); errors.Is(serr, fs.ErrClosed) {
			cerr = fs.ErrClosed
		}
		return fmt.Errorf("arklocal: syncfs %s: %w", root.Name(), cerr)
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) {
		syncAll()
		return nil
	}
	if err != nil {
		return fmt.Errorf("arklocal: syncfs %s: %w", root.Name(), err)
	}
	return nil
}

//go:build linux || darwin

package arkfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark"
)

func fileOwner(fi os.FileInfo) (uid, gid int) {
	if stat, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(stat.Uid), int(stat.Gid)
	}
	return 0, 0
}

// errNoRoot is the owner result of an entry restored without root that does
// not belong to its stored owner: nobody asked for another one.
var errNoRoot = errors.New("arkfs: owner not set without root")

// mayChown reports whether a restore may give a file the owner uid and the
// group gid: root may give any, anybody else a file of their own to their
// effective or one of their supplementary groups.
func mayChown(uid, gid int) bool {
	if os.Geteuid() == 0 {
		return true
	}
	if uid != os.Geteuid() {
		return false
	}
	if gid == os.Getegid() {
		return true
	}
	groups, err := os.Getgroups()
	return err == nil && slices.Contains(groups, gid)
}

// fchown sets the owner of the open file fd when the restore may (mayChown).
// Otherwise, or when the filesystem refuses a chown without root (refused), it
// reports errNoRoot unless the file already has that owner and group. A user
// who holds CAP_CHOWN without uid 0 is not tried.
func fchown(fd, uid, gid int) error {
	if mayChown(uid, gid) {
		if err := setOwner(fd, uid, gid); !refused(err) {
			return err
		}
	}
	var st unix.Stat_t
	return unowned(unix.Fstat(fd, &st), &st, uid, gid)
}

// fchownat is fchown for name in the directory parent, never through a
// symlink under that name.
func fchownat(parent int, name string, uid, gid int) error {
	if mayChown(uid, gid) {
		if err := unix.Fchownat(parent, name, uid, gid, unix.AT_SYMLINK_NOFOLLOW); !refused(err) {
			return err
		}
	}
	var st unix.Stat_t
	return unowned(unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW), &st, uid, gid)
}

// refused reports whether err is a chown that a filesystem refused to a user
// without root, as vfat, exFAT, NFS with root_squash and some FUSE
// filesystems do. Such a restore stays as quiet as one that never tried.
func refused(err error) bool {
	return err != nil && os.Geteuid() != 0 &&
		(errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP))
}

// unowned returns errNoRoot unless st, read with the result statErr, shows
// the owner uid and the group gid. A failed stat is returned as it is: the
// owner is unknown, not merely left alone.
func unowned(statErr error, st *unix.Stat_t, uid, gid int) error {
	switch {
	case statErr != nil:
		return fmt.Errorf("stat: %w", statErr)
	case int(st.Uid) == uid && int(st.Gid) == gid:
		return nil
	default:
		return errNoRoot
	}
}

// ownedMode returns mode as an entry other than a directory may carry it
// once its owner was set, best effort, with the result owner: changing the
// owner requires root, and without root it is not tried (errNoRoot). Setuid and setgid name the owner and the group, so they
// are dropped when those could not be set, as cp does: a restored file must
// not hand the restoring user's identity to whoever runs it. A directory
// keeps them: setgid there only passes the directory's group to new children,
// and nothing runs as it.
func ownedMode(owner error, mode os.FileMode) os.FileMode {
	if owner != nil {
		return mode &^ (os.ModeSetuid | os.ModeSetgid)
	}
	return mode
}

// inodeKey identifies the inode behind a path. Two paths with the same key are
// names for the same file, which is what makes the second one a hardlink.
type inodeKey struct {
	dev, ino uint64
}

// fileID returns the inode key of fi, how many names that inode carries, and
// whether the platform exposes the numbers at all.
func fileID(fi os.FileInfo) (inodeKey, uint64, bool) {
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return inodeKey{}, 0, false
	}
	//nolint:unconvert // field widths differ per platform
	dev, ino, nlink := uint64(stat.Dev), uint64(stat.Ino), uint64(stat.Nlink)
	return inodeKey{dev: dev, ino: ino}, nlink, true
}

// leaseWait bounds the wait for a lease on the file to break. Linux takes a
// lease from a holder who keeps it after /proc/sys/fs/lease-break-time, 45 s
// unless the host raised it.
const (
	leaseWait = time.Minute
	leasePoll = 20 * time.Millisecond
)

// openWalked opens the regular file that the walk saw at path as walked.
// Whatever else sits under the name by now, or nothing, is an error wrapping
// ark.ErrEntryChanged, and none of its content is read: O_NOFOLLOW refuses a
// symlink as the last component, O_NONBLOCK returns at once from a fifo
// without a writer, and the inode compare catches a file of the same type,
// also when a directory above it was swapped after the walk saw the file. It
// does not catch a directory that was a symlink already when the walk went
// through it: the walk itself resolves its paths by name.
//
// O_NONBLOCK also fails the open of a file under a lease (a Samba oplock)
// instead of waiting for the holder. That first open starts the lease break,
// so the open is tried again until it breaks, ctx ends or leaseWait is over.
// The flag is cleared once the file is known to be regular.
func openWalked(ctx context.Context, path string, walked os.FileInfo) (*os.File, error) {
	changed := func(what string) error {
		return fmt.Errorf("arkfs: open %s: %s: %w", path, what, ark.ErrEntryChanged)
	}
	var f *os.File
	var err error
	for deadline := time.Now().Add(leaseWait); ; {
		f, err = os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("arkfs: open %s: %w", path, ctx.Err())
		case <-time.After(leasePoll):
		}
	}
	switch {
	case errors.Is(err, unix.ELOOP):
		return nil, changed("its path holds a symlink now")
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return nil, changed("it is gone")
	case errors.Is(err, unix.ENXIO):
		return nil, changed("it is no longer a regular file")
	case errors.Is(err, fs.ErrPermission):
		return nil, leftOutError("open", path, err)
	case err != nil:
		return nil, fmt.Errorf("arkfs: open %s: %w", path, err)
	}
	now, err := f.Stat()
	if err == nil && now.Mode().IsRegular() && os.SameFile(walked, now) {
		if err = setBlocking(f); err == nil {
			return f, nil
		}
	}
	_ = f.Close()
	switch {
	case err != nil:
		return nil, fmt.Errorf("arkfs: open %s: %w", path, err)
	case !now.Mode().IsRegular():
		return nil, changed("it is no longer a regular file")
	default:
		return nil, changed("another file took its place")
	}
}

// changedSince reports whether the file now differs from what the walk saw in
// size or mtime, or with ctime set in its ctime.
func changedSince(walked, now os.FileInfo, ctime bool) bool {
	if walked.Size() != now.Size() || !walked.ModTime().Equal(now.ModTime()) {
		return true
	}
	if !ctime {
		return false
	}
	wc, _ := changeID(walked)
	nc, _ := changeID(now)
	return !wc.Equal(nc)
}

// setBlocking clears O_NONBLOCK on f, so that no file system answers a read
// with EAGAIN.
func setBlocking(f *os.File) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := conn.Control(func(fd uintptr) { ferr = unix.SetNonblock(int(fd), false) }); err != nil {
		return err
	}
	if ferr != nil {
		return fmt.Errorf("clear O_NONBLOCK: %w", ferr)
	}
	return nil
}

// deviceNumbers returns the major and minor number of the device node fi.
func deviceNumbers(fi os.FileInfo) (major, minor uint32) {
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0
	}
	dev := uint64(stat.Rdev) //nolint:unconvert // int32 on darwin, its low bits are the number
	return unix.Major(dev), unix.Minor(dev)
}

// makeNode creates the fifo or device node of entry as name in the directory
// dirfd; path names it in errors. A device without the privilege to make one,
// or a node the target filesystem cannot hold, is ark.ErrEntrySkipped.
func makeNode(dirfd int, name, path string, entry ark.FileInfo) error {
	mode, dev := uint32(unix.S_IFIFO), uint64(0)
	if entry.Type != ark.FileTypeFifo {
		mode = unix.S_IFBLK
		if entry.Type == ark.FileTypeCharDevice {
			mode = unix.S_IFCHR
		}
		dev = unix.Mkdev(entry.DevMajor, entry.DevMinor)
		// mknod takes a 32-bit number: a larger one would make another device.
		if dev > math.MaxUint32 || unix.Major(dev) != entry.DevMajor || unix.Minor(dev) != entry.DevMinor {
			return fmt.Errorf("arkfs: create the %s %s: device number %d, %d does not fit this system (%w)",
				entry.Type, path, entry.DevMajor, entry.DevMinor, ark.ErrEntrySkipped)
		}
	}
	err := mknodAt(dirfd, name, path, mode|uint32(entry.Mode.Perm()), int(dev))
	switch {
	case err == nil:
		return nil
	case refusedNode(err):
		return fmt.Errorf("arkfs: create the %s %s: %w (%w)", entry.Type, path, err, ark.ErrEntrySkipped)
	default:
		return fmt.Errorf("arkfs: create the %s %s: %w", entry.Type, path, err)
	}
}

// refusedNode reports whether a mkfifo or mknod error means the node cannot
// exist here: no privilege for a device, or a filesystem such as vfat, exFAT
// or an SMB share that holds no such nodes.
func refusedNode(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP)
}

// changeID returns the ctime and inode number of fi, which a backup compares
// with the parent snapshot to trust that the file is unchanged.
func changeID(fi os.FileInfo) (time.Time, uint64) {
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, 0
	}
	return changeTime(stat), uint64(stat.Ino) //nolint:unconvert // field widths differ per platform
}

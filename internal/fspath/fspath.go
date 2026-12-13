// Package fspath answers path questions about the local file system that
// arkprofile and the CLI share.
package fspath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Within reports whether dir is parent or lies below it. Symlinks in both
// are followed and directories are compared by device and inode, so a name
// through a symlink matches the directory it points at. A dir or parent that
// does not exist is not within; any other stat error is returned.
func Within(dir, parent string) (bool, error) {
	pfi, err := os.Stat(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	d, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if d, err = filepath.Abs(d); err != nil {
		return false, err
	}
	for {
		fi, err := os.Stat(d)
		if err != nil {
			return false, err
		}
		if os.SameFile(fi, pfi) {
			return true, nil
		}
		up := filepath.Dir(d)
		if up == d {
			return false, nil
		}
		d = up
	}
}

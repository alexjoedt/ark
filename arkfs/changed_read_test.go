package arkfs_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
)

// changeSource runs change after the open of the entry at path and before its
// read, which is the gap a writer races while the backup reads the file.
type changeSource struct {
	ark.Source

	path   string
	change func() error
}

func (s changeSource) Walk(ctx context.Context, fn ark.WalkFunc) error {
	return s.Source.Walk(ctx, func(e ark.FileInfo, open func() (io.ReadCloser, error)) error {
		if e.Path != s.path || open == nil {
			return fn(e, open)
		}
		return fn(e, func() (io.ReadCloser, error) {
			rc, err := open()
			if err != nil {
				return nil, err
			}
			return rc, s.change()
		})
	})
}

func TestBackupWarnsOfAFileChangedWhileRead(t *testing.T) {
	later := time.Now().Add(-time.Hour)
	tests := []struct {
		name   string
		change func(path string) error
		want   string
	}{
		{"append", func(path string) error {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = f.WriteString(" and more")
			return err
		}, "walked"},
		{"rewrite of equal size", func(path string) error {
			if err := os.WriteFile(path, []byte("WALKED"), 0o600); err != nil {
				return err
			}
			return os.Chtimes(path, later, later)
		}, "WALKED"},
		// A change of the ctime alone is a warning too. This is confirmed and
		// frozen with the CLI contract: a backup that sees it exits 7.
		{"ctime only", func(path string) error {
			time.Sleep(20 * time.Millisecond) // timestamp granularity
			return os.Chmod(path, 0o640)
		}, "walked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			repo := openRepo(t)
			src, victim := swapTree(t)
			inner, err := arkfs.NewSource(src)
			if err != nil {
				t.Fatal(err)
			}
			snap, err := repo.Backup(ctx, changeSource{Source: inner, path: "victim", change: func() error {
				return tt.change(victim)
			}})
			if err != nil {
				t.Fatalf("Backup: %v, want a snapshot with a warning", err)
			}
			if len(snap.Warnings) != 1 {
				t.Fatalf("Warnings = %v, want one", snap.Warnings)
			}
			if w := snap.Warnings[0]; !errors.Is(w, ark.ErrEntryChanged) || !strings.HasPrefix(w.Error(), "victim: ") {
				t.Errorf("warning %q, want one naming victim and wrapping ErrEntryChanged", w)
			}
			dst := t.TempDir()
			if _, err := arkfs.Restore(ctx, repo, snap.ID, dst); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dst, "victim"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("stored %q, want %q", got, tt.want)
			}
		})
	}
}

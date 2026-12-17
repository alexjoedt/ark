package arklocal

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
)

func TestEmpty(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  bool
	}{
		{"empty dir", func(*testing.T, string) {}, true},
		{"foreign file", func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"subdir only", func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "keys"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "repo")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			b, err := New(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = b.Close() })
			tc.setup(t, dir)
			got, err := b.Empty(context.Background())
			if err != nil || got != tc.want {
				t.Fatalf("Empty = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestEmptyStopsOnACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newBackend(t).Empty(ctx); err == nil {
		t.Fatal("Empty on a cancelled context = nil error")
	}
}

// TestInitOverAForeignFile pins v1.1.0: Init does not refuse a directory that
// holds unrelated files; a caller asks Empty first.
func TestInitOverAForeignFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if empty, err := b.Empty(ctx); err != nil || empty {
		t.Fatalf("Empty before Init = %v, %v; want false", empty, err)
	}
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatalf("Init over a foreign file = %v, want nil", err)
	}
}

// TestEmptyRefusesAPathThatNoLongerNamesTheRoot covers a directory removed,
// replaced by a dangling link or by another directory (an unmounted
// mountpoint) after New: Init would write there, so Empty is an error.
func TestEmptyRefusesAPathThatNoLongerNamesTheRoot(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T, dir string)
		notExist bool
	}{
		{"removed", func(t *testing.T, dir string) {
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"dangling link", func(t *testing.T, dir string) {
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(filepath.Dir(dir), "gone"), dir); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"other directory", func(t *testing.T, dir string) {
			if err := os.Rename(dir, dir+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "repo")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			b, err := New(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = b.Close() })
			tc.setup(t, dir)
			got, err := b.Empty(context.Background())
			if err == nil {
				t.Fatalf("Empty = %v, nil; want an error", got)
			}
			if tc.notExist && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("Empty = %v; want fs.ErrNotExist", err)
			}
		})
	}
}

// TestCallsRefuseAReplacedDirectory puts another directory in the place of
// the opened one, as an unmount does, and then none at all.
func TestCallsRefuseAReplacedDirectory(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	h := ark.Handle{Type: ark.KeyFile, Name: "a"}
	missing := ark.Handle{Type: ark.SnapshotFile, Name: "b"}
	calls := func(state string, fail bool) {
		t.Helper()
		for name, call := range map[string]func() error{
			"Put":    func() error { return b.Put(ctx, h, strings.NewReader("x")) },
			"Delete": func() error { return b.Delete(ctx, h) },
			"Sync":   func() error { return b.Sync(ctx) },
			"List": func() error {
				return b.List(ctx, ark.SnapshotFile, func(ark.BlobInfo) error { return nil })
			},
			"ListAside": func() error { return b.ListAside(ctx, func(string) error { return nil }) },
			"Exists":    func() error { _, err := b.Exists(ctx, missing); return err },
			"Stat":      func() error { _, err := b.Stat(ctx, missing); return notMissing(err) },
			"Get":       func() error { _, err := b.Get(ctx, missing); return notMissing(err) },
		} {
			if err := call(); (err != nil) != fail {
				t.Errorf("%s: %s = %v, want an error: %v", state, name, err, fail)
			}
		}
	}
	calls("opened", false)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	calls("gone", true)
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a write created the directory anew: %v", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	calls("replaced", true)
	sub := filepath.Join(dir, ark.SnapshotFile.String())
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := b.List(ctx, ark.SnapshotFile, func(ark.BlobInfo) error { return nil }); err == nil {
		t.Error("List took the namespace of another directory for its own")
	}
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the replacement holds %v, %v; want nothing", entries, err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".old", dir); err != nil {
		t.Fatal(err)
	}
	calls("back", false)
}

// notMissing drops the answer that an object is missing.
func notMissing(err error) error {
	if errors.Is(err, ark.ErrObjectNotFound) {
		return nil
	}
	return err
}

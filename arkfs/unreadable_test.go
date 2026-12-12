package arkfs_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
)

// lockedTree builds a tree with a file, and with entries the walk may not
// read: a mode-000 file with a second name, a mode-000 directory with
// entries below it, and a directory that lists but cannot be searched.
func lockedTree(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file and searches a mode-000 directory")
	}
	src := t.TempDir()
	for _, dir := range []string{"locked/in", "nosearch/sub"} {
		if err := os.MkdirAll(filepath.Join(src, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"a", "x", "locked/in/c", "nosearch/d", "nosearch/sub/e"} {
		if err := os.WriteFile(filepath.Join(src, file), []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(src, "x"), filepath.Join(src, "xlink")); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{"x": 0, "locked": 0, "nosearch": 0o600} {
		if err := os.Chmod(filepath.Join(src, path), mode); err != nil {
			t.Fatal(err)
		}
		// TempDir cannot remove what it cannot list.
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(src, path), 0o700) })
	}
	return src
}

func snapshotPaths(t *testing.T, repo *ark.Repository, id ark.SnapshotID) []string {
	t.Helper()
	var paths []string
	err := repo.Walk(context.Background(), id, func(fi ark.FileInfo) error {
		paths = append(paths, fi.Path)
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	slices.Sort(paths)
	return paths
}

// TestBackupSkipsUnreadableEntries: a file that cannot be opened, a directory
// that cannot be listed and the children of one that cannot be searched each
// leave the snapshot with one warning; nothing below the unlisted directory
// is named, and the unsearchable one stays, empty. The scan passes over all
// of them without failing.
func TestBackupSkipsUnreadableEntries(t *testing.T) {
	ctx := context.Background()
	src := lockedTree(t)
	repo := openRepo(t)
	snap, err := arkfs.Backup(ctx, repo, src)
	if err != nil {
		t.Fatalf("Backup: %v, want a snapshot with warnings", err)
	}
	if got, want := snapshotPaths(t, repo, snap.ID), []string{"./", "a", "nosearch/"}; !slices.Equal(got, want) {
		t.Errorf("snapshot paths = %v, want %v", got, want)
	}
	want := []string{"locked", "nosearch/d", "nosearch/sub", "x", "xlink"}
	if len(snap.Warnings) != len(want) || int(snap.Stats.Warnings) != len(want) {
		t.Fatalf("Warnings = %v, Stats.Warnings = %d; want one each for %v", snap.Warnings, snap.Stats.Warnings, want)
	}
	for i, w := range snap.Warnings {
		if !errors.Is(w, ark.ErrEntryUnreadable) || !strings.HasPrefix(w.Error(), want[i]+": ") {
			t.Errorf("warning %d = %v, want one naming %s and wrapping ErrEntryUnreadable", i, w, want[i])
		}
		if want[i] != "xlink" && !errors.Is(w, fs.ErrPermission) {
			t.Errorf("warning %d = %v, want it to wrap the permission error", i, w)
		}
	}

	source, err := arkfs.NewSource(src)
	if err != nil {
		t.Fatal(err)
	}
	scanned := map[string]bool{}
	err = source.(ark.RewalkSource).Rewalk(ctx, func(e ark.FileInfo) error {
		scanned[e.Path] = true
		return nil
	})
	if err != nil {
		t.Fatalf("Rewalk: %v, want it to pass over what it cannot read", err)
	}
	if got, want := slices.Sorted(
		maps.Keys(scanned),
	), []string{
		".",
		"a",
		"locked",
		"nosearch",
		"x",
		"xlink",
	}; !slices.Equal(
		got,
		want,
	) {
		t.Errorf("Rewalk yielded %v, want %v", got, want)
	}
}

// TestBackupWarnsOfANameGoneBeforeItsLstat: a name the directory listing held
// and the lstat no longer finds is a change, not a failure.
func TestBackupWarnsOfANameGoneBeforeItsLstat(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	inner, err := arkfs.NewSource(src)
	if err != nil {
		t.Fatal(err)
	}
	repo := openRepo(t)
	// The walk lists the directory once, so b is gone when its turn comes.
	snap, err := repo.Backup(ctx, atSource{Source: inner, path: "a", do: func() {
		if err := os.Remove(filepath.Join(src, "b")); err != nil {
			t.Error(err)
		}
	}})
	if err != nil {
		t.Fatalf("Backup: %v, want a snapshot with a warning", err)
	}
	if got, want := snapshotPaths(t, repo, snap.ID), []string{"./", "a", "c"}; !slices.Equal(got, want) {
		t.Errorf("snapshot paths = %v, want %v", got, want)
	}
	if len(snap.Warnings) != 1 || !errors.Is(snap.Warnings[0], ark.ErrEntryChanged) ||
		!strings.HasPrefix(snap.Warnings[0].Error(), "b: ") {
		t.Errorf("Warnings = %v, want one naming b and wrapping ErrEntryChanged", snap.Warnings)
	}
}

// atSource runs do when the walk yields the entry at path.
type atSource struct {
	ark.Source

	path string
	do   func()
}

func (s atSource) Walk(ctx context.Context, fn ark.WalkFunc) error {
	return s.Source.Walk(ctx, func(e ark.FileInfo, open func() (io.ReadCloser, error)) error {
		if e.Path == s.path {
			s.do()
		}
		return fn(e, open)
	})
}

// TestBackupFailsOnAnUnreadableRoot: a root that cannot be listed is no entry
// to leave out. The backup fails and stores no snapshot.
func TestBackupFailsOnAnUnreadableRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists a mode-000 directory")
	}
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.Mkdir(src, 0); err != nil {
		t.Fatal(err)
	}
	repo := openRepo(t)
	if _, err := arkfs.Backup(ctx, repo, src); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Backup = %v, want the permission error", err)
	}
	snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{})
	if err != nil || len(snaps) != 0 {
		t.Errorf("Snapshots = %v, %v; want none", snaps, err)
	}
}

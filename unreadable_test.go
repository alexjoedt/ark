package ark_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
)

// TestBackupEntryUnreadable: an entry the source may not read leaves the
// snapshot with a warning that wraps ErrEntryUnreadable and the source's own
// error, whether a regular file's open says so or the source reports another
// entry through an open func. A hardlink to such a file goes with it and its
// warning wraps the same sentinel.
func TestBackupEntryUnreadable(t *testing.T) {
	denied := fmt.Errorf("open: %w: %w", fs.ErrPermission, ark.ErrEntryUnreadable)
	gone := fmt.Errorf("lstat: %w: %w", fs.ErrNotExist, ark.ErrEntryChanged)
	reported := func(path string, typ ark.FileType, err error) changeEntry {
		return changeEntry{info: ark.FileInfo{Path: path, Type: typ}, openErr: err}
	}
	tests := []struct {
		name      string
		entries   func() []changeEntry
		wantPaths []string
		wantWarn  []string // the path each warning names, in order
		wantIs    error
	}{
		{
			name: "file",
			entries: func() []changeEntry {
				x := changeFile("x", "secret")
				x.openErr = denied
				return []changeEntry{changeFile("a", "kept"), x}
			},
			wantPaths: []string{"a"},
			wantWarn:  []string{"x"},
			wantIs:    ark.ErrEntryUnreadable,
		},
		{
			name: "hardlink to an unreadable file",
			entries: func() []changeEntry {
				x := changeFile("x", "secret")
				x.openErr = denied
				return []changeEntry{changeFile("a", "kept"), x, changeLink("l", "x")}
			},
			wantPaths: []string{"a"},
			wantWarn:  []string{"x", "l"},
			wantIs:    ark.ErrEntryUnreadable,
		},
		{
			name: "directory",
			entries: func() []changeEntry {
				return []changeEntry{changeFile("a", "kept"), reported("locked", ark.FileTypeDirectory, denied)}
			},
			wantPaths: []string{"a"},
			wantWarn:  []string{"locked"},
			wantIs:    ark.ErrEntryUnreadable,
		},
		{
			name: "entry of unknown type",
			entries: func() []changeEntry {
				return []changeEntry{reported("d/child", "", denied), changeFile("a", "kept")}
			},
			wantPaths: []string{"a"},
			wantWarn:  []string{"d/child"},
			wantIs:    ark.ErrEntryUnreadable,
		},
		{
			name: "entry gone before the source read it",
			entries: func() []changeEntry {
				return []changeEntry{changeFile("a", "kept"), reported("vanished", "", gone)}
			},
			wantPaths: []string{"a"},
			wantWarn:  []string{"vanished"},
			wantIs:    ark.ErrEntryChanged,
		},
	}
	for _, tt := range tests {
		for _, concurrent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/concurrent=%v", tt.name, concurrent), func(t *testing.T) {
				ctx := context.Background()
				repo := openConcRepo(t, 4)
				snap, err := repo.Backup(ctx, &changeSource{concurrent: concurrent, entries: tt.entries()})
				if err != nil {
					t.Fatalf("Backup: %v", err)
				}
				got := snapshotPaths(t, repo, snap.ID)
				if paths := slices.Sorted(maps.Keys(got)); !slices.Equal(paths, tt.wantPaths) {
					t.Errorf("snapshot paths = %v, want %v", paths, tt.wantPaths)
				}
				if int(snap.Stats.Warnings) != len(tt.wantWarn) || len(snap.Warnings) != len(tt.wantWarn) {
					t.Fatalf("Stats.Warnings = %d, Warnings = %v; want %d",
						snap.Stats.Warnings, snap.Warnings, len(tt.wantWarn))
				}
				for i, w := range snap.Warnings {
					if !errors.Is(w, tt.wantIs) || !strings.HasPrefix(w.Error(), tt.wantWarn[i]+": ") {
						t.Errorf("warning %d = %v, want one naming %s and wrapping %v", i, w, tt.wantWarn[i], tt.wantIs)
					}
				}
				if errors.Is(tt.wantIs, ark.ErrEntryUnreadable) && !errors.Is(snap.Warnings[0], fs.ErrPermission) {
					t.Errorf("warning %v does not wrap the source's own error", snap.Warnings[0])
				}
				listed, err := repo.Snapshot(ctx, snap.ID)
				if err != nil {
					t.Fatalf("Snapshot: %v", err)
				}
				if int(listed.Stats.Warnings) != len(tt.wantWarn) {
					t.Errorf("read back: Stats.Warnings = %d, want %d", listed.Stats.Warnings, len(tt.wantWarn))
				}
			})
		}
	}
}

// readerSource yields one directory with an open func that returns a reader.
type readerSource struct{ *changeSource }

func (readerSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	return fn(ark.FileInfo{Path: "d", Type: ark.FileTypeDirectory},
		func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("x")), nil })
}

// TestBackupRefusesAMisreportedEntry: the open func of an entry that is no
// regular file only carries the reason it was left out. Any other error fails
// the backup, as does a reader, the root, and a path the source named before:
// a systemic failure must not store a hollow snapshot.
func TestBackupRefusesAMisreportedEntry(t *testing.T) {
	denied := fmt.Errorf("open: %w", ark.ErrEntryUnreadable)
	boom := errors.New("input/output error")
	dir := func(path string, err error) changeEntry {
		return changeEntry{info: ark.FileInfo{Path: path, Mode: 0o755, Type: ark.FileTypeDirectory}, openErr: err}
	}
	tests := []struct {
		name string
		src  ark.Source
		want string
	}{
		{"other error", &changeSource{entries: []changeEntry{dir("d", boom)}}, boom.Error()},
		{"reader", readerSource{&changeSource{}}, "not a regular file"},
		{"root", &changeSource{entries: []changeEntry{dir(".", denied)}}, "its root"},
		{"yielded before", &changeSource{entries: []changeEntry{dir("d", nil), dir("d", denied)}}, "yielded before"},
		{
			"reported twice",
			&changeSource{entries: []changeEntry{dir("d", denied), dir("d/", denied)}},
			"yielded before",
		},
		{"yielded after", &changeSource{entries: []changeEntry{dir("d", denied), dir("d", nil)}}, "more than once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := openConcRepo(t, 4)
			_, err := repo.Backup(context.Background(), tt.src)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Backup = %v, want an error naming %q", err, tt.want)
			}
			snaps, err := repo.Snapshots(context.Background(), ark.SnapshotFilter{})
			if err != nil || len(snaps) != 0 {
				t.Errorf("Snapshots = %v, %v; want none", snaps, err)
			}
		})
	}
}

// TestBackupStoresNothingWhenNoEntryIsRead: a backup that dropped entries and
// kept no file below its root fails and stores no snapshot, which retention would
// count like the good one before it. A source that is honestly empty, and one
// whose only file changed but stayed, still store their snapshot.
func TestBackupStoresNothingWhenNoEntryIsRead(t *testing.T) {
	denied := fmt.Errorf("open: %w: %w", fs.ErrPermission, ark.ErrEntryUnreadable)
	gone := fmt.Errorf("lstat: %w: %w", fs.ErrNotExist, ark.ErrEntryChanged)
	root := changeEntry{info: ark.FileInfo{Path: ".", Mode: 0o755, Type: ark.FileTypeDirectory}}
	dir := func(path string, err error) changeEntry {
		return changeEntry{info: ark.FileInfo{Path: path, Mode: 0o755, Type: ark.FileTypeDirectory}, openErr: err}
	}
	file := func(path string, err error) changeEntry {
		f := changeFile(path, "secret")
		f.openErr = err
		return f
	}
	symlink := changeEntry{info: ark.FileInfo{Path: "l", Mode: 0o777, Type: ark.FileTypeSymlink, LinkDest: "x"}}
	torn := changeFile("a", "torn")
	torn.closeErr = fmt.Errorf("size changed: %w", ark.ErrEntryChanged)
	tests := []struct {
		name    string
		entries []changeEntry
		wantIs  error // nil: the snapshot is stored
	}{
		{"every directory unreadable", []changeEntry{root, dir("a", denied), dir("b", denied)}, ark.ErrEntryUnreadable},
		{"every file unreadable", []changeEntry{root, file("x", denied), changeLink("l", "x")}, ark.ErrEntryUnreadable},
		{"every entry gone", []changeEntry{dir("a", gone)}, ark.ErrEntryChanged},
		{
			"a readable directory of unreadable files",
			[]changeEntry{root, dir("d", nil), file("d/x", denied), file("d/y", denied)},
			ark.ErrEntryUnreadable,
		},
		{
			"a symlink beside an unreadable file",
			[]changeEntry{root, file("x", denied), symlink},
			ark.ErrEntryUnreadable,
		},
		{"an empty file beside an unreadable file", []changeEntry{root, file("x", denied), changeFile("e", "")}, nil},
		{"honestly empty", []changeEntry{root}, nil},
		{"no entry at all", nil, nil},
		{"one torn file kept", []changeEntry{root, torn}, nil},
		{
			"one file read beside unreadable directories",
			[]changeEntry{root, dir("a", denied), changeFile("f", "x")},
			nil,
		},
	}
	for _, tt := range tests {
		for _, concurrent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/concurrent=%v", tt.name, concurrent), func(t *testing.T) {
				ctx := context.Background()
				repo := openConcRepo(t, 4)
				_, err := repo.Backup(ctx, &changeSource{concurrent: concurrent, entries: tt.entries})
				if tt.wantIs == nil {
					if err != nil {
						t.Fatalf("Backup: %v", err)
					}
				} else if !errors.Is(err, tt.wantIs) || !strings.Contains(err.Error(), "nothing is stored") {
					t.Fatalf("Backup = %v, want an error that nothing is stored wrapping %v", err, tt.wantIs)
				}
				snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{})
				if err != nil {
					t.Fatalf("Snapshots: %v", err)
				}
				if want := tt.wantIs == nil; (len(snaps) == 1) != want {
					t.Errorf("stored %d snapshots, want a snapshot: %v", len(snaps), want)
				}
			})
		}
	}
}

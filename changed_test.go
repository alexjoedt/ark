package ark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// changeSource yields its entries in order. A regular file's open fails with
// openErr when set; its reader fails with readErr after the content and its
// Close returns closeErr.
type changeSource struct {
	concurrent bool
	entries    []changeEntry
}

type changeEntry struct {
	info     ark.FileInfo
	content  string
	openErr  error
	readErr  error
	closeErr error
}

type closeErrReader struct {
	io.Reader
	err error
}

func (r closeErrReader) Close() error { return r.err }

func (s *changeSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "change", Type: ark.SourceTypeFile}
}

func (s *changeSource) ConcurrentOpen() bool { return s.concurrent }

func (s *changeSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	for _, e := range s.entries {
		var open func() (io.ReadCloser, error)
		if e.info.Type == ark.FileTypeRegular {
			open = func() (io.ReadCloser, error) {
				if e.openErr != nil {
					return nil, e.openErr
				}
				var r io.Reader = strings.NewReader(e.content)
				if e.readErr != nil {
					r = io.MultiReader(r, iotest.ErrReader(e.readErr))
				}
				return closeErrReader{r, e.closeErr}, nil
			}
		}
		if err := fn(e.info, open); err != nil {
			return err
		}
	}
	return nil
}

func changeFile(path, content string) changeEntry {
	return changeEntry{
		info:    ark.FileInfo{Path: path, Size: int64(len(content)), Mode: 0o644, Type: ark.FileTypeRegular},
		content: content,
	}
}

func changeLink(path, dest string) changeEntry {
	return changeEntry{info: ark.FileInfo{Path: path, Mode: 0o644, Type: ark.FileTypeHardlink, LinkDest: dest}}
}

func snapshotPaths(t *testing.T, repo *ark.Repository, id ark.SnapshotID) map[string]ark.FileInfo {
	t.Helper()
	got := map[string]ark.FileInfo{}
	err := repo.Walk(context.Background(), id, func(fi ark.FileInfo) error {
		got[fi.Path] = fi
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	return got
}

func TestBackupEntryChanged(t *testing.T) {
	swapped := fmt.Errorf("swapped for a symlink: %w", ark.ErrEntryChanged)
	grew := fmt.Errorf("grew while read: %w", ark.ErrEntryChanged)
	tests := []struct {
		name      string
		entries   func() []changeEntry
		wantPaths []string
		wantFiles int
		wantSize  int64
		wantWarn  []string // the path each warning names, in order
	}{
		{
			name: "open drops the entry",
			entries: func() []changeEntry {
				v := changeFile("victim", "outside bytes")
				v.openErr = swapped
				return []changeEntry{changeFile("keep", "kept"), v}
			},
			wantPaths: []string{"keep"},
			wantFiles: 1,
			wantSize:  4,
			wantWarn:  []string{"victim"},
		},
		{
			name: "close keeps the bytes read",
			entries: func() []changeEntry {
				f := changeFile("growing", "read so far")
				f.closeErr = grew
				return []changeEntry{f}
			},
			wantPaths: []string{"growing"},
			wantFiles: 1,
			wantSize:  11,
			wantWarn:  []string{"growing"},
		},
		{
			name: "hardlinks to a dropped entry go with it",
			entries: func() []changeEntry {
				v := changeFile("d/victim", "outside bytes")
				v.openErr = swapped
				return []changeEntry{
					{info: ark.FileInfo{Path: "d", Mode: 0o755, Type: ark.FileTypeDirectory}},
					v, changeLink("d/l1", "d/victim"), changeLink("l2", "./d/victim"),
				}
			},
			wantPaths: []string{"d/"},
			wantWarn:  []string{"d/victim", "d/l1", "l2"},
		},
		{
			name: "a hardlink yielded before the dropped hardlink it names goes too",
			entries: func() []changeEntry {
				v := changeFile("f", "outside bytes")
				v.openErr = swapped
				return []changeEntry{changeLink("h2", "h1"), changeLink("h1", "f"), v}
			},
			wantWarn: []string{"h2", "h1", "f"},
		},
		{
			name: "warnings come in walk order",
			entries: func() []changeEntry {
				a := changeFile("a", "outside bytes")
				a.openErr = swapped
				z := changeFile("z", "read so far")
				z.closeErr = grew
				return []changeEntry{a, changeLink("l", "a"), z}
			},
			wantPaths: []string{"z"},
			wantFiles: 1,
			wantSize:  11,
			wantWarn:  []string{"a", "l", "z"},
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
				for _, p := range tt.wantPaths {
					if fi := got[p]; fi.Type == ark.FileTypeRegular && fi.Size != tt.wantSize {
						t.Errorf("%s size = %d, want %d", p, fi.Size, tt.wantSize)
					}
				}
				st := snap.Stats
				if st.FileCount != tt.wantFiles || st.TotalSize != tt.wantSize || st.Skipped != 0 {
					t.Errorf("FileCount, TotalSize, Skipped = %d, %d, %d; want %d, %d, 0",
						st.FileCount, st.TotalSize, st.Skipped, tt.wantFiles, tt.wantSize)
				}
				if st.Warnings != len(tt.wantWarn) || len(snap.Warnings) != len(tt.wantWarn) {
					t.Fatalf(
						"Stats.Warnings = %d, Warnings = %v; want %d",
						st.Warnings,
						snap.Warnings,
						len(tt.wantWarn),
					)
				}
				for i, w := range snap.Warnings {
					if !errors.Is(w, ark.ErrEntryChanged) || !strings.HasPrefix(w.Error(), tt.wantWarn[i]+": ") {
						t.Errorf(
							"warning %d = %v, want one naming %s and wrapping ErrEntryChanged",
							i,
							w,
							tt.wantWarn[i],
						)
					}
				}

				listed, err := repo.Snapshot(ctx, snap.ID)
				if err != nil {
					t.Fatalf("Snapshot: %v", err)
				}
				if listed.Stats.Warnings != len(tt.wantWarn) || listed.Warnings != nil {
					t.Errorf("read back: Stats.Warnings = %d, Warnings = %v; want %d and nil",
						listed.Stats.Warnings, listed.Warnings, len(tt.wantWarn))
				}
			})
		}
	}
}

func TestBackupOtherOpenOrCloseErrorFails(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct{ open, close error }{{open: boom}, {close: boom}} {
		for _, concurrent := range []bool{false, true} {
			t.Run(fmt.Sprintf("open=%v/concurrent=%v", tc.open != nil, concurrent), func(t *testing.T) {
				f := changeFile("f", "data")
				f.openErr, f.closeErr = tc.open, tc.close
				repo := openConcRepo(t, 4)
				_, err := repo.Backup(
					context.Background(),
					&changeSource{concurrent: concurrent, entries: []changeEntry{f}},
				)
				if !errors.Is(err, boom) {
					t.Fatalf("Backup = %v, want it to fail with %v", err, boom)
				}
			})
		}
	}
}

func TestSnapshotStatsWarningsJSON(t *testing.T) {
	data, err := json.Marshal(ark.SnapshotStats{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"warnings"`)) {
		t.Errorf("zero stats marshal %s, want no warnings key", data)
	}
	var st ark.SnapshotStats
	if err := json.Unmarshal(data, &st); err != nil || st.Warnings != 0 {
		t.Errorf("unmarshal without the key = %d, %v; want 0", st.Warnings, err)
	}
	data, _ = json.Marshal(ark.SnapshotStats{Warnings: 2})
	if err := json.Unmarshal(data, &st); err != nil || st.Warnings != 2 {
		t.Errorf("round trip of %s = %d, %v; want 2", data, st.Warnings, err)
	}
}

// A reader whose Close reports the change keeps the entry even when a read
// failed before; a failed read alone, whatever it wraps, fails the backup.
func TestBackupReadErrorWithChangedClose(t *testing.T) {
	boom := errors.New("stale file handle")
	grew := fmt.Errorf("truncated while read: %w", ark.ErrEntryChanged)
	for _, concurrent := range []bool{false, true} {
		t.Run(fmt.Sprintf("concurrent=%v", concurrent), func(t *testing.T) {
			ctx := context.Background()
			f := changeFile("f", "partly read")
			f.readErr, f.closeErr = boom, grew
			repo := openConcRepo(t, 4)
			snap, err := repo.Backup(ctx, &changeSource{concurrent: concurrent, entries: []changeEntry{f}})
			if err != nil {
				t.Fatalf("Backup: %v", err)
			}
			if _, ok := snapshotPaths(t, repo, snap.ID)["f"]; !ok {
				t.Errorf("the snapshot holds no entry f")
			}
			if len(snap.Warnings) != 1 || !errors.Is(snap.Warnings[0], ark.ErrEntryChanged) ||
				!errors.Is(snap.Warnings[0], boom) {
				t.Errorf("Warnings = %v, want one wrapping ErrEntryChanged and the read error", snap.Warnings)
			}

			for _, readErr := range []error{boom, grew} {
				f := changeFile("f", "partly read")
				f.readErr = readErr
				_, err := repo.Backup(ctx, &changeSource{concurrent: concurrent, entries: []changeEntry{f}})
				if !errors.Is(err, readErr) {
					t.Errorf("Backup with the read error %v alone = %v, want it to fail with it", readErr, err)
				}
			}
		})
	}
}

// A file stored torn has no ModTime in the snapshot, so the next backup reads
// it again even when the source reports the size and mtime of the first walk.
func TestBackupReadsATornFileAgain(t *testing.T) {
	ctx := context.Background()
	repo := openConcRepo(t, 4)
	torn := changeFile("f", "torn")
	torn.info.ModTime = time.Now().Add(-time.Hour).Truncate(time.Second)
	whole := torn
	whole.content = "full"
	torn.closeErr = fmt.Errorf("rewritten while read: %w", ark.ErrEntryChanged)

	first, err := repo.Backup(ctx, &changeSource{entries: []changeEntry{torn}})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if mt := snapshotPaths(t, repo, first.ID)["f"].ModTime; !mt.IsZero() {
		t.Errorf("the torn entry is stored with the ModTime %v, want none", mt)
	}
	second, err := repo.Backup(ctx, &changeSource{entries: []changeEntry{whole}})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if second.ParentID != first.ID || second.Stats.FilesUnchanged != 0 || second.Stats.ChunksNew != 1 {
		t.Errorf("second backup: parent %s, FilesUnchanged %d, ChunksNew %d; want %s, 0, 1",
			second.ParentID, second.Stats.FilesUnchanged, second.Stats.ChunksNew, first.ID)
	}
	third, err := repo.Backup(ctx, &changeSource{entries: []changeEntry{whole}})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if third.Stats.FilesUnchanged != 1 {
		t.Errorf("third backup: FilesUnchanged %d, want 1", third.Stats.FilesUnchanged)
	}
}

// A changed entry is logged when it is seen, so a backup that fails later
// leaves a trace of it, and a file dropped at open counts as no file done.
func TestBackupLogsAChangedEntryAndCountsNoDroppedFile(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	if err := ark.Init(ctx, b, testPassword); err != nil {
		t.Fatalf("Init: %v", err)
	}
	var logs bytes.Buffer
	repo := openOn(t, b, ark.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	victim := changeFile("victim", "outside bytes")
	victim.openErr = fmt.Errorf("swapped for a symlink: %w", ark.ErrEntryChanged)

	boom := errors.New("boom")
	failing := changeFile("failing", "data")
	failing.openErr = boom
	if _, err := repo.Backup(ctx, &changeSource{entries: []changeEntry{victim, failing}}); !errors.Is(err, boom) {
		t.Fatalf("Backup = %v, want it to fail with %v", err, boom)
	}
	if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "path=victim") ||
		!strings.Contains(got, "swapped for a symlink") {
		t.Errorf("the failed backup logged no warning naming victim:\n%s", got)
	}

	for _, concurrent := range []bool{false, true} {
		done := 0
		src := &changeSource{concurrent: concurrent, entries: []changeEntry{changeFile("keep", "kept"), victim}}
		_, err := repo.Backup(ctx, src, ark.WithBackupProgress(func(ev ark.ProgressEvent) {
			if ev.Phase == ark.PhaseStore {
				done = max(done, ev.FilesDone)
			}
		}))
		if err != nil {
			t.Fatalf("Backup: %v", err)
		}
		if done != 1 {
			t.Errorf("concurrent=%v: the store phase reported %d files done, want 1", concurrent, done)
		}
	}
}

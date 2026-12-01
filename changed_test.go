package ark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
)

// changeSource yields its entries in order. A regular file's open fails with
// openErr when set; its reader's Close returns closeErr.
type changeSource struct {
	concurrent bool
	entries    []changeEntry
}

type changeEntry struct {
	info     ark.FileInfo
	content  string
	openErr  error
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
				return closeErrReader{strings.NewReader(e.content), e.closeErr}, nil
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

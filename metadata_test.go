package ark_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
)

// metadataSink restores every entry and reports metadata it could not set:
// from Receive for the paths in warnOn, from Close the error closeErr.
type metadataSink struct {
	recordingSink
	warnOn   map[string]bool
	skipOn   map[string]bool
	failOn   map[string]error
	errOn    map[string]error
	closeErr error
}

func (s *metadataSink) Receive(ctx context.Context, info ark.FileInfo, r io.Reader) error {
	if err := s.recordingSink.Receive(ctx, info, r); err != nil {
		return err
	}
	if s.warnOn[info.Path] {
		return fmt.Errorf("mode not set: %w", ark.ErrEntryMetadata)
	}
	if err := s.failOn[info.Path]; err != nil {
		return errors.Join(fmt.Errorf("mode not set: %w", ark.ErrEntryMetadata), err)
	}
	if err := s.errOn[info.Path]; err != nil {
		return err
	}
	if s.skipOn[info.Path] {
		return fmt.Errorf("node: %w (%w)", fmt.Errorf("mode not set: %w", ark.ErrEntryMetadata), ark.ErrEntrySkipped)
	}
	return nil
}

func (s *metadataSink) Close() error { return s.closeErr }

// TestRestoreCountsAnEntryWithoutItsMetadata: an entry whose metadata the
// sink could not set is restored, counted and listed in Warnings with its
// path; Close reports several at once, and any other leaf of its error still
// fails the restore.
func TestRestoreCountsAnEntryWithoutItsMetadata(t *testing.T) {
	ctx := context.Background()
	repo := chunkyRepo(t, newCountingBackend())
	snap, err := repo.Backup(ctx, bigFiles(t))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	dirWarning := func(dir string) error {
		return fmt.Errorf("directory %s: mode (operation not permitted): %w", dir, ark.ErrEntryMetadata)
	}
	broken := errors.New("directory b: lost")

	for _, c := range []struct {
		name     string
		sink     *metadataSink
		want     []string // in each warning, in order
		skipped  int
		wantFail bool
	}{
		{name: "none", sink: &metadataSink{}},
		{
			name: "from receive",
			sink: &metadataSink{warnOn: map[string]bool{"a/two.bin": true}},
			want: []string{"a/two.bin: mode not set"},
		},
		{
			name:     "from receive, next to a failure",
			sink:     &metadataSink{failOn: map[string]error{"a/two.bin": broken}},
			wantFail: true,
		},
		{
			name:     "from receive, joined with the bare sentinel",
			sink:     &metadataSink{errOn: map[string]error{"a/two.bin": errors.Join(ark.ErrEntryMetadata, broken)}},
			wantFail: true,
		},
		{
			name: "from receive, the cause next to a wrapped sentinel",
			sink: &metadataSink{errOn: map[string]error{
				"a/two.bin": fmt.Errorf("chmod: %w (%w)", broken, fmt.Errorf("mode: %w", ark.ErrEntryMetadata)),
			}},
			want: []string{"a/two.bin: chmod: directory b: lost"},
		},
		{
			name: "from close, joined",
			sink: &metadataSink{closeErr: errors.Join(dirWarning("b"), dirWarning("a"))},
			want: []string{"directory b", "directory a"},
		},
		{
			name: "from close, one wrapping its cause and the sentinel",
			sink: &metadataSink{closeErr: fmt.Errorf("directory a: %w (%w)", broken, ark.ErrEntryMetadata)},
			want: []string{"directory a: directory b: lost"},
		},
		{
			name:     "from close, next to a failure",
			sink:     &metadataSink{closeErr: errors.Join(dirWarning("a"), broken)},
			wantFail: true,
		},
		{
			name:     "from close, joined with the bare sentinel",
			sink:     &metadataSink{closeErr: errors.Join(ark.ErrEntryMetadata, broken)},
			wantFail: true,
		},
		{
			name: "from close, joined below a wrap",
			sink: &metadataSink{closeErr: fmt.Errorf("mysink: %w", errors.Join(dirWarning("b"), dirWarning("a")))},
			want: []string{"directory b", "directory a"},
		},
		{
			name:     "from close, next to a failure below a wrap",
			sink:     &metadataSink{closeErr: fmt.Errorf("mysink: %w", errors.Join(dirWarning("a"), broken))},
			wantFail: true,
		},
		{
			name:    "skipped, wrapping a metadata error too",
			sink:    &metadataSink{skipOn: map[string]bool{"a/": true}},
			skipped: 1,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			res, err := repo.Restore(ctx, snap.ID, c.sink)
			if c.wantFail {
				if !errors.Is(err, broken) || errors.Is(err, ark.ErrEntryMetadata) {
					t.Fatalf("Restore error = %v, want only the failure", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if res.FilesRestored != 3 || res.BytesRestored != int64(3*len(payload(1))) {
				t.Errorf("restored %d files, %d bytes, want all 3", res.FilesRestored, res.BytesRestored)
			}
			if len(res.Skipped) != c.skipped {
				t.Errorf("Skipped = %v, want %d", res.Skipped, c.skipped)
			}
			if len(res.Warnings) != len(c.want) {
				t.Fatalf("Warnings = %v, want %d", res.Warnings, len(c.want))
			}
			for i, w := range res.Warnings {
				if !errors.Is(w, ark.ErrEntryMetadata) || !strings.Contains(w.Error(), c.want[i]) {
					t.Errorf("Warnings[%d] = %v, want ErrEntryMetadata naming %q", i, w, c.want[i])
				}
			}
		})
	}
}

// typeSink restores directories and regular files only and skips every other
// type, as the documented sample Sink does with its default branch.
type typeSink struct{ metadataSink }

func (s *typeSink) Receive(ctx context.Context, info ark.FileInfo, r io.Reader) error {
	if info.Type == ark.FileTypeDirectory || info.Type == ark.FileTypeRegular {
		return s.metadataSink.Receive(ctx, info, r)
	}
	return ark.ErrEntrySkipped
}

// TestRestoreListsAnEntryOfATypeTheSinkDoesNotKnow: a sink that returns
// ErrEntrySkipped for a type it does not handle costs that entry, not the
// restore, so a later release may add a FileType.
func TestRestoreListsAnEntryOfATypeTheSinkDoesNotKnow(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t, newCountingBackend())
	entries := []ark.FileInfo{
		{Path: ".", Type: ark.FileTypeDirectory, Mode: 0o755},
		{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644, Size: 1},
		{Path: "p", Type: ark.FileTypeFifo, Mode: 0o644},
	}
	snap, err := repo.Backup(ctx, entrySource{opened: new(int), entries: entries})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	res, err := repo.Restore(ctx, snap.ID, &typeSink{})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(res.Skipped) != 1 || !errors.Is(res.Skipped[0], ark.ErrEntrySkipped) ||
		!strings.Contains(res.Skipped[0].Error(), "p") {
		t.Errorf("Skipped = %v, want the fifo p", res.Skipped)
	}
	if res.FilesRestored != 1 {
		t.Errorf("FilesRestored = %d, want the one file", res.FilesRestored)
	}
}

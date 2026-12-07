package ark_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alexjoedt/ark"
)

// counted reads n zero bytes without holding them and adds what it hands out
// to read.
type counted struct {
	n    int64
	read *atomic.Int64
}

func (c *counted) Read(p []byte) (int, error) {
	if c.n == 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), c.n)
	clear(p[:n])
	c.n -= n
	c.read.Add(n)
	return int(n), nil
}

func (c *counted) Close() error { return nil }

// plantedLarge lists, beside what its backend holds, a 2 GiB object of typ
// named name, any name when it has none, and counts the bytes read of it.
type plantedLarge struct {
	ark.Backend
	typ  ark.HandleType
	name string
	read *atomic.Int64
}

const plantedSize = 2 << 30

func (b plantedLarge) is(h ark.Handle) bool {
	return h.Type == b.typ && (b.name == "" || h.Name == b.name)
}

func (b plantedLarge) List(ctx context.Context, typ ark.HandleType, fn func(ark.BlobInfo) error) error {
	if err := b.Backend.List(ctx, typ, fn); err != nil || typ != b.typ {
		return err
	}
	return fn(ark.BlobInfo{Name: cmpOr(b.name, "planted"), Size: plantedSize})
}

func (b plantedLarge) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	if b.is(h) {
		return &counted{n: plantedSize, read: b.read}, nil
	}
	return b.Backend.Get(ctx, h)
}

func (b plantedLarge) Exists(ctx context.Context, h ark.Handle) (bool, error) {
	if b.is(h) {
		return true, nil
	}
	return b.Backend.Exists(ctx, h)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func backupString(ctx context.Context, r *ark.Repository, content string) error {
	_, err := r.Backup(ctx, ark.NewStreamSource("f", strings.NewReader(content)))
	return err
}

// A lock, a manifest or an index object above its maximum is refused with
// ark.ErrUnsupportedFormat, and the reader takes no more than the maximum and
// one byte of it.
func TestOversizedSingleObjectsAreRefusedReadingAtMostTheMaximum(t *testing.T) {
	for _, tc := range []struct {
		kind ark.HandleType
		name string
		max  int64
		run  func(context.Context, *ark.Repository) error
	}{
		{ark.LockFile, "0123456789abcdefghjkmnpqrs", 64 << 10, func(ctx context.Context, r *ark.Repository) error {
			return backupString(ctx, r, "content")
		}},
		{ark.SnapshotFile, strings.Repeat("ab", 16), 1 << 20, func(ctx context.Context, r *ark.Repository) error {
			_, err := r.Snapshots(ctx, ark.SnapshotFilter{})
			return err
		}},
		{ark.DataIndexFile, strings.Repeat("ab", 32), 64 << 20, func(ctx context.Context, r *ark.Repository) error {
			return backupString(ctx, r, "content")
		}},
		{ark.TreeIndexFile, strings.Repeat("ab", 32), 64 << 20, func(ctx context.Context, r *ark.Repository) error {
			return backupString(ctx, r, "content")
		}},
	} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			ctx := context.Background()
			b := plantedLarge{
				Backend: initRepo(t, ark.NoPassword()),
				typ:     tc.kind,
				name:    tc.name,
				read:    new(atomic.Int64),
			}
			r, err := ark.Open(ctx, b, ark.NoPassword())
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if err := tc.run(ctx, r); !errors.Is(err, ark.ErrUnsupportedFormat) {
				t.Errorf("err = %v, want ark.ErrUnsupportedFormat", err)
			}
			if got := b.read.Load(); got == 0 || got > tc.max+1 {
				t.Errorf("read %d bytes of the planted object, want 1 to %d", got, tc.max+1)
			}
		})
	}
}

// The lost-pack marker counts by its presence: backup, check and prune never
// read a byte of it, however large it is.
func TestLostPackMarkerIsNeverRead(t *testing.T) {
	ctx := context.Background()
	b := plantedLarge{Backend: initRepo(t, ark.NoPassword()), typ: ark.LostPackFile, read: new(atomic.Int64)}
	r, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i := range 2 {
		if err := backupString(ctx, r, fmt.Sprint("content ", i)); err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
	}
	if _, err := r.Check(ctx); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if _, err := r.Prune(ctx); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := b.read.Load(); got != 0 {
		t.Errorf("read %d bytes of the marker, want none", got)
	}
}

// walkFails is a source whose walk fails the test.
type walkFails struct{ t *testing.T }

func (s walkFails) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "src", Type: ark.SourceTypeFile}
}

func (s walkFails) Walk(context.Context, ark.WalkFunc) error {
	s.t.Error("the backup walked its source")
	return nil
}

// A backup whose tags would not fit the manifest fails before it walks its
// source, and stores nothing, not even a lock.
func TestBackupOfAnOversizedManifestFailsBeforeItReadsAFile(t *testing.T) {
	ctx := context.Background()
	b := initRepo(t, ark.NoPassword())
	r, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	tags := make([]string, 200_000)
	for i := range tags {
		tags[i] = fmt.Sprintf("tag-%06d", i)
	}
	if _, err := r.Backup(ctx, walkFails{t}, ark.WithTags(tags...)); err == nil {
		t.Fatal("Backup = nil, want a refusal")
	}
	for _, typ := range []ark.HandleType{ark.LockFile, ark.SnapshotFile, ark.DataPackFile, ark.TreePackFile} {
		var n int
		_ = b.List(ctx, typ, func(ark.BlobInfo) error { n++; return nil })
		if n != 0 {
			t.Errorf("%d %s objects stored, want none", n, typ)
		}
	}
}

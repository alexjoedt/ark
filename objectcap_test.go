package ark_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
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
			_, err := r.Prune(ctx)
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

// An import whose metadata would not fit the manifest fails before it stores
// the file that follows the metadata.
func TestImportOfAnOversizedManifestFailsBeforeItStoresAFile(t *testing.T) {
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
	meta, err := json.Marshal(map[string]any{"version": 1, "source_name": "app", "tags": tags})
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, e := range []struct {
		name string
		body []byte
	}{{"metadata.json", meta}, {"data/f", []byte("content")}} {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Import(ctx, &archive); err == nil || !strings.Contains(err.Error(), "refusing to store") {
		t.Fatalf("Import = %v, want the manifest refused", err)
	}
	for _, typ := range []ark.HandleType{ark.SnapshotFile, ark.DataPackFile, ark.TreePackFile} {
		var n int
		_ = b.List(ctx, typ, func(ark.BlobInfo) error { n++; return nil })
		if n != 0 {
			t.Errorf("%d %s objects stored, want none", n, typ)
		}
	}
}

// A manifest stored above its maximum is refused before its tag is read, so
// nothing tells a plant from damage: a forget by id removes it unread, and a
// check names that way out.
func TestForgetRemovesAnOversizedManifest(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo, id := backupFixture(t, b)
	h := ark.Handle{Type: ark.SnapshotFile, Name: string(id)}
	if err := b.Put(ctx, h, bytes.NewReader(make([]byte, 2<<20))); err != nil {
		t.Fatal(err)
	}
	_, err := repo.Check(ctx)
	if !errors.Is(err, ark.ErrUnsupportedFormat) || !strings.Contains(err.Error(), "a forget of this id removes it") {
		t.Fatalf("Check = %v, want ErrUnsupportedFormat naming the forget", err)
	}
	res, err := repo.Forget(ctx, ark.ForgetPolicy{}, ark.SnapshotFilter{IDs: []ark.SnapshotID{id}})
	if err != nil || len(res.Remove) != 1 || res.Remove[0].ID != id {
		t.Fatalf("Forget %s = %+v, %v, want it removed", id, res, err)
	}
	if _, err := b.Stat(ctx, h); !errors.Is(err, ark.ErrObjectNotFound) {
		t.Errorf("manifest after Forget: %v, want ErrObjectNotFound", err)
	}
}

// An id filter reads the named manifests strictly and passes over an
// oversized one it does not name.
func TestSnapshotsByIDPassesOverAnOversizedManifestItDoesNotName(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo, id := backupFixture(t, b)
	bad := ark.SnapshotID(strings.Repeat("ab", 32))
	if err := b.Put(
		ctx,
		ark.Handle{Type: ark.SnapshotFile, Name: string(bad)},
		bytes.NewReader(make([]byte, 2<<20)),
	); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Snapshots(ctx, ark.SnapshotFilter{IDs: []ark.SnapshotID{id}})
	if err != nil || len(got) != 1 || got[0].ID != id {
		t.Fatalf("Snapshots(%s) = %v, %v, want that snapshot", id, got, err)
	}
	if _, err := repo.Snapshots(ctx, ark.SnapshotFilter{IDs: []ark.SnapshotID{bad}}); err == nil {
		t.Errorf("Snapshots(%s) = nil, want the oversized manifest's error", bad)
	}
}

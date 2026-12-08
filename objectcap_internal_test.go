package ark

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// A writer refuses content that would not fit the maximum stored raw, before
// it stores anything, and stores the largest it accepts within the maximum.
func TestWriterKeepsLocksAndManifestsUnderTheirMaximum(t *testing.T) {
	ctx := context.Background()
	for _, typ := range []HandleType{LockFile, SnapshotFile} {
		limit := objectMaxima[typ]
		t.Run(typ.String(), func(t *testing.T) {
			r, _, _ := numbersRepo(t)
			h := Handle{Type: typ, Name: string(newSnapshotID())}
			if typ == LockFile {
				h.Name = strings.Repeat("0", 26)
			}
			if err := r.putSealed(ctx, h, make([]byte, limit-sealOverhead+1)); err == nil {
				t.Fatalf("putSealed of %d bytes = nil, want a refusal", limit-sealOverhead+1)
			}
			if ok, err := r.backend.Exists(ctx, h); err != nil || ok {
				t.Fatalf("Exists after the refusal = %v, %v, want false", ok, err)
			}
			// Content that does not compress is stored raw, the largest case.
			content := make([]byte, limit-sealOverhead)
			_, _ = crand.Read(content)
			if err := r.putSealed(ctx, h, content); err != nil {
				t.Fatal(err)
			}
			if obj := getObject(t, r.backend, h); len(obj) > limit {
				t.Errorf("stored %d bytes, above the maximum %d", len(obj), limit)
			}
			if got, err := r.getSealed(ctx, h); err != nil || !bytes.Equal(got, content) {
				t.Errorf("getSealed = %d bytes, %v, want the content back", len(got), err)
			}
		})
	}
}

// The index writer closes an object only between packs, so the largest object
// a build writes lists 49 999 blobs of earlier packs, each in a pack of its
// own, and a full pack of the smallest sealed blobs. It stays far under the
// maximum; one pack that lists more than the maximum holds is refused.
func TestIndexWriterStaysUnderTheMaximum(t *testing.T) {
	ctx := context.Background()
	s := testPackSpaces(t)[0]
	b := newStubBackend()
	x := newPackIndex(b, s, quietLogger)
	rng := rand.NewChaCha8([32]byte{2})

	// A pack is uploaded once its blobs reach the target, so it holds at most
	// one blob past target-1 bytes.
	full := (packTargetSize-1)/sealOverhead + 1
	packs := make([]indexedPack, 0, recordCap)
	for range recordCap - 1 {
		packs = append(packs, syntheticPack(rng, 1))
	}
	packs = append(packs, syntheticPack(rng, full))
	names := writeTestIndex(t, x, packs)
	if len(names) != 1 {
		t.Fatalf("%d index objects, want 1", len(names))
	}
	obj := getObject(t, b, Handle{Type: s.index, Name: names[0]})
	if len(obj) > maxIndexObject/2 {
		t.Errorf("the largest index object a build writes is %d bytes, want at most half the maximum %d",
			len(obj), maxIndexObject)
	}

	// The cap is on the pack boundary: one pack more than 50 000 records
	// closes the object, 49 999 and a full pack do not.
	singles := make([]indexedPack, 0, recordCap+1)
	for range recordCap + 1 {
		singles = append(singles, syntheticPack(rng, 1))
	}
	if names := writeTestIndex(t, newPackIndex(newStubBackend(), s, quietLogger), singles); len(names) != 2 {
		t.Errorf("%d index objects for %d one-blob packs, want 2", len(names), len(singles))
	}

	over := syntheticPack(rng, (maxIndexObject-sealOverhead-indexHeaderSize-32)/indexRecordSize+1)
	if names, err := x.write(ctx, []indexedPack{over}); err == nil || len(names) != 0 {
		t.Fatalf("write of a pack above the maximum = %v, %v, want a refusal", names, err)
	}
	if n := countObjects(t, b, s.index); n != 1 {
		t.Errorf("%d index objects after the refusal, want 1", n)
	}
}

// The check a backup makes before it reads a file takes every field it does
// not know yet at its widest, so a manifest it lets through fits when stored.
func TestBackupManifestCheckIsAnUpperBound(t *testing.T) {
	ctx := context.Background()
	r, _, _ := numbersRepo(t)
	src := func() Source { return NewStreamSource("f", strings.NewReader("content")) }
	comment := func(n int) BackupOption { return WithComment(strings.Repeat("c", n)) }
	fits := func(n int) bool {
		o := &backupOptions{}
		comment(n)(o)
		return backupManifest(src().Meta(), *o).checkFits() == nil
	}
	n := 0
	for step := maxManifestObject; step > 0; step /= 2 {
		if fits(n + step) {
			n += step
		}
	}
	if fits(n+1) || !fits(n) {
		t.Fatalf("no largest comment found: fits(%d) = %v, fits(%d) = %v", n, fits(n), n+1, fits(n+1))
	}
	// At the largest comment the manifest with every field the check does not
	// know at its widest fills the maximum to the byte, under either root key.
	for _, rootTree := range []bool{false, true} {
		o := &backupOptions{}
		comment(n)(o)
		m := backupManifest(src().Meta(), *o)
		m.ParentID = SnapshotID(strings.Repeat("f", 32))
		m.CreatedAt = time.Date(9999, 12, 31, 23, 59, 59, 123_456_789, time.UTC)
		if rootTree {
			m.RootTree = strings.Repeat("f", 64)
		} else {
			m.Root = strings.Repeat("f", 64)
		}
		m.Writer = writer
		m.Stats = manifestStats{Duration: "-2562047h47m16.854775808s"}
		for _, p := range []*int64{
			&m.Stats.FileCount, &m.Stats.DirCount, &m.Stats.Skipped, &m.Stats.FilesUnchanged, &m.Stats.Warnings,
			&m.Stats.TotalSize, &m.Stats.StoredSize, &m.Stats.NewChunksRawSize, &m.Stats.ChunksTotal,
			&m.Stats.ChunksNew, &m.Stats.ChunksReused,
		} {
			*p = 9223372036854775807
		}
		data, err := json.Marshal(m.stored())
		if err != nil {
			t.Fatal(err)
		}
		if limit := (1 << 20) - 41; len(data) > limit || (rootTree && len(data) != limit) {
			t.Errorf("widest manifest under root_tree %v at the largest comment is %d bytes, the maximum %d",
				rootTree, len(data), limit)
		}
	}
	// A manifest that names root, as an imported one may, is measured under
	// root, five bytes shorter than root_tree.
	for extra, want := range map[int]bool{5: true, 6: false} {
		o := &backupOptions{}
		comment(n + extra)(o)
		m := backupManifest(src().Meta(), *o)
		m.Root = strings.Repeat("f", 64)
		if got := m.checkFits() == nil; got != want {
			t.Errorf("checkFits under root with a comment %d bytes past the largest = %v, want fits %v",
				extra, got, want)
		}
	}
	if _, err := r.Backup(ctx, src(), comment(n+1)); err == nil {
		t.Error("Backup with a comment one byte too long = nil, want a refusal")
	}
	snap, err := r.Backup(ctx, src(), comment(n))
	if err != nil {
		t.Fatalf("Backup with the largest comment: %v", err)
	}
	if obj := getObject(t, r.backend, Handle{Type: SnapshotFile, Name: string(snap.ID)}); len(obj) > maxManifestObject {
		t.Errorf("stored manifest is %d bytes, above the maximum", len(obj))
	}
}

func countObjects(t *testing.T, b Backend, typ HandleType) int {
	t.Helper()
	n := 0
	if err := b.List(context.Background(), typ, func(BlobInfo) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	return n
}

// A manifest past its maximum, stored or decompressed, is the one refused
// manifest a listing and a policy forget pass over with a warning. Prune and
// info stop on it, and a forget by id removes it unread.
func TestManifestPastItsMaximumIsPassedOverByListingAndPolicyForget(t *testing.T) {
	ctx := context.Background()
	variants := []struct {
		name string
		put  func(t *testing.T, r *Repository, id SnapshotID, m []byte)
	}{
		{"stored", func(t *testing.T, r *Repository, id SnapshotID, _ []byte) {
			putObject(t, r.backend, Handle{Type: SnapshotFile, Name: string(id)}, make([]byte, maxManifestObject+1))
		}},
		{"decompressed", func(t *testing.T, r *Repository, id SnapshotID, m []byte) {
			sealLarge(t, r, Handle{Type: SnapshotFile, Name: string(id)}, m, maxManifestObject)
		}},
	}
	for _, v := range variants {
		setup := func(t *testing.T) (r *Repository, big, good SnapshotID, logs *bytes.Buffer) {
			t.Helper()
			r, big, m := numbersRepo(t)
			snap, err := r.Backup(ctx, NewStreamSource("g", strings.NewReader("other")))
			if err != nil {
				t.Fatalf("Backup: %v", err)
			}
			v.put(t, r, big, m)
			logs = new(bytes.Buffer)
			r.logger = slog.New(slog.NewTextHandler(logs, nil))
			return r, big, snap.ID, logs
		}
		warned := func(t *testing.T, logs *bytes.Buffer, big SnapshotID) {
			t.Helper()
			if got := logs.String(); !strings.Contains(got, "passing over") || !strings.Contains(got, string(big)) {
				t.Errorf("logged %q, want a warning naming %s", got, big)
			}
		}
		exists := func(t *testing.T, r *Repository, id SnapshotID) bool {
			t.Helper()
			ok, err := r.backend.Exists(ctx, Handle{Type: SnapshotFile, Name: string(id)})
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		t.Run(v.name+"/snapshots", func(t *testing.T) {
			r, big, good, logs := setup(t)
			snaps, err := r.Snapshots(ctx, SnapshotFilter{})
			if err != nil || len(snaps) != 1 || snaps[0].ID != good {
				t.Fatalf("Snapshots = %d snapshots, %v, want only %s", len(snaps), err, good)
			}
			warned(t, logs, big)
		})
		t.Run(v.name+"/snapshots by id", func(t *testing.T) {
			r, big, _, _ := setup(t)
			_, err := r.Snapshots(ctx, SnapshotFilter{IDs: []SnapshotID{big}})
			if !errors.Is(err, errTooLarge) || !strings.Contains(err.Error(), string(big)) {
				t.Errorf("Snapshots by id = %v, want an error naming %s as past its maximum", err, big)
			}
		})
		t.Run(v.name+"/policy forget", func(t *testing.T) {
			r, big, good, logs := setup(t)
			res, err := r.Forget(ctx, ForgetPolicy{KeepLast: 1}, SnapshotFilter{})
			if err != nil || len(res.Remove) != 0 || len(res.Keep) != 1 || res.Keep[0].ID != good {
				t.Fatalf("Forget = %+v, %v, want to keep only %s and remove nothing", res, err, good)
			}
			warned(t, logs, big)
			if !exists(t, r, big) {
				t.Errorf("the policy forget removed %s", big)
			}
		})
		t.Run(v.name+"/prune", func(t *testing.T) {
			r, big, _, _ := setup(t)
			if _, err := r.Prune(ctx); !errors.Is(err, errTooLarge) || !strings.Contains(err.Error(), string(big)) {
				t.Errorf("Prune = %v, want an error naming %s as past its maximum", err, big)
			}
		})
		t.Run(v.name+"/forget by id", func(t *testing.T) {
			r, big, good, _ := setup(t)
			res, err := r.Forget(ctx, ForgetPolicy{}, SnapshotFilter{IDs: []SnapshotID{big}})
			if err != nil || len(res.Remove) != 1 || res.Remove[0].ID != big {
				t.Fatalf("Forget by id = %+v, %v, want %s removed", res, err, big)
			}
			if exists(t, r, big) || !exists(t, r, good) {
				t.Errorf("after the forget %s exists = %v, %s exists = %v, want false and true",
					big, exists(t, r, big), good, exists(t, r, good))
			}
		})
	}
}

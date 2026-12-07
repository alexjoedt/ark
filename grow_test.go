package ark_test

import (
	"context"
	"errors"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// TestPruneKeepsNothingAliveForAReferenceElsewhere pins a rule of "How
// version 1 grows": a version 1 prune marks what the manifests under
// snapshots/ reference and nothing else. A reference that a later build keeps
// in a namespace of its own, a label or an extra pair of a tree entry keeps
// no blob alive, so such a build turns on a name of required_to_remove first.
func TestPruneKeepsNothingAliveForAReferenceElsewhere(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo, id := backupFixture(t, b)
	h := ark.Handle{Type: ark.SnapshotFile, Name: string(id)}
	elsewhere := readObject(t, b, h.Type, h.Name)
	if err := b.Delete(ctx, h); err != nil {
		t.Fatal(err)
	}
	if len(objectNames(t, b, ark.DataPackFile)) == 0 {
		t.Fatal("the backup stored no data pack")
	}

	if _, err := repo.Prune(ctx); err != nil {
		t.Fatalf("Prune with a manifest kept elsewhere: %v, want it to run", err)
	}
	if got := objectNames(t, b, ark.DataPackFile); len(got) != 0 {
		t.Errorf("%d data packs left, want 0: the manifest kept elsewhere (%d bytes) holds nothing alive",
			len(got), len(elsewhere))
	}
}

// TestBackupDeduplicatesAgainstABlobOfALaterCodec pins the other: the index
// holds no format byte, so a version 1 backup references a blob by its name
// without reading it, also when the pack now holds it under a format byte
// this build does not read. The backup succeeds and the snapshot can't be
// restored, which is why such a byte on a blob goes with required_to_write.
func TestBackupDeduplicatesAgainstABlobOfALaterCodec(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)
	if _, err := repo.Backup(ctx, stubSource{name: "first", content: "one"}); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	name := blobNames(t, repo, ark.BlobFile)[0]
	h := ark.Handle{Type: ark.BlobFile, Name: name}
	pack, offset, length, err := ark.BlobPlace(ctx, repo, h.Type, h.Name)
	if err != nil {
		t.Fatal(err)
	}
	whole := readObject(t, b, pack.Type, pack.Name)
	later, err := ark.Retag(repo, h, whole[offset:offset+length], 0x04)
	if err != nil {
		t.Fatal(err)
	}
	writeBlob(t, b, repo, h.Type, h.Name, later)

	snap, err := repo.Backup(ctx, stubSource{name: "second", content: "one"})
	if err != nil {
		t.Fatalf("Backup of the same content: %v, want it to reference the blob unread", err)
	}
	_, err = repo.Restore(ctx, snap.ID, discardSink{})
	wantUnsupported(t, "Restore of the new snapshot", err, "0x04")
}

// TestOpenAndBackupBesideARemovedFeaturesObject pins the third: a version 1
// build can't tell a repository that never had a features object from one
// that lost it, so deleting the object lifts every requirement.
func TestOpenAndBackupBesideARemovedFeaturesObject(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)
	h := ark.Handle{Type: ark.ConfigFile, Name: "features"}
	if err := ark.PutObject(ctx, repo, h, []byte(`{"required":["later"]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := ark.Open(ctx, b, testPassword); !errors.Is(err, ark.ErrUnsupportedFormat) {
		t.Fatalf("Open with the object = %v, want ErrUnsupportedFormat", err)
	}
	if err := b.Delete(ctx, h); err != nil {
		t.Fatal(err)
	}

	again, err := ark.Open(ctx, b, testPassword)
	if err != nil {
		t.Fatalf("Open without the object: %v", err)
	}
	defer again.Close()
	if _, err := again.Backup(ctx, stubSource{name: "app", content: "one"}); err != nil {
		t.Errorf("Backup without the object: %v", err)
	}
}

package ark_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// TestForgetPolicyPassesOverASnapshotWithoutItsTree: the newest snapshot lost
// the pack of its root tree and restores nothing. KeepLast 1 keeps the newest
// one that restores, not the damaged one in its place, and the damaged one
// stays too, named in MissingTree with the one reason that says what to run.
func TestForgetPolicyPassesOverASnapshotWithoutItsTree(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)
	now := time.Now()
	backup := func(content string, age time.Duration) ark.SnapshotID {
		t.Helper()
		snap, err := repo.Backup(ctx, stubSource{name: "app", content: content}, ark.WithTime(now.Add(-age)))
		if err != nil {
			t.Fatalf("Backup: %v", err)
		}
		return snap.ID
	}
	oldest := backup("one", 3*time.Hour)
	whole := backup("two", 2*time.Hour)
	before := objectNames(t, b, ark.TreePackFile)
	damaged := backup("three", time.Hour)
	for _, pack := range objectNames(t, b, ark.TreePackFile) {
		if !slices.Contains(before, pack) {
			if err := b.Delete(ctx, ark.Handle{Type: ark.TreePackFile, Name: pack}); err != nil {
				t.Fatal(err)
			}
		}
	}

	ids := func(snaps []*ark.Snapshot) []ark.SnapshotID {
		var out []ark.SnapshotID
		for _, s := range snaps {
			out = append(out, s.ID)
		}
		return out
	}
	for _, opts := range [][]ark.ForgetOption{{ark.WithForgetDryRun()}, nil} {
		res, err := openOn(t, b).Forget(ctx, ark.ForgetPolicy{KeepLast: 1}, ark.SnapshotFilter{}, opts...)
		if err != nil {
			t.Fatalf("Forget: %v", err)
		}
		if keep, remove, missing := ids(res.Keep), ids(res.Remove), ids(res.MissingTree); !slices.Equal(
			keep, []ark.SnapshotID{damaged, whole}) || !slices.Equal(remove, []ark.SnapshotID{oldest}) ||
			!slices.Equal(missing, []ark.SnapshotID{damaged}) {
			t.Fatalf("Forget keeps %v, removes %v, lists %v without a tree; want %v, %v, %v",
				keep, remove, missing, []ark.SnapshotID{damaged, whole}, oldest, damaged)
		}
		if got := res.KeepReasons[damaged]; !slices.Equal(got, []string{"tree missing, run check"}) {
			t.Errorf("the snapshot without its tree is kept for %q", got)
		}
		if got := res.KeepReasons[whole]; !slices.Equal(got, []string{"last snapshot"}) {
			t.Errorf("the newest snapshot that restores is kept for %q, want the last snapshot", got)
		}
	}
	left, err := openOn(t, b).Snapshots(ctx, ark.SnapshotFilter{})
	if err != nil {
		t.Fatalf("Snapshots: %v", err)
	}
	if got := ids(left); !slices.Equal(got, []ark.SnapshotID{damaged, whole}) {
		t.Errorf("after the forget the repository lists %v, want %v", got, []ark.SnapshotID{damaged, whole})
	}
}

// listFails fails every List of one handle type.
type listFails struct {
	ark.Backend
	typ ark.HandleType
}

func (b listFails) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	if t == b.typ {
		return errInjected
	}
	return b.Backend.List(ctx, t, fn)
}

// TestForgetPolicyStopsWhenTheTreeIndexDoesNotLoad: without the index no rule
// can tell which snapshot restores, so a policy run fails, a dry run too, and
// removes nothing.
func TestForgetPolicyStopsWhenTheTreeIndexDoesNotLoad(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)
	for _, content := range []string{"one", "two"} {
		if _, err := repo.Backup(ctx, stubSource{name: "app", content: content}); err != nil {
			t.Fatalf("Backup: %v", err)
		}
	}
	for _, opts := range [][]ark.ForgetOption{{ark.WithForgetDryRun()}, nil} {
		failing := openOn(t, listFails{Backend: b, typ: ark.TreePackFile})
		_, err := failing.Forget(ctx, ark.ForgetPolicy{KeepLast: 1}, ark.SnapshotFilter{}, opts...)
		if !errors.Is(err, errInjected) || !strings.Contains(err.Error(), "tree index") {
			t.Fatalf("Forget = %v, want %v naming the tree index", err, errInjected)
		}
	}
	left, err := openOn(t, b).Snapshots(ctx, ark.SnapshotFilter{})
	if err != nil {
		t.Fatalf("Snapshots: %v", err)
	}
	if len(left) != 2 {
		t.Errorf("after the failed forget the repository lists %d snapshots, want 2", len(left))
	}
}

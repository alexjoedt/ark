package ark_test

import (
	"context"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/arkmem"
)

// TestNilOptionsAreSkipped: a nil option among real ones is skipped by every
// function of this package that applies options.
func TestNilOptionsAreSkipped(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	if err := ark.Init(ctx, b, testPassword, nil, ark.WithChunkerConfig(ark.ChunkerConfig{}), nil); err != nil {
		t.Fatalf("Init: %v", err)
	}
	repo, err := ark.Open(ctx, b, testPassword, nil, ark.WithLogger(nil), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	if err := ark.ValidateBackupOptions(nil, ark.WithBackupScan()); err != nil {
		t.Errorf("ValidateBackupOptions: %v", err)
	}
	snap, err := repo.Backup(ctx, smallFiles("app", 2), nil, ark.WithBackupScan(), nil)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	sink, err := arkfs.NewSink(t.TempDir())
	if err != nil {
		t.Fatalf("NewSink: %v", err)
	}
	if _, err := repo.Restore(ctx, snap.ID, sink, nil, ark.WithRestoreCache(1<<20), nil); err != nil {
		t.Errorf("Restore: %v", err)
	}
	if _, err := repo.Info(ctx, nil, ark.WithInfoExact(), nil); err != nil {
		t.Errorf("Info: %v", err)
	}
	if _, err := repo.Check(ctx, nil, ark.WithCheckReadPacks(), nil); err != nil {
		t.Errorf("Check: %v", err)
	}
	if _, err := repo.Forget(ctx, ark.ForgetPolicy{KeepLast: 1}, ark.SnapshotFilter{},
		nil, ark.WithForgetDryRun(), nil); err != nil {
		t.Errorf("Forget: %v", err)
	}
	if _, err := repo.Prune(ctx, nil, ark.WithPruneDryRun(), nil); err != nil {
		t.Errorf("Prune: %v", err)
	}
	if _, err := repo.Unlock(ctx, nil, ark.WithUnlockForce(), nil); err != nil {
		t.Errorf("Unlock: %v", err)
	}
	src, err := arkfs.NewSource(t.TempDir(), nil, arkfs.WithName("x"), nil)
	if err != nil {
		t.Errorf("arkfs.NewSource: %v", err)
	} else if _, err := repo.Backup(ctx, src, nil); err != nil {
		t.Errorf("Backup of an arkfs source: %v", err)
	}
}

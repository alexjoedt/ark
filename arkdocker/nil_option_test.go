package arkdocker

import (
	"context"
	"testing"

	"github.com/alexjoedt/ark/arkmem"
)

// TestNilOptionsAreSkipped: a nil option among others is skipped wherever
// options are applied. The engine calls run against a cancelled context, so
// they return an error and touch no daemon.
func TestNilOptionsAreSkipped(t *testing.T) {
	c, err := NewClient("", nil, WithClientHelperImage("x"), nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	NewVolumeSource(c, "v", nil)
	NewVolumeSink(c, "v", nil)
	e, err := New(testRepo(t, arkmem.New()), nil, WithoutStop(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = e.BackupVolume(ctx, "v", nil, WithBackupOptions(nil))
	_, _ = e.RestoreVolume(ctx, "id", "v", nil, WithRestoreOptions(nil))
	_, _ = e.DryRunVolume(ctx, "id", "v", nil)
}

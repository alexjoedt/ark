package ark_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// TestBackupDryRunStoresNothing: a dry run over packs and checkpoints leaves
// every object as it was and reports what the backup after it stores.
func TestBackupDryRunStoresNothing(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)
	ark.SetPackLimits(repo, 256, 2)
	parent := mustBackup(t, repo, smallFiles("app", 6))
	before := stored(t, b)

	src := smallFiles("app", 40)
	src.files["a/dup"] = src.files["a/f000"]
	src.order = append(src.order, "a/dup")
	dry, err := repo.Backup(ctx, src, ark.WithBackupDryRun(), ark.WithTags("t"))
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if after := stored(t, b); !maps.EqualFunc(before, after, slices.Equal[[]string]) {
		t.Errorf("dry run changed objects:\nbefore %v\nafter  %v", before, after)
	}
	if locks := objectNames(t, b, ark.LockFile); len(locks) != 0 {
		t.Errorf("locks after the dry run: %v", locks)
	}
	if dry.ID != "" || dry.ParentID != parent.ID || !slices.Equal(dry.Tags, []string{"t"}) || dry.Writer == "" {
		t.Errorf("dry run snapshot: id %q parent %q tags %v writer %q, want no id, parent %s, tag t",
			dry.ID, dry.ParentID, dry.Tags, dry.Writer, parent.ID)
	}

	d, r := dry.Stats, mustBackup(t, repo, src).Stats
	if d.ChunksNew == 0 || d.ChunksNew != r.ChunksNew || d.NewChunksRawSize != r.NewChunksRawSize ||
		d.StoredSize != r.StoredSize || d.FileCount != r.FileCount || d.FilesUnchanged != r.FilesUnchanged {
		t.Errorf("dry run stats %+v, backup after it %+v", d, r)
	}
	mustCheck(t, repo)
}

package ark_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
)

// swallowSource ends Walk with nil whatever fn returned.
type swallowSource struct{ *changeSource }

func (s swallowSource) Walk(ctx context.Context, fn ark.WalkFunc) error {
	_ = s.changeSource.Walk(ctx, fn)
	return nil
}

// TestBackupFailsWhenASourceSwallowsFnsError: a Source that ignores what fn
// returned and ends Walk with nil does not turn a refused entry into a
// snapshot without it.
func TestBackupFailsWhenASourceSwallowsFnsError(t *testing.T) {
	boom := errors.New("input/output error")
	tests := []struct {
		name    string
		entries []changeEntry
		want    string
	}{
		{
			name:    "a bad path",
			entries: []changeEntry{changeFile("a", "kept"), changeFile("../evil", "x")},
		},
		{
			name: "an entry whose open fails",
			entries: []changeEntry{changeFile("a", "kept"), {
				info:    ark.FileInfo{Path: "d", Mode: 0o755, Type: ark.FileTypeDirectory},
				openErr: boom,
			}},
		},
	}
	for _, tt := range tests {
		for _, concurrent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/concurrent=%v", tt.name, concurrent), func(t *testing.T) {
				ctx := context.Background()
				repo := openConcRepo(t, 4)
				src := swallowSource{&changeSource{concurrent: concurrent, entries: tt.entries}}
				if _, err := repo.Backup(ctx, src); err == nil {
					t.Fatal("Backup succeeded, want the error fn returned")
				}
				snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{})
				if err != nil {
					t.Fatalf("Snapshots: %v", err)
				}
				if len(snaps) != 0 {
					t.Errorf("%d snapshots written, want none", len(snaps))
				}
			})
		}
	}
}

// keepGoingSource calls fn for every entry and ends Walk with nil whatever fn
// returned.
type keepGoingSource struct{ *changeSource }

func (s keepGoingSource) Walk(ctx context.Context, fn ark.WalkFunc) error {
	for _, e := range s.changeSource.entries {
		_ = fn(e.info, nil)
	}
	return nil
}

// TestBackupReportsTheFirstErrorOfAKeepGoingSource: after the first refusal
// the backup processes nothing more and names that refusal.
func TestBackupReportsTheFirstErrorOfAKeepGoingSource(t *testing.T) {
	repo := openConcRepo(t, 4)
	src := keepGoingSource{&changeSource{entries: []changeEntry{
		changeFile("../first", "x"), changeFile("../second", "x"),
	}}}
	_, err := repo.Backup(context.Background(), src)
	if err == nil || !strings.Contains(err.Error(), "first") || strings.Contains(err.Error(), "second") {
		t.Fatalf("Backup = %v, want the error of ../first", err)
	}
}

package ark_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/internal/laterbuild"
)

// laterSource is entrySource with a label under ark/ that no build of this
// version sets on its own.
type laterSource struct{ entrySource }

func (laterSource) Meta() ark.SourceMeta {
	m := entrySource{}.Meta()
	m.Labels = map[string]string{"ark/later": "yes"}
	return m
}

const laterMark = "growthmark"

// growthRepo is a directory repository with two snapshots, as a later build
// would store them: both carry a label under ark/, and the directory they share
// holds an extra field. Beside the format it holds an object in a namespace
// of its own, one next to the config and a key file of a later build. Forgetting
// the first leaves the shared node alive in a pack that also holds a dead one.
func growthRepo(
	t *testing.T,
) (repo *ark.Repository, b ark.Backend, dir string, first, second *ark.Snapshot, planted map[string][]byte) {
	t.Helper()
	ctx := laterbuild.WithEntryExtra(context.Background(), map[string]map[string][]byte{
		"./d/f": {"k": []byte(laterMark)},
	})
	dir = t.TempDir()
	local, err := arklocal.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = local.Close() })
	b = local
	repo = openRepo(t, b)

	mtime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	entries := []ark.FileInfo{
		{Path: ".", Type: ark.FileTypeDirectory, Mode: 0o755, ModTime: mtime},
		{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o755, ModTime: mtime},
		{Path: "d/f", Type: ark.FileTypeRegular, Mode: 0o644, Size: 3, ModTime: mtime},
	}
	snap := func(entries []ark.FileInfo) *ark.Snapshot {
		s, err := repo.Backup(ctx, laterSource{entrySource{opened: new(int), entries: entries}})
		if err != nil {
			t.Fatalf("Backup: %v", err)
		}
		return s
	}
	first = snap(entries)
	second = snap(
		append(
			slices.Clone(entries),
			ark.FileInfo{Path: "e", Type: ark.FileTypeDirectory, Mode: 0o755, ModTime: mtime},
		),
	)

	planted = map[string][]byte{
		"later/object":    []byte("an object in a namespace of a later build"),
		"config/stats":    []byte(`{"a":"file beside the config"}`),
		"lostpacks/later": []byte("an object beside the lost-pack marker"),
		"keys/" + "k0k":   []byte(`{"version":3,"kdf":"none","key":"00"}`),
	}
	for name, body := range planted {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return repo, b, dir, first, second, planted
}

// TestGrowthTableRowsSurvive walks the rows of "How version 1 grows" that a
// later build relies on: what it stores in a namespace of its own, beside the
// config, in a key file, in a label under ark/ or in the extra field of a
// tree entry survives what a build of this version does to a repository.
func TestGrowthTableRowsSurvive(t *testing.T) {
	ctx := context.Background()
	newPassword := ark.NewPassword("changed")
	cases := []struct {
		name     string
		run      func(t *testing.T, repo *ark.Repository, first *ark.Snapshot)
		password ark.Password
	}{
		{"forget", func(t *testing.T, repo *ark.Repository, first *ark.Snapshot) {
			mustForget(t, repo, first)
		}, testPassword},
		{"forget and prune", func(t *testing.T, repo *ark.Repository, first *ark.Snapshot) {
			mustForget(t, repo, first)
			if _, err := repo.Prune(ctx); err != nil {
				t.Fatalf("Prune: %v", err)
			}
		}, testPassword},
		{"prune", func(t *testing.T, repo *ark.Repository, _ *ark.Snapshot) {
			if _, err := repo.Prune(ctx); err != nil {
				t.Fatalf("Prune: %v", err)
			}
		}, testPassword},
		{"repair index", func(t *testing.T, repo *ark.Repository, _ *ark.Snapshot) {
			if _, err := repo.RebuildIndex(ctx); err != nil {
				t.Fatalf("RebuildIndex: %v", err)
			}
		}, testPassword},
		{"forget, prune and repair index", func(t *testing.T, repo *ark.Repository, first *ark.Snapshot) {
			mustForget(t, repo, first)
			if _, err := repo.Prune(ctx); err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if _, err := repo.RebuildIndex(ctx); err != nil {
				t.Fatalf("RebuildIndex: %v", err)
			}
		}, testPassword},
		{"key passwd", func(t *testing.T, repo *ark.Repository, _ *ark.Snapshot) {
			if err := repo.ChangePassword(ctx, newPassword); err != nil {
				t.Fatalf("ChangePassword: %v", err)
			}
		}, newPassword},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, mine, dir, first, second, planted := growthRepo(t)
			treePacks := func() []string {
				return objectNames(t, mine, ark.TreePackFile)
			}
			before := treePacks()
			tc.run(t, repo, first)

			for name, want := range planted {
				if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s = %q, %v; want it kept as it was", name, got, err)
				}
			}
			b, err := arklocal.New(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			again, err := ark.Open(ctx, b, tc.password)
			if err != nil {
				t.Fatalf("Open beside a key file of a later build: %v", err)
			}
			defer again.Close()
			info, err := again.Info(ctx)
			if err != nil {
				t.Fatalf("Info: %v", err)
			}
			if want := dirBytes(t, dir, "config") + dirBytes(t, dir, "lostpacks"); info.Stored.Other != want {
				t.Errorf("Info counts %d bytes of other objects, want %d: those in config/ and lostpacks/",
					info.Stored.Other, want)
			}
			snaps, err := again.Snapshots(ctx, ark.SnapshotFilter{Labels: map[string]string{"ark/later": "yes"}})
			if err != nil || !slices.ContainsFunc(snaps, func(s *ark.Snapshot) bool { return s.ID == second.ID }) {
				t.Errorf(
					"Snapshots filtered on the label under ark/ = %d snapshots, %v, want the kept one",
					len(snaps),
					err,
				)
			}
			if !extraShown(t, snapshotFS(t, again, second.ID), laterMark) {
				t.Error("the extra field of the kept snapshot is gone")
			}
			if res, err := again.Check(ctx, ark.WithCheckReadPacks()); err != nil ||
				len(res.Errors)+len(res.Warnings) != 0 {
				t.Errorf("Check = %+v, %v; want a clean repository", res, err)
			}
			if tc.name == "forget and prune" && slices.Equal(before, treePacks()) {
				t.Error("the prune repacked nothing: the extra field did not go through a repack")
			}
		})
	}
}

// dirBytes is the size of the files in the namespace sub of the repository at dir.
func dirBytes(t *testing.T, dir, sub string) int64 {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, sub))
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		n += fi.Size()
	}
	return n
}

// TestLabelUnderArkSurvivesListFilterExportImport: version 1 keeps a label under
// ark/ with the snapshot, lists it, filters on it and carries it through an
// export and an import.
func TestLabelUnderArkSurvivesListFilterExportImport(t *testing.T) {
	ctx := context.Background()
	repo, _, _, _, second, _ := growthRepo(t)
	has := func(repo *ark.Repository, id ark.SnapshotID) bool {
		snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{Labels: map[string]string{"ark/later": "yes"}})
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(snaps, func(s *ark.Snapshot) bool {
			return s.ID == id && s.Labels["ark/later"] == "yes"
		})
	}
	if !has(repo, second.ID) {
		t.Fatal("a listing filtered on the label under ark/ does not show the snapshot with the label")
	}
	otherValue := ark.SnapshotFilter{Labels: map[string]string{"ark/later": "no"}}
	if snaps, err := repo.Snapshots(ctx, otherValue); err != nil || len(snaps) != 0 {
		t.Errorf("a filter on another value shows %d snapshots, %v", len(snaps), err)
	}
	var archive bytes.Buffer
	if err := repo.Export(ctx, second.ID, &archive); err != nil {
		t.Fatalf("Export: %v", err)
	}
	other := openRepo(t, arkmem.New())
	imported, err := other.Import(ctx, &archive)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if !has(other, imported.ID) {
		t.Error("the label under ark/ did not survive an export and an import")
	}
}

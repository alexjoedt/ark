package ark_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/internal/debugnode"
)

// rootInfo is a root directory with what a 16-bit id, a second-resolution
// time, a 0777 mode or a text value would lose.
func rootInfo(path string) ark.FileInfo {
	return ark.FileInfo{
		Path:    path,
		Type:    ark.FileTypeDirectory,
		Mode:    0o750 | os.ModeSetgid,
		UID:     100000,
		GID:     70000,
		ModTime: time.Unix(1700000000, 123456789).UTC(),
		Xattrs:  map[string][]byte{"user.bin": {0x00, 0xff, 0x80, '\n'}},
	}
}

func rootedEntries(root ark.FileInfo) []ark.FileInfo {
	mtime := time.Unix(1600000000, 0).UTC()
	return []ark.FileInfo{
		{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o755, ModTime: mtime},
		{Path: "d/f", Type: ark.FileTypeRegular, Mode: 0o644, Size: 5, ModTime: mtime},
		root, // at any point of the walk
		{Path: "g", Type: ark.FileTypeRegular, Mode: 0o644, Size: 3, ModTime: mtime},
	}
}

func backupEntries(t *testing.T, repo *ark.Repository, entries []ark.FileInfo) *ark.Snapshot {
	t.Helper()
	snap, err := repo.Backup(context.Background(), entrySource{entries: entries, opened: new(int)})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	return snap
}

func restoredEntries(t *testing.T, repo *ark.Repository, id ark.SnapshotID, opts ...ark.RestoreOption) []ark.FileInfo {
	t.Helper()
	sink := &entrySink{}
	if _, err := repo.Restore(context.Background(), id, sink, opts...); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	infos := make([]ark.FileInfo, len(sink.entries))
	for i, e := range sink.entries {
		infos[i] = e.FileInfo
	}
	return infos
}

// wantRoot fails unless got is the root entry a reader hands out under path
// for the root a source yielded as rootInfo.
func wantRoot(t *testing.T, what, path string, got ark.FileInfo) {
	t.Helper()
	if want := rootInfo(path); !reflect.DeepEqual(got, want) {
		t.Errorf("%s: the root is\n %+v, want\n %+v", what, got, want)
	}
}

func TestSnapshotStoresItsRootDirectory(t *testing.T) {
	ctx := context.Background()
	for _, path := range []string{".", "./", ""} {
		repo := openRepo(t, arkmem.New())
		snap := backupEntries(t, repo, rootedEntries(rootInfo(path)))

		root, rootTree, err := ark.ManifestRoots(ctx, repo, snap.ID)
		if err != nil || root == "" || rootTree != "" {
			t.Fatalf("root %q, root_tree %q, %v: want root alone", root, rootTree, err)
		}
		if snap.Stats.DirCount != 1 {
			t.Errorf("total_dirs is %d, want 1: the root is not counted", snap.Stats.DirCount)
		}

		got := restoredEntries(t, repo, snap.ID)
		if len(got) != 4 {
			t.Fatalf("the sink received %d entries, want the root and 3: %+v", len(got), got)
		}
		wantRoot(t, "restore", ".", got[0])
		for _, e := range restoredEntries(t, repo, snap.ID, ark.WithRestorePaths("d")) {
			if e.Path == "." {
				t.Error("a restore of some paths handed the root to the sink")
			}
		}

		var walked []ark.FileInfo
		err = repo.Walk(ctx, snap.ID, func(fi ark.FileInfo) error {
			walked = append(walked, fi)
			return nil
		})
		if err != nil || len(walked) != 4 {
			t.Fatalf("Walk: %d entries, %v", len(walked), err)
		}
		wantRoot(t, "walk", "./", walked[0])

		if res, err := repo.Check(ctx); err != nil || len(res.Errors) != 0 {
			t.Errorf("Check: %+v, %v", res, err)
		}
	}
}

func TestReaderShowsTheStoredRoot(t *testing.T) {
	repo := openRepo(t, arkmem.New())
	snap := backupEntries(t, repo, rootedEntries(rootInfo(".")))
	rd, err := repo.OpenReader(context.Background())
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer rd.Close()
	fsys, err := rd.FS(snap.ID)
	if err != nil {
		t.Fatalf("FS: %v", err)
	}
	info, err := fsys.Stat(".")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	want := rootInfo(".")
	if got := info.Sys().(ark.FileInfo); !reflect.DeepEqual(got, want) {
		t.Errorf("the root is\n %+v, want\n %+v", got, want)
	}
	if info.Mode() != want.Mode|os.ModeDir || !info.ModTime().Equal(want.ModTime) {
		t.Errorf("mode %v, mtime %v", info.Mode(), info.ModTime())
	}
	if list, err := fsys.ReadDir("."); err != nil || len(list) != 2 {
		t.Errorf("ReadDir: %d entries, %v, want d and g", len(list), err)
	}

	node, err := debugnode.Dump(fsys, ".")
	if err != nil {
		t.Fatalf("debugnode.Dump: %v", err)
	}
	var debug struct {
		Root struct {
			Name, Mode string
			UID, GID   int
			MtimeNs    int64 `json:"mtime_ns"`
			Xattrs     []struct{ Name, Value string }
		}
		Entries []struct{ Name string }
	}
	if err := json.Unmarshal(node, &debug); err != nil {
		t.Fatalf("debugnode.Dump: %v", err)
	}
	r := debug.Root
	if r.Name != "root" || r.Mode != "02750" || r.UID != 100000 || r.GID != 70000 ||
		r.MtimeNs != want.ModTime.UnixNano() || len(r.Xattrs) != 1 || r.Xattrs[0].Value != "AP+ACg==" {
		t.Errorf("debug node root: %+v", r)
	}
	if len(debug.Entries) != 2 {
		t.Errorf("debug node lists %d entries, want 2", len(debug.Entries))
	}
	if sub, err := debugnode.Dump(fsys, "d"); err != nil || strings.Contains(string(sub), `"root"`) {
		t.Errorf("the node of d shows a root: %s, %v", sub, err)
	}
}

// TestRootlessSourceStoresNoRoot: a source that yields no root keeps
// root_tree, and nothing is made up for a sink or a walk.
func TestRootlessSourceStoresNoRoot(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t, arkmem.New())
	snap := backupEntries(t, repo, rootedEntries(rootInfo("."))[:2])
	root, rootTree, err := ark.ManifestRoots(ctx, repo, snap.ID)
	if err != nil || root != "" || rootTree == "" {
		t.Fatalf("root %q, root_tree %q, %v: want root_tree alone", root, rootTree, err)
	}
	if got := restoredEntries(t, repo, snap.ID); len(got) != 2 || got[0].Path != "d/" {
		t.Errorf("the sink received %+v, want d/ and d/f", got)
	}
}

func TestBackupRefusesARootItCannotStore(t *testing.T) {
	file := rootInfo(".")
	file.Type = ark.FileTypeRegular
	for name, entries := range map[string][]ark.FileInfo{
		"more than once":  {rootInfo("."), rootInfo("./")},
		"not a directory": {file},
	} {
		repo := openRepo(t, arkmem.New())
		_, err := repo.Backup(context.Background(), entrySource{entries: entries, opened: new(int)})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("Backup of a root yielded %s: %v", name, err)
		}
	}
}

// TestPruneKeepsTheRootNode: the second snapshot differs from the first in
// its root alone, so its root node is the only object its backup stored. A
// prune that did not count the node as referenced would remove its pack.
func TestPruneKeepsTheRootNode(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t, arkmem.New())
	first := backupEntries(t, repo, rootedEntries(rootInfo(".")))
	other := rootInfo(".")
	other.Mode = 0o700
	second := backupEntries(t, repo, rootedEntries(other))
	if second.Stats.FilesUnchanged != 2 {
		t.Errorf("the second backup took %d files from its parent, want 2", second.Stats.FilesUnchanged)
	}

	if _, err := repo.Prune(ctx); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := restoredEntries(t, repo, second.ID)[0]; got.Mode != 0o700 {
		t.Errorf("after the prune the second root has mode %v, want 0700", got.Mode)
	}
	wantRoot(t, "after the prune", ".", restoredEntries(t, repo, first.ID)[0])
	if _, err := repo.Forget(ctx, ark.ForgetPolicy{}, ark.SnapshotFilter{IDs: []ark.SnapshotID{first.ID}}); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if _, err := repo.Prune(ctx); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if res, err := repo.Verify(ctx, second.ID); err != nil || !res.OK {
		t.Errorf("Verify after the prune: %+v, %v", res, err)
	}
}

// TestManifestNamesExactlyOneRoot: both keys, or neither, is a manifest no
// build wrote. It is refused wherever a manifest is read, a prune included,
// and still leaves by its ID.
func TestManifestNamesExactlyOneRoot(t *testing.T) {
	ctx := context.Background()
	for name, both := range map[string]bool{"both": true, "neither": false} {
		repo := openRepo(t, arkmem.New())
		snap := backupEntries(t, repo, rootedEntries(rootInfo(".")))
		root, _, err := ark.ManifestRoots(ctx, repo, snap.ID)
		if err != nil {
			t.Fatalf("ManifestRoots: %v", err)
		}
		if !both {
			root = ""
		}
		if err := ark.SetManifestRoots(ctx, repo, snap.ID, root, root); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := repo.Restore(ctx, snap.ID, &entrySink{}); !errors.Is(err, ark.ErrUnsupportedFormat) {
			t.Errorf("%s: Restore: %v, want ErrUnsupportedFormat", name, err)
		}
		if _, err := repo.Prune(ctx); !errors.Is(err, ark.ErrUnsupportedFormat) {
			t.Errorf("%s: Prune: %v, want ErrUnsupportedFormat", name, err)
		}
	}
}

// TestRootNodeHoldsOneDirectoryNamedRoot: a node under the root key that is
// not the one directory entry named "root" is a corrupt tree, to every reader.
func TestRootNodeHoldsOneDirectoryNamedRoot(t *testing.T) {
	ctx := context.Background()
	mtime := time.Unix(1600000000, 0).UTC()
	dir := func(name string) ark.FileInfo {
		return ark.FileInfo{Path: name, Type: ark.FileTypeDirectory, Mode: 0o755, ModTime: mtime}
	}
	file := ark.FileInfo{Path: "root", Type: ark.FileTypeRegular, Mode: 0o644, Size: 1, ModTime: mtime}
	for name, entries := range map[string][]ark.FileInfo{
		"another name":  {dir("d")},
		"two entries":   {dir("root"), dir("d")},
		"a file":        {file},
		"no entry":      {},
		"the root node": {dir("root")},
	} {
		repo := openRepo(t, arkmem.New())
		snap := backupEntries(t, repo, entries)
		// The node of the top-level entries stands in for a root node.
		_, tree, err := ark.ManifestRoots(ctx, repo, snap.ID)
		if err != nil {
			t.Fatalf("ManifestRoots: %v", err)
		}
		if err := ark.SetManifestRoots(ctx, repo, snap.ID, tree, ""); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ok := name == "the root node"
		calls := map[string]func() error{
			"Restore": func() error { _, err := repo.Restore(ctx, snap.ID, &entrySink{}); return err },
			"Walk":    func() error { return repo.Walk(ctx, snap.ID, func(ark.FileInfo) error { return nil }) },
			"Verify":  func() error { _, err := repo.Verify(ctx, snap.ID); return err },
			"FS": func() error {
				rd, err := repo.OpenReader(ctx)
				if err != nil {
					t.Fatalf("OpenReader: %v", err)
				}
				defer rd.Close()
				_, err = rd.FS(snap.ID)
				return err
			},
		}
		for call, fn := range calls {
			if err := fn(); errors.Is(err, ark.ErrCorruptTree) == ok {
				t.Errorf("%s: %s: %v, want a corrupt tree: %v", name, call, err, !ok)
			}
		}
	}
}

// TestExportAndImportKeepTheRoot: the root travels as the directory entry at
// the data prefix, and an export of the imported snapshot writes that entry
// again as the first export did.
func TestExportAndImportKeepTheRoot(t *testing.T) {
	ctx := context.Background()
	// export returns the archive of the snapshot and its entries named data/.
	export := func(repo *ark.Repository, id ark.SnapshotID) (*bytes.Buffer, []*tar.Header) {
		var archive bytes.Buffer
		if err := repo.Export(ctx, id, &archive); err != nil {
			t.Fatalf("Export: %v", err)
		}
		var roots []*tar.Header
		for tr := tar.NewReader(bytes.NewReader(archive.Bytes())); ; {
			h, err := tr.Next()
			if err != nil {
				break
			}
			if h.Name == "data/" {
				roots = append(roots, h)
			}
		}
		return &archive, roots
	}

	repo := openRepo(t, arkmem.New())
	snap := backupEntries(t, repo, rootedEntries(rootInfo(".")))
	archive, first := export(repo, snap.ID)
	if len(first) != 1 || first[0].Typeflag != tar.TypeDir {
		t.Fatalf("the archive holds %d entries named data/, want 1 directory", len(first))
	}
	target := openRepo(t, arkmem.New())
	imported, err := target.Import(ctx, archive)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if root, _, err := ark.ManifestRoots(ctx, target, imported.ID); err != nil || root == "" {
		t.Errorf("the imported snapshot has root %q, %v", root, err)
	}
	wantRoot(t, "import", ".", restoredEntries(t, target, imported.ID)[0])
	if imported.Stats.DirCount != 1 {
		t.Errorf("total_dirs is %d after the import, want 1", imported.Stats.DirCount)
	}
	if _, again := export(target, imported.ID); !reflect.DeepEqual(again, first) {
		t.Errorf("the export of the imported snapshot writes the root as\n %+v, the first as\n %+v", again, first)
	}
}

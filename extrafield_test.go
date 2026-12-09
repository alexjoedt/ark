package ark_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/internal/debugnode"
	"github.com/alexjoedt/ark/internal/laterbuild"
)

// exportedXattrs is the xattrs each entry of an export of snapshot id carries
// as PAX records, by the entry's name in the archive, and the archive.
func exportedXattrs(t *testing.T, repo *ark.Repository, id ark.SnapshotID) (map[string]map[string]string, []byte) {
	t.Helper()
	var archive bytes.Buffer
	if err := repo.Export(context.Background(), id, &archive); err != nil {
		t.Fatalf("Export: %v", err)
	}
	xattrs := map[string]map[string]string{}
	for tr := tar.NewReader(bytes.NewReader(archive.Bytes())); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return xattrs, archive.Bytes()
		}
		if err != nil {
			t.Fatal(err)
		}
		for key, value := range h.PAXRecords {
			if name, ok := strings.CutPrefix(key, "SCHILY.xattr."); ok {
				if xattrs[h.Name] == nil {
					xattrs[h.Name] = map[string]string{}
				}
				xattrs[h.Name][name] = value
			}
		}
	}
}

// restoredXattrs is the xattrs of every entry a restore of snapshot id hands
// its sink, by path.
func restoredXattrs(t *testing.T, repo *ark.Repository, id ark.SnapshotID) map[string]map[string]string {
	t.Helper()
	sink := &entrySink{}
	if _, err := repo.Restore(context.Background(), id, sink); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got := map[string]map[string]string{}
	for _, f := range sink.entries {
		for name, value := range f.Xattrs {
			if got[f.Path] == nil {
				got[f.Path] = map[string]string{}
			}
			got[f.Path][name] = string(value)
		}
	}
	return got
}

// TestAnXattrUnderArkIsAnXattrLikeAnyOther: version 1 reserves no xattr name.
// One that starts with "ark/" is stored without a warning, restored, exported
// and imported with its file.
func TestAnXattrUnderArkIsAnXattrLikeAnyOther(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t, arkmem.New())
	src := entrySource{opened: new(int), entries: []ark.FileInfo{
		{Path: ".", Type: ark.FileTypeDirectory, Mode: 0o755, Xattrs: map[string][]byte{"ark/x": {1}}},
		{Path: "a", Type: ark.FileTypeRegular, Mode: 0o644, Size: 3, Xattrs: map[string][]byte{
			"ark/x": []byte("kept"), "ark/": {}, "user.other": []byte("too"),
		}},
	}}
	snap, err := repo.Backup(ctx, src)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if len(snap.Warnings) != 0 || snap.Stats.Warnings != 0 {
		t.Errorf("the backup warns: %v (%d counted), want no warning", snap.Warnings, snap.Stats.Warnings)
	}
	file := map[string]string{"ark/x": "kept", "ark/": "", "user.other": "too"}
	same := func(got, want map[string]map[string]string) bool {
		return maps.EqualFunc(got, want, maps.Equal[map[string]string])
	}
	want := map[string]map[string]string{"./": {"ark/x": "\x01"}, "a": file}
	if got := restoredXattrs(t, repo, snap.ID); !same(got, want) {
		t.Errorf("restored xattrs %q, want %q", got, want)
	}

	exported, archive := exportedXattrs(t, repo, snap.ID)
	if want := map[string]map[string]string{"data/": {"ark/x": "\x01"}, "data/a": file}; !same(exported, want) {
		t.Errorf("exported xattrs %q, want %q", exported, want)
	}
	other := openRepo(t, arkmem.New())
	imported, err := other.Import(ctx, bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if len(imported.Warnings) != 0 || imported.Stats.Warnings != 0 {
		t.Errorf("the import warns: %v (%d counted), want no warning", imported.Warnings, imported.Stats.Warnings)
	}
	if got := restoredXattrs(t, other, imported.ID); !same(got, want) {
		t.Errorf("xattrs restored after an import %q, want %q", got, want)
	}
}

// handsOut reports whether fi, what a reader hands out for an entry, carries
// mark: as text in a path, a target or an xattr name, or as an xattr value,
// which the JSON form of a FileInfo holds in base64.
func handsOut(t *testing.T, fi any, mark string) bool {
	t.Helper()
	b, err := json.Marshal(fi)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(b, []byte(mark)) ||
		bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString([]byte(mark))))
}

// extraShown reports whether the nodes of a snapshot, the root node included,
// hold an extra field as debugnode.Dump prints it, and fails for a FileInfo of the
// file system that carries mark.
func extraShown(t *testing.T, fsys *ark.SnapshotFS, mark string) bool {
	t.Helper()
	stored := false
	err := fs.WalkDir(fsys, ".", func(dir string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if handsOut(t, info.Sys(), mark) {
			t.Errorf("SnapshotFS hands out %+v, which holds the extra field", info.Sys())
		}
		if !d.IsDir() {
			return nil
		}
		node, err := debugnode.Dump(fsys, dir)
		stored = stored || bytes.Contains(node, []byte(`"extra": [`))
		return err
	})
	if err != nil {
		t.Fatalf("reading the nodes: %v", err)
	}
	return stored
}

// TestOnlyALaterBuildStoresAnExtraField: a backup stores the extra field of a
// tree entry only when it runs as a later build would. No reader of this
// build hands the field out. This build's next backup of the same files
// carries the field of a file it takes unread from its parent and stores
// the directories without it, as does its import of an export.
func TestOnlyALaterBuildStoresAnExtraField(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t, arkmem.New())
	const mark = "laterbuildmark"
	mtime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	src := entrySource{opened: new(int), entries: []ark.FileInfo{
		{Path: ".", Type: ark.FileTypeDirectory, Mode: 0o755, ModTime: mtime},
		{Path: "a", Type: ark.FileTypeRegular, Mode: 0o644, Size: 3, ModTime: mtime, ChangeTime: mtime, Inode: 7},
	}}
	later := laterbuild.WithEntryExtra(ctx, map[string]map[string][]byte{
		".": {"k": []byte(mark)}, "./a": {"k": []byte(mark), "": nil},
	})
	withField, err := repo.Backup(later, src)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if len(withField.Warnings) != 0 {
		t.Errorf("the backup warns: %v", withField.Warnings)
	}
	if !extraShown(t, snapshotFS(t, repo, withField.ID), mark) {
		t.Fatal("the backup of a later build stored no extra field")
	}
	node, err := debugnode.Dump(snapshotFS(t, repo, withField.ID), ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"key": "k"`, `"key": ""`, `"value": "bGF0ZXJidWlsZG1hcms="`} {
		if strings.Count(string(node), want) == 0 {
			t.Errorf("debugnode.Dump shows no %s:\n%s", want, node)
		}
	}

	// No reader hands the field out.
	if err := repo.Walk(ctx, withField.ID, func(fi ark.FileInfo) error {
		if handsOut(t, fi, mark) {
			t.Errorf("Walk hands out %+v, which holds the extra field", fi)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := restoredXattrs(t, repo, withField.ID); len(got) != 0 {
		t.Errorf("a restore hands out the xattrs %q, want none", got)
	}
	exported, archive := exportedXattrs(t, repo, withField.ID)
	if len(exported) != 0 || bytes.Contains(archive, []byte(mark)) {
		t.Errorf("the export carries the xattr records %q or the bytes of the field, want neither", exported)
	}
	if res, err := repo.Check(ctx, ark.WithCheckReadPacks()); err != nil || len(res.Errors)+len(res.Warnings) != 0 {
		t.Errorf("Check = %+v, %v; want a clean repository", res, err)
	}

	// This build's next backup carries the field of the file it takes
	// unread and stores the directory without it.
	plain, err := repo.Backup(ctx, src)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if *src.opened != 1 || plain.Stats.FilesUnchanged != 1 {
		t.Errorf("the second backup opened the file (%d opens, %d unchanged), want it taken from the parent",
			*src.opened, plain.Stats.FilesUnchanged)
	}
	node, err = debugnode.Dump(snapshotFS(t, repo, plain.ID), ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"key": "k"`, `"key": ""`, `"value": "bGF0ZXJidWlsZG1hcms="`} {
		if n := strings.Count(string(node), want); n != 1 {
			t.Errorf("debugnode.Dump of the next backup shows %d of %s, want the file's only:\n%s", n, want, node)
		}
	}
	if res, err := repo.Check(ctx, ark.WithCheckReadPacks()); err != nil || len(res.Errors)+len(res.Warnings) != 0 {
		t.Errorf("Check = %+v, %v; want a clean repository", res, err)
	}

	// A run as a later build stores the fields it names and no other: the
	// file it takes unread keeps none the run leaves out.
	dirOnly, err := repo.Backup(laterbuild.WithEntryExtra(ctx, map[string]map[string][]byte{
		".": {"k": []byte(mark)},
	}), src)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if dirOnly.Stats.FilesUnchanged != 1 {
		t.Errorf("the later build took %d files unread, want 1", dirOnly.Stats.FilesUnchanged)
	}
	node, err = debugnode.Dump(snapshotFS(t, repo, dirOnly.ID), ".")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(node), `"key": ""`) {
		t.Errorf("the later build carried a field of the file it did not name:\n%s", node)
	}

	// A file that is read again loses the field.
	src.entries[1].Size = 4
	src.entries[1].ModTime = mtime.Add(time.Hour)
	reread, err := repo.Backup(ctx, src, ark.WithParent(plain.ID))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if reread.Stats.FilesUnchanged != 0 {
		t.Errorf("the backup of a changed file took %d files unread, want 0", reread.Stats.FilesUnchanged)
	}
	if extraShown(t, snapshotFS(t, repo, reread.ID), mark) {
		t.Error("the backup of a changed file kept the extra field")
	}
	other := openRepo(t, arkmem.New())
	imported, err := other.Import(ctx, bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if extraShown(t, snapshotFS(t, other, imported.ID), mark) {
		t.Error("the import by this build stored an extra field")
	}
}

// snapshotFS is snapshot id of repo as a file system, read through a reader
// of its own that the test closes.
func snapshotFS(t *testing.T, repo *ark.Repository, id ark.SnapshotID) *ark.SnapshotFS {
	t.Helper()
	rd, err := repo.OpenReader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rd.Close() })
	fsys, err := rd.FS(id)
	if err != nil {
		t.Fatal(err)
	}
	return fsys
}

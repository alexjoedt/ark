package ark_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/internal/laterbuild"
	"github.com/alexjoedt/ark/internal/v1fixture"
)

// The stored repositories of format version 1 (scripts/v1fixture), one with a
// password and one without. A build that fails these tests can no longer read
// what version 1 wrote, or names other chunks or tree nodes for the same
// input. The fixture may be stored again to make them pass only before v1.1.0
// is tagged: never after the tag. Pack and index bytes are not compared, nor
// are snapshot bytes beyond the writer suffix and the hex excludes of a
// manifest, nor key file bytes beyond the version and kdf prefix;
// golden_internal_test.go pins the JSON a writer emits.

// eachFixture runs fn for every stored repository.
func eachFixture(t *testing.T, fn func(t *testing.T, fx v1fixture.Repo)) {
	t.Helper()
	for _, fx := range v1fixture.Repos() {
		t.Run(filepath.Base(fx.Dir), func(t *testing.T) { fn(t, fx) })
	}
}

// copyFixture copies a stored repository into dst, only the namespaces in
// types when any are given, so no test writes into testdata.
func copyFixture[B ark.Backend](t *testing.T, fx v1fixture.Repo, dst B, types ...ark.HandleType) B {
	t.Helper()
	ctx := context.Background()
	src, err := arklocal.New(fx.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if len(types) == 0 {
		for typ := ark.ConfigFile; typ <= ark.LostPackFile; typ++ {
			types = append(types, typ)
		}
	}
	for _, typ := range types {
		var names []string
		if err := src.List(ctx, typ, func(bi ark.BlobInfo) error {
			names = append(names, bi.Name)
			return nil
		}); err != nil {
			t.Fatalf("list %s: %v", typ, err)
		}
		for _, name := range names {
			h := ark.Handle{Type: typ, Name: name}
			if err := dst.Put(ctx, h, bytes.NewReader(readObject(t, src, typ, name))); err != nil {
				t.Fatalf("put %s/%s: %v", typ, name, err)
			}
		}
	}
	return dst
}

func openFixture(t *testing.T, fx v1fixture.Repo, b ark.Backend) *ark.Repository {
	t.Helper()
	repo, err := ark.Open(context.Background(), b, fx.Password)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

// fixtureSnapshots returns the stored snapshots, oldest first.
func fixtureSnapshots(t *testing.T, repo *ark.Repository) []*ark.Snapshot {
	t.Helper()
	snaps, err := repo.Snapshots(context.Background(), ark.SnapshotFilter{})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(snaps, func(a, b *ark.Snapshot) int { return a.CreatedAt.Compare(b.CreatedAt) })
	if len(snaps) != len(v1fixture.Snapshots()) {
		t.Fatalf("the fixture holds %d snapshots, want %d", len(snaps), len(v1fixture.Snapshots()))
	}
	return snaps
}

// entrySink keeps every entry a restore hands it, with its content.
type entrySink struct {
	meta    ark.SourceMeta
	entries []v1fixture.File
}

func (s *entrySink) Open(_ context.Context, meta ark.SourceMeta) error {
	s.meta = meta
	return nil
}

func (s *entrySink) Receive(_ context.Context, fi ark.FileInfo, r io.Reader) error {
	f := v1fixture.File{FileInfo: fi}
	if r != nil {
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		f.Content = data
	}
	s.entries = append(s.entries, f)
	return nil
}

func (*entrySink) Close() error { return nil }

func TestFixtureV1RestoresWhatItsSourceYielded(t *testing.T) {
	eachFixture(t, func(t *testing.T, fx v1fixture.Repo) {
		ctx := context.Background()
		b := copyFixture(t, fx, arkmem.New())
		repo := openFixture(t, fx, b)
		snaps := fixtureSnapshots(t, repo)

		for i, want := range v1fixture.Snapshots() {
			snap := snaps[i]
			if !snap.CreatedAt.Equal(want.Time) || snap.Host != v1fixture.Host ||
				snap.SourceName != want.Meta.Name || snap.SourceType != want.Meta.Type ||
				!slices.Equal(snap.Tags, want.Tags) || !maps.Equal(snap.Labels, want.Labels) ||
				!slices.Equal(snap.Excludes, want.Meta.Excludes) || snap.Comment != want.Comment ||
				snap.Stats.Warnings != want.Warnings() {
				t.Errorf("snapshot %d: %+v", i, snap)
			}

			// A source that yields its root directory has a manifest with
			// root, any other one with root_tree.
			rooted := slices.ContainsFunc(want.Files, func(f v1fixture.File) bool { return f.Path == "." })
			root, rootTree, err := ark.ManifestRoots(ctx, repo, snap.ID)
			if err != nil || (root != "") != rooted || (rootTree != "") == rooted {
				t.Errorf("snapshot %d: root %q, root_tree %q, %v; the source yields a root: %v",
					i, root, rootTree, err, rooted)
			}

			sink := &entrySink{}
			res, err := repo.Restore(ctx, snap.ID, sink)
			if err != nil {
				t.Fatalf("restore snapshot %d: %v", i, err)
			}
			if len(res.Skipped) != 0 {
				t.Errorf("restore snapshot %d skipped %v", i, res.Skipped)
			}
			got := make(map[string]v1fixture.File, len(sink.entries))
			for _, f := range sink.entries {
				f.Path = strings.TrimSuffix(f.Path, "/") // a restore names a directory with a trailing slash
				got[f.Path] = f
			}
			byPath := make(map[string]v1fixture.File, len(want.Files))
			for _, w := range want.Files {
				byPath[w.Path] = w
			}
			if len(got) != len(want.Files) {
				t.Errorf("snapshot %d restored %d entries, want %d", i, len(got), len(want.Files))
			}
			for _, w := range want.Files {
				g, ok := got[w.Path]
				if !ok {
					t.Errorf("snapshot %d: %q not restored", i, w.Path)
					continue
				}
				if w = restored(w, byPath); !sameEntry(g, w) {
					t.Errorf("snapshot %d: %q restored as\n%+v\nwant\n%+v", i, w.Path, g.FileInfo, w.FileInfo)
				}
			}
		}
		if snaps[1].ParentID != snaps[0].ID || snaps[2].ParentID != "" {
			t.Errorf("parents %q and %q, want %q and none: two series",
				snaps[1].ParentID, snaps[2].ParentID, snaps[0].ID)
		}

		// A chunk and a tree node of each codec, so a reader that drops one
		// fails here.
		for _, typ := range []ark.HandleType{ark.BlobFile, ark.TreeFile} {
			formats := map[byte]int{}
			for _, name := range blobNames(t, repo, typ) {
				formats[readBlob(t, b, repo, typ, name)[0]]++
			}
			if formats[0x02] == 0 || formats[0x03] == 0 || len(formats) != 2 {
				t.Errorf("format bytes of the %s: %v, want zstd (0x02) and raw (0x03) both", typ, formats)
			}
		}

		if res := mustCheck(t, repo); len(res.Errors)+len(res.Warnings) != 0 {
			t.Errorf("check: %+v", res)
		}
	})
}

// restored returns want as a restore hands it out. A hardlink comes back with
// the regular file it names, through any links between, and with that file's
// size; a file that changed while it was read comes back without its mtime.
func restored(want v1fixture.File, byPath map[string]v1fixture.File) v1fixture.File {
	if want.Type == ark.FileTypeHardlink {
		target := byPath[want.LinkDest]
		for hops := 0; target.Type == ark.FileTypeHardlink; hops++ {
			if hops > len(byPath) {
				panic("hardlink cycle at " + want.Path)
			}
			target = byPath[target.LinkDest]
		}
		want.LinkDest, want.Size = target.Path, target.Size
	}
	if want.Changed {
		want.ModTime = time.Time{}
	}
	// What a later build keeps for itself stays in the repository.
	want.Xattrs = maps.Clone(want.Xattrs)
	maps.DeleteFunc(want.Xattrs, func(name string, _ []byte) bool { return reservedName(name) })
	return want
}

func reservedName(xattr string) bool { return strings.HasPrefix(xattr, ark.ReservedXattrPrefix) }

// reservedEntries counts the entries of s with an xattr under
// ark.ReservedXattrPrefix.
func reservedEntries(s v1fixture.Snapshot) int64 {
	var n int64
	for _, f := range s.Files {
		if slices.ContainsFunc(slices.Collect(maps.Keys(f.Xattrs)), reservedName) {
			n++
		}
	}
	return n
}

// storedReserved counts the xattrs under ark.ReservedXattrPrefix in the nodes
// of a snapshot, the root node included, as DebugNode prints them.
func storedReserved(t *testing.T, fsys *ark.SnapshotFS) int {
	t.Helper()
	n := 0
	err := fs.WalkDir(fsys, ".", func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		node, err := fsys.DebugNode(dir)
		n += strings.Count(string(node), `"name": "`+ark.ReservedXattrPrefix)
		return err
	})
	if err != nil {
		t.Fatalf("reading the nodes: %v", err)
	}
	return n
}

// TestFixtureV1KeepsReservedXattrsToItself reads the entries a later build
// stored with an xattr under ark.ReservedXattrPrefix: the nodes hold them, and
// no reader hands one out. Restore is in
// TestFixtureV1RestoresWhatItsSourceYielded, whose sink is no sink of ark.
func TestFixtureV1KeepsReservedXattrsToItself(t *testing.T) {
	eachFixture(t, func(t *testing.T, fx v1fixture.Repo) {
		ctx := context.Background()
		repo := openFixture(t, fx, copyFixture(t, fx, arkmem.New()))
		plain := openFixture(t, fx, copyFixture(t, fx, arkmem.New(), ark.ConfigFile, ark.KeyFile))
		snaps := fixtureSnapshots(t, repo)
		rd, err := repo.OpenReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer rd.Close()
		shown := func(where string, i int, fi ark.FileInfo) {
			for name := range fi.Xattrs {
				if reservedName(name) {
					t.Errorf("snapshot %d: %s shows the xattr %q of %q", i, where, name, fi.Path)
				}
			}
		}

		for i, want := range v1fixture.Snapshots() {
			id := snaps[i].ID
			wantStored := 0
			for _, f := range want.Files {
				for name := range f.Xattrs {
					if reservedName(name) {
						wantStored++
					}
				}
			}
			if i < 2 && wantStored != 3 {
				t.Fatalf("snapshot %d of the fixture source yields %d reserved xattrs, want 3", i, wantStored)
			}
			fsys, err := rd.FS(id)
			if err != nil {
				t.Fatal(err)
			}
			if got := storedReserved(t, fsys); got != wantStored {
				t.Errorf("snapshot %d stores %d reserved xattrs, want %d", i, got, wantStored)
			}

			entries := 0
			if err := repo.Walk(ctx, id, func(fi ark.FileInfo) error {
				entries++
				shown("Walk", i, fi)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if entries != len(want.Files) {
				t.Errorf("snapshot %d: Walk yields %d entries, want %d", i, entries, len(want.Files))
			}
			if err := fs.WalkDir(fsys, ".", func(_ string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := d.Info()
				if err != nil {
					return err
				}
				shown("SnapshotFS", i, info.Sys().(ark.FileInfo))
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			var archive bytes.Buffer
			if err := repo.Export(ctx, id, &archive); err != nil {
				t.Fatal(err)
			}
			records := 0
			for tr := tar.NewReader(&archive); ; {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				for key := range h.PAXRecords {
					if name, ok := strings.CutPrefix(key, "SCHILY.xattr."); ok {
						records++
						if reservedName(name) {
							t.Errorf("snapshot %d: the export of %q carries the record %q", i, h.Name, key)
						}
					}
				}
			}
			if i < 2 && records != 5 {
				t.Errorf("snapshot %d: the export carries %d xattr records, want the 5 not reserved", i, records)
			}

			// The same source through this build: every such entry is stored
			// without the xattr and counts a warning.
			snap, err := plain.Backup(ctx, want.Source(), want.Options()...)
			if err != nil {
				t.Fatalf("backup %d: %v", i, err)
			}
			lost := 0
			for _, w := range snap.Warnings {
				if errors.Is(w, ark.ErrReservedXattr) {
					lost++
				}
			}
			if n := reservedEntries(want); int64(lost) != n || snap.Stats.Warnings != want.Warnings()+n {
				t.Errorf("backup %d: %d warnings for a reserved xattr of %d, want %d of %d: %v",
					i, lost, snap.Stats.Warnings, n, want.Warnings()+n, snap.Warnings)
			}
			prd, err := plain.OpenReader(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pfs, err := prd.FS(snap.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := storedReserved(t, pfs); got != 0 {
				t.Errorf("backup %d stored %d reserved xattrs, want none", i, got)
			}
			if err := prd.Close(); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// sameEntry compares what a restore handed out with what it should.
func sameEntry(got, want v1fixture.File) bool {
	return got.Path == want.Path && got.Type == want.Type && got.Mode == want.Mode &&
		got.UID == want.UID && got.GID == want.GID && got.Size == want.Size &&
		got.ModTime.Equal(want.ModTime) && got.ChangeTime.Equal(want.ChangeTime) &&
		got.Inode == want.Inode && got.LinkDest == want.LinkDest &&
		got.DevMajor == want.DevMajor && got.DevMinor == want.DevMinor &&
		maps.EqualFunc(got.Xattrs, want.Xattrs, bytes.Equal) && bytes.Equal(got.Content, want.Content)
}

// TestFixtureV1StoredObjects reads what the fixture holds beside its trees:
// key files of version 2 under each kdf, manifests with the writer and with a
// string in hex form, a lock and the lost-pack marker.
func TestFixtureV1StoredObjects(t *testing.T) {
	eachFixture(t, func(t *testing.T, fx v1fixture.Repo) {
		ctx := context.Background()
		b := copyFixture(t, fx, newOpCountingBackend())
		repo := openFixture(t, fx, b)
		snaps := fixtureSnapshots(t, repo)

		keys := objectNames(t, b, ark.KeyFile)
		if len(keys) != 1 {
			t.Fatalf("%d key files, want 1", len(keys))
		}
		if kf := readObject(t, b, ark.KeyFile, keys[0]); !bytes.HasPrefix(kf, []byte(`{"version":2,"kdf":"`+fx.KDF+`",`)) {
			t.Errorf("key file %s, want version 2 and kdf %s", kf, fx.KDF)
		}

		for i, snap := range snaps {
			m, err := ark.OpenObject(ctx, repo, ark.SnapshotFile, string(snap.ID))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasSuffix(m, []byte(`,"writer":"ark (devel)"}`)) {
				t.Errorf("manifest %d does not end with the writer of an untagged build: %s", i, m)
			}
			if hex := `"excludes":["*.tmp","hex:63616368652fff2a"]`; i == 1 && !bytes.Contains(m, []byte(hex)) {
				t.Errorf("manifest 1 holds no %s: %s", hex, m)
			}
		}

		// The shared lock a backup held when its process died, read a minute
		// after it was stored: a prune yields to it.
		locks, err := repo.Locks(ctx)
		if err != nil || len(locks) != 1 {
			t.Fatalf("Locks = %+v, %v; want the one stored lock", locks, err)
		}
		held := locks[0].Time.Add(time.Minute)
		ark.SetClock(repo, func() time.Time { return held })
		locks, err = repo.Locks(ctx)
		if err != nil || len(locks) != 1 {
			t.Fatalf("Locks = %+v, %v; want the one stored lock", locks, err)
		}
		if l := locks[0]; !slices.Equal(objectNames(t, b, ark.LockFile), []string{l.ID}) || l.Exclusive ||
			l.Stale || l.Time.Year() != 2026 || l.Hostname != v1fixture.Host || l.Username != "fixture" || l.PID != 1 {
			t.Errorf("lock %+v", l)
		}
		if _, err := repo.Prune(ctx); !errors.Is(err, ark.ErrRepoLocked) {
			t.Errorf("Prune under the stored lock = %v, want ErrRepoLocked", err)
		}
		ark.SetClock(repo, time.Now)

		// The marker, and a backup that sees it: one that takes its only file
		// unread from the parent loads the data index while the marker is
		// stored, and does not once it is gone.
		marker := ark.LostPackMarker(repo)
		if got := objectNames(t, b, ark.LostPackFile); !slices.Equal(got, []string{marker.Name}) {
			t.Fatalf("lost-pack markers %v, want %s", got, marker.Name)
		}
		probe := newStatSource("probe", map[string]statFile{
			"f": {content: "unchanged", mtime: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
		})
		mustBackup(t, repo, probe)
		b.take()
		mustBackup(t, repo, probe)
		if got := b.take(); probe.opens["f"] != 1 || got["list dataindex"] == 0 {
			t.Errorf("backup under the marker: file opened %d times, requests %v; want once and a load of "+
				"the data index", probe.opens["f"], got)
		}
		if err := b.Delete(ctx, marker); err != nil {
			t.Fatal(err)
		}
		mustBackup(t, repo, probe)
		if got := b.take(); probe.opens["f"] != 1 || got["list dataindex"] != 0 {
			t.Errorf("backup without the marker: file opened %d times, requests %v; want once and no load "+
				"of the data index", probe.opens["f"], got)
		}
	})
}

func TestFixtureV1BackupStoresTheSameNames(t *testing.T) {
	eachFixture(t, func(t *testing.T, fx v1fixture.Repo) {
		ctx := context.Background()
		stored := openFixture(t, fx, copyFixture(t, fx, arkmem.New()))
		again := openFixture(t, fx, copyFixture(t, fx, arkmem.New(), ark.ConfigFile, ark.KeyFile))

		storedSnaps := fixtureSnapshots(t, stored)
		for i, s := range v1fixture.Snapshots() {
			// As the fixture was written: with the xattrs of a later build.
			snap, err := again.Backup(laterbuild.WithReservedXattrs(ctx), s.Source(), s.Options()...)
			if err != nil {
				t.Fatalf("backup %d: %v", i, err)
			}
			want, err := ark.RootTree(ctx, stored, storedSnaps[i].ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ark.RootTree(ctx, again, snap.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("snapshot %d: root tree %s, the fixture stores %s", i, got, want)
			}
		}
		for _, typ := range []ark.HandleType{ark.BlobFile, ark.TreeFile} {
			if got, want := blobNames(t, again, typ), blobNames(t, stored, typ); !slices.Equal(got, want) {
				t.Errorf("%s names:\n%v\nthe fixture stores\n%v", typ, got, want)
			}
		}
	})
}

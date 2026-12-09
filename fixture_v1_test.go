package ark_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/internal/debugnode"
	"github.com/alexjoedt/ark/internal/v1fixture"
)

// The stored repositories of format version 1 (scripts/v1fixture), one with a
// password and one without. A build that fails these tests can no longer read
// what version 1 wrote, or names other chunks or tree nodes for the same
// input. The fixture is never stored again since v0.5.0: a failure here means
// the format changed. Pack and index bytes are not compared, nor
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
	return want
}

// storedExtra is the extra pairs in the nodes of a snapshot, the root node
// included, by the path of their entry, as debugnode.Dump prints them.
func storedExtra(t *testing.T, fsys *ark.SnapshotFS) map[string]map[string][]byte {
	t.Helper()
	type entry struct {
		Name  string `json:"name"`
		Extra []struct {
			Key    string `json:"key"`
			KeyRaw string `json:"key_raw"`
			Value  []byte `json:"value"`
		} `json:"extra"`
	}
	got := map[string]map[string][]byte{}
	add := func(p string, e entry) {
		for _, x := range e.Extra {
			key := x.Key
			if x.KeyRaw != "" {
				raw, err := base64.StdEncoding.DecodeString(x.KeyRaw)
				if err != nil {
					t.Fatalf("key_raw %q of %s: %v", x.KeyRaw, p, err)
				}
				key = string(raw)
			}
			if got[p] == nil {
				got[p] = map[string][]byte{}
			}
			got[p][key] = x.Value
		}
	}
	err := fs.WalkDir(fsys, ".", func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		out, err := debugnode.Dump(fsys, dir)
		if err != nil {
			return err
		}
		var node struct {
			Root    *entry  `json:"root"`
			Entries []entry `json:"entries"`
		}
		if err := json.Unmarshal(out, &node); err != nil {
			return err
		}
		if node.Root != nil {
			add(".", *node.Root)
		}
		for _, e := range node.Entries {
			add(path.Join(dir, e.Name), e)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("reading the nodes: %v", err)
	}
	return got
}

// TestFixtureV1KeepsTheExtraFieldToItself reads the entries a later build
// stored with an extra field. The nodes hold the pairs, every node of the
// fixture encodes back to the bytes it was read from and so keeps its name,
// and no reader hands a pair out. Restore is in
// TestFixtureV1RestoresWhatItsSourceYielded.
func TestFixtureV1KeepsTheExtraFieldToItself(t *testing.T) {
	eachFixture(t, func(t *testing.T, fx v1fixture.Repo) {
		ctx := context.Background()
		repo := openFixture(t, fx, copyFixture(t, fx, arkmem.New()))
		snaps := fixtureSnapshots(t, repo)

		// docs/readme.txt changes between the two snapshots of the file
		// series, so two nodes hold its entry and the note.
		noted := 0
		for _, name := range blobNames(t, repo, ark.TreeFile) {
			stored, err := ark.OpenObject(ctx, repo, ark.TreeFile, name)
			if err != nil {
				t.Fatal(err)
			}
			again, err := ark.ReencodeTreeNode(stored)
			if err != nil || !bytes.Equal(again, stored) || ark.ObjectName(repo, again) != name {
				t.Errorf("node %s encodes to other bytes (%v):\n got %x\nwant %x", name, err, again, stored)
			}
			if bytes.Contains(stored, []byte(v1fixture.ExtraNote)) {
				noted++
			}
		}
		if noted != 2 {
			t.Errorf("%d nodes hold the note of the fixture, want 2", noted)
		}

		for i, want := range v1fixture.Snapshots() {
			id := snaps[i].ID
			wantExtra := map[string]map[string][]byte{}
			xattrs := 0
			for _, f := range want.Files {
				xattrs += len(f.Xattrs)
				if len(f.Extra) > 0 {
					wantExtra[f.Path] = f.Extra
				}
			}
			if i < 2 && len(wantExtra) != 3 {
				t.Fatalf("snapshot %d of the fixture source has %d entries with an extra field, want 3",
					i, len(wantExtra))
			}
			fsys := snapshotFS(t, repo, id)
			got := storedExtra(t, fsys)
			samePairs := func(g, w map[string][]byte) bool { return maps.EqualFunc(g, w, bytes.Equal) }
			if !maps.EqualFunc(got, wantExtra, samePairs) {
				t.Errorf("snapshot %d stores the extra pairs %q, want %q", i, got, wantExtra)
			}

			// Every key of the fixture starts with "fixture/", which no path,
			// target or xattr of it holds.
			shown := func(where string, fi any) {
				if handsOut(t, fi, "fixture/") || handsOut(t, fi, v1fixture.ExtraNote) {
					t.Errorf("snapshot %d: %s hands out %+v, which holds an extra pair", i, where, fi)
				}
			}
			entries := 0
			if err := repo.Walk(ctx, id, func(fi ark.FileInfo) error {
				entries++
				shown("Walk", fi)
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
				shown("SnapshotFS", info.Sys())
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			exported, archive := exportedXattrs(t, repo, id)
			records := 0
			for _, x := range exported {
				records += len(x)
			}
			if records != xattrs || bytes.Contains(archive, []byte(v1fixture.ExtraNote)) ||
				bytes.Contains(archive, []byte("fixture/")) {
				t.Errorf("snapshot %d: the export carries %d xattr records or the bytes of an extra pair, "+
					"want the %d xattrs of the source and no pair", i, records, xattrs)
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
		if kf := readObject(
			t,
			b,
			ark.KeyFile,
			keys[0],
		); !bytes.HasPrefix(
			kf,
			[]byte(`{"version":2,"kdf":"`+fx.KDF+`",`),
		) {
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
			snap, err := again.Backup(s.Context(ctx), s.Source(), s.Options()...)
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

// TestFixtureV1ImportsTheStoredArchive imports the stored export archive into
// each fixture repository, which holds the keys and chunker the root node
// name depends on, and compares the name with the one version 1 stores. A
// build that fails it reads an archive of version 1 into another tree.
func TestFixtureV1ImportsTheStoredArchive(t *testing.T) {
	data, err := os.ReadFile(v1fixture.Archive)
	if err != nil {
		t.Fatal(err)
	}
	checkArchiveCoverage(t, data)
	roots := map[string]string{
		v1fixture.Dir:           "5592d25484c1124ae1de176fc487937f0c37f792b6d64b8bdf584b32117211bc",
		v1fixture.DirNoPassword: "641f4373eb11856d2f375ddb1be56427d04c69c1c18705317647d8947cb9b31c",
	}
	want := v1fixture.Snapshots()[1]
	eachFixture(t, func(t *testing.T, fx v1fixture.Repo) {
		ctx := context.Background()
		repo := openFixture(t, fx, copyFixture(t, fx, arkmem.New(), ark.ConfigFile, ark.KeyFile))
		snap, err := repo.Import(ctx, bytes.NewReader(data))
		if err != nil {
			t.Fatalf("Import: %v", err)
		}
		if !snap.CreatedAt.Equal(want.Time) || snap.Host != v1fixture.Host || snap.SourceName != want.Meta.Name ||
			snap.SourceType != want.Meta.Type || !slices.Equal(snap.Tags, want.Tags) ||
			!maps.Equal(snap.Labels, want.Labels) || !slices.Equal(snap.Excludes, want.Meta.Excludes) ||
			snap.Comment != want.Comment || snap.ParentID == "" || snap.Stats.Warnings != 0 {
			t.Errorf("imported snapshot %+v", snap)
		}
		root, err := ark.RootNode(ctx, repo, snap.ID)
		if err != nil {
			t.Fatal(err)
		}
		if root != roots[fx.Dir] {
			t.Errorf("root node %s, version 1 stores %s", root, roots[fx.Dir])
		}
	})
}

// TestFixtureV1ExportsTheStoredArchive exports the snapshot the stored
// archive was made of and compares the bytes, the one link the archive
// changes put back: the metadata member, its mode and indent, the headers and
// the device fields are what version 1 writes. A build that fails it writes
// another archive for the same snapshot.
func TestFixtureV1ExportsTheStoredArchive(t *testing.T) {
	want, err := os.ReadFile(v1fixture.Archive)
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		ID ark.SnapshotID `json:"id"`
	}
	tr := tar.NewReader(bytes.NewReader(want))
	if h, err := tr.Next(); err != nil || h.Name != "metadata.json" {
		t.Fatalf("the stored archive does not open with metadata.json: %v", err)
	}
	if err := json.NewDecoder(tr).Decode(&meta); err != nil || meta.ID == "" {
		t.Fatalf("the metadata of the stored archive names no snapshot: %v", err)
	}
	i := slices.IndexFunc(v1fixture.Repos(), func(fx v1fixture.Repo) bool { return fx.Dir == v1fixture.DirNoPassword })
	fx := v1fixture.Repos()[i]
	repo := openFixture(t, fx, copyFixture(t, fx, arkmem.New()))
	var export bytes.Buffer
	if err := repo.Export(context.Background(), meta.ID, &export); err != nil {
		t.Fatalf("Export of %s: %v", meta.ID, err)
	}
	var got bytes.Buffer
	relinked := false
	tr, tw := tar.NewReader(&export), tar.NewWriter(&got)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "data/data/big.hard2" && h.Linkname == "data/data/big.bin" {
			h.Linkname, relinked = "data/data/big.hard", true
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if !relinked {
		t.Error("the export holds no data/data/big.hard2 linked to data/data/big.bin, " +
			"the one link the stored archive changes")
	}
	if !bytes.Equal(got.Bytes(), want) {
		n := 0
		for n < min(got.Len(), len(want)) && got.Bytes()[n] == want[n] {
			n++
		}
		t.Errorf("export is %d bytes, the stored archive %d, first difference at byte %d", got.Len(), len(want), n)
	}
}

// TestFixtureV1ImportImpliesAMissingDirectory imports the stored archive
// without the member of data/docs/: the import stores the directory with mode
// 0755 and the owner and mtime of the first member below it.
func TestFixtureV1ImportImpliesAMissingDirectory(t *testing.T) {
	data, err := os.ReadFile(v1fixture.Archive)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	tr, tw := tar.NewReader(bytes.NewReader(data)), tar.NewWriter(&archive)
	var first *tar.Header
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "data/docs/" {
			continue
		}
		if first == nil && strings.HasPrefix(h.Name, "data/docs/") {
			first = h
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if first == nil {
		t.Fatal("the stored archive holds no member below data/docs/")
	}
	i := slices.IndexFunc(v1fixture.Repos(), func(fx v1fixture.Repo) bool { return fx.Dir == v1fixture.DirNoPassword })
	fx := v1fixture.Repos()[i]
	ctx := context.Background()
	repo := openFixture(t, fx, copyFixture(t, fx, arkmem.New(), ark.ConfigFile, ark.KeyFile))
	snap, err := repo.Import(ctx, &archive)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	var sink entrySink
	if _, err := repo.Restore(ctx, snap.ID, &sink); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	j := slices.IndexFunc(sink.entries, func(f v1fixture.File) bool { return f.Path == "docs/" })
	if j < 0 {
		t.Fatal("no entry docs/ restored")
	}
	got := sink.entries[j].FileInfo
	if got.Type != ark.FileTypeDirectory || got.Mode != 0o755 || got.UID != first.Uid ||
		got.GID != first.Gid || !got.ModTime.Equal(first.ModTime) {
		t.Errorf("implied directory %+v, want mode 0755 with the owner and mtime of %s", got, first.Name)
	}
}

// checkArchiveCoverage fails unless the archive holds the root, every entry
// type, a hardlink that names another hardlink, an xattr and a name that is
// not UTF-8.
func checkArchiveCoverage(t *testing.T, data []byte) {
	t.Helper()
	types := map[byte]bool{}
	links := map[string]bool{}
	var root, chain, xattr, raw bool
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		types[h.Typeflag] = true
		root = root || h.Name == "data/"
		chain = chain || h.Typeflag == tar.TypeLink && links[h.Linkname]
		if h.Typeflag == tar.TypeLink {
			links[h.Name] = true
		}
		raw = raw || !utf8.ValidString(h.Name)
		for k := range h.PAXRecords {
			xattr = xattr || strings.HasPrefix(k, "SCHILY.xattr.")
		}
	}
	for _, typ := range []byte{
		tar.TypeReg, tar.TypeLink, tar.TypeSymlink, tar.TypeChar, tar.TypeBlock, tar.TypeDir, tar.TypeFifo,
	} {
		if !types[typ] {
			t.Errorf("the archive holds no member of tar type %q", typ)
		}
	}
	if !root || !chain || !xattr || !raw {
		t.Errorf("the archive holds root %v, a hardlink chain %v, an xattr %v, a name not UTF-8 %v; want all",
			root, chain, xattr, raw)
	}
}

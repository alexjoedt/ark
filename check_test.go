package ark_test

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// smallFiles returns a source of n files in two directories, each with its
// own content and so its own chunk, in the order a backup stores them.
func smallFiles(name string, n int) multiSource {
	src := multiSource{name: name, dirs: []string{"a", "b"}, files: map[string]string{}}
	for i := range n {
		p := fmt.Sprintf("%s/f%03d", src.dirs[i%2], i)
		src.files[p] = fmt.Sprintf("content of file %d of %s", i, name)
		src.order = append(src.order, p)
	}
	return src
}

func mustBackup(t *testing.T, repo *ark.Repository, src ark.Source) *ark.Snapshot {
	t.Helper()
	snap, err := repo.Backup(context.Background(), src)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	return snap
}

func mustCheck(t *testing.T, repo *ark.Repository) *ark.CheckResult {
	t.Helper()
	res, err := repo.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	return res
}

// naming reports whether one of findings holds every one of parts.
func naming(findings []string, parts ...string) bool {
	return slices.ContainsFunc(findings, func(f string) bool {
		for _, p := range parts {
			if !strings.Contains(f, p) {
				return false
			}
		}
		return true
	})
}

// place returns the data pack that holds the chunk of content, and where.
func place(t *testing.T, repo *ark.Repository, content string) (pack string, offset, length int64) {
	t.Helper()
	h, offset, length, err := ark.BlobPlace(
		context.Background(), repo, ark.BlobFile, ark.ObjectName(repo, []byte(content)))
	if err != nil {
		t.Fatalf("BlobPlace: %v", err)
	}
	return h.Name, offset, length
}

// cutPack cuts the data pack that holds the chunks of src short, inside the
// chunk in the middle of it, and returns the paths whose chunks the cut hit.
// The chunks reach the pack in any order, so the middle is found by offset.
func cutPack(t *testing.T, b ark.Backend, repo *ark.Repository, src multiSource) []string {
	t.Helper()
	type placed struct {
		path, pack     string
		offset, length int64
	}
	var chunks []placed
	for _, p := range src.order {
		pack, offset, length := place(t, repo, src.files[p])
		chunks = append(chunks, placed{p, pack, offset, length})
	}
	slices.SortFunc(chunks, func(a, b placed) int { return cmp.Compare(a.offset, b.offset) })
	mid := chunks[len(chunks)/2]
	whole := readObject(t, b, ark.DataPackFile, mid.pack)
	putObject(t, b, ark.DataPackFile, mid.pack, whole[:mid.offset+mid.length/2])
	var hit []string
	for _, c := range chunks {
		if c.pack != mid.pack {
			t.Fatalf("fixture: the chunks of %s lie in several packs", src.name)
		}
		if c.offset >= mid.offset {
			hit = append(hit, c.path)
		}
	}
	return hit
}

// TestVerifyReadsEachPackRangeOnce pins what a verify costs: the chunks it
// needs from one pack come in one range read while they lie at most 1 MiB
// apart, no byte range is asked for twice, and progress arrives once per
// pack with the chunk references settled so far.
func TestVerifyReadsEachPackRangeOnce(t *testing.T) {
	ctx := context.Background()
	b := newCountingBackend()
	if err := ark.Init(ctx, b, testPassword); err != nil {
		t.Fatalf("Init: %v", err)
	}
	var fetches []ark.ProgressEvent
	// One writer, so the chunks reach the pack in the order of the source.
	repo, err := ark.Open(ctx, b, testPassword, ark.WithConcurrency(1), ark.WithProgress(func(e ark.ProgressEvent) {
		if e.Operation == ark.OperationVerify && e.Phase == ark.PhaseFetch {
			fetches = append(fetches, e)
		}
	}))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// Three files stored in one pack, in this order: the middle one is wider
	// than the gap a range read spans.
	filler := make([]byte, 3<<20)
	_, _ = rand.Read(filler)
	all := multiSource{
		name:  "all",
		files: map[string]string{"first": "the first file", "middle": string(filler), "last": "the last file"},
		order: []string{"first", "middle", "last"},
	}
	// The outer two again, one of them twice, and a file of its own that
	// lands in a second pack.
	ends := multiSource{
		name: "ends",
		files: map[string]string{
			"first": "the first file", "again": "the first file", "last": "the last file", "own": "a new file",
		},
		order: []string{"first", "again", "last", "own"},
	}
	snapAll := mustBackup(t, repo, all)
	snapEnds := mustBackup(t, repo, ends)

	pack, firstAt, firstLen := place(t, repo, "the first file")
	lastPack, lastAt, _ := place(t, repo, "the last file")
	ownPack, _, _ := place(t, repo, "a new file")
	if pack != lastPack || lastAt-(firstAt+firstLen) <= 1<<20 || ownPack == pack || snapEnds.Stats.ChunksNew != 1 {
		t.Fatalf("fixture: first at %d+%d of %s, last at %d of %s, own in %s, %d new chunks; "+
			"want first and last in one pack more than 1 MiB apart and one new chunk in another",
			firstAt, firstLen, pack, lastAt, lastPack, ownPack, snapEnds.Stats.ChunksNew)
	}

	verify := func(snap *ark.Snapshot, wantReads, wantPacks, wantChunks int) {
		t.Helper()
		b.reset()
		fetches = nil
		res, err := repo.Verify(ctx, snap.ID)
		if err != nil || !res.OK || res.ChunksChecked != int64(wantChunks) {
			t.Fatalf("Verify = %+v, %v; want OK with %d chunks", res, err, wantChunks)
		}
		b.mu.Lock()
		gets := maps.Clone(b.gets)
		b.mu.Unlock()
		if len(gets) != wantReads {
			t.Errorf("verify read %d ranges of data packs, want %d: %v", len(gets), wantReads, gets)
		}
		for r, n := range gets {
			if n != 1 {
				t.Errorf("verify read %s %d times, want once", r, n)
			}
		}
		if len(fetches) != wantPacks {
			t.Fatalf("verify reported %d fetch events, want one per pack, %d", len(fetches), wantPacks)
		}
		var done int64
		for _, e := range fetches {
			if e.ChunksDone <= done || e.ChunksTotal != snap.Stats.ChunksTotal {
				t.Errorf("fetch event %d/%d after %d, want a growing count of %d references",
					e.ChunksDone, e.ChunksTotal, done, snap.Stats.ChunksTotal)
			}
			done = e.ChunksDone
		}
		if done != snap.Stats.ChunksTotal {
			t.Errorf("the last fetch event reports %d references, want all %d", done, snap.Stats.ChunksTotal)
		}
	}
	// Every chunk of the pack: one read. The two ends and the second pack:
	// three reads, and the file stored twice is read once.
	verify(snapAll, 1, 1, int(snapAll.Stats.ChunksTotal))
	verify(snapEnds, 3, 2, 3)
}

// TestVerifyBlamesExactlyTheChunksADamageCovers: every chunk is opened on its
// own, so a flipped byte fails the chunk it lies in and a pack that was cut
// off fails the chunks behind the cut, both as corrupt chunks of a verify
// that returns no error. The chunks beside them still count as checked.
func TestVerifyBlamesExactlyTheChunksADamageCovers(t *testing.T) {
	ctx := context.Background()
	src := smallFiles("app", 9)
	names := func(repo *ark.Repository, paths ...string) []string {
		var out []string
		for _, p := range paths {
			out = append(out, ark.ObjectName(repo, []byte(src.files[p])))
		}
		slices.Sort(out)
		return out
	}
	cases := []struct {
		name string
		// damage breaks the pack and returns the paths whose chunks it hit.
		damage func(t *testing.T, b *arkmem.Backend, repo *ark.Repository) []string
	}{
		{"flipped byte", func(t *testing.T, b *arkmem.Backend, repo *ark.Repository) []string {
			hit := src.order[4]
			name := ark.ObjectName(repo, []byte(src.files[hit]))
			obj := readBlob(t, b, repo, ark.BlobFile, name)
			obj[len(obj)/2] ^= 0x01
			writeBlob(t, b, repo, ark.BlobFile, name, obj)
			return []string{hit}
		}},
		{"cut off", func(t *testing.T, b *arkmem.Backend, repo *ark.Repository) []string {
			return cutPack(t, b, repo, src)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := arkmem.New()
			repo := openRepo(t, b)
			snap := mustBackup(t, repo, src)
			want := names(repo, tc.damage(t, b, repo)...)

			res, err := repo.Verify(ctx, snap.ID)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.OK || !slices.Equal(res.CorruptChunks, want) || len(res.MissingChunks) != 0 {
				t.Errorf("Verify = OK %v, corrupt %v, missing %v; want not OK with exactly the corrupt chunks %v",
					res.OK, res.CorruptChunks, res.MissingChunks, want)
			}
			if res.ChunksChecked != int64(len(src.files)-len(want)) {
				t.Errorf("Verify checked %d chunks, want the %d intact ones",
					res.ChunksChecked, len(src.files)-len(want))
			}
			check := mustCheck(t, repo)
			if len(check.Errors) != len(want) {
				t.Errorf("Check reports %d errors, want one per corrupt chunk, %d: %v",
					len(check.Errors), len(want), check.Errors)
			}
			for _, chunk := range want {
				if !naming(check.Errors, string(snap.ID), "corrupt chunk "+chunk) {
					t.Errorf("Check errors %q name no corrupt chunk %s of snapshot %s", check.Errors, chunk, snap.ID)
				}
			}
		})
	}
}

// TestVerifyAsksForNoChunkBehindTheEndOfACutPack: the range that runs past
// the end of a pack tells that it was cut, and its size tells where. The
// chunks in front of the cut come in one more range read and the chunks
// behind it are corrupt without a request each.
func TestVerifyAsksForNoChunkBehindTheEndOfACutPack(t *testing.T) {
	b := newCountingBackend()
	repo := openRepo(t, b)
	src := smallFiles("app", 40)
	snap := mustBackup(t, repo, src)
	hit := cutPack(t, b, repo, src)

	b.reset()
	res, err := repo.Verify(context.Background(), snap.ID)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(res.CorruptChunks) != len(hit) || len(res.MissingChunks) != 0 ||
		res.ChunksChecked != int64(len(src.files)-len(hit)) {
		t.Errorf("Verify = %d corrupt, %d missing, %d checked; want the %d chunks behind the cut corrupt "+
			"and the other %d checked", len(res.CorruptChunks), len(res.MissingChunks), res.ChunksChecked,
			len(hit), len(src.files)-len(hit))
	}
	if n := b.totalGets(); n != 2 {
		t.Errorf("verify of a cut pack read %d ranges, want 2: the one past its end and the one in front of it", n)
	}
}

// TestVerifyReportsTheChunksNoIndexListsAsProgress: a chunk without an index
// entry is settled without a read, and a snapshot of nothing but such chunks
// still reports them as done.
func TestVerifyReportsTheChunksNoIndexListsAsProgress(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	if err := ark.Init(ctx, b, testPassword); err != nil {
		t.Fatalf("Init: %v", err)
	}
	var fetches []ark.ProgressEvent
	repo, err := ark.Open(ctx, b, testPassword, ark.WithProgress(func(e ark.ProgressEvent) {
		if e.Operation == ark.OperationVerify && e.Phase == ark.PhaseFetch {
			fetches = append(fetches, e)
		}
	}))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	snap := mustBackup(t, repo, smallFiles("app", 5))
	for _, name := range objectNames(t, b, ark.DataIndexFile) {
		if err := b.Delete(ctx, ark.Handle{Type: ark.DataIndexFile, Name: name}); err != nil {
			t.Fatalf("delete index object: %v", err)
		}
	}

	res, err := repo.Verify(ctx, snap.ID)
	if err != nil || len(res.MissingChunks) != 5 {
		t.Fatalf("Verify = %+v, %v; want 5 missing chunks", res, err)
	}
	if len(fetches) != 1 || fetches[0].ChunksDone != 5 || fetches[0].ChunksTotal != 5 {
		t.Errorf("fetch events %+v, want one that reports 5 of 5 references", fetches)
	}
}

// TestCheckReadsAChunkSeveralSnapshotsShareOnce: a check verifies every
// snapshot, but what it read for one it does not read again for the next, and
// a chunk that did not open is reported for every snapshot that references it.
func TestCheckReadsAChunkSeveralSnapshotsShareOnce(t *testing.T) {
	b := newCountingBackend()
	repo := openRepo(t, b)
	src := smallFiles("app", 9)
	again := src
	again.name = "copy"
	snaps := []*ark.Snapshot{mustBackup(t, repo, src), mustBackup(t, repo, again)}
	if snaps[1].Stats.ChunksNew != 0 {
		t.Fatalf("fixture: the second backup stored %d new chunks, want none", snaps[1].Stats.ChunksNew)
	}
	broken := ark.ObjectName(repo, []byte(src.files[src.order[4]]))
	obj := readBlob(t, b, repo, ark.BlobFile, broken)
	obj[len(obj)/2] ^= 0x01
	writeBlob(t, b, repo, ark.BlobFile, broken, obj)

	b.reset()
	check := mustCheck(t, repo)
	b.mu.Lock()
	gets := maps.Clone(b.gets)
	b.mu.Unlock()
	for r, n := range gets {
		if n != 1 {
			t.Errorf("check read %s of the data packs %d times, want once", r, n)
		}
	}
	for _, snap := range snaps {
		if !naming(check.Errors, "snapshot "+string(snap.ID), "corrupt chunk "+broken) {
			t.Errorf("Check errors %q name no corrupt chunk %s of snapshot %s", check.Errors, broken, snap.ID)
		}
	}
	if len(check.Errors) != len(snaps) {
		t.Errorf("Check reports %d errors, want one per snapshot: %v", len(check.Errors), check.Errors)
	}
}

// TestCheckReportsAPackThatDisagreesWithTheIndex stores two packs under each
// other's name. Every blob in them fails to open where the index says it is,
// and the table each pack carries shows why: it lists other blobs. Check says
// so per pack, naming the blob the index expects there, beside the finding of
// each snapshot that could not read it.
func TestCheckReportsAPackThatDisagreesWithTheIndex(t *testing.T) {
	ctx := context.Background()
	for _, typ := range []ark.HandleType{ark.BlobFile, ark.TreeFile} {
		t.Run(typ.String(), func(t *testing.T) {
			b := arkmem.New()
			repo := openRepo(t, b)
			contents := []string{"contents of one", "what the second holds"}
			var snaps, blobs []string
			var packs []ark.Handle
			for _, content := range contents {
				snap := mustBackup(t, repo, stubSource{name: content, content: content})
				blob := ark.ObjectName(repo, []byte(content))
				if typ == ark.TreeFile {
					var err error
					if blob, err = ark.RootTree(ctx, repo, snap.ID); err != nil {
						t.Fatalf("RootTree: %v", err)
					}
				}
				pack, _, _, err := ark.BlobPlace(ctx, repo, typ, blob)
				if err != nil {
					t.Fatalf("BlobPlace: %v", err)
				}
				snaps, blobs, packs = append(snaps, string(snap.ID)), append(blobs, blob), append(packs, pack)
			}
			first := readObject(t, b, packs[0].Type, packs[0].Name)
			putObject(t, b, packs[0].Type, packs[0].Name, readObject(t, b, packs[1].Type, packs[1].Name))
			putObject(t, b, packs[1].Type, packs[1].Name, first)

			check := mustCheck(t, repo)
			for i, pack := range packs {
				// The pack holds the other one: a rebuild reads no table from
				// a pack that is not named by its hash, and the finding says so.
				if !naming(check.Errors, pack.Type.String()+" object "+pack.Name, "disagrees with the index",
					blobs[i], "holds the pack "+packs[1-i].Name, "an index rebuild takes nothing from it") {
					t.Errorf("Check errors %q have none saying that pack %s holds pack %s and disagrees "+
						"with the index about %s", check.Errors, pack.Name, packs[1-i].Name, blobs[i])
				}
				if !naming(check.Errors, "snapshot "+snaps[i], blobs[i]) {
					t.Errorf("Check errors %q have none of snapshot %s naming %s", check.Errors, snaps[i], blobs[i])
				}
			}
			if len(check.Errors) != 4 {
				t.Errorf("Check reports %d errors, want one per pack and one per snapshot: %v",
					len(check.Errors), check.Errors)
			}
			// Reading the packs reports no pack a second time for its name.
			res, err := repo.Check(ctx, ark.WithCheckReadPacks())
			if err != nil || len(res.Errors) != 4 {
				t.Errorf("Check reading the packs = %+v, %v; want the same four errors", res, err)
			}
		})
	}
}

// TestCheckWarnsAboutWhatPruneRemoves: a pack no index lists and an index
// object that does not open cost no snapshot anything, so they are warnings
// and the check passes. The index object that lists a referenced chunk is
// another matter: without it the chunk is missing, which is an error.
func TestCheckWarnsAboutWhatPruneRemoves(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)
	snap := mustBackup(t, repo, smallFiles("app", 5))

	stray := []ark.Handle{
		{Type: ark.DataPackFile, Name: strings.Repeat("0a", 32)},
		{Type: ark.TreePackFile, Name: strings.Repeat("0b", 32)},
		{Type: ark.DataIndexFile, Name: strings.Repeat("0c", 32)},
		{Type: ark.TreeIndexFile, Name: strings.Repeat("0d", 32)},
	}
	for _, h := range stray {
		putObject(t, b, h.Type, h.Name, []byte("left behind by something that never finished"))
	}

	check := mustCheck(t, repo)
	if len(check.Errors) != 0 {
		t.Errorf("Check reports errors over objects no snapshot needs: %v", check.Errors)
	}
	for _, h := range stray {
		detail := "no index lists"
		if h.Type == ark.DataIndexFile || h.Type == ark.TreeIndexFile {
			detail = "does not open"
		}
		if !naming(check.Warnings, h.Type.String(), h.Name, detail) {
			t.Errorf("Check warnings %q have none naming %s object %s with %q", check.Warnings, h.Type, h.Name, detail)
		}
	}
	if len(check.Warnings) != len(stray) {
		t.Errorf("Check reports %d warnings, want %d: %v", len(check.Warnings), len(stray), check.Warnings)
	}
	if res, err := repo.Verify(ctx, snap.ID); err != nil || !res.OK {
		t.Errorf("Verify beside the stray objects = %+v, %v; want OK", res, err)
	}

	if _, err := repo.Prune(ctx); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if check := mustCheck(t, repo); len(check.Errors) != 0 || len(check.Warnings) != 0 {
		t.Errorf("Check after the prune = %+v, want no findings", check)
	}

	for _, name := range objectNames(t, b, ark.DataIndexFile) {
		if err := b.Delete(ctx, ark.Handle{Type: ark.DataIndexFile, Name: name}); err != nil {
			t.Fatalf("delete index object: %v", err)
		}
	}
	check = mustCheck(t, repo)
	chunks := 0
	for _, e := range check.Errors {
		if strings.Contains(e, string(snap.ID)) && strings.Contains(e, "missing chunk") {
			chunks++
		}
	}
	if chunks != 5 || len(check.Errors) != 5 {
		t.Errorf("Check without the data index reports %v, want the 5 chunks of %s as missing", check.Errors, snap.ID)
	}
	if !naming(check.Warnings, "datapacks", "no index lists", "an index rebuild lists them") {
		t.Errorf("Check warnings %q do not say that the pack is unlisted and an index rebuild lists it", check.Warnings)
	}
}

// TestRebuildIndexRestoresALostIndex deletes every index object. The packs
// describe themselves, so RebuildIndex brings back an index under which the
// check passes and every snapshot restores what was backed up.
func TestRebuildIndexRestoresALostIndex(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)

	first := smallFiles("app", 40)
	second := smallFiles("app", 60)
	second.files[second.order[3]] = "changed in the second backup"
	sources := map[ark.SnapshotID]multiSource{
		mustBackup(t, repo, first).ID:  first,
		mustBackup(t, repo, second).ID: second,
	}
	packs := len(objectNames(t, b, ark.DataPackFile)) + len(objectNames(t, b, ark.TreePackFile))
	blobs := len(blobNames(t, repo, ark.BlobFile)) + len(blobNames(t, repo, ark.TreeFile))

	for _, typ := range []ark.HandleType{ark.DataIndexFile, ark.TreeIndexFile} {
		for _, name := range objectNames(t, b, typ) {
			if err := b.Delete(ctx, ark.Handle{Type: typ, Name: name}); err != nil {
				t.Fatalf("delete index object: %v", err)
			}
		}
	}
	if check := mustCheck(t, repo); len(check.Errors) != len(sources) {
		t.Fatalf("Check without an index reports %v, want one error per snapshot", check.Errors)
	}
	_, err := repo.Prune(ctx)
	if (!errors.Is(err, ark.ErrMissingChunk) && !errors.Is(err, ark.ErrMissingTree)) ||
		!strings.Contains(err.Error(), "index rebuild") {
		t.Fatalf("Prune without an index = %v, want ErrMissingChunk or ErrMissingTree advising an index rebuild", err)
	}

	putForeignLock(t, repo, false)
	if _, err := repo.RebuildIndex(ctx); !errors.Is(err, ark.ErrRepoLocked) {
		t.Errorf("RebuildIndex beside a shared lock = %v, want ErrRepoLocked", err)
	}
	if _, err := repo.Unlock(ctx, ark.WithUnlockForce()); err != nil {
		t.Fatalf("Unlock: %v", err)
	}

	res, err := repo.RebuildIndex(ctx)
	if err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if res.PacksIndexed != int64(packs) || res.BlobsIndexed != int64(blobs) || len(res.UnreadablePacks) != 0 {
		t.Errorf("RebuildIndex = %+v, want %d packs with %d blobs and none unreadable", res, packs, blobs)
	}
	if check := mustCheck(t, repo); len(check.Errors) != 0 || len(check.Warnings) != 0 {
		t.Errorf("Check after the rebuild = %+v, want no findings", check)
	}
	for id, src := range sources {
		sink := &recordingSink{}
		if _, err := repo.Restore(ctx, id, sink); err != nil {
			t.Fatalf("Restore %s: %v", id, err)
		}
		if !maps.Equal(sink.written, src.files) {
			t.Errorf("restore of %s wrote %d files that differ from the %d backed up",
				id, len(sink.written), len(src.files))
		}
	}

	// A rebuild over a complete index replaces it: the index objects of two
	// backups become one per type, and nothing a reader sees changes.
	mustBackup(t, repo, smallFiles("later", 10))
	count := func() int {
		return len(objectNames(t, b, ark.DataIndexFile)) + len(objectNames(t, b, ark.TreeIndexFile))
	}
	if before := count(); before != 4 {
		t.Fatalf("fixture: %d index objects after another backup, want 4", before)
	}
	if _, err := repo.RebuildIndex(ctx); err != nil {
		t.Fatalf("second RebuildIndex: %v", err)
	}
	if after := count(); after != 2 {
		t.Errorf("%d index objects after a rebuild over a complete index, want one per type", after)
	}
	if check := mustCheck(t, repo); len(check.Errors) != 0 || len(check.Warnings) != 0 {
		t.Errorf("Check after the second rebuild = %+v, want no findings", check)
	}
	if res, err := repo.Prune(ctx); err != nil || res.BlobsRemoved != 0 {
		t.Errorf("Prune after the rebuild = %+v, %v; want nothing removed", res, err)
	}
}

// TestRebuildIndexKeepsWhatTheOldIndexKnowsOfADamagedPack: one flipped byte
// makes the table of a pack unreadable, and with it the place of every chunk
// beside the damaged one. A rebuild names the pack and keeps the old entries,
// so those chunks stay readable. Once the old index is gone as well, nothing
// locates them: they are missing, never other bytes.
func TestRebuildIndexKeepsWhatTheOldIndexKnowsOfADamagedPack(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)
	src := smallFiles("app", 6)
	snap := mustBackup(t, repo, src)
	// A second pack is lost altogether: that one the rebuild forgets.
	lost := mustBackup(t, repo, stubSource{name: "lost", content: "in a pack that goes missing"})
	deletePackOf(t, b, repo, ark.BlobFile, ark.ObjectName(repo, []byte("in a pack that goes missing")))
	if _, err := repo.Forget(ctx, ark.ForgetPolicy{}, ark.SnapshotFilter{IDs: []ark.SnapshotID{lost.ID}}); err != nil {
		t.Fatalf("Forget: %v", err)
	}

	broken := ark.ObjectName(repo, []byte(src.files[src.order[2]]))
	pack, _, _ := place(t, repo, src.files[src.order[2]])
	obj := readBlob(t, b, repo, ark.BlobFile, broken)
	obj[len(obj)/2] ^= 0x01
	writeBlob(t, b, repo, ark.BlobFile, broken, obj)

	res, err := repo.RebuildIndex(ctx)
	if err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if !slices.Equal(res.UnreadablePacks, []string{pack}) {
		t.Errorf("RebuildIndex names the unreadable packs %v, want [%s]", res.UnreadablePacks, pack)
	}
	vr, err := repo.Verify(ctx, snap.ID)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !slices.Equal(vr.CorruptChunks, []string{broken}) || len(vr.MissingChunks) != 0 || vr.ChunksChecked != 5 {
		t.Errorf("Verify after the rebuild = %+v, want only chunk %s corrupt and the other 5 checked", vr, broken)
	}
	if check := mustCheck(t, repo); len(check.Errors) != 1 || naming(check.Errors, "not stored") {
		t.Errorf("Check after the rebuild reports %q, want the corrupt chunk and no pack that is not stored",
			check.Errors)
	}

	for _, name := range objectNames(t, b, ark.DataIndexFile) {
		if err := b.Delete(ctx, ark.Handle{Type: ark.DataIndexFile, Name: name}); err != nil {
			t.Fatalf("delete index object: %v", err)
		}
	}
	if _, err := repo.RebuildIndex(ctx); err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	vr, err = repo.Verify(ctx, snap.ID)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(vr.MissingChunks) != 6 || vr.ChunksChecked != 0 {
		t.Errorf("Verify without the old index = %+v, want all 6 chunks of the damaged pack missing", vr)
	}
	sink := &recordingSink{}
	if _, err := repo.Restore(ctx, snap.ID, sink); !errors.Is(err, ark.ErrMissingChunk) {
		t.Errorf("Restore = %v, want ErrMissingChunk", err)
	}
	for p, got := range sink.written {
		if got != "" && got != src.files[p] {
			t.Errorf("restore wrote other bytes for %s", p)
		}
	}
}

// TestRebuildIndexDropsADamagedCopyOfABlobStoredTwice: a backup that finds no
// index stores every chunk again, and with the old index back each chunk is
// in two packs. A lookup resolves it to the pack with the smaller name, so
// when that pack is damaged the rebuild must not keep its entries for chunks
// the other pack holds: they would hide the copy that opens.
func TestRebuildIndexDropsADamagedCopyOfABlobStoredTwice(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	repo := openRepo(t, b)
	src := smallFiles("app", 6)
	snap := mustBackup(t, repo, src)

	saved := make(map[ark.Handle][]byte)
	for _, typ := range []ark.HandleType{ark.DataIndexFile, ark.TreeIndexFile} {
		for _, name := range objectNames(t, b, typ) {
			h := ark.Handle{Type: typ, Name: name}
			saved[h] = readObject(t, b, typ, name)
			if err := b.Delete(ctx, h); err != nil {
				t.Fatalf("delete index object: %v", err)
			}
		}
	}
	again := src
	again.name = "copy"
	mustBackup(t, repo, again)
	for h, obj := range saved {
		putObject(t, b, h.Type, h.Name, obj)
	}
	if n := len(objectNames(t, b, ark.DataPackFile)); n != 2 {
		t.Fatalf("fixture: %d data packs, want the chunks in two", n)
	}

	content := src.files[src.order[2]]
	broken := ark.ObjectName(repo, []byte(content))
	pack, _, _ := place(t, repo, content)
	obj := readBlob(t, b, repo, ark.BlobFile, broken)
	obj[len(obj)/2] ^= 0x01
	writeBlob(t, b, repo, ark.BlobFile, broken, obj)
	if vr, err := repo.Verify(ctx, snap.ID); err != nil || !slices.Equal(vr.CorruptChunks, []string{broken}) {
		t.Fatalf("fixture: Verify = %+v, %v; want chunk %s corrupt in the copy a lookup finds", vr, err, broken)
	}

	res, err := repo.RebuildIndex(ctx)
	if err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if !slices.Equal(res.UnreadablePacks, []string{pack}) {
		t.Errorf("RebuildIndex names the unreadable packs %v, want [%s]", res.UnreadablePacks, pack)
	}
	if now, _, _ := place(t, repo, content); now == pack {
		t.Errorf("after the rebuild chunk %s still resolves to the damaged pack %s", broken, pack)
	}
	vr, err := repo.Verify(ctx, snap.ID)
	if err != nil || !vr.OK || vr.ChunksChecked != int64(len(src.files)) {
		t.Errorf("Verify after the rebuild = %+v, %v; want OK with all %d chunks read from the pack that opens",
			vr, err, len(src.files))
	}
	// Every chunk of the damaged pack has a copy, so the index lists nothing
	// in it any more and Prune removes it.
	check := mustCheck(t, repo)
	if len(check.Errors) != 0 || !naming(check.Warnings, "no index lists", pack) {
		t.Errorf("Check after the rebuild = %+v, want no error and the damaged pack %s unlisted", check, pack)
	}
}

// TestCheckReadsPacksAgainstTheirNames damages a data pack where no snapshot
// reads: a Check passes over it, and one with WithCheckReadPacks names the
// pack as an error and in a progress event. The repository holds two data
// packs, the first with the chunks of a forgotten snapshot only.
func TestCheckReadsPacksAgainstTheirNames(t *testing.T) {
	cases := []struct {
		name string
		// first picks the pack no snapshot references, else the other one.
		first  bool
		damage func(pack []byte) []byte
	}{
		{"last byte cut", false, func(p []byte) []byte { return p[:len(p)-1] }},
		{"one byte appended", false, func(p []byte) []byte { return append(p, 0) }},
		{"flipped byte in the table", false, func(p []byte) []byte { p[len(p)-10] ^= 0x01; return p }},
		{"flipped byte in an unreferenced blob", true, func(p []byte) []byte { p[10] ^= 0x01; return p }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			b := newOpCountingBackend()
			if err := ark.Init(ctx, b, testPassword); err != nil {
				t.Fatalf("Init: %v", err)
			}
			var events []ark.ProgressEvent
			repo, err := ark.Open(ctx, b, testPassword,
				ark.WithProgress(func(e ark.ProgressEvent) { events = append(events, e) }))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = repo.Close() })

			dataPacks := func() (names []string, packs int) {
				for h := range packObjects(t, b) {
					switch h.Type { //nolint:exhaustive // packs only
					case ark.DataPackFile:
						names = append(names, h.Name)
						packs++
					case ark.TreePackFile:
						packs++
					}
				}
				return names, packs
			}
			gone := mustBackup(t, repo, smallFiles("gone", 4))
			first, _ := dataPacks()
			mustBackup(t, repo, smallFiles("kept", 4))
			_, err = repo.Forget(ctx, ark.ForgetPolicy{}, ark.SnapshotFilter{IDs: []ark.SnapshotID{gone.ID}})
			if err != nil {
				t.Fatalf("Forget: %v", err)
			}
			both, packs := dataPacks()
			if len(first) != 1 || len(both) != 2 {
				t.Fatalf("fixture: data packs %v after the first backup, %v after the second", first, both)
			}
			victim := first[0]
			if !c.first {
				victim = both[1-slices.Index(both, victim)]
			}

			// A sound repository passes, and reading the packs costs one
			// listing per pack namespace and one Get per pack on top.
			b.take()
			if res := mustCheck(t, repo); len(res.Errors) != 0 {
				t.Fatalf("Check of a sound repository: %v", res.Errors)
			}
			plain := b.take()
			res, err := repo.Check(ctx, ark.WithCheckReadPacks())
			if err != nil || len(res.Errors) != 0 {
				t.Fatalf("Check reading the packs of a sound repository: %v, %v", res, err)
			}
			extra := 0
			for k, n := range b.take() {
				extra += n - plain[k]
			}
			if extra != packs+2 {
				t.Errorf("reading %d packs cost %d requests more, want %d", packs, extra, packs+2)
			}

			putObject(t, b, ark.DataPackFile, victim, c.damage(readObject(t, b, ark.DataPackFile, victim)))
			if res := mustCheck(t, repo); len(res.Errors) != 0 {
				t.Fatalf("fixture: a Check that reads no pack whole finds the damage: %v", res.Errors)
			}
			events = nil
			res, err = repo.Check(ctx, ark.WithCheckReadPacks())
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if len(res.Errors) != 1 || !naming(res.Errors, "datapacks object "+victim, "not named by the hash") {
				t.Errorf("Check errors %q, want one naming data pack %s", res.Errors, victim)
			}
			named := slices.ContainsFunc(events, func(e ark.ProgressEvent) bool {
				return e.Phase == ark.PhaseFetch && e.CurrentPath == "datapacks/"+victim
			})
			if !named {
				t.Errorf("no fetch event names datapacks/%s", victim)
			}
			// Without a total: the packs are not counted, and the snapshots
			// are all checked before the first pack is read.
			totals := slices.ContainsFunc(events, func(e ark.ProgressEvent) bool {
				return strings.Contains(e.CurrentPath, "packs/") && e.FilesTotal+e.BytesTotal != 0
			})
			if totals {
				t.Errorf("a pack event carries a total: %+v", events)
			}
			if last := events[len(events)-1]; last.Phase != ark.PhaseFinalize {
				t.Errorf("last event %q, want finalize", last.Phase)
			}
		})
	}
}

// TestCheckReadPacksNamesAnObjectThatIsNoPack: a file that a tool left in a
// pack namespace is no pack that changed, and the finding does not say so.
func TestCheckReadPacksNamesAnObjectThatIsNoPack(t *testing.T) {
	b := arkmem.New()
	repo := openRepo(t, b)
	mustBackup(t, repo, smallFiles("app", 3))
	putObject(t, b, ark.DataPackFile, "foo.partial", []byte("left by a tool"))

	res, err := repo.Check(context.Background(), ark.WithCheckReadPacks())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(res.Errors) != 1 || !naming(res.Errors, `datapacks object "foo.partial" has no pack name`) ||
		naming(res.Errors, "changed after") {
		t.Errorf("Check errors %q, want one saying that foo.partial has no pack name", res.Errors)
	}
}

// TestCheckReadPacksPassesOverAPackThatIsGone: a pack that was listed and is
// removed before it is read is not damage. The snapshots that miss what it
// held say so on their own.
func TestCheckReadPacksPassesOverAPackThatIsGone(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	mustBackup(t, openRepo(t, b), smallFiles("app", 3))
	repo, err := ark.Open(ctx, vanishingPacksBackend{b}, testPassword)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	res, err := repo.Check(ctx, ark.WithCheckReadPacks())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !naming(res.Errors, "missing chunk") || naming(res.Errors, "datapacks object") {
		t.Errorf("Check errors %q, want the missing chunks and no finding about a data pack", res.Errors)
	}
}

// unreadablePacksBackend fails every whole read of a data pack with an I/O
// error and serves the range reads a snapshot needs.
type unreadablePacksBackend struct{ ark.Backend }

func (b unreadablePacksBackend) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	if h.Type == ark.DataPackFile {
		return nil, fmt.Errorf("read %s: input/output error", h.Name)
	}
	return b.Backend.Get(ctx, h)
}

// TestCheckReadPacksListsAPackItCannotReadApart: an I/O error on a pack is no
// damage. The check goes on, reads the other packs and names the pack in
// Unread, not in Errors.
func TestCheckReadPacksListsAPackItCannotReadApart(t *testing.T) {
	ctx := context.Background()
	b := arkmem.New()
	mustBackup(t, openRepo(t, b), smallFiles("app", 3))
	var read []string
	repo, err := ark.Open(ctx, unreadablePacksBackend{b}, testPassword,
		ark.WithProgress(func(e ark.ProgressEvent) {
			if strings.Contains(e.CurrentPath, "packs/") {
				read = append(read, e.CurrentPath)
			}
		}))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	res, err := repo.Check(ctx, ark.WithCheckReadPacks())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(res.Errors) != 0 {
		t.Errorf("Check errors %q, want none: an I/O error is no damage", res.Errors)
	}
	if len(res.Unread) != 1 || !naming(res.Unread, "datapacks object", "input/output error") {
		t.Errorf("Check unread %q, want the one data pack with its I/O error", res.Unread)
	}
	if !slices.ContainsFunc(read, func(p string) bool { return strings.HasPrefix(p, "treepacks/") }) {
		t.Errorf("packs read %q, want the tree packs read after the data pack failed", read)
	}
}

// TestCheckWithoutOptionsCostsWhatItDid pins the backend requests of a Check
// that was asked for nothing more: it reads no data pack whole.
func TestCheckWithoutOptionsCostsWhatItDid(t *testing.T) {
	b := newOpCountingBackend()
	repo := openRepo(t, b)
	mustBackup(t, repo, smallFiles("app", 4))
	mustBackup(t, repo, smallFiles("web", 4))
	b.take()
	mustCheck(t, repo)
	got := b.take()
	want := map[string]int{
		"get config": 1, "list snapshots": 1, "get snapshots": 2,
		"list dataindex": 1, "get dataindex": 2, "list datapacks": 2, "range datapacks": 2,
		"list treeindex": 1, "get treeindex": 2, "list treepacks": 2, "get treepacks": 2,
	}
	if !maps.Equal(got, want) {
		t.Errorf("Check made the requests %v, want %v", got, want)
	}
}

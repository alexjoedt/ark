package arkfind_test

import (
	"context"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfind"
	"github.com/alexjoedt/ark/arkglob"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
)

// treeSource yields its entries in order; a path ending in "/" is a directory.
type treeSource struct {
	name    string
	entries []entry
}

type entry struct {
	path    string
	content string
	mtime   time.Time
}

func (s treeSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: s.name, Type: ark.SourceTypeFile}
}

func (s treeSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	for _, e := range s.entries {
		if dir, ok := strings.CutSuffix(e.path, "/"); ok {
			info := ark.FileInfo{Path: dir, Mode: 0o755, Type: ark.FileTypeDirectory, ModTime: e.mtime}
			if err := fn(info, nil); err != nil {
				return err
			}
			continue
		}
		info := ark.FileInfo{
			Path:    e.path,
			Size:    int64(len(e.content)),
			Mode:    0o644,
			Type:    ark.FileTypeRegular,
			ModTime: e.mtime,
		}
		content := e.content
		open := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(content)), nil }
		if err := fn(info, open); err != nil {
			return err
		}
	}
	return nil
}

func newRepo(t *testing.T) (*ark.Repository, *arkmem.Backend) {
	t.Helper()
	ctx := context.Background()
	b := arkmem.New()
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	return repo, b
}

func backup(t *testing.T, repo *ark.Repository, src ark.Source, opts ...ark.BackupOption) *ark.Snapshot {
	t.Helper()
	snap, err := repo.Backup(context.Background(), src, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// find collects every match as "<snapshot id> <path>".
func find(t *testing.T, repo *ark.Repository, filter ark.SnapshotFilter, patterns ...string) []string {
	t.Helper()
	var got []string
	err := arkfind.Find(context.Background(), repo, filter, patterns, func(m arkfind.Match) error {
		got = append(got, string(m.Snapshot.ID)+" "+m.File.Path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestFindNewestFirstGroupedInTreeOrder(t *testing.T) {
	repo, _ := newRepo(t)
	mtime := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	report := entry{path: "a/report.txt", content: "quarterly numbers", mtime: mtime}
	s1 := backup(
		t,
		repo,
		treeSource{name: "docs", entries: []entry{{path: "a/"}, report, {path: "b/"}, {path: "b/y.txt", content: "y"}}},
	)
	s2 := backup(t, repo, treeSource{name: "docs", entries: []entry{{path: "a/"}, {path: "a/z.log", content: "z"}}})
	s3 := backup(t, repo, treeSource{name: "docs", entries: []entry{
		{path: "a/"}, report, {path: "b/"}, {path: "b/y.txt", content: "y"}, {path: "b/w.txt", content: "w"},
	}})

	var got []arkfind.Match
	err := arkfind.Find(
		context.Background(),
		repo,
		ark.SnapshotFilter{},
		[]string{"report.txt"},
		func(m arkfind.Match) error {
			got = append(got, m)
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Snapshot.ID != s3.ID || got[1].Snapshot.ID != s1.ID {
		t.Fatalf("matches = %v, want report.txt in %s then %s", got, s3.ID, s1.ID)
	}
	for _, m := range got {
		f := m.File
		if f.Path != "a/report.txt" || f.Size != int64(len(report.content)) || !f.ModTime.Equal(mtime) {
			t.Errorf("snapshot %s: file = %q size %d mtime %v, want a/report.txt size %d mtime %v",
				m.Snapshot.ID, f.Path, f.Size, f.ModTime, len(report.content), mtime)
		}
	}

	all := find(t, repo, ark.SnapshotFilter{}, "*.txt")
	want := []string{
		string(s3.ID) + " a/report.txt", string(s3.ID) + " b/w.txt", string(s3.ID) + " b/y.txt",
		string(s1.ID) + " a/report.txt", string(s1.ID) + " b/y.txt",
	}
	if !slices.Equal(all, want) {
		t.Errorf("*.txt = %q, want %q (s2 %s has none)", all, want, s2.ID)
	}
}

func TestFindMatchRule(t *testing.T) {
	repo, _ := newRepo(t)
	backup(t, repo, treeSource{name: "src", entries: []entry{
		{path: "report.txt", content: "r"},
		{path: "docs/"},
		{path: "docs/report.txt", content: "r"},
		{path: "docs/old/"},
		{path: "docs/old/report.txt", content: "r"},
		{path: "docs/old/notes.md", content: "n"},
		{path: "src/"},
		{path: "src/main.go", content: "m"},
	}})

	tests := []struct {
		name     string
		patterns []string
		want     []string
	}{
		{
			"base name anywhere",
			[]string{"report.txt"},
			[]string{"docs/old/report.txt", "docs/report.txt", "report.txt"},
		},
		{"glob on base name", []string{"*.md"}, []string{"docs/old/notes.md"}},
		{"unanchored path", []string{"old/notes.md"}, []string{"docs/old/notes.md"}},
		{"leading slash anchors at root", []string{"/report.txt"}, []string{"report.txt"}},
		{"anchored path", []string{"/docs/report.txt"}, []string{"docs/report.txt"}},
		{"anchored path not below root", []string{"/old"}, nil},
		{
			"directory yields descendants",
			[]string{"old"},
			[]string{"docs/old/", "docs/old/notes.md", "docs/old/report.txt"},
		},
		{"patterns are ORed", []string{"*.go", "notes.md"}, []string{"docs/old/notes.md", "src/main.go"}},
		{"no hit", []string{"missing"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, m := range find(t, repo, ark.SnapshotFilter{}, tt.patterns...) {
				_, p, _ := strings.Cut(m, " ")
				got = append(got, p)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("Find(%q) = %q, want %q", tt.patterns, got, tt.want)
			}
		})
	}
}

func TestFindFilter(t *testing.T) {
	repo, _ := newRepo(t)
	files := []entry{{path: "f.txt", content: "f"}}
	home1 := backup(t, repo, treeSource{name: "home", entries: files}, ark.WithTags("daily"), ark.WithHost("laptop"))
	work := backup(t, repo, treeSource{name: "work", entries: files}, ark.WithTags("weekly"), ark.WithHost("laptop"))
	home2 := backup(
		t,
		repo,
		treeSource{name: "home", entries: files},
		ark.WithTags("daily", "weekly"),
		ark.WithHost("server"),
	)

	tests := []struct {
		name   string
		filter ark.SnapshotFilter
		want   []*ark.Snapshot
	}{
		{"none", ark.SnapshotFilter{}, []*ark.Snapshot{home2, work, home1}},
		{"name", ark.SnapshotFilter{Source: "home"}, []*ark.Snapshot{home2, home1}},
		{"tags", ark.SnapshotFilter{Tags: []string{"weekly"}}, []*ark.Snapshot{home2, work}},
		{"host", ark.SnapshotFilter{Host: "laptop"}, []*ark.Snapshot{work, home1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var want []string
			for _, s := range tt.want {
				want = append(want, string(s.ID)+" f.txt")
			}
			if got := find(t, repo, tt.filter, "f.txt"); !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestFindBadPatternsTouchNoRepository(t *testing.T) {
	for _, patterns := range [][]string{nil, {}, {"["}, {"ok", ""}} {
		// A nil repository panics on first use, so an error proves nothing was read.
		err := arkfind.Find(context.Background(), nil, ark.SnapshotFilter{}, patterns, func(arkfind.Match) error {
			t.Fatal("fn called")
			return nil
		})
		if !errors.Is(err, path.ErrBadPattern) {
			t.Errorf("Find(%q) = %v, want path.ErrBadPattern", patterns, err)
		}
	}
}

func TestFindStopsOnCallbackError(t *testing.T) {
	repo, _ := newRepo(t)
	src := treeSource{name: "src", entries: []entry{{path: "a.txt", content: "a"}, {path: "b.txt", content: "b"}}}
	backup(t, repo, src)
	backup(t, repo, src)

	stop := errors.New("stop")
	calls := 0
	err := arkfind.Find(context.Background(), repo, ark.SnapshotFilter{}, []string{"*.txt"}, func(arkfind.Match) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) || calls != 1 {
		t.Errorf("err = %v after %d calls, want stop after 1", err, calls)
	}
}

func TestFindReturnsCancellationUnwrapped(t *testing.T) {
	repo, _ := newRepo(t)
	src := treeSource{name: "src", entries: []entry{{path: "a.txt", content: "a"}}}
	backup(t, repo, src)
	backup(t, repo, src)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err := arkfind.Find(ctx, repo, ark.SnapshotFilter{}, []string{"a.txt"}, func(arkfind.Match) error {
		calls++
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || err.Error() != context.Canceled.Error() || calls != 1 {
		t.Errorf("err = %v after %d calls, want bare context.Canceled after 1", err, calls)
	}
}

// TestFindSkipsSnapshotForgottenDuringSearch: a forget takes the exclusive
// lock and waits for the search, but one that ignored the search's lock, as
// stale or after a forced Unlock, can remove a listed snapshot between two
// walks. The manifest is deleted as that forget would.
func TestFindSkipsSnapshotForgottenDuringSearch(t *testing.T) {
	repo, b := newRepo(t)
	ctx := context.Background()
	src := treeSource{name: "src", entries: []entry{{path: "a.txt", content: "a"}}}
	s1 := backup(t, repo, src)
	s2 := backup(t, repo, src)
	s3 := backup(t, repo, src)

	var got []ark.SnapshotID
	err := arkfind.Find(ctx, repo, ark.SnapshotFilter{}, []string{"a.txt"}, func(m arkfind.Match) error {
		got = append(got, m.Snapshot.ID)
		if m.Snapshot.ID != s3.ID {
			return nil
		}
		return b.Delete(ctx, ark.Handle{Type: ark.SnapshotFile, Name: string(s2.ID)})
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []ark.SnapshotID{s3.ID, s1.ID}; !slices.Equal(got, want) {
		t.Errorf("searched %q, want %q", got, want)
	}
}

func TestFindReaderMissesSnapshotStoredAfterFirstRead(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := context.Background()
	backup(t, repo, treeSource{name: "src", entries: []entry{{path: "a.txt", content: "a"}}})
	rd, err := repo.OpenReader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	none := func(arkfind.Match) error { return nil }
	if err := arkfind.FindReader(ctx, rd, ark.SnapshotFilter{}, []string{"a.txt"}, none); err != nil {
		t.Fatal(err)
	}
	backup(t, repo, treeSource{name: "src", entries: []entry{{path: "b/a.txt", content: "b"}}})

	err = arkfind.FindReader(ctx, rd, ark.SnapshotFilter{}, []string{"a.txt"}, none)
	if !errors.Is(err, ark.ErrMissingTree) {
		t.Errorf("err = %v, want ErrMissingTree", err)
	}
	if err := arkfind.Find(ctx, repo, ark.SnapshotFilter{}, []string{"a.txt"}, none); err != nil {
		t.Errorf("Find with a new Reader: %v", err)
	}
}

func TestFindNamesSnapshotOnWalkError(t *testing.T) {
	repo, b := newRepo(t)
	ctx := context.Background()
	snap := backup(t, repo, treeSource{name: "src", entries: []entry{{path: "a.txt", content: "a"}}})

	var packs []string
	if err := b.List(ctx, ark.TreePackFile, func(bi ark.BlobInfo) error {
		packs = append(packs, bi.Name)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range packs {
		if err := b.Delete(ctx, ark.Handle{Type: ark.TreePackFile, Name: name}); err != nil {
			t.Fatal(err)
		}
	}

	err := arkfind.Find(ctx, repo, ark.SnapshotFilter{}, []string{"a.txt"}, func(arkfind.Match) error { return nil })
	if err == nil || !strings.Contains(err.Error(), string(snap.ID)) {
		t.Errorf("err = %v, want an error naming snapshot %s", err, snap.ID)
	}
}

// countingBackend counts the locks written and the tree index loads.
type countingBackend struct {
	ark.Backend
	lockPuts, indexLists atomic.Int64
}

func (b *countingBackend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	if h.Type == ark.LockFile {
		b.lockPuts.Add(1)
	}
	return b.Backend.Put(ctx, h, r)
}

func (b *countingBackend) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	if t == ark.TreeIndexFile {
		b.indexLists.Add(1)
	}
	return b.Backend.List(ctx, t, fn)
}

// TestFindTakesOneLockForTheSearch: ten one-file snapshots on arklocal took
// about 2 s with a lock and an index load per snapshot.
func TestFindTakesOneLockForTheSearch(t *testing.T) {
	ctx := context.Background()
	local, err := arklocal.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &countingBackend{Backend: local}
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	src := treeSource{name: "src", entries: []entry{{path: "a.txt", content: "a"}}}
	for range 10 {
		backup(t, repo, src)
	}
	b.lockPuts.Store(0)
	b.indexLists.Store(0)

	start := time.Now()
	got := find(t, repo, ark.SnapshotFilter{}, "a.txt")
	t.Logf("find over 10 snapshots: %v", time.Since(start))
	if len(got) != 10 {
		t.Fatalf("%d matches, want 10", len(got))
	}
	if n := b.lockPuts.Load(); n != 1 {
		t.Errorf("%d locks written, want 1", n)
	}
	if n := b.indexLists.Load(); n != 1 {
		t.Errorf("%d tree index loads, want 1", n)
	}
}

// TestFindMatchesOneWalkPerSnapshot compares Find and FindReader with the
// search Find ran before it shared one Reader: a Repository.Walk per snapshot.
func TestFindMatchesOneWalkPerSnapshot(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := context.Background()
	backup(t, repo, treeSource{name: "docs", entries: []entry{
		{path: "a/"}, {path: "a/x.txt", content: "x"}, {path: "a/b/"}, {path: "a/b/y.log", content: "y"},
	}})
	backup(t, repo, treeSource{name: "other", entries: []entry{{path: "x.txt", content: "x2"}}})
	backup(t, repo, treeSource{name: "docs", entries: []entry{
		{path: "a/"}, {path: "a/b/"}, {path: "a/b/x.txt", content: "x3"}, {path: "c/"}, {path: "c/z.txt", content: "z"},
	}})
	patterns := []string{"x.txt", "a/b"}

	matcher, err := arkglob.New(patterns...)
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, snap := range snaps {
		err := repo.Walk(ctx, snap.ID, func(fi ark.FileInfo) error {
			if matcher.Match(fi.Path) {
				want = append(want, string(snap.ID)+" "+fi.Path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(want) < 5 {
		t.Fatalf("reference found %q, want a search with several matches", want)
	}

	if got := find(t, repo, ark.SnapshotFilter{}, patterns...); !slices.Equal(got, want) {
		t.Errorf("Find = %q, want %q", got, want)
	}
	rd, err := repo.OpenReader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	var got []string
	err = arkfind.FindReader(ctx, rd, ark.SnapshotFilter{}, patterns, func(m arkfind.Match) error {
		got = append(got, string(m.Snapshot.ID)+" "+m.File.Path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("FindReader = %q, want %q", got, want)
	}
}

// treeReads counts reads of tree packs.
type treeReads struct {
	ark.Backend
	n atomic.Int64
}

func (b *treeReads) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	if h.Type == ark.TreePackFile {
		b.n.Add(1)
	}
	return b.Backend.Get(ctx, h)
}

func (b *treeReads) GetRange(ctx context.Context, h ark.Handle, off, n int64) ([]byte, error) {
	if h.Type == ark.TreePackFile {
		b.n.Add(1)
	}
	return b.Backend.GetRange(ctx, h, off, n)
}

func TestFindLimit(t *testing.T) {
	ctx := context.Background()
	b := &treeReads{Backend: arkmem.New()}
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	for _, c := range []string{"1", "2", "3"} {
		backup(t, repo, treeSource{name: "src", entries: []entry{
			{path: "d" + c + "/"}, {path: "d" + c + "/a.txt", content: c}, {path: "d" + c + "/b.txt", content: c},
		}})
	}
	run := func(opts ...arkfind.Option) (calls int, err error) {
		err = arkfind.Find(ctx, repo, ark.SnapshotFilter{}, []string{"*.txt"}, func(arkfind.Match) error {
			calls++
			return nil
		}, opts...)
		return calls, err
	}

	b.n.Store(0)
	if calls, err := run(); err != nil || calls != 6 {
		t.Fatalf("unlimited: %d calls, err %v, want 6, nil", calls, err)
	}
	full := b.n.Load()

	for _, n := range []int{0, -1} {
		if calls, err := run(arkfind.WithLimit(n)); err != nil || calls != 6 {
			t.Errorf("WithLimit(%d): %d calls, err %v, want 6, nil", n, calls, err)
		}
	}
	for _, tc := range []struct{ n, want int }{{1, 1}, {2, 2}, {3, 3}, {6, 6}, {9, 6}} {
		if calls, err := run(arkfind.WithLimit(tc.n)); err != nil || calls != tc.want {
			t.Errorf("WithLimit(%d): %d calls, err %v, want %d, nil", tc.n, calls, err, tc.want)
		}
	}

	b.n.Store(0)
	if calls, err := run(arkfind.WithLimit(2)); err != nil || calls != 2 {
		t.Fatalf("WithLimit(2): %d calls, err %v", calls, err)
	}
	if got := b.n.Load(); got == 0 || got*3 > full {
		t.Errorf("limit 2 read %d tree packs, unlimited %d: want the first snapshot only", got, full)
	}

	stop := errors.New("stop")
	err = arkfind.Find(ctx, repo, ark.SnapshotFilter{}, []string{"*.txt"}, func(arkfind.Match) error {
		return stop
	}, arkfind.WithLimit(5))
	if !errors.Is(err, stop) {
		t.Errorf("callback error under a limit: err = %v, want stop", err)
	}
}

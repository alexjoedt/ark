package arktest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
)

// entry is one filesystem entry the source and sink suite writes and reads
// back. It is the suite's own shape, close to ark.FileInfo but carrying the
// content instead of a reader.
type entry struct {
	Path     string
	Type     ark.FileType
	Mode     os.FileMode
	Content  string
	LinkDest string
	Xattrs   map[string][]byte
	DevMajor uint32
	DevMinor uint32
}

// bogusSourceType is a type no implementation can restore. The suite uses it
// to check that Open rejects what it cannot handle.
const bogusSourceType ark.SourceType = "arktest-not-a-real-source-type"

// The modes the fixtures use. Ordinary permissions, so a sink that adjusts
// them to stay writable does not have to change them.
const (
	modeDir     os.FileMode = 0o755
	modeFile    os.FileMode = 0o644
	modePrivate os.FileMode = 0o600
	modeSymlink os.FileMode = 0o777
)

// RunSourceSinkTests checks one Source and Sink pair against the contract in
// package ark: what the Sink receives, the Source yields again.
//
// typ is the source type the pair produces and accepts; the suite opens the
// Sink under it. newSink returns a Sink over a fresh, empty medium and the
// location that medium can be reopened from; newSource opens a Source over
// such a location. The location is whatever names one medium for the
// implementation, a directory for arkfs and a volume name for arkdocker.
//
// Every entry belongs to the user running the suite, so the Sink sets all of
// its metadata: an error wrapping ark.ErrEntryMetadata, from Receive or
// Close, fails the suite. A medium may not take extended attributes: when
// entries with some meet such an error, the suite writes them again without
// their extended attributes to a fresh medium, and only an error there
// fails it; the Xattrs test then skips. Such an error from Receive still
// means the entry was created and its reader consumed.
//
//	func TestSourceSinkConformance(t *testing.T) {
//		arktest.RunSourceSinkTests(t, ark.SourceTypeFile,
//			func(t *testing.T, loc string) ark.Source { ... },
//			func(t *testing.T) (ark.Sink, string) { ... },
//		)
//	}
func RunSourceSinkTests(
	t *testing.T,
	typ ark.SourceType,
	newSource func(t *testing.T, location string) ark.Source,
	newSink func(t *testing.T) (ark.Sink, string),
	opts ...Option,
) {
	t.Helper()
	apply(opts)

	// The sink is opened under the pair's own type; a sink that only accepts
	// its own source type is asked with the one it knows.
	write := func(t *testing.T, entries []entry) string {
		t.Helper()
		return write(t, newSink, ark.SourceMeta{Name: "arktest", Type: typ}, entries)
	}

	t.Run("RoundTrip", func(t *testing.T) { testSourceSinkRoundTrip(t, newSource, write) })
	t.Run("EmptyFileAndDirectory", func(t *testing.T) { testEmptyEntries(t, newSource, write) })
	t.Run("Hardlink", func(t *testing.T) { testHardlink(t, newSource, write) })
	t.Run("Symlink", func(t *testing.T) { testSymlink(t, newSource, write) })
	t.Run("SpecialModes", func(t *testing.T) { testSpecialModes(t, newSource, write) })
	t.Run("Xattrs", func(t *testing.T) { testXattrs(t, newSource, write) })
	t.Run("SpecialFiles", func(t *testing.T) { testSpecialFiles(t, newSource, newSink, typ) })
	t.Run("WalkWithoutOpen", func(t *testing.T) { testWalkWithoutOpen(t, newSource, write) })
	t.Run("ConcurrentOpen", func(t *testing.T) { testConcurrentOpen(t, newSource, write) })
	t.Run("Rewalk", func(t *testing.T) { testRewalk(t, newSource, write) })
	t.Run("IncompatibleSourceType", func(t *testing.T) { testIncompatibleSourceType(t, newSink) })
}

// writeFunc feeds entries into a fresh sink and returns the location to read back.
type writeFunc func(t *testing.T, entries []entry) string

// write feeds entries into a fresh sink and returns the location to read back.
// Entries arrive in the order given, which is the order the core uses: parents
// before children, a hardlink after the entry it points at. Every entry is
// owned by the user running the suite, so a sink needs no privilege to set it.
func write(t *testing.T, newSink func(t *testing.T) (ark.Sink, string), meta ark.SourceMeta, entries []entry) string {
	t.Helper()
	location, skipped := writeSkipping(t, newSink, meta, entries)
	for path, err := range skipped {
		t.Fatalf("Sink.Receive(%s): %v", path, err)
	}
	return location
}

// writeSkipping is write, except that an entry the sink refuses with an error
// wrapping ark.ErrEntrySkipped is returned with that error instead of failing
// the test. Metadata not set on entries with extended attributes, from
// Receive or Close, has the entries written again to a fresh sink without
// them: a medium without extended attributes passes that way, and any other
// metadata the sink does not set fails the test there.
func writeSkipping(
	t *testing.T,
	newSink func(t *testing.T) (ark.Sink, string),
	meta ark.SourceMeta,
	entries []entry,
) (string, map[string]error) {
	t.Helper()
	skipped := make(map[string]error)
	ctx := context.Background()

	sink, location := newSink(t)
	if err := sink.Open(ctx, meta); err != nil {
		t.Fatalf("Sink.Open: %v", err)
	}

	for _, e := range entries {
		info := ark.FileInfo{
			Path:     e.Path,
			Size:     int64(len(e.Content)),
			Mode:     e.Mode,
			ModTime:  time.Now().Add(-time.Hour).Truncate(time.Second),
			Type:     e.Type,
			LinkDest: e.LinkDest,
			Xattrs:   e.Xattrs,
			UID:      max(os.Getuid(), 0),
			GID:      max(os.Getgid(), 0),
			DevMajor: e.DevMajor,
			DevMinor: e.DevMinor,
		}
		var r io.Reader
		if e.Type == ark.FileTypeRegular {
			r = io.LimitReader(bytes.NewReader([]byte(e.Content)), info.Size)
		}
		err := sink.Receive(ctx, info, r)
		switch {
		case errors.Is(err, ark.ErrEntrySkipped) && r == nil:
			skipped[e.Path] = err
		case errors.Is(err, ark.ErrEntryMetadata) && hasXattrs(entries):
			_ = sink.Close()
			return writeWithoutXattrs(t, newSink, meta, entries, err)
		case errors.Is(err, ark.ErrEntryMetadata):
			t.Fatalf("Sink.Receive(%s) left metadata of an entry the user owns unset: %v", e.Path, err)
		case err != nil:
			t.Fatalf("Sink.Receive(%s): %v", e.Path, err)
		}
	}

	err := sink.Close()
	switch {
	case errors.Is(err, ark.ErrEntryMetadata) && hasXattrs(entries):
		return writeWithoutXattrs(t, newSink, meta, entries, err)
	case errors.Is(err, ark.ErrEntryMetadata):
		t.Fatalf("Sink.Close left metadata of an entry the user owns unset: %v", err)
	case err != nil:
		t.Fatalf("Sink.Close: %v", err)
	}
	return location, skipped
}

func hasXattrs(entries []entry) bool {
	return slices.ContainsFunc(entries, func(e entry) bool { return len(e.Xattrs) > 0 })
}

// writeWithoutXattrs is writeSkipping of entries without their extended
// attributes, after err reported metadata not set with them.
func writeWithoutXattrs(
	t *testing.T,
	newSink func(t *testing.T) (ark.Sink, string),
	meta ark.SourceMeta,
	entries []entry,
	err error,
) (string, map[string]error) {
	t.Helper()
	t.Logf("writing again without extended attributes, the medium may not take them: %v", err)
	bare := slices.Clone(entries)
	for i := range bare {
		bare[i].Xattrs = nil
	}
	return writeSkipping(t, newSink, meta, bare)
}

// read walks a source and returns what it yielded, keyed by path.
func read(t *testing.T, newSource func(t *testing.T, location string) ark.Source, location string) map[string]entry {
	t.Helper()
	ctx := context.Background()

	got := make(map[string]entry)
	err := newSource(t, location).Walk(ctx, func(info ark.FileInfo, open func() (io.ReadCloser, error)) error {
		e := entry{
			Path:     info.Path,
			Type:     info.Type,
			Mode:     info.Mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky),
			LinkDest: info.LinkDest,
			Xattrs:   info.Xattrs,
			DevMajor: info.DevMajor,
			DevMinor: info.DevMinor,
		}
		content, err := readEntry(t, info, open)
		if err != nil {
			return err
		}
		e.Content = content
		got[info.Path] = e
		return nil
	})
	if err != nil {
		t.Fatalf("Source.Walk: %v", err)
	}
	return got
}

// readEntry opens and reads what a Source handed out, checking the contract
// that only regular files get an open func. A Source may pass one for another
// entry only to report that it could not read it (ark.ErrEntryUnreadable);
// the suite's trees hold no such entry.
func readEntry(t *testing.T, info ark.FileInfo, open func() (io.ReadCloser, error)) (string, error) {
	t.Helper()

	if info.Type != ark.FileTypeRegular {
		if open != nil {
			t.Errorf("Source yielded an open func for %s, a %s the suite can read: open is nil for "+
				"everything but a regular file and an entry reported as unreadable", info.Path, info.Type)
		}
		return "", nil
	}
	if open == nil {
		t.Errorf("Source yielded a nil open func for the regular file %s", info.Path)
		return "", nil
	}

	rc, err := open()
	if err != nil {
		return "", fmt.Errorf("arktest: opening %s: %w", info.Path, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return "", fmt.Errorf("arktest: reading %s: %w", info.Path, err)
	}
	return string(data), nil
}

// roundTrip writes entries through a sink and reads them back through a source.
func roundTrip(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
	entries []entry,
) map[string]entry {
	t.Helper()
	return read(t, newSource, write(t, entries))
}

func testSourceSinkRoundTrip(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	entries := []entry{
		{Path: "conf", Type: ark.FileTypeDirectory, Mode: modeDir},
		{Path: "conf/app.toml", Type: ark.FileTypeRegular, Mode: modeFile, Content: "key = 1"},
		{Path: "data.bin", Type: ark.FileTypeRegular, Mode: modePrivate, Content: "binary-ish\x00\xffcontent"},
	}

	got := roundTrip(t, newSource, write, entries)

	for _, want := range entries {
		e, ok := got[want.Path]
		if !ok {
			t.Errorf("%s did not come back, got %v", want.Path, paths(got))
			continue
		}
		if e.Type != want.Type {
			t.Errorf("%s came back as %q, want %q", want.Path, e.Type, want.Type)
		}
		if want.Type == ark.FileTypeRegular {
			if e.Content != want.Content {
				t.Errorf("%s came back with %q, want %q", want.Path, e.Content, want.Content)
			}
			if e.Mode != want.Mode {
				t.Errorf("%s came back with mode %v, want %v", want.Path, e.Mode, want.Mode)
			}
		}
	}
}

func testEmptyEntries(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	entries := []entry{
		{Path: "empty-dir", Type: ark.FileTypeDirectory, Mode: modeDir},
		{Path: "empty-file", Type: ark.FileTypeRegular, Mode: modeFile},
	}

	got := roundTrip(t, newSource, write, entries)

	dir, ok := got["empty-dir"]
	if !ok {
		t.Errorf("the empty directory did not come back, got %v", paths(got))
	} else if dir.Type != ark.FileTypeDirectory {
		t.Errorf("empty-dir came back as %q, want %q", dir.Type, ark.FileTypeDirectory)
	}

	file, ok := got["empty-file"]
	if !ok {
		t.Errorf("the empty file did not come back, got %v", paths(got))
	} else {
		if file.Type != ark.FileTypeRegular {
			t.Errorf("empty-file came back as %q, want %q", file.Type, ark.FileTypeRegular)
		}
		if file.Content != "" {
			t.Errorf("empty-file came back with %q, want no content", file.Content)
		}
	}
}

func testHardlink(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	const content = "two names, one inode"
	entries := []entry{
		{Path: "target.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: content},
		{Path: "link.txt", Type: ark.FileTypeHardlink, Mode: modeFile, LinkDest: "target.txt"},
	}

	got := roundTrip(t, newSource, write, entries)

	first, second := got["link.txt"], got["target.txt"]
	if first.Path == "" || second.Path == "" {
		t.Fatalf("the hardlink pair did not come back, got %v", paths(got))
	}

	// Which of the two names the source reports as the link depends on the
	// order it walks them, so the suite only asks that exactly one is.
	links := 0
	for _, e := range []entry{first, second} {
		if e.Type == ark.FileTypeHardlink {
			links++
			if e.LinkDest != "target.txt" && e.LinkDest != "link.txt" {
				t.Errorf("the hardlink points at %q, want the other name of the pair", e.LinkDest)
			}
		}
	}
	if links != 1 {
		t.Errorf("%d of the two names came back as a hardlink, want exactly 1", links)
	}

	for _, e := range []entry{first, second} {
		if e.Type == ark.FileTypeRegular && e.Content != content {
			t.Errorf("%s came back with %q, want %q", e.Path, e.Content, content)
		}
	}
}

func testSymlink(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	entries := []entry{
		{Path: "target.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: "pointed at"},
		{Path: "link", Type: ark.FileTypeSymlink, Mode: modeSymlink, LinkDest: "target.txt"},
	}

	got := roundTrip(t, newSource, write, entries)

	link, ok := got["link"]
	if !ok {
		t.Fatalf("the symlink did not come back, got %v", paths(got))
	}
	if link.Type != ark.FileTypeSymlink {
		t.Errorf("link came back as %q, want %q", link.Type, ark.FileTypeSymlink)
	}
	if link.LinkDest != "target.txt" {
		t.Errorf("link points at %q, want target.txt", link.LinkDest)
	}
}

// testSpecialModes checks that setuid, setgid and sticky survive, as the
// [ark.FileInfo] Mode contract asks.
func testSpecialModes(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	if runtime.GOOS == "windows" {
		t.Skip("windows holds no setuid, setgid or sticky bit")
	}
	entries := []entry{
		{Path: "shared", Type: ark.FileTypeDirectory, Mode: os.ModeSetgid | os.ModeSticky | 0o775},
		{Path: "suid", Type: ark.FileTypeRegular, Mode: os.ModeSetuid | 0o755, Content: "runs as its owner"},
		{Path: "sgid", Type: ark.FileTypeRegular, Mode: os.ModeSetgid | 0o755, Content: "runs as its group"},
	}

	got := roundTrip(t, newSource, write, entries)

	for _, want := range entries {
		e, ok := got[want.Path]
		if !ok {
			t.Errorf("%s did not come back, got %v", want.Path, paths(got))
			continue
		}
		if e.Mode != want.Mode {
			t.Errorf("%s came back with mode %v, want %v", want.Path, e.Mode, want.Mode)
		}
	}
}

func testXattrs(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	want := map[string][]byte{"user.ark": []byte("value")}
	entries := []entry{
		{Path: "labelled.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: "has xattrs", Xattrs: want},
	}

	got := roundTrip(t, newSource, write, entries)

	e, ok := got["labelled.txt"]
	if !ok {
		t.Fatalf("the file did not come back, got %v", paths(got))
	}
	if len(e.Xattrs) == 0 {
		t.Skip("this medium carries no extended attributes")
	}
	if string(e.Xattrs["user.ark"]) != "value" {
		t.Errorf("user.ark came back as %q, want %q", e.Xattrs["user.ark"], "value")
	}
}

// testSpecialFiles checks a fifo, a character device and a block device: each
// comes back with its type, mode and device numbers, or the sink refused it
// with ark.ErrEntrySkipped and the source does not yield it. A sink without
// the privilege to make a device node refuses the devices that way.
func testSpecialFiles(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	newSink func(t *testing.T) (ark.Sink, string),
	typ ark.SourceType,
) {
	entries := []entry{
		{Path: "pipe", Type: ark.FileTypeFifo, Mode: 0o640},
		{Path: "null", Type: ark.FileTypeCharDevice, Mode: 0o666, DevMajor: 1, DevMinor: 3},
		{Path: "loop", Type: ark.FileTypeBlockDevice, Mode: 0o660, DevMajor: 7, DevMinor: 5},
	}
	location, skipped := writeSkipping(t, newSink, ark.SourceMeta{Name: "arktest", Type: typ}, entries)
	got := read(t, newSource, location)

	for _, want := range entries {
		e, ok := got[want.Path]
		if err := skipped[want.Path]; err != nil {
			t.Logf("the sink skipped %s: %v", want.Path, err)
			if ok {
				t.Errorf("%s came back although the sink skipped it", want.Path)
			}
			continue
		}
		if !ok {
			t.Errorf("%s did not come back and the sink did not skip it, got %v", want.Path, paths(got))
			continue
		}
		if e.Type != want.Type || e.Mode != want.Mode || e.DevMajor != want.DevMajor || e.DevMinor != want.DevMinor {
			t.Errorf("%s came back as %s %v %d,%d, want %s %v %d,%d", want.Path,
				e.Type, e.Mode, e.DevMajor, e.DevMinor, want.Type, want.Mode, want.DevMajor, want.DevMinor)
		}
	}
}

// testWalkWithoutOpen checks that a walk succeeds when the caller never opens
// a file, as a backup does for files its parent holds unchanged, and that
// opening only some of them still yields the right bytes for those.
func testWalkWithoutOpen(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	entries := []entry{
		{Path: "a.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: strings.Repeat("a", 3000)},
		{Path: "b.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: "bravo"},
		{Path: "c.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: strings.Repeat("c", 700)},
		{Path: "d.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: "delta"},
	}
	location := write(t, entries)
	want := make(map[string]string, len(entries))
	for _, e := range entries {
		want[e.Path] = e.Content
	}
	ctx := context.Background()

	seen := 0
	err := newSource(t, location).Walk(ctx, func(info ark.FileInfo, _ func() (io.ReadCloser, error)) error {
		if _, ok := want[info.Path]; ok {
			seen++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Source.Walk without open: %v", err)
	}
	if seen != len(entries) {
		t.Errorf("walk without open yielded %d of %d files", seen, len(entries))
	}

	// Open b and d only: the skipped a and c must not shift the stream.
	err = newSource(t, location).Walk(ctx, func(info ark.FileInfo, open func() (io.ReadCloser, error)) error {
		if info.Path != "b.txt" && info.Path != "d.txt" {
			return nil
		}
		got, err := readEntry(t, info, open)
		if err != nil {
			return err
		}
		if got != want[info.Path] {
			t.Errorf("%s read %q after skipped files, want %q", info.Path, got, want[info.Path])
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Source.Walk opening some files: %v", err)
	}
}

// testConcurrentOpen checks an ark.ConcurrentSource: every open stays valid
// after the walk returned and the files read correctly in parallel.
func testConcurrentOpen(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	entries := []entry{
		{Path: "a.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: strings.Repeat("a", 3000)},
		{Path: "b.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: "bravo"},
		{Path: "c.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: strings.Repeat("c", 700)},
	}
	src := newSource(t, write(t, entries))
	if cs, ok := src.(ark.ConcurrentSource); !ok || !cs.ConcurrentOpen() {
		t.Skip("source does not open concurrently")
	}

	opens := make(map[string]func() (io.ReadCloser, error))
	infos := make(map[string]ark.FileInfo)
	err := src.Walk(context.Background(), func(info ark.FileInfo, open func() (io.ReadCloser, error)) error {
		if info.Type == ark.FileTypeRegular {
			opens[info.Path], infos[info.Path] = open, info
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Source.Walk: %v", err)
	}

	var wg sync.WaitGroup
	for _, e := range entries {
		wg.Go(func() {
			got, err := readEntry(t, infos[e.Path], opens[e.Path])
			if err != nil {
				t.Errorf("reading %s after the walk: %v", e.Path, err)
			} else if got != e.Content {
				t.Errorf("%s read %q after the walk, want %q", e.Path, got, e.Content)
			}
		})
	}
	wg.Wait()
}

// testRewalk checks an ark.RewalkSource: Rewalk yields the entries of Walk in
// the same order, with the same type and regular-file size, and reads neither
// xattrs nor symlink targets.
func testRewalk(
	t *testing.T,
	newSource func(t *testing.T, location string) ark.Source,
	write writeFunc,
) {
	entries := []entry{
		{Path: "dir", Type: ark.FileTypeDirectory, Mode: modeDir},
		{Path: "dir/a.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: strings.Repeat("a", 3000)},
		{Path: "dir/link.txt", Type: ark.FileTypeHardlink, Mode: modeFile, LinkDest: "dir/a.txt"},
		{Path: "labelled.txt", Type: ark.FileTypeRegular, Mode: modeFile, Content: "x",
			Xattrs: map[string][]byte{"user.ark": []byte("value")}},
		{Path: "sym", Type: ark.FileTypeSymlink, Mode: modeSymlink, LinkDest: "labelled.txt"},
	}
	src := newSource(t, write(t, entries))
	rs, ok := src.(ark.RewalkSource)
	if !ok {
		t.Skip("source does not rewalk")
	}

	type seen struct {
		path string
		typ  ark.FileType
		size int64
	}
	key := func(e ark.FileInfo) seen {
		k := seen{e.Path, e.Type, 0}
		if e.Type == ark.FileTypeRegular {
			k.size = e.Size
		}
		return k
	}
	ctx := context.Background()

	var walked []seen
	xattrs := false
	err := src.Walk(ctx, func(e ark.FileInfo, _ func() (io.ReadCloser, error)) error {
		xattrs = xattrs || len(e.Xattrs) > 0
		walked = append(walked, key(e))
		return nil
	})
	if err != nil {
		t.Fatalf("Source.Walk: %v", err)
	}
	if !xattrs {
		t.Log("this medium carries no extended attributes; Rewalk is not checked for reading them")
	}

	var rewalked []seen
	err = rs.Rewalk(ctx, func(e ark.FileInfo) error {
		if len(e.Xattrs) > 0 {
			t.Errorf("Rewalk read the xattrs of %s", e.Path)
		}
		if e.Type == ark.FileTypeSymlink && e.LinkDest != "" {
			t.Errorf("Rewalk read the target of the symlink %s", e.Path)
		}
		rewalked = append(rewalked, key(e))
		return nil
	})
	if err != nil {
		t.Fatalf("Rewalk: %v", err)
	}
	if !slices.Equal(rewalked, walked) {
		t.Errorf("Rewalk yielded %v, Walk %v", rewalked, walked)
	}
}

func testIncompatibleSourceType(t *testing.T, newSink func(t *testing.T) (ark.Sink, string)) {
	sink, _ := newSink(t)

	err := sink.Open(context.Background(), ark.SourceMeta{Name: "arktest", Type: bogusSourceType})
	if err == nil {
		t.Fatalf("Sink.Open accepted the source type %q", bogusSourceType)
	}
	if !errors.Is(err, ark.ErrIncompatibleSourceType) {
		t.Errorf("Sink.Open returned %v, want an error wrapping ErrIncompatibleSourceType", err)
	}
}

// paths lists what came back, for a failure message that says what is there.
func paths(got map[string]entry) []string {
	out := make([]string, 0, len(got))
	for p := range got {
		out = append(out, p)
	}
	return out
}

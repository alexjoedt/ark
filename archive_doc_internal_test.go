package ark

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const archivePage = "docs/format/archive.md"

var archiveKeyRow = regexp.MustCompile("^\\| `([a-z_]+)` \\| ")

// TestArchivePageNamesEveryMetadataKey fails when the metadata table of the
// archive page leaves out a manifest key or names one the manifest lacks.
func TestArchivePageNamesEveryMetadataKey(t *testing.T) {
	page := map[string]bool{}
	for line := range strings.Lines(pageSection(t, archivePage, "## Metadata")) {
		if m := archiveKeyRow.FindStringSubmatch(line); m != nil {
			page[m[1]] = true
		}
	}
	for f := range reflect.TypeFor[manifest]().Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !page[name] {
			t.Errorf("%s: the metadata table does not name the manifest key %q", archivePage, name)
		}
		delete(page, name)
	}
	for name := range page {
		t.Errorf("%s: the metadata table names %q, which the manifest does not have", archivePage, name)
	}
}

var archivePAXRow = regexp.MustCompile("^\\| `([^`]+)` \\| (ark|the tar layer) \\|")

// TestArchivePageNamesEveryPAXRecord binds the PAX table of the archive page
// to the code: the rows written by ark are the keys export.go sets, and an
// export of entries that need every record writes exactly the rows, size
// aside, which only a file above 8 GiB needs.
func TestArchivePageNamesEveryPAXRecord(t *testing.T) {
	const xattrRow = paxXattrPrefix + "<name>"
	rows := map[string]string{}
	for line := range strings.Lines(pageSection(t, archivePage, "### PAX records")) {
		if m := archivePAXRow.FindStringSubmatch(line); m != nil {
			rows[m[1]] = m[2]
		}
	}
	byArk := []string{xattrRow, paxDevice[0], paxDevice[1]}
	for _, key := range byArk {
		if rows[key] != "ark" {
			t.Errorf("%s: no row says ark writes %s", archivePage, key)
		}
	}
	for key, by := range rows {
		if by == "ark" && !slices.Contains(byArk, key) {
			t.Errorf("%s: the row %s says ark writes it, export.go does not", archivePage, key)
		}
	}

	ctx := context.Background()
	repo := initArchiveRepo(t)
	nano := time.Date(2025, 3, 2, 10, 0, 0, 1, time.UTC)
	snap, err := repo.Backup(ctx, entriesSource{
		{
			Path: ".", Type: FileTypeDirectory, Mode: 0o755, ModTime: nano,
			Xattrs: map[string][]byte{"user.a": []byte("b")},
		},
		{
			Path: "caf\xe9" + strings.Repeat("x", 100), Type: FileTypeRegular, Mode: 0o644, Size: 1,
			UID: 1 << 22, GID: 1 << 22, ModTime: nano,
		},
		{Path: "l", Type: FileTypeSymlink, Mode: 0o777, LinkDest: strings.Repeat("y", 101), ModTime: nano},
		{Path: "n", Type: FileTypeCharDevice, Mode: 0o600, DevMajor: 1 << 22, DevMinor: 1 << 22, ModTime: nano},
	})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	var archive bytes.Buffer
	if err := repo.Export(ctx, snap.ID, &archive); err != nil {
		t.Fatalf("Export: %v", err)
	}
	written := map[string]bool{}
	tr := tar.NewReader(&archive)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for key := range h.PAXRecords {
			if strings.HasPrefix(key, paxXattrPrefix) {
				key = xattrRow
			}
			written[key] = true
		}
	}
	for key := range written {
		if rows[key] == "" {
			t.Errorf("the export writes the record %s, %s has no row for it", key, archivePage)
		}
	}
	for key := range rows {
		if !written[key] && key != "size" {
			t.Errorf("%s names the record %s, the export does not write it", archivePage, key)
		}
	}
}

// entriesSource yields its entries in order, each regular file with the
// content "x".
type entriesSource []FileInfo

func (entriesSource) Meta() SourceMeta { return SourceMeta{Name: "entries", Type: SourceTypeFile} }

func (s entriesSource) Walk(_ context.Context, fn WalkFunc) error {
	for _, fi := range s {
		var open func() (io.ReadCloser, error)
		if fi.Type == FileTypeRegular {
			open = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("x")), nil }
		}
		if err := fn(fi, open); err != nil {
			return err
		}
	}
	return nil
}

func initArchiveRepo(t *testing.T) *Repository {
	t.Helper()
	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

// archiveMeta is metadata an import takes.
const archiveMeta = `{"version":1,"id":"0123456789abcdef0123456789abcdef","created_at":"2025-03-02T10:00:00Z",` +
	`"source_name":"app","source_type":"file","host":"h","stats":{}}`

type archiveMember struct {
	h    tar.Header
	body string
}

func metaMember(json string) archiveMember {
	return archiveMember{tar.Header{Name: exportMetadataName, Mode: 0o644}, json}
}

func fileMember(name string) archiveMember {
	return archiveMember{tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg}, "x"}
}

func typedMember(name string, typ byte, link string) archiveMember {
	return archiveMember{tar.Header{Name: name, Mode: 0o755, Typeflag: typ, Linkname: link}, ""}
}

func tarOf(t *testing.T, members ...archiveMember) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, m := range members {
		h := m.h
		h.Size = int64(len(m.body))
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("write header %s: %v", h.Name, err)
		}
		if _, err := tw.Write([]byte(m.body)); err != nil {
			t.Fatalf("write %s: %v", h.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// withMeta returns an archive of metadata json and one file.
func withMeta(json string) func(*testing.T, *Repository) []byte {
	return func(t *testing.T, _ *Repository) []byte { return tarOf(t, metaMember(json), fileMember("data/f")) }
}

// withData returns an archive of archiveMeta and members.
func withData(members ...archiveMember) func(*testing.T, *Repository) []byte {
	return func(t *testing.T, _ *Repository) []byte {
		return tarOf(t, append([]archiveMember{metaMember(archiveMeta)}, members...)...)
	}
}

const (
	rowArchiveVersion = "a `version` not written `1`, `1.0` among them, or none, judged before any data after " +
		"the JSON value"
	rowArchiveDecode = "metadata that doesn't decode: not one JSON object, a value of another type, a number " +
		"outside the range its row gives, or data after the JSON value"
	rowArchivePath     = "a member path that isn't clean: absolute, or with `.`, `..`, or an empty name in it"
	rowArchiveHardlink = "a hardlink whose target is outside `data/`, absolute or not clean, comes later in " +
		"the archive, is missing, or is a directory"
)

// archiveRefusals holds a case per row of the refusal table of the archive
// page, several for a row that names several inputs.
var archiveRefusals = []struct {
	name, row string
	archive   func(*testing.T, *Repository) []byte
}{
	{
		"large metadata", "a `metadata.json` above 4194304 bytes",
		withMeta(archiveMeta + strings.Repeat(" ", 4*maxManifestObject)),
	},
	{"version 2", rowArchiveVersion, withMeta(`{"version":2,"stats":{"total_files":"all"}}`)},
	{"no version", rowArchiveVersion, withMeta(`{"source_name":"app"}`)},
	{"version as a string", rowArchiveVersion, withMeta(`{"version":"1"}`)},
	{"version 1.0", rowArchiveVersion, withMeta(`{"version":1.0}`)},
	{"version 2 before data after the value", rowArchiveVersion, withMeta(`{"version":2}{}`)},
	{"unknown key", "a key the manifest has no field for", withMeta(`{"version":1,"later":1}`)},
	{
		"unknown key beside a bad value", "a key the manifest has no field for",
		withMeta(`{"version":1,"host":1,"stats":{"later":1}}`),
	},
	{"not JSON", rowArchiveDecode, withMeta(`version 1`)},
	{"value of another type", rowArchiveDecode, withMeta(`{"version":1,"host":1}`)},
	{"negative statistic", rowArchiveDecode, withMeta(`{"version":1,"stats":{"total_files":-1}}`)},
	{"fraction", rowArchiveDecode, withMeta(`{"version":1,"stats":{"total_files":1.5}}`)},
	{"data after the value", rowArchiveDecode, withMeta(`{"version":1}{}`)},
	{
		"hex of bytes stored as they are", "a string that begins with `hex:` in a way its stored form doesn't allow",
		withMeta(`{"version":1,"host":"hex:64"}`),
	},
	{
		"manifest above its maximum", "metadata whose manifest would be above the maximum of a stored manifest",
		withMeta(`{"version":1,"tags":["` + strings.Repeat("t", maxManifestObject) + `"]}`),
	},
	{"id held", "an `id` the repository holds", func(t *testing.T, r *Repository) []byte {
		archive := withData(fileMember("data/f"))(t, r)
		if _, err := r.Import(context.Background(), bytes.NewReader(archive)); err != nil {
			t.Fatalf("first Import: %v", err)
		}
		return archive
	}},
	{"no metadata", "no `metadata.json`, or a second one", func(t *testing.T, _ *Repository) []byte {
		return tarOf(t, fileMember("data/f"))
	}},
	{"second metadata", "no `metadata.json`, or a second one", withData(metaMember(archiveMeta))},
	{"tar", "a tar or gzip stream that doesn't read", func(*testing.T, *Repository) []byte {
		return bytes.Repeat([]byte("x"), 1024)
	}},
	{"gzip", "a tar or gzip stream that doesn't read", func(*testing.T, *Repository) []byte {
		return append([]byte(gzipMagic), bytes.Repeat([]byte("x"), 1024)...)
	}},
	{"absolute path", rowArchivePath, withData(fileMember("data//f"))},
	{"dot dot", rowArchivePath, withData(fileMember("data/d/../f"))},
	{"empty name", rowArchivePath, withData(fileMember("data/d//f"))},
	{"dot", rowArchivePath, withData(fileMember("data/./f"))},
	{
		"path twice", "two members of one path, or two root members",
		withData(fileMember("data/f"), fileMember("data/f")),
	},
	{
		"root twice", "two members of one path, or two root members",
		withData(typedMember("data/", tar.TypeDir, ""), typedMember("data/.", tar.TypeDir, "")),
	},
	{"root as a file", "a `data/` member that isn't a directory", withData(typedMember("data/.", tar.TypeReg, ""))},
	{"symlink", "a symlink or hardlink without a target", withData(typedMember("data/l", tar.TypeSymlink, ""))},
	{"hardlink", "a symlink or hardlink without a target", withData(typedMember("data/l", tar.TypeLink, "data/"))},
	{
		"target outside data/", rowArchiveHardlink,
		withData(
			typedMember("data/a/", tar.TypeDir, ""), fileMember("data/a/f"),
			typedMember("data/l", tar.TypeLink, "a/f"),
		),
	},
	{
		"absolute target", rowArchiveHardlink,
		withData(fileMember("data/f"), typedMember("data/l", tar.TypeLink, "data//f")),
	},
	{
		"unclean target", rowArchiveHardlink,
		withData(fileMember("data/f"), typedMember("data/l", tar.TypeLink, "data/d/../f")),
	},
	{"later target", rowArchiveHardlink, withData(typedMember("data/l", tar.TypeLink, "data/f"), fileMember("data/f"))},
	{"missing target", rowArchiveHardlink, withData(typedMember("data/l", tar.TypeLink, "data/f"))},
	{
		"directory target", rowArchiveHardlink,
		withData(typedMember("data/d/", tar.TypeDir, ""), typedMember("data/l", tar.TypeLink, "data/d")),
	},
	{"device number", "a device number above 4294967295", withData(archiveMember{h: tar.Header{
		Name: "data/n", Mode: 0o600, Typeflag: tar.TypeChar, Format: tar.FormatPAX,
		PAXRecords: map[string]string{paxDevice[0]: "4294967296"},
	}})},
}

// TestArchivePageStatesEveryImportRefusal runs a case per row of the refusal
// table of the archive page: a row of the class unsupported must fail with
// ErrUnsupportedFormat, one of the class error with any other error. Neither
// stores a snapshot.
func TestArchivePageStatesEveryImportRefusal(t *testing.T) {
	ctx := context.Background()
	rows := map[string]string{}
	for line := range strings.Lines(pageSection(t, archivePage, "## What an import refuses")) {
		cells := strings.Split(strings.TrimSpace(line), " | ")
		if len(cells) == 2 && strings.HasPrefix(cells[0], "| ") && cells[0] != "| Input" {
			rows[strings.TrimPrefix(cells[0], "| ")] = strings.TrimSuffix(cells[1], " |")
		}
	}
	if len(rows) == 0 {
		t.Fatalf("%s: the refusal section has no table", archivePage)
	}
	tested := map[string]bool{}
	for _, tc := range archiveRefusals {
		class, ok := rows[tc.row]
		if !ok {
			t.Errorf("refusal %q: %s has no row %q", tc.name, archivePage, tc.row)
			continue
		}
		tested[tc.row] = true
		t.Run(tc.name, func(t *testing.T) {
			r := initArchiveRepo(t)
			archive := tc.archive(t, r)
			before, err := r.Snapshots(ctx, SnapshotFilter{})
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Import(ctx, bytes.NewReader(archive))
			switch unsupported := errors.Is(err, ErrUnsupportedFormat); {
			case err == nil:
				t.Fatalf("Import took it, want a refusal of class %s", class)
			case class == "unsupported" && !unsupported, class == "error" && unsupported:
				t.Errorf("Import = %v, want class %s", err, class)
			case class != "unsupported" && class != "error":
				t.Fatalf("row %q has the class %q", tc.row, class)
			}
			after, err := r.Snapshots(ctx, SnapshotFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if len(after) != len(before) {
				t.Errorf("the refused import stored a snapshot: %d before, %d after", len(before), len(after))
			}
		})
	}
	for row := range rows {
		if !tested[row] {
			t.Errorf("%s states the refusal %q, which no case of archiveRefusals tests", archivePage, row)
		}
	}
}

// TestImportMapsAForeignParent: a parent_id that is no 32 lowercase hex is
// mapped as an id of that value is, so it names the copy an import of the
// parent's archive makes, and a huge one is judged by its mapped size.
func TestImportMapsAForeignParent(t *testing.T) {
	r := initArchiveRepo(t)
	for _, parent := range []string{"01HZX0000000000000000000AB", strings.Repeat("A", 32), strings.Repeat("x", 1_048_300)} {
		archive := tarOf(t, metaMember(`{"version":1,"parent_id":"`+parent+`"}`), fileMember("data/f"))
		snap, err := r.Import(context.Background(), bytes.NewReader(archive))
		if err != nil {
			t.Fatalf("Import with parent_id %.20q: %v", parent, err)
		}
		if want := importedSnapshotID(SnapshotID(parent)); snap.ParentID != want || !isHexSnapshotID(string(want)) {
			t.Errorf("parent_id %.20q imported as %q, want %q", parent, snap.ParentID, want)
		}
	}
}

// TestImportTakesMetadataWithoutTheKeysItAlwaysHolds: a key the manifest
// always holds may be missing from the metadata, as the archive page says.
func TestImportTakesMetadataWithoutTheKeysItAlwaysHolds(t *testing.T) {
	r := initArchiveRepo(t)
	snap, err := r.Import(context.Background(), bytes.NewReader(withMeta(`{"version":1}`)(t, r)))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if !snap.CreatedAt.IsZero() || snap.SourceName != "" || snap.Host != "" || snap.Stats.FileCount != 1 {
		t.Errorf("imported %+v", snap)
	}
}

// TestDeviceNumberOfSevenOctalDigitsStaysInItsField: 0o7777777 is the largest
// device number a header field holds, the next one goes into a PAX record.
func TestDeviceNumberOfSevenOctalDigitsStaysInItsField(t *testing.T) {
	var h tar.Header
	setTarDevice(&h, 0o7777777, 0o7777777+1)
	if h.Devmajor != 0o7777777 || h.Devminor != 0 || len(h.PAXRecords) != 1 ||
		h.PAXRecords["SCHILY.devminor"] != "2097152" {
		t.Errorf("header holds major %d, minor %d, records %v", h.Devmajor, h.Devminor, h.PAXRecords)
	}
}

package ark

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const treeNodePage = "docs/format/tree-node.md"

// dumpLine is one line of the page's dump: the bytes of one field and the
// comment that says what they mean.
type dumpLine struct {
	b       []byte
	comment string
}

// pageDump returns the lines of the first fenced block after the heading
// "## " + section: each line is hex bytes separated by single spaces, then
// two spaces and a comment.
func pageDump(t *testing.T, page, section string) []dumpLine {
	t.Helper()
	_, after, ok := strings.Cut(page, "\n## "+section+"\n")
	if !ok {
		t.Fatalf("%s has no section %s", treeNodePage, section)
	}
	_, after, ok = strings.Cut(after, "\n```text\n")
	if !ok {
		t.Fatalf("%s: %s has no text block", treeNodePage, section)
	}
	block, _, ok := strings.Cut(after, "\n```\n")
	if !ok {
		t.Fatalf("%s: the text block of %s does not end", treeNodePage, section)
	}
	var lines []dumpLine
	for line := range strings.Lines(block) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		field, comment, _ := strings.Cut(line, "  ")
		var l dumpLine
		for h := range strings.FieldsSeq(field) {
			b, err := hex.DecodeString(h)
			if err != nil || len(b) != 1 {
				t.Fatalf("%s: %q in the line %q is not one byte in hex", treeNodePage, h, line)
			}
			l.b = append(l.b, b[0])
		}
		l.comment = strings.TrimSpace(comment)
		lines = append(lines, l)
	}
	return lines
}

var (
	dumpBytesRe = regexp.MustCompile(`^(?:name|target|key|value): (\d+) bytes, "(.*)"$`)
	dumpTimeRe  = regexp.MustCompile(`^[cm]time (-?\d+) ns$`)
	dumpModeRe  = regexp.MustCompile(`^mode (0[0-7]+)$`)
	dumpUintRe  = regexp.MustCompile(`^(?:version|type|uid|gid|inode|major|minor|length) (\d+)\b`)
	dumpCountRe = regexp.MustCompile(`^(\d+) (?:entry|entries|chunks|xattrs?|pairs?)$`)
	dumpHashRe  = regexp.MustCompile(`^(?:tree hash|id), bytes \d+ to \d+$`)
	dumpFlags   = map[string]byte{
		"flags: none": 0, "flags: bit 0, ctime": 1, "flags: bit 1, xattrs": 2, "flags: bit 2, extra": 4,
	}
)

// dumpCommentBytes is the encoding of the value a comment of the dump states,
// and false for a comment that states no value of its own.
func dumpCommentBytes(t *testing.T, comment string) ([]byte, bool) {
	t.Helper()
	parse := func(s string, base int) uint64 {
		n, err := strconv.ParseUint(s, base, 64)
		if err != nil {
			t.Fatalf("the comment %q: %v", comment, err)
		}
		return n
	}
	if m := dumpBytesRe.FindStringSubmatch(comment); m != nil {
		return append(binary.AppendUvarint(nil, parse(m[1], 10)), m[2]...), true
	}
	if m := dumpTimeRe.FindStringSubmatch(comment); m != nil {
		ns, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			t.Fatalf("the comment %q: %v", comment, err)
		}
		return binary.LittleEndian.AppendUint64(nil, uint64(ns)), true
	}
	if m := dumpModeRe.FindStringSubmatch(comment); m != nil {
		return binary.LittleEndian.AppendUint16(nil, uint16(parse(m[1], 8))), true
	}
	for _, re := range []*regexp.Regexp{dumpUintRe, dumpCountRe} {
		if m := re.FindStringSubmatch(comment); m != nil {
			return binary.AppendUvarint(nil, parse(m[1], 10)), true
		}
	}
	if f, ok := dumpFlags[comment]; ok {
		return []byte{f}, true
	}
	if !dumpHashRe.MatchString(comment) {
		t.Errorf("the dump comment %q is of no known form", comment)
	}
	return nil, false
}

// pageExampleNode is the node the comments of the page's dump describe.
func pageExampleNode() *treeNode {
	mtime := time.Date(2026, 11, 21, 18, 35, 7, 123456789, time.UTC)
	e := func(name string, typ FileType, mode uint32, uid, gid int, inode uint64) treeEntry {
		return treeEntry{Name: name, Type: typ, Mode: mode, UID: uid, GID: gid, ModTime: mtime, Inode: inode}
	}
	dir := e("dir", FileTypeDirectory, 0o755, 1000, 1000, 0)
	dir.TreeHash = nodeID(0xcc)
	dir.Xattrs = map[string][]byte{"user.tag": []byte("ok")}
	file := e("file", FileTypeRegular, 0o644, 1000, 1000, 4242)
	file.ChangeTime = time.Date(2026, 11, 21, 18, 35, 8, 0, time.UTC)
	file.Chunks = []chunkRef{{ID: nodeID(0xaa), Length: 1 << 20}, {ID: nodeID(0xbb), Length: 300, Offset: 1 << 20}}
	file.Size = 1_048_876
	link := e("link", FileTypeHardlink, 0o644, 1000, 1000, 4242)
	link.LinkDest = "file"
	null := e("null", FileTypeCharDevice, 0o666, 0, 0, 0)
	null.DevMajor, null.DevMinor = 1, 3
	sda := e("sda", FileTypeBlockDevice, 0o660, 0, 6, 0)
	sda.DevMajor = 8
	sym := e("sym", FileTypeSymlink, 0o777, 1000, 1000, 0)
	sym.LinkDest = "dir/x"
	pipe := e("pipe", FileTypeFifo, 0o600, 1000, 1000, 0)
	return &treeNode{Entries: []treeEntry{dir, file, link, null, pipe, sda, sym}}
}

// dumpBytes is the bytes of a dump, each line checked against its comment.
func dumpBytes(t *testing.T, lines []dumpLine) []byte {
	t.Helper()
	var stored []byte
	for _, l := range lines {
		stored = append(stored, l.b...)
		if want, ok := dumpCommentBytes(t, l.comment); ok && !bytes.Equal(l.b, want) {
			t.Errorf("the dump line %x says %q, which is %x", l.b, l.comment, want)
		}
	}
	return stored
}

// TestTreeNodePageRootNodeIsARootNode: the page's root node is the node its
// comments describe, the one encoding of it, and what a reader takes for the
// root of a snapshot whose manifest names it.
func TestTreeNodePageRootNodeIsARootNode(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(treeNodePage)
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	stored := dumpBytes(t, pageDump(t, page, "Root node"))
	want := treeEntry{
		Name: rootEntryName, Type: FileTypeDirectory, Mode: 0o750, UID: 472, GID: 472,
		ModTime: time.Date(2026, 11, 21, 18, 35, 7, 123456789, time.UTC), TreeHash: nodeID(0xdd),
	}
	if again := mustEncodeNode(t, &treeNode{Entries: []treeEntry{want}}); !bytes.Equal(again, stored) {
		t.Fatalf("the root node of the page is not the encoding of its comments:\n got %x\nwant %x", stored, again)
	}
	if say := fmt.Sprintf("The root node is %d bytes.", len(stored)); !strings.Contains(page, say) {
		t.Errorf("%s does not say %q", treeNodePage, say)
	}
	load := func(string) (*treeNode, error) { return decodeTreeNode(stored) }
	root, ok, err := snapshotRoot(load, &manifest{Root: nodeID(0x11)})
	if err != nil || !ok || !reflect.DeepEqual(root, want) {
		t.Errorf("snapshotRoot(the page's root node) = %+v, %v, %v", root, ok, err)
	}
}

// TestTreeNodePageExtraFieldIsKept: the page's entry with an extra field is
// the node its comments describe and encodes back to the bytes of the page.
func TestTreeNodePageExtraFieldIsKept(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(treeNodePage)
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	stored := dumpBytes(t, pageDump(t, page, "Extra field"))
	want := &treeNode{Entries: []treeEntry{{
		Name: "pipe", Type: FileTypeFifo, Mode: 0o600, UID: 1000, GID: 1000,
		ModTime: time.Date(2026, 11, 21, 18, 35, 7, 123456789, time.UTC),
		Extra:   map[string][]byte{"k1": {}, "k2": []byte("later")},
	}}}
	node, err := decodeTreeNode(stored)
	if err != nil {
		t.Fatalf("decodeTreeNode(the entry with an extra field): %v", err)
	}
	if !reflect.DeepEqual(node, want) {
		t.Errorf("the dump is not the node its comments describe:\n got %+v\nwant %+v", node, want)
	}
	if again := mustEncodeNode(t, node); !bytes.Equal(again, stored) {
		t.Errorf("the dump encodes to other bytes:\n got %x\nwant %x", again, stored)
	}
	if say := fmt.Sprintf("This node is %d bytes", len(stored)); !strings.Contains(page, say) {
		t.Errorf("%s does not say %q", treeNodePage, say)
	}
}

func TestTreeNodePageExampleRoundTrips(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(treeNodePage)
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	stored := dumpBytes(t, pageDump(t, page, "Worked example"))

	node, err := decodeTreeNode(stored)
	if err != nil {
		t.Fatalf("decodeTreeNode(the example): %v", err)
	}
	if want := pageExampleNode(); !reflect.DeepEqual(node, want) {
		t.Errorf("the example is not the node its comments describe:\n got %+v\nwant %+v", node, want)
	}
	again := mustEncodeNode(t, node)
	if !bytes.Equal(again, stored) {
		t.Fatalf("the example encodes to other bytes:\n got %x\nwant %x", again, stored)
	}
	if want := fmt.Sprintf("The node is %d bytes.", len(stored)); !strings.Contains(page, want) {
		t.Errorf("%s does not say %q", treeNodePage, want)
	}

	types := map[FileType]bool{}
	var ctime, xattrs bool
	for _, e := range node.Entries {
		types[e.Type] = true
		ctime = ctime || !e.ChangeTime.IsZero()
		xattrs = xattrs || len(e.Xattrs) > 0
	}
	for _, typ := range nodeTypes[1:] {
		if !types[typ] {
			t.Errorf("the example has no entry of type %s", typ)
		}
	}
	if !ctime || !xattrs {
		t.Errorf("the example has an entry with a ctime: %v, with xattrs: %v; want both", ctime, xattrs)
	}
}

// nodeRefusalRows names, per case of nodeRefusals, the row of the page's
// tables that states the rule it breaks.
var nodeRefusalRows = map[string]string{
	"unknown version":       "a version byte other than `0x01`",
	"version zero":          "a version byte other than `0x01`",
	"file type zero":        "a type byte of `0x00` or above `0x07`",
	"unknown file type":     "a type byte of `0x00` or above `0x07`",
	"unknown flag bit":      "a flag bit from bit 3 to bit 7",
	"unknown high flag bit": "a flag bit from bit 3 to bit 7",

	"non-minimal uvarint as count":              "a uvarint that isn't in its shortest form",
	"non-minimal uvarint as zero":               "a uvarint that isn't in its shortest form",
	"non-minimal uvarint in an entry":           "a uvarint that isn't in its shortest form",
	"uvarint above 64 bits":                     "a uvarint that doesn't fit 64 bits",
	"entries descending":                        "entries not in strictly ascending order, two of one name too",
	"entries of one name":                       "entries not in strictly ascending order, two of one name too",
	"xattrs descending":                         "xattrs of an entry not in strictly ascending order, two of one name too",
	"xattrs of one name":                        "xattrs of an entry not in strictly ascending order, two of one name too",
	"extra pairs descending":                    "extra pairs of an entry not in strictly ascending order, two of one key too",
	"extra pairs of one key":                    "extra pairs of an entry not in strictly ascending order, two of one key too",
	"empty name":                                "an empty name",
	"name with a slash":                         "a name that holds `/` or NUL",
	"name with a NUL":                           "a name that holds `/` or NUL",
	"name that is a dot":                        "the name `.` or `..`",
	"name that is two dots":                     "the name `.` or `..`",
	"symlink without a target":                  "a symlink or hardlink with an empty target",
	"hardlink without a target":                 "a symlink or hardlink with an empty target",
	"mode above 07777":                          "a mode above `07777`",
	"uid above 32 bits":                         "a uid or gid above `4294967295`",
	"gid above 32 bits":                         "a uid or gid above `4294967295`",
	"device major above 32 bits":                "a device major or minor above `4294967295`",
	"device minor above 32 bits":                "a device major or minor above `4294967295`",
	"zero-length chunk":                         "a chunk of length 0",
	"xattr flag with count zero":                "flag bit 1 with an xattr count of 0",
	"extra flag with count zero":                "flag bit 2 with an extra count of 0",
	"extra flag with nothing behind it":         "an empty input, or one that ends inside a field",
	"extra flag with nothing behind the xattrs": "an empty input, or one that ends inside a field",
	"extra count the input cannot hold":         "an xattr count or an extra count above the bytes after it divided by 2",
	"huge extra count":                          "an xattr count or an extra count above the bytes after it divided by 2",
	"extra value longer than the input":         "a name, target, xattr name, extra key or value longer than the rest of the input",
	"entry count the input cannot hold":         "an entry count above the bytes after it divided by 17",
	"huge entry count":                          "an entry count above the bytes after it divided by 17",
	"chunk count the input cannot hold":         "a chunk count above the bytes after it divided by 33",
	"huge chunk count":                          "a chunk count above the bytes after it divided by 33",
	"xattr count the input cannot hold":         "an xattr count or an extra count above the bytes after it divided by 2",
	"huge xattr count":                          "an xattr count or an extra count above the bytes after it divided by 2",
	"name longer than the input":                "a name, target, xattr name, extra key or value longer than the rest of the input",
	"link target longer than the input":         "a name, target, xattr name, extra key or value longer than the rest of the input",
	"trailing bytes":                            "bytes after the last entry",
	"trailing bytes after an empty node":        "bytes after the last entry",
	"empty input":                               "an empty input, or one that ends inside a field",
	"chunk length above an int64":               "chunk lengths of one file whose sum is above `9223372036854775807`",
	"chunk lengths above an int64 together":     "chunk lengths of one file whose sum is above `9223372036854775807`",
}

// TestTreeNodePageStatesEveryRefusal ties each refusal the decoder is tested
// for to a row of the page with the error it returns, so no rule lives only
// in the Go source.
func TestTreeNodePageStatesEveryRefusal(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(treeNodePage)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for line := range strings.Lines(string(b)) {
		cells := strings.Split(strings.TrimSpace(line), " | ")
		if len(cells) == 2 && strings.HasPrefix(cells[0], "| ") {
			rows[strings.TrimPrefix(cells[0], "| ")] = strings.TrimSuffix(cells[1], " |")
		}
	}
	cases := map[string]bool{}
	for _, tc := range nodeRefusals() {
		cases[tc.name] = true
		row, ok := nodeRefusalRows[tc.name]
		if !ok {
			t.Errorf("refusal %q has no row in nodeRefusalRows", tc.name)
			continue
		}
		want := "`ErrCorruptTree`"
		if errors.Is(tc.want, ErrUnsupportedFormat) {
			want = "`ErrUnsupportedFormat`"
		}
		switch got, ok := rows[row]; {
		case !ok:
			t.Errorf("refusal %q: %s has no row %q", tc.name, treeNodePage, row)
		case got != want:
			t.Errorf("refusal %q: the row %q gives %s, want %s", tc.name, row, got, want)
		}
	}
	stated := map[string]bool{}
	for name, row := range nodeRefusalRows {
		stated[row] = true
		if !cases[name] {
			t.Errorf("nodeRefusalRows names %q, which nodeRefusals has no case for", name)
		}
	}
	for row, err := range rows {
		if (err == "`ErrCorruptTree`" || err == "`ErrUnsupportedFormat`") && !stated[row] {
			t.Errorf("%s states the refusal %q, which no case of nodeRefusals tests", treeNodePage, row)
		}
	}
}

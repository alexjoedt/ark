package ark

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/alexjoedt/ark/internal/debugnode"
)

//nolint:gochecknoinits // the seam keeps the node dump out of the exported API
func init() {
	debugnode.Dump = func(fsys fs.FS, dir string) ([]byte, error) {
		s, ok := fsys.(*SnapshotFS)
		if !ok {
			err := fmt.Errorf("%T is not a snapshot: %w", fsys, fs.ErrInvalid)
			return nil, &fs.PathError{Op: "read node", Path: dir, Err: err}
		}
		return s.debugNode(dir)
	}
}

// debugNode is debugnode.Dump for s. For the root of a snapshot that stores
// its root directory the object also holds that entry, the one entry of the
// root node, as "root". Unlike the io/fs methods dir may hold bytes that are
// not UTF-8.
func (s *SnapshotFS) debugNode(dir string) ([]byte, error) {
	fail := func(err error) ([]byte, error) {
		return nil, &fs.PathError{Op: "read node", Path: dir, Err: err}
	}
	if err := s.rd.enter(); err != nil {
		return fail(err)
	}
	defer s.rd.leave()
	hash := s.root.TreeHash
	var root *debugEntry
	if normEntryPath(dir) == "" {
		if s.rooted {
			e := newDebugEntry(s.root)
			root = &e
		}
	} else {
		te, err := s.entryAt(dir)
		if err != nil {
			return fail(err)
		}
		if te.Type != FileTypeDirectory {
			return fail(fmt.Errorf("not a directory: %w", fs.ErrInvalid))
		}
		hash = te.TreeHash
	}
	node, err := s.node(hash)
	if err != nil {
		return fail(err)
	}
	entries := make([]debugEntry, 0, len(node.Entries))
	for _, te := range node.Entries {
		entries = append(entries, newDebugEntry(te))
	}
	return json.MarshalIndent(struct {
		Root    *debugEntry  `json:"root,omitempty"`
		Entries []debugEntry `json:"entries"`
	}{root, entries}, "", "  ")
}

type debugEntry struct {
	Name      string       `json:"name"`
	NameRaw   string       `json:"name_raw,omitempty"`
	Type      string       `json:"type"`
	Mode      string       `json:"mode"`
	UID       int          `json:"uid"`
	GID       int          `json:"gid"`
	MtimeNs   int64        `json:"mtime_ns"`
	Mtime     string       `json:"mtime"`
	CtimeNs   *int64       `json:"ctime_ns,omitempty"`
	Inode     uint64       `json:"inode,omitempty"`
	Chunks    []debugChunk `json:"chunks,omitempty"`
	Tree      string       `json:"tree,omitempty"`
	Target    string       `json:"target,omitempty"`
	TargetRaw string       `json:"target_raw,omitempty"`
	DevMajor  *uint32      `json:"dev_major,omitempty"`
	DevMinor  *uint32      `json:"dev_minor,omitempty"`
	Xattrs    []debugXattr `json:"xattrs,omitempty"`
	Extra     []debugExtra `json:"extra,omitempty"`
}

type debugChunk struct {
	ID     string `json:"id"`
	Length int64  `json:"length"`
}

type debugXattr struct {
	Name    string `json:"name"`
	NameRaw string `json:"name_raw,omitempty"`
	Value   string `json:"value"`
}

type debugExtra struct {
	Key    string `json:"key"`
	KeyRaw string `json:"key_raw,omitempty"`
	Value  string `json:"value"`
}

func newDebugEntry(te treeEntry) debugEntry {
	d := debugEntry{
		Name: te.Name, NameRaw: rawIfInvalid(te.Name), Type: string(te.Type),
		Mode: "0" + strconv.FormatUint(uint64(te.Mode), 8), UID: te.UID, GID: te.GID,
		MtimeNs: mtimeNano(te.ModTime), Mtime: te.ModTime.UTC().Format(time.RFC3339Nano), Inode: te.Inode,
		Tree: te.TreeHash, Target: te.LinkDest, TargetRaw: rawIfInvalid(te.LinkDest),
	}
	if !te.ChangeTime.IsZero() {
		ns := te.ChangeTime.UnixNano()
		d.CtimeNs = &ns
	}
	for _, c := range te.Chunks {
		d.Chunks = append(d.Chunks, debugChunk{ID: c.ID, Length: c.Length})
	}
	if te.Type == FileTypeCharDevice || te.Type == FileTypeBlockDevice {
		d.DevMajor, d.DevMinor = &te.DevMajor, &te.DevMinor
	}
	for _, n := range slices.Sorted(maps.Keys(te.Xattrs)) {
		d.Xattrs = append(d.Xattrs, debugXattr{
			Name: n, NameRaw: rawIfInvalid(n), Value: base64.StdEncoding.EncodeToString(te.Xattrs[n]),
		})
	}
	for _, k := range slices.Sorted(maps.Keys(te.Extra)) {
		d.Extra = append(d.Extra, debugExtra{
			Key: k, KeyRaw: rawIfInvalid(k), Value: base64.StdEncoding.EncodeToString(te.Extra[k]),
		})
	}
	return d
}

func rawIfInvalid(s string) string {
	if utf8.ValidString(s) {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte(s))
}

package ark

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// manifestVersion is the only supported manifest format.
const manifestVersion = 1

// manifest describes a CDC snapshot stored on disk.
// Only v1 manifests are written; all other versions are rejected.
type manifest struct {
	Version    uint32            `json:"version"`
	ID         SnapshotID        `json:"id"`
	ParentID   SnapshotID        `json:"parent_id,omitempty"`
	CreatedAt  time.Time         `json:"created_at"`
	SourceName string            `json:"source_name"`
	SourceType SourceType        `json:"source_type"`
	Labels     map[string]string `json:"labels,omitempty"`
	Excludes   []string          `json:"excludes,omitempty"`
	Tags       []string          `json:"tags,omitempty"`
	Host       string            `json:"host"`
	Comment    string            `json:"comment,omitempty"`
	// Exactly one of Root and RootTree is set: Root names the root node of a
	// snapshot that stores its root directory's metadata, RootTree the node
	// of the top-level entries of one that does not.
	Root     string        `json:"root,omitempty"`
	RootTree string        `json:"root_tree,omitempty"`
	Stats    manifestStats `json:"stats"`
	// Writer names the build that stored the manifest. saveManifest sets it;
	// a reader gives it no meaning, and a manifest without it is legal.
	Writer string `json:"writer,omitempty"`
}

// writer is what this build stores as a manifest's writer: "ark" and the
// version of this module as the binary's build info has it, "(devel)" for a
// build that has none or runs the module from a directory.
var writer = "ark " + moduleVersion()

func moduleVersion() string {
	const path, devel = "github.com/alexjoedt/ark", "(devel)"
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return devel
	}
	for _, m := range append([]*debug.Module{&bi.Main}, bi.Deps...) {
		if m.Path == path && m.Replace == nil && m.Version != "" {
			return m.Version
		}
	}
	return devel
}

// storedPrefix starts a stored string that holds the hex of its bytes.
const storedPrefix = "hex:"

// StoredString returns s as a manifest or a lock stores it, which is also the
// form to print as JSON: s itself, or "hex:" and the lowercase hex of its
// bytes when s is not valid UTF-8 or begins with "hex:". JSON holds no other
// bytes, and so two strings never share a stored form. It applies to a
// snapshot's source name, source type, host, tags, comment, label values and
// excludes, and to a lock's host and user name. [ParseStoredString] is the
// inverse; the pair fits paths and names of any bytes in JSON.
func StoredString(s string) string {
	if utf8.ValidString(s) && !strings.HasPrefix(s, storedPrefix) {
		return s
	}
	return storedPrefix + hex.EncodeToString([]byte(s))
}

// ParseStoredString returns the string that s is the stored form of, the
// inverse of [StoredString]. It is strict: a "hex:" string that StoredString
// does not write, with odd or upper case hex or the hex of bytes that need no
// escaping, fails with an error. A string without the prefix is returned as
// it is.
func ParseStoredString(s string) (string, error) {
	return loadedString(s)
}

// loadedString returns the string that s is the stored form of. It refuses a
// "hex:" string that [StoredString] does not write: odd or upper case hex, or
// the hex of bytes that are stored as they are. The caller names the object
// and the class: loadManifest ErrUnsupportedFormat, the archive import damage.
func loadedString(s string) (string, error) {
	digits, ok := strings.CutPrefix(s, storedPrefix)
	if !ok {
		return s, nil
	}
	raw, err := hex.DecodeString(digits)
	if err != nil || StoredString(string(raw)) != s {
		return "", fmt.Errorf("the string %q is not the lowercase hex of bytes that need it", s)
	}
	return string(raw), nil
}

// withStrings returns a copy of m with conv applied to every string the
// stored form covers. Its error names the key of the first one conv refuses,
// a label by its own key, the first in key order.
// Strings in memory are the caller's bytes: saveManifest and the archive
// metadata of an export pass [StoredString], the readers loadedString.
func (m *manifest) withStrings(conv func(string) (string, error)) (*manifest, error) {
	c := *m
	c.Tags, c.Excludes, c.Labels = slices.Clone(m.Tags), slices.Clone(m.Excludes), maps.Clone(m.Labels)
	var refused error
	do := func(key string, s *string) {
		v, err := conv(*s)
		if err != nil && refused == nil {
			refused = fmt.Errorf("%s: %w", key, err)
		}
		*s = v
	}
	do("source_name", &c.SourceName)
	do("source_type", (*string)(&c.SourceType))
	do("host", &c.Host)
	do("comment", &c.Comment)
	for i := range c.Tags {
		do("tags", &c.Tags[i])
	}
	for i := range c.Excludes {
		do("excludes", &c.Excludes[i])
	}
	for _, k := range slices.Sorted(maps.Keys(c.Labels)) {
		v := c.Labels[k]
		do(fmt.Sprintf("labels[%q]", k), &v)
		c.Labels[k] = v
	}
	return &c, refused
}

// stored returns m as it is marshalled.
func (m *manifest) stored() *manifest {
	c, _ := m.withStrings(func(s string) (string, error) { return StoredString(s), nil })
	return c
}

// fileEntry is the internal representation of a file inside a snapshot.
// FileInfo is embedded so that CAS lookups can pass fe.FileInfo directly
// to sinks without a field-by-field copy. It is never stored: a tree node
// holds a treeEntry.
type fileEntry struct {
	FileInfo
	Chunks []chunkRef
	// Extra is the extra field of the entry to store. No build of version 1
	// fills it in but as internal/laterbuild asks and as a backup takes it
	// with the chunks of an unchanged regular file from the parent, whose
	// entry walkTree returns with it; no other entry read from a tree
	// carries it.
	Extra map[string][]byte
}

// manifestStats is what a manifest stores of SnapshotStats: the counters and
// the duration. The two ratios follow from the counters, so they are not
// stored and are computed on load. Every number is 0 to 2^63-1 on every
// build: validate refuses a negative one for the writer and for the reader.
type manifestStats struct {
	FileCount        int64  `json:"total_files"`
	DirCount         int64  `json:"total_dirs"`
	Skipped          int64  `json:"skipped"`
	FilesUnchanged   int64  `json:"files_unchanged,omitempty"`
	Warnings         int64  `json:"warnings,omitempty"`
	TotalSize        int64  `json:"total_size"`
	StoredSize       int64  `json:"stored_size"`
	NewChunksRawSize int64  `json:"new_chunks_raw_size"`
	ChunksTotal      int64  `json:"chunks_total"`
	ChunksNew        int64  `json:"chunks_new"`
	ChunksReused     int64  `json:"chunks_reused"`
	Duration         string `json:"duration"`
}

// validate refuses a number below 0, which no manifest may hold.
func (s manifestStats) validate() error {
	for _, n := range []int64{
		s.FileCount, s.DirCount, s.Skipped, s.FilesUnchanged, s.Warnings, s.TotalSize, s.StoredSize,
		s.NewChunksRawSize, s.ChunksTotal, s.ChunksNew, s.ChunksReused,
	} {
		if n < 0 {
			return fmt.Errorf("the stats hold the number %d, below 0", n)
		}
	}
	return nil
}

// storedStats returns s as a manifest stores it.
func storedStats(s SnapshotStats) manifestStats {
	return manifestStats{
		FileCount:        s.FileCount,
		DirCount:         s.DirCount,
		Skipped:          s.Skipped,
		FilesUnchanged:   s.FilesUnchanged,
		Warnings:         s.Warnings,
		TotalSize:        s.TotalSize,
		StoredSize:       s.StoredSize,
		NewChunksRawSize: s.NewChunksRawSize,
		ChunksTotal:      s.ChunksTotal,
		ChunksNew:        s.ChunksNew,
		ChunksReused:     s.ChunksReused,
		Duration:         s.Duration.String(),
	}
}

// snapshotStats returns the public form of s with the ratios computed. An
// unparsable duration leaves the field zero rather than failing the manifest.
func (s manifestStats) snapshotStats() SnapshotStats {
	d, err := time.ParseDuration(s.Duration)
	if err != nil {
		d = 0
	}
	stats := SnapshotStats{
		FileCount:        s.FileCount,
		DirCount:         s.DirCount,
		Skipped:          s.Skipped,
		FilesUnchanged:   s.FilesUnchanged,
		Warnings:         s.Warnings,
		TotalSize:        s.TotalSize,
		StoredSize:       s.StoredSize,
		NewChunksRawSize: s.NewChunksRawSize,
		ChunksTotal:      s.ChunksTotal,
		ChunksNew:        s.ChunksNew,
		ChunksReused:     s.ChunksReused,
		Duration:         d,
	}
	stats.computeRatios()
	return stats
}

// statsJSON is the JSON shape of the public SnapshotStats: the field order is
// fixed and the duration is a string, so the shape lives here rather than in
// struct tags on the public type. A manifest stores manifestStats instead.
type statsJSON struct {
	FileCount          int64   `json:"total_files"`
	DirCount           int64   `json:"total_dirs"`
	Skipped            int64   `json:"skipped"`
	FilesUnchanged     int64   `json:"files_unchanged,omitempty"`
	Warnings           int64   `json:"warnings,omitempty"`
	TotalSize          int64   `json:"total_size"`
	StoredSize         int64   `json:"stored_size"`
	NewChunksRawSize   int64   `json:"new_chunks_raw_size"`
	ChunksTotal        int64   `json:"chunks_total"`
	ChunksNew          int64   `json:"chunks_new"`
	ChunksReused       int64   `json:"chunks_reused"`
	DeduplicationRatio float64 `json:"deduplication_ratio"`
	CompressionRatio   float64 `json:"compression_ratio"`
	Duration           string  `json:"duration"`
}

// MarshalJSON writes the counters, the two ratios and Duration as the string
// field "duration".
func (s SnapshotStats) MarshalJSON() ([]byte, error) {
	data, err := json.Marshal(statsJSON{
		FileCount:          s.FileCount,
		DirCount:           s.DirCount,
		Skipped:            s.Skipped,
		FilesUnchanged:     s.FilesUnchanged,
		Warnings:           s.Warnings,
		TotalSize:          s.TotalSize,
		StoredSize:         s.StoredSize,
		NewChunksRawSize:   s.NewChunksRawSize,
		ChunksTotal:        s.ChunksTotal,
		ChunksNew:          s.ChunksNew,
		ChunksReused:       s.ChunksReused,
		DeduplicationRatio: s.DeduplicationRatio,
		CompressionRatio:   s.CompressionRatio,
		Duration:           s.Duration.String(),
	})
	if err != nil {
		return nil, fmt.Errorf("ark: failed to marshal stats: %w", err)
	}
	return data, nil
}

// UnmarshalJSON reads what MarshalJSON writes. An unparsable duration leaves
// the field zero. A key the shape does not have is ErrUnsupportedFormat, a
// counter below 0 is an error as in a manifest.
func (s *SnapshotStats) UnmarshalJSON(data []byte) error {
	var raw statsJSON
	if err := decodeStrict("stats", data, &raw); err != nil {
		if errors.Is(err, ErrUnsupportedFormat) {
			return err
		}
		return fmt.Errorf("ark: failed to parse stats: %w", err)
	}
	d, err := time.ParseDuration(raw.Duration)
	if err != nil {
		d = 0
	}
	stats := SnapshotStats{
		FileCount:          raw.FileCount,
		DirCount:           raw.DirCount,
		Skipped:            raw.Skipped,
		FilesUnchanged:     raw.FilesUnchanged,
		Warnings:           raw.Warnings,
		TotalSize:          raw.TotalSize,
		StoredSize:         raw.StoredSize,
		NewChunksRawSize:   raw.NewChunksRawSize,
		ChunksTotal:        raw.ChunksTotal,
		ChunksNew:          raw.ChunksNew,
		ChunksReused:       raw.ChunksReused,
		DeduplicationRatio: raw.DeduplicationRatio,
		CompressionRatio:   raw.CompressionRatio,
		Duration:           d,
	}
	if err := storedStats(stats).validate(); err != nil {
		return fmt.Errorf("ark: failed to parse stats: %w", err)
	}
	*s = stats
	return nil
}

// chunkRef references a content-addressable chunk in the CAS.
type chunkRef struct {
	ID     string
	Length int64
	Offset int64 // derived at load, never stored
}

// checkFits refuses m, a manifest whose parent, time, root and stats are not
// known yet, when it would not fit its maximum with each of them at its
// widest; a parent it names is measured as it is, and so is the root key it
// names, as an imported one does; with none, root_tree, the longer key. A
// backup asks before it reads a file; saveManifest checks the manifest it
// stores.
func (m *manifest) checkFits() error {
	w := *m
	if w.ParentID == "" {
		w.ParentID = SnapshotID(strings.Repeat("0", 32))
	}
	w.CreatedAt = time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC)
	if w.Root != "" {
		w.Root = strings.Repeat("0", 64)
	} else {
		w.RootTree = strings.Repeat("0", 64)
	}
	w.Writer = writer
	n := int64(math.MaxInt64)
	w.Stats = manifestStats{n, n, n, n, n, n, n, n, n, n, n, time.Duration(math.MinInt64).String()}
	data, err := json.Marshal(w.stored())
	if err != nil {
		return fmt.Errorf("manifest: failed to marshal: %w", err)
	}
	return checkFits(Handle{Type: SnapshotFile, Name: string(m.ID)}, len(data))
}

// saveManifest seals m and writes it under SnapshotFile between two
// durability barriers: the first makes every chunk and tree the manifest
// references durable before anything can point at them, the second makes the
// manifest itself durable before the caller reports the snapshot.
func (r *Repository) saveManifest(ctx context.Context, m *manifest) error {
	m.CreatedAt = m.CreatedAt.UTC()
	m.Writer = writer
	if err := m.Stats.validate(); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	data, err := json.Marshal(m.stored())
	if err != nil {
		return fmt.Errorf("manifest: failed to marshal: %w", err)
	}
	if err := r.backend.Sync(ctx); err != nil {
		return fmt.Errorf("manifest: failed to sync objects: %w", err)
	}
	if err := checkLock(ctx); err != nil {
		return err
	}
	if err := r.putSealed(ctx, Handle{Type: SnapshotFile, Name: string(m.ID)}, data); err != nil {
		return err
	}
	// The check before the Put cannot stop a request in flight: a manifest
	// that landed past the timeout may reference packs a prune removed since.
	if err := checkLock(ctx); err != nil {
		return fmt.Errorf("manifest: %s stored as the lock expired, a check shows whether it restores: %w", m.ID, err)
	}
	if err := r.backend.Sync(ctx); err != nil {
		return fmt.Errorf("manifest: failed to sync %s: %w", m.ID, err)
	}
	return nil
}

// otherManifestVersion returns the version the JSON object data states, "0"
// for none, when it is not this build's. other is false for this build's
// version and for data whose version does not read.
func otherManifestVersion(data []byte) (v string, other bool) {
	var stated struct {
		Version json.RawMessage `json:"version"`
	}
	if json.NewDecoder(bytes.NewReader(data)).Decode(&stated) != nil ||
		string(stated.Version) == strconv.Itoa(manifestVersion) {
		return "", false
	}
	return cmp.Or(string(stated.Version), "0"), true
}

// errManifestUndecodable marks, beside ErrUnsupportedFormat, a manifest whose
// tag verifies and whose JSON does not decode, unless it states a version
// other than this build's or has a key this build does not know. With one
// stored larger than its maximum, it is the unsupported manifest a Forget by
// id removes unread.
var errManifestUndecodable = errors.New("manifest does not decode")

// loadManifest reads and opens a manifest. One that was changed or moved
// from another snapshot id fails with ErrCorruptManifest, one with a format
// byte, a JSON key or a version this build does not know with
// ErrUnsupportedFormat. So does one that opens under a name that is not a
// snapshot ID of this format, that names both or neither of root and
// root_tree, or whose JSON does not decode: no build of it wrote that object,
// and no damage authenticates. One that is not stored fails with
// ErrSnapshotNotFound.
func (r *Repository) loadManifest(ctx context.Context, id SnapshotID) (*manifest, error) {
	data, err := r.getSealed(ctx, Handle{Type: SnapshotFile, Name: string(id)})
	if errors.Is(err, errSealBroken) {
		return nil, fmt.Errorf("%w: snapshot %s: %w", ErrCorruptManifest, id, err)
	}
	// No build stores a manifest that large. One stored past the maximum is
	// judged before its tag is read, so anyone with storage access can put it
	// there; one that decompresses past it is judged after the tag, so only a
	// holder of the key can. A Forget by id removes either unread.
	if errors.Is(err, errTooLarge) {
		return nil, fmt.Errorf("snapshot %s: %w; a forget of this id removes it unread", id, err)
	}
	if errors.Is(err, ErrObjectNotFound) {
		return nil, fmt.Errorf("%w: %s", ErrSnapshotNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	// Judged after the tag, like an unknown format byte: only a holder of the
	// key can have stored it there.
	if !isHexSnapshotID(string(id)) {
		return nil, fmt.Errorf("snapshot %s: %w: the name is not 32 lowercase hex characters", id, ErrUnsupportedFormat)
	}
	// The version is read on its own and judged first: what another version
	// stores under a key, in a value or after the JSON value is unknown here.
	// So only a manifest that states this build's version can be one that
	// does not decode, which a Forget by id deletes unread. One that states
	// none has version 0.
	if v, other := otherManifestVersion(data); other {
		return nil, fmt.Errorf("snapshot %s: %w: manifest has version %s, this build reads version %d",
			id, ErrUnsupportedFormat, v, manifestVersion)
	}
	var m manifest
	if err := decodeStrict("manifest", data, &m); err != nil {
		if errors.Is(err, ErrUnsupportedFormat) {
			return nil, fmt.Errorf("snapshot %s: %w", id, err)
		}
		return nil, undecodableManifest(id, err)
	}
	// A number outside its range fails like one that does not decode, and so
	// does a string in a hex form no writer stores.
	if err := m.Stats.validate(); err != nil {
		return nil, undecodableManifest(id, err)
	}
	loaded, err := m.withStrings(loadedString)
	if err != nil {
		return nil, undecodableManifest(id, err)
	}
	m = *loaded
	if (m.Root == "") == (m.RootTree == "") {
		return nil, fmt.Errorf("snapshot %s: %w: the manifest has both or neither of root and root_tree",
			id, ErrUnsupportedFormat)
	}
	// The name is the ID, bound by the tag; the id key is not compared with it.
	m.ID = id
	m.CreatedAt = m.CreatedAt.UTC()
	return &m, nil
}

// undecodableManifest is the error of a manifest of this build's version,
// with no key it does not know, that does not decode. It names the way out
// without a Go method, since the command line prints it.
func undecodableManifest(id SnapshotID, err error) error {
	return fmt.Errorf("snapshot %s: %w: %w: %w; a forget of this id removes it unread",
		id, ErrUnsupportedFormat, errManifestUndecodable, err)
}

// readManifests returns all manifests, newest first. A manifest that does not
// load is an error, except one past its maximum when passOver is set: a
// listing must not hide a snapshot, and prune must not treat one it cannot
// read as absent and sweep its objects. One that is gone by the time it is
// read was deleted after the listing and is left out.
//
// With passOver, one past its maximum, stored or decompressed, is left out
// and logged with the forget that removes it: a listing and a policy forget
// leave it alone, while prune, which sweeps what no manifest names, still
// fails on it. A backup goes on without a parent and warns, as beside any
// refused manifest. A manifest named in strict is never passed over.
func (r *Repository) readManifests(ctx context.Context, passOver bool, strict ...SnapshotID) ([]*manifest, error) {
	var manifests []*manifest
	err := r.backend.List(ctx, SnapshotFile, func(info BlobInfo) error {
		m, err := r.loadManifest(ctx, SnapshotID(info.Name))
		if errors.Is(err, ErrSnapshotNotFound) {
			return nil
		}
		if passOver && errors.Is(err, errTooLarge) && !slices.Contains(strict, SnapshotID(info.Name)) {
			r.logger.WarnContext(ctx, "passing over a manifest past its maximum, forget it by id to remove it",
				"snapshot", info.Name, "error", err)
			return nil
		}
		if err != nil {
			return err // names the snapshot
		}
		manifests = append(manifests, m)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("manifest: failed to list snapshots: %w", err)
	}
	// Snapshot IDs are random, so only CreatedAt orders them.
	slices.SortFunc(manifests, func(a, b *manifest) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), strings.Compare(string(b.ID), string(a.ID)))
	})
	return manifests, nil
}

// manifestToSnapshot converts an internal manifest to the public Snapshot type.
func manifestToSnapshot(m *manifest) *Snapshot {
	return &Snapshot{
		ID:         m.ID,
		SourceName: m.SourceName,
		SourceType: m.SourceType,
		Labels:     maps.Clone(m.Labels),
		Excludes:   append([]string(nil), m.Excludes...),
		Host:       m.Host,
		Tags:       append([]string(nil), m.Tags...),
		Comment:    m.Comment,
		CreatedAt:  m.CreatedAt,
		ParentID:   m.ParentID,
		Stats:      m.Stats.snapshotStats(),
		Writer:     m.Writer,
	}
}

// walkSnapshot streams the entries of a snapshot to fn, parents before
// children and hardlinks after their targets, without materialising the list.
// The root directory's own entry comes first, under rootPath, when the
// snapshot stores one and the walk is not filtered: a walk of some paths
// leaves the directory above them to its owner.
//
// filter prunes the walk before anything is read. Hardlink entries are held
// back until the end because tree order is by name, so a link can precede its
// target and both a Sink and tar need the target first; only their metadata
// waits, never file content.
//
// A hardlink whose target a restore cannot resolve ends the walk with an
// error naming it. With a non-nil badLink the walk reports that error there
// instead, leaves the link out and goes on, so one pass finds every such link.
// A target that fails to load is no such link and ends the walk either way.
func walkSnapshot(
	ctx context.Context,
	trees *objectStore,
	m *manifest,
	filter pathFilter,
	badLink func(error),
	fn func(fileEntry) error,
) error {
	cache := newNodeCache(treeNodeCacheEntries)
	load := func(hash string) (*treeNode, error) {
		return cache.load(hash, func() (*treeNode, error) { return loadTreeNode(ctx, trees, hash) })
	}
	root, stored, err := snapshotRoot(load, m)
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	if stored && filter.all() {
		if err := fn(fileEntry{FileInfo: root.fileInfo(rootPath)}); err != nil {
			return err
		}
	}
	var links []fileEntry
	err = walkTreeWithPrefix(load, root.TreeHash, "", filter, func(e fileEntry) error {
		if e.Type == FileTypeHardlink {
			links = append(links, e)
			return nil
		}
		return fn(e)
	})
	if err != nil {
		return fmt.Errorf("manifest: tree walk failed: %w", err)
	}

	for _, e := range links {
		// A path filter can keep a link and drop its target. The link then
		// arrives as a regular file with the target's content.
		var err error
		if !filter.keep(e.LinkDest) {
			var target treeEntry
			if target, err = linkTarget(load, root.TreeHash, e.LinkDest); err == nil {
				e.Type = FileTypeRegular
				e.LinkDest = ""
				e.Size = target.Size
				e.Chunks = target.Chunks
			}
		} else {
			e.Size, err = linkSize(load, root.TreeHash, e.LinkDest)
		}
		if err != nil {
			err = fmt.Errorf("manifest: hardlink %s: %w", e.Path, err)
			if badLink == nil || !errors.Is(err, ErrCorruptTree) {
				return err
			}
			badLink(err)
			continue
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

// latestSnapshotID returns the id of the newest snapshot of series, or an
// empty string when the repository holds none. Another host's snapshot of the
// same name, or one of another source type, is never the parent: its files
// may match by path, size and mtime and still differ.
//
// The manifests are the only record of what a source last backed up; there is
// no pointer object that can drift from them.
func (r *Repository) latestSnapshotID(ctx context.Context, series seriesKey) (SnapshotID, error) {
	manifests, err := r.readManifests(ctx, false)
	if err != nil {
		return "", err
	}
	for _, m := range manifests {
		if manifestToSnapshot(m).series() == series {
			return m.ID, nil
		}
	}
	return "", nil
}

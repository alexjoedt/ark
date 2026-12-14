package ark

import (
	"fmt"
	"maps"
	"time"
)

// SnapshotID names a snapshot. A full ID is 32 lowercase hex characters. A
// method or option that takes one also accepts a unique prefix of it, in
// upper or lower case, and fails with ErrSnapshotNotFound or ErrAmbiguousID when it
// names no snapshot or more than one. Chunk names and lock names are plain strings.
type SnapshotID string

// Snapshot describes a completed backup, as returned by the public API.
type Snapshot struct {
	ID         SnapshotID
	SourceName string
	SourceType SourceType
	Labels     map[string]string // the source's labels and those of WithLabels
	Excludes   []string          // patterns the source excluded, see SourceMeta.Excludes
	Host       string
	Tags       []string
	Comment    string
	CreatedAt  time.Time
	ParentID   SnapshotID
	Stats      SnapshotStats
	// Writer names the build that stored the snapshot, "ark v1.1.0" for
	// one. Every Backup and Import sets it to the build that runs; it is
	// empty for a snapshot whose writer recorded none.
	Writer string

	// Warnings lists the entries the backup dropped or stored as read because
	// they changed while it ran, and those it dropped because the source
	// could not read them, one error per entry in walk order, naming its
	// path and wrapping ErrEntryChanged or ErrEntryUnreadable. The backup
	// also logs each one
	// when it sees it. A backup that found no parent because a manifest
	// refused or could not be read, or used none because the parent belongs
	// to another source or its tree did not load, adds one first, wrapping
	// that error.
	// Only the snapshot Backup returns carries it;
	// the repository stores the count in Stats.Warnings, so Snapshots returns
	// it nil.
	Warnings []error
}

// seriesKey identifies a series: the snapshots of one source type and source
// name written from one host. Parent selection and the forget keep policy
// group by it. The three fields are compared verbatim as the manifest stores
// them, so an empty host is a series of its own.
type seriesKey struct {
	sourceType SourceType
	sourceName string
	host       string
}

func (s *Snapshot) series() seriesKey { return seriesKey{s.SourceType, s.SourceName, s.Host} }

// SnapshotStats holds deduplication and compression statistics for a snapshot.
// Skipped counts entries the source yielded that the v1 format does not model,
// such as sockets. FilesUnchanged counts the regular files a backup took from
// the parent snapshot without reading them. Warnings counts the entries the
// backup dropped or stored as read because they changed while it ran
// (ErrEntryChanged) and those it dropped because the source could not read
// them (ErrEntryUnreadable), plus one when it found no parent because a manifest
// refused or could not be read, or used none because the parent belongs to
// another source or its tree did not load; a dropped entry counts nowhere else.
//
// FileCount counts regular files and hardlink entries. TotalSize sums the
// bytes of the regular files, so the content of a hardlinked file counts once.
// NewChunksRawSize is the raw size of the distinct data chunks the backup
// wrote, each counted once however often the snapshot references it, and
// StoredSize is what they take in packs after compression and encryption.
// Neither includes the snapshot's tree objects.
//
// Every counter is an int64, as a manifest stores it.
type SnapshotStats struct { //nolint:recvcheck // value MarshalJSON, pointer UnmarshalJSON: exported API
	FileCount          int64         `json:"total_files"`
	DirCount           int64         `json:"total_dirs"`
	Skipped            int64         `json:"skipped"`
	FilesUnchanged     int64         `json:"files_unchanged,omitempty"`
	Warnings           int64         `json:"warnings,omitempty"`
	TotalSize          int64         `json:"total_size"`
	StoredSize         int64         `json:"stored_size"`
	NewChunksRawSize   int64         `json:"new_chunks_raw_size"`
	ChunksTotal        int64         `json:"chunks_total"`
	ChunksNew          int64         `json:"chunks_new"`
	ChunksReused       int64         `json:"chunks_reused"`
	DeduplicationRatio float64       `json:"deduplication_ratio"`
	CompressionRatio   float64       `json:"compression_ratio"`
	Duration           time.Duration `json:"-"`
}

// computeRatios derives the two ratios from the counters, once they are final.
func (s *SnapshotStats) computeRatios() {
	if s.TotalSize > 0 {
		s.DeduplicationRatio = 1.0 - float64(s.NewChunksRawSize)/float64(s.TotalSize)
	}
	if s.NewChunksRawSize > 0 {
		s.CompressionRatio = 1.0 - float64(s.StoredSize)/float64(s.NewChunksRawSize)
	}
}

// SnapshotFilter narrows which snapshots are returned by Snapshots or Forget.
// Zero value means no filtering — all snapshots are included.
type SnapshotFilter struct {
	// IDs selects exactly these snapshots. Snapshots resolves prefixes to
	// full ids before matching, so Match itself compares them verbatim.
	IDs []SnapshotID

	// Source filters by source name (volume name, path, etc.); empty = all.
	Source string

	// Type filters by source type, e.g. SourceTypeFile; empty = all.
	Type SourceType

	// Tags filters to snapshots carrying ALL the given tags; empty = all.
	Tags []string

	// Host filters by host; empty = all.
	Host string

	// Labels filters to snapshots carrying every given label with exactly
	// the given value; empty = all. A pair with an empty value needs the key
	// with an empty value, not just the key.
	Labels map[string]string

	// Before includes only snapshots created before this time (exclusive).
	Before time.Time

	// After includes only snapshots created at or after this time
	// (inclusive). A caller that polls with the last seen CreatedAt as a
	// cursor gets that snapshot again and skips it by ID.
	After time.Time
}

// backupOptions collects the BackupOption values of one Backup call. It is
// unexported so the With* functions stay the only way to build it.
type backupOptions struct {
	comment  string
	tags     []string
	labels   map[string]string
	host     string
	parent   SnapshotID
	time     time.Time
	timeSet  bool
	progress ProgressFunc
	scan     bool
	dryRun   bool
}

// checkTime refuses a WithTime that is the zero time, lies in the future or
// has a year before 0: RFC 3339 writes years 0 to 9999, and a later year is
// in the future already.
func (o *backupOptions) checkTime() error {
	switch {
	case !o.timeSet:
		return nil
	case o.time.IsZero():
		return fmt.Errorf("%w: the zero time", ErrInvalidTime)
	case o.time.After(time.Now()):
		return fmt.Errorf("%w: %s is in the future", ErrInvalidTime, o.time.Format(time.RFC3339))
	case o.time.UTC().Year() < 0:
		return fmt.Errorf("%w: the year %d is before 0", ErrInvalidTime, o.time.UTC().Year())
	}
	return nil
}

// BackupOption is a functional option for Backup.
type BackupOption func(*backupOptions)

// WithComment attaches a human-readable description to the snapshot.
func WithComment(s string) BackupOption {
	return func(o *backupOptions) { o.comment = s }
}

// WithTags attaches one or more tags to the snapshot. A second call replaces
// the list of the first; [WithLabels] adds up instead.
func WithTags(tags ...string) BackupOption {
	return func(o *backupOptions) { o.tags = tags }
}

// WithLabels adds labels to the snapshot, beside those the source records.
// Several calls add up; for a key set twice the later value wins. Backup
// checks them with [ValidateLabels] and refuses a key the source sets as
// well, both before it writes anything.
func WithLabels(labels map[string]string) BackupOption {
	return func(o *backupOptions) {
		if o.labels == nil {
			o.labels = make(map[string]string, len(labels))
		}
		maps.Copy(o.labels, labels)
	}
}

// WithHost sets the host recorded in the snapshot; the default is empty, the
// library never reads the machine's hostname. The host is part of the series
// key with the source type and source name: snapshots of one source from two
// hosts are two series, each with its own parent chain and its own keep
// policy in [Repository.Forget].
func WithHost(h string) BackupOption {
	return func(o *backupOptions) { o.host = h }
}

// WithTime sets the time recorded as the snapshot's CreatedAt, stored in UTC,
// in place of the time the backup starts: for a backup of data as it was at
// an earlier time, and for tests of a keep policy. Backup refuses the zero
// time, a time in the future and a year outside 0 to 9999 with [ErrInvalidTime]
// before it writes anything.
//
// The time does not change which snapshot is the parent, still the newest of
// the series by CreatedAt, so a backup dated before its parent is allowed.
// Files changed since the recorded time are read again by the next backup
// that takes this snapshot as its parent, which is why a future time, which
// would let that backup pass over a file changed during this one, is refused.
func WithTime(t time.Time) BackupOption {
	return func(o *backupOptions) { o.time, o.timeSet = t, true }
}

// WithParent names the parent snapshot explicitly, as a full ID or a unique
// prefix. Without it the parent is the newest snapshot of the same series:
// source type, source name and host ([WithHost], empty by default). A parent
// of another source type or name is not recorded: every file is read and the
// backup counts one warning that names the parent.
func WithParent(snapshotID SnapshotID) BackupOption {
	return func(o *backupOptions) { o.parent = snapshotID }
}

// WithBackupProgress sets the observer for this backup, overriding the
// repository default of WithProgress; nil keeps the default. Events of one
// call never interleave with another operation's. fn must not block.
func WithBackupProgress(fn ProgressFunc) BackupOption {
	return func(o *backupOptions) { o.progress = fn }
}

// WithBackupScan counts the files and bytes of the source in a second walk
// beside the store, so progress events carry FilesTotal and BytesTotal: the
// running count goes in FilesDone and BytesDone of PhaseScan events while the
// scan runs, the final count in the totals of the last PhaseScan event and of
// every PhaseStore event after it. It applies to a RewalkSource and does
// nothing for any other source or when the backup has no progress handler,
// per call or on the repository. The count follows the source's excludes and
// includes unchanged files, as do the FilesDone and BytesDone of PhaseStore
// events. A scan that fails is dropped, one still running when the files are
// stored is cancelled; neither changes the backup, so totals are best effort.
func WithBackupScan() BackupOption {
	return func(o *backupOptions) { o.scan = true }
}

// WithBackupDryRun runs the backup and stores nothing but its lock, as
// restic's backup --dry-run does. It reads, chunks, compresses and seals the
// source against the parent and the index as a backup does and returns the
// Snapshot that backup would store, with an empty ID: its Stats say what the
// backup would add, ChunksNew, NewChunksRawSize and StoredSize. It takes the
// shared lock with read access, as the dry runs of Forget and Prune do, so it
// runs beside backups and on a repository this build may not write to.
func WithBackupDryRun() BackupOption {
	return func(o *backupOptions) { o.dryRun = true }
}

// restoreOptions collects the RestoreOption values of one Restore call.
type restoreOptions struct {
	progress   ProgressFunc
	paths      []string
	cacheLimit int64
	cacheSet   bool
}

// RestoreOption is a functional option for Restore.
type RestoreOption func(*restoreOptions)

// WithRestoreProgress sets the observer for this restore, overriding the
// repository default of WithProgress; nil keeps the default. Events of one
// call never interleave with another operation's. fn must not block.
func WithRestoreProgress(fn ProgressFunc) RestoreOption {
	return func(o *restoreOptions) { o.progress = fn }
}

// WithRestorePaths restores only the entries under the given paths. Prefixes
// are matched against the snapshot's own paths. The empty string and "." name
// the root: alone they restore the whole snapshot, like no path at all. Beside
// other paths an empty entry is dropped, it does not widen the restore.
// Restore returns an error
// wrapping [ErrPathNotFound], and writes nothing, when one of the paths
// matches no entry, however many others do. The walk is pruned before any
// chunk is read, so the skipped part costs nothing.
func WithRestorePaths(paths ...string) RestoreOption {
	return func(o *restoreOptions) { o.paths = paths }
}

// WithRestoreCache caps the bytes of chunk content the restore keeps around to
// serve content that repeats within the snapshot. The default is 256 MiB, and
// zero disables the cache.
//
// The memory a restore holds is this cap plus one chunk per worker in flight,
// where the workers are bounded by WithConcurrency. It does not grow with the
// size of the snapshot or of any single file.
func WithRestoreCache(bytes int64) RestoreOption {
	return func(o *restoreOptions) {
		o.cacheLimit = bytes
		o.cacheSet = true
	}
}

// RestoreResult is returned by Restore.
type RestoreResult struct {
	FilesRestored int64
	BytesRestored int64
	// Skipped holds one error per entry the sink left out with an error
	// wrapping ErrEntrySkipped, in restore order. Each names the entry's
	// path; the restore of every other entry went on.
	Skipped []error
	// Warnings holds one error per entry the sink restored without all of
	// its metadata, wrapping ErrEntryMetadata, in the order the sink reported
	// them. Each names the entry's path; such an entry counts in
	// FilesRestored and BytesRestored.
	Warnings []error
}

// PruneResult is returned by Prune. A dry run fills it with what the same
// prune would do.
type PruneResult struct {
	// BlobsRemoved counts the chunks and tree nodes the index listed in the
	// packs that were deleted, less those copied into new packs. A pack no
	// index listed adds its bytes only.
	BlobsRemoved int64
	// BytesFreed is the stored size of the deleted packs less BytesRepacked.
	BytesFreed int64
	// PacksDeleted counts the packs that were deleted: those without a
	// referenced object, those no index listed, and those whose referenced
	// objects were copied into new packs.
	PacksDeleted int64
	// BytesRepacked is the sealed size of the objects copied into new packs.
	BytesRepacked int64
	// BytesUnused is the sealed size of what stays in the repository without
	// use, objects no snapshot references and second copies of objects: at
	// most 5% of the object bytes, not counting the second copies in packs
	// without an unreferenced object, which no prune rewrites.
	BytesUnused int64
	DryRun      bool
}

// VerifyResult is returned by Verify.
type VerifyResult struct {
	SnapshotID    SnapshotID
	ChunksChecked int64
	MissingChunks []string
	CorruptChunks []string
	// BrokenEntries names every hardlink of the tree that a restore cannot
	// resolve, with the reason: a snapshot written before a source was
	// refused such a link can hold one. Like a missing chunk it leaves OK
	// false and is no error of Verify.
	BrokenEntries []string
	OK            bool
}

// CheckResult is returned by Check, which walks all snapshots.
type CheckResult struct {
	SnapshotsChecked int64
	// Errors are findings that break a snapshot or a later backup: a
	// manifest, tree or chunk that is missing or does not open, a pack the
	// index lists that is not stored, a pack whose own table disagrees with
	// the index. With WithCheckReadPacks also a pack that is not named by the
	// hash of its bytes.
	Errors []string
	// Unread names each pack WithCheckReadPacks could not read for an error
	// that is no damage, such as an I/O error, with that error. The check
	// went on; the pack was not compared with its name.
	Unread []string
	// Warnings are findings that leave every snapshot intact: a pack no index
	// lists or an index object that does not open, both of which Prune
	// removes, a lock that does not open, which Unlock WithUnlockForce removes, or
	// an aside file a backend lists (see [Leftovers]), with the mv that
	// restores it.
	// A pack with a blob that did not open and that could not be read again
	// to compare its table with the index is one as well, beside the errors
	// about the blob.
	Warnings []string
}

// RebuildIndexResult is returned by RebuildIndex.
type RebuildIndexResult struct {
	// PacksIndexed and BlobsIndexed count what the new index lists.
	PacksIndexed int64
	BlobsIndexed int64
	// UnreadablePacks names the stored packs whose own table does not open,
	// data and tree packs alike. The new index lists in them what the old
	// one did, without the blobs a pack that opens holds as well, and
	// nothing when the old one did not list them.
	UnreadablePacks []string
}

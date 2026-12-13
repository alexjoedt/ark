package ark

import (
	"context"
	"io"
	"os"
	"time"
)

// SourceType tags a snapshot with its origin.
// The core defines SourceTypeFile and SourceTypeStream. Other packages, such
// as arkdocker, define their own SourceType constants; the string value is
// stored in the snapshot manifest and compared at restore time.
type SourceType string

// SourceTypeFile identifies a local filesystem backup.
const SourceTypeFile SourceType = "file"

// SourceMeta is stored verbatim in the snapshot manifest.
type SourceMeta struct {
	// Name is the logical name used as the snapshot label (e.g. volume name, path).
	Name string

	// Type identifies the origin of the data.
	Type SourceType

	// Labels holds arbitrary key-value metadata (e.g. ark/docker-host). The
	// keys a built-in source records start with [ReservedLabelPrefix].
	Labels map[string]string

	// Excludes lists the patterns the source left paths out by. The snapshot
	// records them so a reader can see what the backup does not hold.
	Excludes []string
}

// FileType represents the type of a filesystem entry. A later release may add
// types: a Sink returns an error wrapping [ErrEntrySkipped] for one it does not
// handle, and a switch over FileType has a default branch that does so.
type FileType string

const (
	// FileTypeRegular is a normal file.
	FileTypeRegular FileType = "regular"

	// FileTypeDirectory is a directory.
	FileTypeDirectory FileType = "directory"

	// FileTypeSymlink is a symbolic link.
	FileTypeSymlink FileType = "symlink"

	// FileTypeHardlink is a second name for a file already yielded under
	// another path. LinkDest names that earlier path and the content is
	// stored once, under the first name.
	FileTypeHardlink FileType = "hardlink"

	// FileTypeFifo is a named pipe. It holds no content.
	FileTypeFifo FileType = "fifo"

	// FileTypeCharDevice is a character device node. DevMajor and DevMinor
	// carry its device numbers; it holds no content.
	FileTypeCharDevice FileType = "chardev"

	// FileTypeBlockDevice is a block device node. DevMajor and DevMinor
	// carry its device numbers; it holds no content.
	FileTypeBlockDevice FileType = "blockdev"

	// FileTypeUnsupported marks an entry the format does not model, such as
	// a socket. The core drops it and counts it in SnapshotStats.Skipped.
	FileTypeUnsupported FileType = "unsupported"
)

// FileInfo describes a single entry yielded by a Source or received by a Sink.
//
// The JSON tags are a convenience for callers that log or print entries. They
// are not the repository wire format; the tree entry type owns that.
type FileInfo struct {
	// Path is slash-separated and relative to the root of the source. It
	// carries the raw bytes of each name, which need not be valid UTF-8; so
	// do LinkDest and the Xattrs keys. Encoding FileInfo as JSON replaces
	// such bytes with U+FFFD.
	Path string `json:"path"`
	// Size is the length of a regular file in bytes, and the most its open
	// yields. A source that does not know the length, such as
	// [StreamSource], reports 0 and its open yields until EOF; a backup
	// stores the bytes it read and ignores Size for the content. Size still
	// takes part in the unchanged-file skip, so such a source must also
	// report a zero ModTime, which never matches a parent entry.
	Size int64 `json:"size"`
	// Mode is the permission bits plus [os.ModeSetuid], [os.ModeSetgid] and
	// [os.ModeSticky]. A backup stores these and ignores every other bit a
	// Source sets; the file type is in Type. A Sink receives exactly these
	// bits and no type bit. A Sink that sets an owner sets it before the
	// mode: chown clears setuid and setgid.
	Mode     os.FileMode       `json:"mode"`
	UID      int               `json:"uid"`
	GID      int               `json:"gid"`
	ModTime  time.Time         `json:"mtime"`
	Type     FileType          `json:"type"`
	LinkDest string            `json:"link_dest,omitempty"`
	Xattrs   map[string][]byte `json:"xattrs,omitempty"`

	// ChangeTime and Inode let a backup trust that a regular file is
	// unchanged since its parent snapshot: ctime cannot be set from user
	// space, so it catches a rewrite that kept the mtime. A source that
	// cannot tell (a tar stream) leaves both zero, and only Size and ModTime
	// are compared.
	ChangeTime time.Time `json:"ctime,omitzero"`
	Inode      uint64    `json:"inode,omitempty"`

	// DevMajor and DevMinor are the device numbers of a FileTypeCharDevice
	// or FileTypeBlockDevice entry and zero for every other type.
	DevMajor uint32 `json:"dev_major,omitempty"`
	DevMinor uint32 `json:"dev_minor,omitempty"`
}

// WalkFunc is called for each entry produced by a Source.
//
// open is nil for every entry except regular files and entries the source
// could not read (below); the caller must check entry.Type. For a regular
// file, open returns a reader for entry.Size bytes.
// The caller calls open at most once and closes the reader before
// returning, or never calls it when the parent snapshot already holds the
// file unchanged. A [ConcurrentSource] lets the caller open and read the
// file after returning instead. The next call to fn advances the source past the entry,
// read or not ([archive/tar.Reader.Next] skips unread bytes).
//
// open returns an error wrapping [ErrEntryChanged] when the file is no longer
// the one the walk saw; the caller drops the entry. The reader's Close returns
// one when the file changed while it was read; the caller keeps what it read,
// also when a Read failed before. Either way the caller records a warning and
// goes on. A Read error alone fails the backup, whatever it wraps.
//
// open returns an error wrapping [ErrEntryUnreadable] for a regular file the
// source is not allowed to open. A source that cannot read an entry of
// another type, a directory it may not list, or cannot learn the type of
// one, calls fn with the entry's Path, any other field it knows, and an open
// that returns such an error, or one wrapping [ErrEntryChanged] when the
// entry is gone. The caller calls that open once, only to take the error; it
// drops the entry with a warning and goes on, and fails the backup when open
// returns anything else.
//
// When fn returns an error the source stops and returns that error from Walk.
// The backup fails with the first error fn returned also when Walk returns
// nil, so a source that ignores it stores no snapshot.
type WalkFunc func(entry FileInfo, open func() (io.ReadCloser, error)) error

// Source drives the backup pipeline entry by entry.
//
// Entries may arrive in any order; the core sorts every tree node by name
// before hashing it.
//
// Implementations must:
//   - yield a hardlink target, a regular file or a hardlink to one, before
//     the FileTypeHardlink entries naming it; a link to a hardlink is stored
//     with the regular file as its target
//   - spell every path and every hardlink target relative and clean: after
//     one trailing "/" is trimmed it equals [path.Clean] of itself and holds
//     no ".." component, so "/a", "a//b", "./a", "a/./b" and "a/../b" are
//     refused and "dir/" is not; a symlink's target is free text
//   - yield the root directory itself, when the source has one, as a
//     FileTypeDirectory entry with the path ".", at most once and at any
//     point of the walk; the snapshot stores its mode, owner, ModTime and
//     Xattrs. A source that yields none, as a stream does, leaves the
//     snapshot without a root entry, and nothing is made up for it
//   - pass open = nil for everything but regular files and the entries it
//     reports as unreadable
//   - for regular files, pass an open that yields at most entry.Size bytes
//     (a source that cannot know the length, as a stream, reports Size 0
//     and a zero ModTime, so the file is read every run, and yields until
//     EOF) and does no work until it is called; a walk
//     that never calls open must succeed
//   - wrap [ErrEntryChanged] from open for a file that is no longer the
//     walk's entry, and from the reader's Close for one that changed while
//     it was read, and use it for nothing else
//   - wrap [ErrEntryUnreadable], with the cause, from open for an entry it
//     is not allowed to read, and return every failure that is not about
//     the one entry, such as an I/O error, from Walk or as it is: that
//     fails the backup instead of storing a snapshot with holes
//   - name each path at most once, as an entry or as unreadable: nothing
//     yielded is taken back, so a directory is probed before it is yielded,
//     and nothing below an unreadable directory is yielded
//   - be safe for a single concurrent Walk call
type Source interface {
	Meta() SourceMeta
	Walk(ctx context.Context, fn WalkFunc) error
}

// ConcurrentSource is a Source whose open functions outlive the WalkFunc call
// that passed them: open may run after fn returned, on any goroutine and
// concurrently with the walk and with other opens. A backup reads the files
// of such a source in parallel; it reads any other source inside fn, one file
// at a time. ConcurrentOpen returning false opts a wrapper out.
type ConcurrentSource interface {
	Source
	ConcurrentOpen() bool
}

// RewalkSource is a Source that can be walked a second time, cheaply, while a
// first Walk runs. Rewalk visits the entries Walk would yield, in the same
// order and under the same excludes, but reads only names and stat metadata:
// it opens no file and reads no xattrs, ACLs or symlink targets. Each entry
// carries at least Path, Type and, for a regular file, Size; a second name of
// an inode Walk yields as FileTypeHardlink comes as FileTypeHardlink too. It
// is safe to call concurrently with Walk and returns soon after its ctx is
// cancelled. A backup with WithBackupScan counts files and bytes with it. A
// wrapper over a source without Rewalk returns [errors.ErrUnsupported] from it,
// which skips the scan.
type RewalkSource interface {
	Source
	Rewalk(ctx context.Context, fn func(entry FileInfo) error) error
}

// Sink receives file entries during a restore.
//
// Lifecycle:
//  1. Open    — called once before any Receive; Sink may inspect meta and reject
//     incompatible source types by returning an error (wrap
//     ErrIncompatibleSourceType where appropriate).
//  2. Receive — called once per entry, in walk order.
//  3. Close   — called once after a successful Open: after the last Receive,
//     after a failed Receive and after a cancelled restore. Never called
//     when Open returns an error.
//
// The core reconstructs each file's byte stream from the CAS and calls
// Receive once per entry, parents before children. A FileTypeHardlink entry
// always arrives after the entry it points at.
//
// The root directory's own entry arrives first, as a FileTypeDirectory entry
// with the path ".", when the snapshot stores one and the restore is not
// limited to some paths (WithRestorePaths). A sink applies it only to a target
// the restore owns, such as a directory it created; any other target keeps
// its own metadata, and a sink without a root directory ignores the entry.
//
// Implementations must:
//   - validate source type in Open and return ErrIncompatibleSourceType on mismatch
//   - handle r = nil for everything but regular files
//   - fully consume r for regular files before returning
//   - return an error wrapping [ErrEntrySkipped] only for an entry without
//     content it cannot create, such as a device node without the privilege
//     to make one; the restore goes on and reports the entry in
//     RestoreResult.Skipped
//   - return an error wrapping [ErrEntryMetadata] from Receive for an entry it
//     created, and whose r it consumed, but could not give all of its
//     metadata (mode, times, extended attributes, as root the owner); the
//     restore counts the entry as restored, goes on and reports it in
//     RestoreResult.Warnings. One such error per entry: what Close applies
//     later, such as a directory's mode and mtime, Close reports instead,
//     together with what Receive could not set on that entry. A Receive
//     error wraps ErrEntrySkipped, wraps ErrEntryMetadata, or wraps neither
//     and fails the restore; one that joins ErrEntryMetadata with another
//     failure fails it too, as it does from Close, while one from
//     [fmt.Errorf] with two %w, the sentinel next to its cause, is one warning
//   - from Close, join with [errors.Join] one error per entry it could not
//     finish, each naming the entry's path; those wrapping ErrEntryMetadata
//     become warnings, any other fails the restore
type Sink interface {
	Open(ctx context.Context, meta SourceMeta) error
	Receive(ctx context.Context, entry FileInfo, r io.Reader) error
	Close() error
}

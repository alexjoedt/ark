package ark

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// HandleType identifies the category of an object stored in a Backend.
// Each type owns a namespace named by String(); a backend maps that name to a
// directory or key prefix. New types may appear in minor versions, so a
// backend must derive its layout from String() instead of switching on the
// constants.
type HandleType uint8

const (
	// ConfigFile is the namespace of the repository config, one per
	// repository, and of the optional features object beside it.
	ConfigFile HandleType = 1 + iota
	// BlobFile is the namespace a content chunk is sealed under. Chunks are
	// stored inside data packs, so a repository holds no object of this type.
	BlobFile
	// TreeFile is the namespace a tree node is sealed under, named by the
	// keyed hash of its stored bytes. Tree nodes are stored inside tree packs.
	TreeFile
	// SnapshotFile is a snapshot manifest, named by the snapshot id.
	SnapshotFile
	// LockFile is a repository lock object.
	LockFile
	// KeyFile holds the master key sealed under one password.
	KeyFile
	// DataPackFile is a pack object holding sealed chunks, named by the
	// SHA-256 of its bytes. Directory backends shard these by name prefix.
	DataPackFile
	// TreePackFile is a pack object holding sealed tree nodes, named by the
	// SHA-256 of its bytes. Directory backends shard these by name prefix.
	TreePackFile
	// DataIndexFile is an index object locating chunks in data packs, named
	// by the keyed hash of its content.
	DataIndexFile
	// TreeIndexFile is an index object locating tree nodes in tree packs,
	// named by the keyed hash of its content.
	TreeIndexFile
	// LostPackFile is the marker an index load stores when the index lists a
	// data pack that is not stored. One object, named by the keyed hash of
	// its namespace name; it holds nothing, its presence is the message.
	LostPackFile
)

// UnknownNamespace is the namespace name String returns for a handle type this
// version of ark does not define. Backends compare against it to reject one.
const UnknownNamespace = "unknown"

// String returns the namespace name of the handle type, or UnknownNamespace
// for a type this version of ark does not define.
func (t HandleType) String() string {
	switch t {
	case ConfigFile:
		return "config"
	case BlobFile:
		return "chunks"
	case TreeFile:
		return "trees"
	case SnapshotFile:
		return "snapshots"
	case LockFile:
		return "locks"
	case KeyFile:
		return "keys"
	case DataPackFile:
		return "datapacks"
	case TreePackFile:
		return "treepacks"
	case DataIndexFile:
		return "dataindex"
	case TreeIndexFile:
		return "treeindex"
	case LostPackFile:
		return "lostpacks"
	default:
		return UnknownNamespace
	}
}

// Handle identifies a single object in the Backend.
type Handle struct {
	Type HandleType
	Name string
}

// CheckName returns an error wrapping [ErrInvalidName] if name cannot be an
// object name: an empty name, one that starts with "." or one that holds a
// slash or a backslash. Every object of the format passes it, so a backend
// calls it on each handle before it maps the name to a path or key, and its
// List passes over a stored name it refuses; what it refuses could leave the
// namespace or collide with a backend's or another tool's own files.
func CheckName(name string) error {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("%w %q", ErrInvalidName, name)
	}
	return nil
}

// BlobInfo describes a stored object.
type BlobInfo struct {
	Name string
	Size int64 // size in bytes as stored (e.g. compressed)
}

// Backend is the storage abstraction for all repository objects.
//
// All methods must be safe for concurrent use. One call of the core has at
// most WithConcurrency+2 operations in flight, WithConcurrency defaulting to
// [runtime.NumCPU]*2: WithConcurrency for the stage that moves data (the chunk
// stores of Backup and Import, which also upload the packs, at most four at a
// time, and write the index; the pack reads of Restore, Export and a Reader),
// one for the walk and the index loads beside that stage, and one for the
// lock refresh. A listing of the snapshots that reads each manifest while it
// lists holds two, with no data stage beside it. Calls that run at the same
// time add up, and so do reads of one Reader from several goroutines. A
// remote backend can size its connection pool from that bound.
//
// A backend maps Handle.Type to a namespace by its String() value. A backend
// that stores objects as files shards DataPackFile and TreePackFile one level
// deep by the first two characters of the name, 256 directories created on
// first use, and nothing else. An unknown type maps to the namespace
// "unknown"; implementations may reject it instead. Every method that takes a
// Handle refuses a name [CheckName] refuses with an error wrapping
// [ErrInvalidName], List never yields such a name, and a method called with a
// done ctx returns an error wrapping ctx.Err().
//
// A backend that wraps another one forwards [Leftovers] itself, as
// [InstrumentedBackend] does: Prune and Check find it by a type assertion on
// the Backend they were given, and nothing unwraps a wrapper.
type Backend interface {
	// Put stores r under h atomically: a reader never observes a partial
	// object, and a Put that fails or is cut off leaves either the object
	// it replaced or no object, never a prefix of r. Writing to a temporary
	// name in the same namespace and renaming it into place is one way to
	// get that; a store with atomic uploads needs no rename. Put is
	// idempotent, an existing object is replaced. Put need not make the
	// object durable; Sync does. Put must not read r after it returns.
	Put(ctx context.Context, h Handle, r io.Reader) error

	// Get retrieves a reader for the object stored under h. A missing
	// object returns an error wrapping [ErrObjectNotFound]. Callers must
	// close the returned ReadCloser.
	Get(ctx context.Context, h Handle) (io.ReadCloser, error)

	// GetRange returns exactly length bytes of the object stored under h,
	// starting at offset, without reading the bytes before offset. A zero
	// length returns no bytes once the object exists. A range that ends past
	// the object returns an error wrapping [io.ErrUnexpectedEOF], never a
	// short result; a missing object returns an error wrapping
	// [ErrObjectNotFound]; a negative offset or length is an error.
	GetRange(ctx context.Context, h Handle, offset, length int64) ([]byte, error)

	// Exists returns true if the object identified by h is present.
	Exists(ctx context.Context, h Handle) (bool, error)

	// Delete removes the object identified by h.
	// Removing a non-existent object is not an error.
	Delete(ctx context.Context, h Handle) error

	// Sync is the durability barrier: every Put and Delete that returned
	// before the call has reached stable storage when Sync returns, so a
	// power loss cannot undo it. That covers every object visible at the
	// repository location, whoever wrote it: another process or host that
	// writes to the same repository relies on this Sync for its objects
	// too. A backend that already makes each Put and Delete durable returns
	// nil without doing anything.
	Sync(ctx context.Context) error

	// List calls fn once for each object of the given type with its name and
	// stored size. If fn returns an error, List stops and returns it.
	List(ctx context.Context, t HandleType, fn func(BlobInfo) error) error

	// Stat returns metadata for the object stored under h. A missing
	// object returns an error wrapping [ErrObjectNotFound].
	Stat(ctx context.Context, h Handle) (BlobInfo, error)

	// Close releases any resources held by the backend.
	Close() error
}

// Leftovers is an optional interface for a backend whose writes can leave
// files behind that are no objects: the temporary file of a Put cut off before
// its rename, whose name starts with ".ark-tmp-", and the aside file a Put
// renames the object it replaces to when the server cannot rename over it,
// whose name starts with ".ark-old-". List yields neither. arklocal and
// arksftp implement it; a backend without it never leaves such files.
type Leftovers interface {
	// RemoveTemp deletes every temporary file in every namespace and shard
	// dir, and never an aside file, which may hold the only copy of an
	// object. Prune calls it while it holds the exclusive lock, so no Put
	// of an object other than a lock is in flight; a dry run does not. It
	// skips the locks namespace, where other processes write their locks
	// and the caller refreshes its own; a lock temp a killed process left
	// there stays, harmless, as a stale lock is ignored by expiry. A file it may not remove is logged
	// and kept, so one user's leftover in a shared repository does not fail
	// every prune.
	RemoveTemp(ctx context.Context) error

	// ListAside calls fn with the path of every aside file, relative to the
	// repository root and slash-separated, such as "keys/.ark-old-<name>".
	// The object it held belongs at the same path without the prefix. Check
	// calls it to report each one; nothing removes or restores them. If fn
	// returns an error, ListAside stops and returns it.
	ListAside(ctx context.Context, fn func(path string) error) error
}

package ark

import "errors"

// Sentinel errors returned by Repository methods.
var (
	// ErrSnapshotNotFound is returned when a requested snapshot does not
	// exist: no snapshot has the id, or none starts with the prefix.
	ErrSnapshotNotFound = errors.New("ark: snapshot not found")

	// ErrObjectNotFound is returned by Get, Stat and GetRange of a Backend
	// for an object that is not stored. A Repository does not return it for
	// a snapshot or a blob: those are ErrSnapshotNotFound, ErrMissingChunk
	// and ErrMissingTree.
	ErrObjectNotFound = errors.New("ark: object not found")

	// ErrAmbiguousID is returned when a snapshot id prefix matches more than
	// one snapshot. The message names the candidates.
	ErrAmbiguousID = errors.New("ark: snapshot id prefix is ambiguous")

	// ErrPathNotFound is returned by Restore, before it opens the Sink, when
	// a path of WithRestorePaths matches no entry of the snapshot. The error
	// names the path; nothing is restored.
	ErrPathNotFound = errors.New("ark: path not in snapshot")

	// ErrEmptyPolicy is returned by Forget when the policy keeps nothing and
	// the filter names no ids, which would remove every matching snapshot.
	ErrEmptyPolicy = errors.New("ark: forget policy keeps nothing and no ids given")

	// ErrInvalidPolicy is returned by Forget, before it reads anything, for
	// a policy with a negative count other than Unlimited, a keep-within
	// window (KeepWithin to KeepWithinYearly) outside the bounds of [Within],
	// a KeepTags list without a tag, or one with the empty tag next to others.
	ErrInvalidPolicy = errors.New("ark: invalid forget policy")

	// ErrNoSnapshotKept is returned by Forget when the policy keeps no
	// snapshot of a series among the matches, which only a policy of KeepTags
	// alone can do. Nothing is removed, of no series; the message names the
	// series. A snapshot Forget keeps for being dated in the future does not
	// count as kept, and the message names those of the series too.
	ErrNoSnapshotKept = errors.New("ark: forget policy keeps no snapshot of a series")

	// ErrInvalidLabel is returned by ValidateLabels, and by Backup before it
	// writes anything, for a label key or value a caller may not set, or a
	// key the source sets as well.
	ErrInvalidLabel = errors.New("ark: invalid label")

	// ErrInvalidTime is returned by Backup and ValidateBackupOptions for a
	// WithTime that is the zero time or lies in the future.
	ErrInvalidTime = errors.New("ark: invalid snapshot time")

	// ErrIncompatibleSourceType is returned when restoring a snapshot into a
	// Sink type that is incompatible with the snapshot's SourceType.
	ErrIncompatibleSourceType = errors.New("ark: incompatible source type")

	// ErrEntrySkipped is wrapped by a Sink that leaves out an entry without
	// content it cannot create, such as a device node without the privilege
	// to make one, or a FileType it does not know. Restore goes on and lists
	// the entry in RestoreResult.Skipped.
	ErrEntrySkipped = errors.New("ark: entry skipped")

	// ErrEntryMetadata is wrapped by a Sink that created an entry, with its
	// content, but could not set all of its metadata, such as its mode, its
	// times or an extended attribute. Receive returns it for the entry it was
	// handed, Close joins one per entry whose metadata it applies last, such as
	// the mode and mtime of a directory. Restore counts the entry as restored,
	// goes on and lists it in RestoreResult.Warnings.
	ErrEntryMetadata = errors.New("ark: entry metadata not set")

	// ErrEntryChanged is wrapped by a Source whose file changed between the
	// walk and its read. An open func returning it means the walk's entry is
	// gone (swapped for another inode or type, or removed): the backup drops
	// the entry and every hardlink naming it. A reader whose Close returns
	// it read a file that changed while it was read: the backup keeps the
	// bytes read, without the entry's ModTime, so the next backup reads the
	// file again. Both go on, list the entry in Snapshot.Warnings and count
	// it in SnapshotStats.Warnings; any other open or Close error fails the
	// backup. So does a failed Read, unless the Close after it returns
	// ErrEntryChanged: the entry then keeps what was stored before the
	// failure.
	ErrEntryChanged = errors.New("ark: entry changed during backup")

	// ErrEntryUnreadable is wrapped by a Source for an entry it is not
	// allowed to read, together with the error that says why. From the open
	// func of a regular file it means the file cannot be opened; a Source
	// reports any other entry it cannot read, or one whose type it could
	// not learn, by passing an open func that returns it (see WalkFunc). The
	// backup drops the entry and every hardlink naming it, lists it in
	// Snapshot.Warnings and counts it in SnapshotStats.Warnings. A Source
	// uses it for a refusal that belongs to the one entry, such as a
	// missing permission, never for a failure of the medium.
	ErrEntryUnreadable = errors.New("ark: entry unreadable")

	// ErrCorruptManifest is returned when a snapshot manifest does not
	// authenticate: it was changed, truncated or moved from another snapshot.
	// Snapshots, Prune and a Forget policy fail while one exists; remove it
	// by naming its id to Forget without a policy, then Prune. A manifest
	// that authenticates and does not decode is ErrUnsupportedFormat and
	// leaves the same way.
	ErrCorruptManifest = errors.New("ark: corrupt snapshot manifest")

	// ErrCorruptConfig is returned by Open when a key file opens but the
	// repository config is not the one its master key was created with: the
	// config was changed or replaced, or the key file belongs to another
	// repository. The message says which of the two the config's id points to.
	// A config that was damaged or cut short fails the same way, and the
	// message names that too.
	ErrCorruptConfig = errors.New("ark: repository config does not match its master key")

	// ErrCorruptTree is returned by Restore, Export and Verify when a tree
	// object of the snapshot does not authenticate or does not match its name.
	ErrCorruptTree = errors.New("ark: corrupt snapshot tree")

	// ErrCorruptChunk is returned by Restore and Export when a stored chunk
	// fails its integrity check. Verify lists such a chunk in CorruptChunks.
	ErrCorruptChunk = errors.New("ark: corrupt chunk")

	// ErrCorruptIndex is the error of an index object that does not
	// authenticate or does not describe itself: it was changed, truncated or
	// moved from another name or namespace. An operation that only looks
	// blobs up does not return it: it skips such an object with a warning and
	// reports the blobs only that object lists as missing.
	ErrCorruptIndex = errors.New("ark: corrupt index object")

	// ErrMissingChunk is returned by Restore, Export, Prune and the reads of a
	// Reader when a chunk a snapshot needs is not stored. It matches neither
	// ErrSnapshotNotFound nor ErrObjectNotFound. Verify lists such a chunk in
	// MissingChunks.
	ErrMissingChunk = errors.New("ark: missing chunk")

	// ErrMissingTree is ErrMissingChunk for a tree object.
	ErrMissingTree = errors.New("ark: missing tree")

	// ErrInvalidName is wrapped by CheckName, and so by every backend method
	// that takes a handle, for a name that cannot be an object name.
	ErrInvalidName = errors.New("ark: invalid object name")

	// ErrRepoLocked is returned when a repo-level lock cannot be acquired.
	ErrRepoLocked = errors.New("ark: repository is locked by another operation")

	// ErrNotInitialized is returned by Open when the backend holds no
	// repository config. Call Init first.
	ErrNotInitialized = errors.New("ark: repository is not initialized")

	// ErrAlreadyInitialized is returned by Init when the backend already
	// holds a repository config.
	ErrAlreadyInitialized = errors.New("ark: repository is already initialized")

	// ErrUnsupportedFormat is returned when the repository holds something
	// this build does not read: by Open for a config or key file of another
	// version, and by every operation for a sealed object under an unknown
	// format byte, a tree entry of an unknown file type, or a config, key
	// file, features object, manifest or lock with a JSON key the build
	// does not know or whose JSON does not decode once its tag verified,
	// and for an object above its maximum size: one stored larger is refused
	// before its tag is checked, one that decompresses larger after. Such an
	// object is never skipped and never reported as corrupt; a later build
	// wrote it. Open, and every lock a handle that is open takes, returns it
	// for a feature in required that this build does not know, and an
	// operation that writes or removes returns it in a repository that
	// requires a feature to write or to remove that this build does not know.
	ErrUnsupportedFormat = errors.New("ark: unsupported repository format")

	// ErrWrongPassword is returned by Open when no key file of the
	// repository opens with the given password. The error says so when key
	// files this build does not read were passed over, or when more key
	// files asked for the KDF than Open runs it for. A key file whose sealed
	// key was damaged fails like a wrong password, so the message names both.
	// So does one whose key opens on something this build does not use as a
	// master key: a planted key file learns nothing from the error.
	ErrWrongPassword = errors.New("ark: wrong password or no key file matches")

	// ErrPasswordRequired is returned by Open when NoPassword is given
	// for a password protected repository.
	ErrPasswordRequired = errors.New("ark: repository is password protected")

	// ErrNotPasswordProtected is returned by Open when a password is given
	// for a repository created with NoPassword. A password protected one can
	// hold such a key file too, after its password was removed on purpose or
	// when a key file was planted, so open it without a password only if you
	// created it that way or removed its password.
	ErrNotPasswordProtected = errors.New("ark: repository is not password protected: " +
		"open it without a password only if you created it that way or removed its password")
)

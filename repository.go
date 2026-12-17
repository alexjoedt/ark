package ark

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alexjoedt/ark/internal/chunker"
)

// openConfig holds the options of an Open call. It is the caller's runtime
// configuration; the repository's own on-disk configuration is
// repositoryConfig in config.go.
type openConfig struct {
	logger      *slog.Logger
	concurrency int
	lockWait    time.Duration
	progress    ProgressFunc
	lockEvent   func(LockEvent)
}

// Option configures a Repository at Open time.
type Option func(*openConfig)

// WithLogger sets the logger for the repository. Without it, or with nil, the
// repository logs nothing.
func WithLogger(l *slog.Logger) Option {
	return func(c *openConfig) {
		if l != nil {
			c.logger = l
		}
	}
}

// WithLockWait makes an operation retry a blocked lock for up to d instead of
// failing at once with ErrRepoLocked. The default is zero, no waiting.
func WithLockWait(d time.Duration) Option {
	return func(c *openConfig) {
		if d > 0 {
			c.lockWait = d
		}
	}
}

// WithProgress sets the default progress observer of the repository. Every
// operation reports to it unless the call passes its own observer, see
// WithBackupProgress and WithRestoreProgress; a nil per-call observer falls
// back to this one. Operations running concurrently call fn concurrently, see
// ProgressFunc.
func WithProgress(fn ProgressFunc) Option {
	return func(c *openConfig) { c.progress = fn }
}

// WithLockEvent makes the repository call fn whenever one of its operations
// acquires a lock, has an attempt rejected by conflicting locks, or releases
// one. Released fires once the operation is done and before its lock object
// is deleted, so a consumer that blocks the call orders the release before
// any acquire it allows elsewhere; a failed delete follows as LockLeftOver.
// fn runs on the operation's goroutine and may block, which holds up that
// operation; operations running concurrently call fn concurrently.
func WithLockEvent(fn func(LockEvent)) Option {
	return func(c *openConfig) { c.lockEvent = fn }
}

// WithConcurrency caps how many backend operations the stage of a call that
// moves data runs at once; the call has up to two more in flight, see
// [Backend]. Values below one fall back to the default, twice the number of
// CPUs.
func WithConcurrency(n int) Option {
	return func(c *openConfig) {
		if n > 0 {
			c.concurrency = n
		}
	}
}

// Repository is the primary entry point for all backup operations.
//
// A Repository is safe for concurrent use by several goroutines: operations
// may run at the same time. Those that take the repository lock exclude each
// other, and the operations of other processes, as the lock rules say (see
// WithLockWait). Close must not run while an operation is in flight: call it
// after every operation has returned. A Repository owns the Backend passed to
// Open and closes it in Close.
type Repository struct {
	backend     Backend
	codec       *objectCodec
	logger      *slog.Logger
	concurrency int
	lockWait    time.Duration
	progress    ProgressFunc    // repository default observer, may be nil
	lockEvent   func(LockEvent) // lock hook from WithLockEvent, may be nil

	id      string         // repository id from the config object
	key     *masterKey     // unsealed from the key file Open matched
	keyName string         // name of that key file
	kdf     kdfParams      // argon2id parameters of that key file, zero for none
	chunker chunker.Config // chunker parameters of the config, keyed from key

	// prefetchBytes is the floor of the restore prefetch budget, zero for the
	// default; tests lower it to see the budget at work on small fixtures.
	prefetchBytes int64

	// packTarget and checkpointBlobs are packTargetSize and indexMaxRecords,
	// zero for the default; tests lower them so that a small source fills
	// several packs and lists them in several index objects.
	packTarget, checkpointBlobs int

	// clock is time.Now except in tests, which drive the lock staleness
	// rules through it.
	clock func() time.Time

	// mu guards closed, halt and readers. ops counts the exported calls in
	// progress, a call may re-enter another one; halt cancels their contexts.
	mu      sync.Mutex
	closed  bool
	ops     sync.WaitGroup
	halted  context.Context
	halt    context.CancelFunc
	readers map[*Reader]struct{}
}

// enter starts an exported call and fails once Close has run. The returned
// context is ctx, cancelled by Close as well; leave ends the call.
func (r *Repository) enter(ctx context.Context) (_ context.Context, leave func(), _ error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, nil, fmt.Errorf("ark: repository: %w", fs.ErrClosed)
	}
	if r.halt == nil {
		r.halted, r.halt = context.WithCancel(context.Background())
	}
	r.ops.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(r.halted, cancel)
	return ctx, func() {
		stop()
		cancel()
		r.ops.Done()
	}, nil
}

// now is the repository's notion of the current time.
func (r *Repository) now() time.Time {
	if r.clock == nil {
		return time.Now()
	}
	return r.clock()
}

// Open opens an existing repository in b.
//
// On success the returned Repository owns b: Close closes it, and the caller
// does not. When Open returns an error the caller still owns b.
//
// It reads the config object first and returns ErrNotInitialized when the
// backend holds none, so Open never creates a repository; use Init for that.
// A config naming a format this build does not read returns
// ErrUnsupportedFormat.
//
// Then it unseals the master key with pw before any other object is read. A
// key file this build does not read is passed over while another may open,
// and returns ErrUnsupportedFormat when no key file could be tried. argon2id
// runs for at most 20 key files, and more than 1000 objects in the keys
// namespace return ErrUnsupportedFormat. It
// returns ErrWrongPassword when no key file opens, ErrPasswordRequired for
// NoPassword on a protected repository and ErrNotPasswordProtected for a
// password on a repository created with NoPassword, and ErrCorruptConfig
// when a key opens but the config is not the one it was sealed with. An
// optional features object that requires a feature this build does not know,
// or that authenticates but does not decode, returns ErrUnsupportedFormat; one
// whose tag does not verify returns ErrCorruptConfig. Every operation that
// takes a lock reads the features object again and fails the same way, so a
// Repository that stays open refuses a requirement stored after Open; a call
// that takes no lock, such as Snapshots or Info without WithInfoExact, is checked
// here only. A feature the object requires only to write leaves the
// repository open: Backup, Import, Forget, Prune, RebuildIndex, ChangePassword
// and Unlock then return ErrUnsupportedFormat, a dry run of Backup, Forget or Prune and
// every other call run and store nothing but their lock. Unsealing a password
// protected key file runs argon2id with 64 MiB of memory.
func Open(ctx context.Context, b Backend, pw Password, opts ...Option) (*Repository, error) {
	if err := pw.validate(); err != nil {
		return nil, err
	}
	cfg := &openConfig{
		logger:      slog.New(slog.DiscardHandler),
		concurrency: runtime.NumCPU() * 2,
	}
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(cfg)
	}

	data, err := readRepositoryConfig(ctx, b)
	if err != nil {
		return nil, err
	}

	if err := checkConfigVersion(data); err != nil {
		return nil, err
	}
	codec := newObjectCodec()
	key, keyName, kdf, err := loadMasterKey(ctx, b, codec, data, pw)
	if err != nil {
		codec.Close()
		return nil, err
	}
	rc, err := parseRepositoryConfig(data)
	if err != nil {
		codec.Close()
		return nil, err
	}
	// A feature only writers need leaves the repository open to read: the
	// lock of an operation that writes refuses it, see acquire.
	if _, err := checkFeatures(ctx, b, codec, key); err != nil {
		codec.Close()
		return nil, err
	}
	cc := rc.Chunker.toChunkerConfig()
	cc.Seed = key.ChunkerSeed
	cc.IDKey = key.IDKey
	return &Repository{
		backend:     b,
		codec:       codec,
		logger:      cfg.logger,
		concurrency: cfg.concurrency,
		lockWait:    cfg.lockWait,
		progress:    cfg.progress,
		lockEvent:   cfg.lockEvent,
		id:          rc.ID,
		key:         key,
		keyName:     keyName,
		kdf:         kdf,
		chunker:     cc,
	}, nil
}

// ChangePasswordOption configures ChangePassword. No option exists yet; the
// parameter is there so one can be added without breaking a caller.
type ChangePasswordOption func(*changePasswordConfig)

type changePasswordConfig struct{}

// ChangePassword replaces the key file the repository was opened with by one
// sealed under pw, which may also be NoPassword. The master key stays,
// so no data is rewritten; for the same reason the change does not revoke
// access for anyone who could read the master key before, through the old
// password or a copy of the old key file.
//
// It takes the exclusive lock. The new key file is written before the old
// one is deleted: when the write fails the old password still opens the
// repository, when the delete fails both do and the error says so.
//
// It refuses, and writes nothing, when the new key file could be one that
// Open does not reach: with 1000 key files in the repository, or for a
// password with 20 key files sealed under a password.
func (r *Repository) ChangePassword(ctx context.Context, pw Password, opts ...ChangePasswordOption) error {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if err := pw.validate(); err != nil {
		return err
	}
	ctx, lock, err := r.acquire(ctx, true, accessWrite)
	if err != nil {
		return err
	}
	defer lock.release(ctx)

	if err := checkLock(ctx); err != nil {
		return err
	}
	// The new key file stands beside the old one until the delete, and Open
	// refuses more than maxKeyObjects.
	var names []string
	err = r.backend.List(ctx, KeyFile, func(info BlobInfo) error { names = append(names, info.Name); return nil })
	if err != nil {
		return fmt.Errorf("ark: failed to list key files: %w", err)
	}
	if len(names) >= maxKeyObjects {
		return fmt.Errorf("ark: the repository holds %d key files and one more would exceed the %d a reader "+
			"takes: delete the ones no password opens first", len(names), maxKeyObjects)
	}
	// The name of the new key file is random and Open runs argon2id for the
	// first maxKDFRuns in listing order only: one more than that, and the new
	// password may open nothing once the old key file is gone.
	if !pw.none {
		runs, err := kdfKeyFiles(ctx, r.backend, names)
		if err != nil {
			return err
		}
		if runs >= maxKDFRuns {
			return fmt.Errorf("ark: the repository holds %d key files sealed under a password and Open tries "+
				"only the first %d, so the new one might not be tried: delete the ones no password opens first",
				runs, maxKDFRuns)
		}
	}
	kdf := r.newKDF()
	name, err := putKeyFileWith(ctx, r.backend, r.codec, r.key, pw, kdf)
	if err != nil {
		return err
	}
	// The old key goes only once the new one is durable: a power loss in
	// between must leave at least one key file that opens the repository.
	if err := r.backend.Sync(ctx); err != nil {
		return fmt.Errorf("ark: failed to sync the new key file %s: %w", name, err)
	}
	if err := checkLock(ctx); err != nil {
		return fmt.Errorf("ark: new key file %s written, old key file %s kept: %w", name, r.keyName, err)
	}
	if err := r.backend.Delete(ctx, Handle{Type: KeyFile, Name: r.keyName}); err != nil {
		return fmt.Errorf(
			"ark: new key file %s written, failed to delete the old key file %s: %w",
			name,
			r.keyName,
			err,
		)
	}
	r.keyName = name
	if pw.none {
		kdf = kdfParams{}
	}
	r.kdf = kdf
	return nil
}

// ID returns the repository id written by Init.
func (r *Repository) ID() string { return r.id }

// Backup walks src and stores its entries as a new snapshot.
//
// A cancelled or failed backup leaves packs behind, no snapshot: the manifest
// is written last, so the snapshot never becomes visible. Before it returns it
// lists the packs it stored in the index, for up to 30 seconds after a
// cancellation, so a later backup of the same data does not store them again.
// When that last listing fails or runs out of time, the later backup reuses
// what the backup stored up to its last checkpoint, and the rest stays until
// Prune deletes it.
//
// A parent tree node whose blob does not open fails the backup with
// [ErrCorruptTree] before it stores anything: a tree node is named by its
// content, so the new snapshot would share the damaged node.
//
// Backups may overlap, also from several processes, but two that run at once
// store content they both have new twice, in a pack each. A Prune removes
// the copies only from a pack that holds nothing else in use; in a pack that
// also holds other content they stay. Running them one at a time avoids that.
func (r *Repository) Backup(ctx context.Context, src Source, opts ...BackupOption) (*Snapshot, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	o := &backupOptions{}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(o)
	}
	// Nobody would see the totals, so the second walk is not paid for.
	o.scan = o.scan && (o.progress != nil || r.progress != nil)
	o.progress = r.observer(OperationBackup, o.progress)
	if err := o.checkTime(); err != nil {
		return nil, err
	}
	meta := src.Meta()
	if err := checkBackupLabels(meta.Labels, o.labels); err != nil {
		return nil, err
	}
	if err := backupManifest(meta, *o).checkFits(); err != nil {
		return nil, fmt.Errorf("backup: %w", err)
	}

	access := accessWrite
	if o.dryRun {
		access = accessRead
	}
	ctx, lock, err := r.acquire(ctx, false, access)
	if err != nil {
		return nil, err
	}
	defer lock.release(ctx)
	if o.dryRun {
		// The session drops every write, so checkLock has none to refuse in a
		// repository this build may not write to.
		lock.noWrite = nil
	}

	if o.parent != "" {
		parent, resolveErr := r.resolveID(ctx, o.parent)
		if resolveErr != nil {
			return nil, resolveErr
		}
		o.parent = parent
	}
	session := r.writeSession()
	if o.dryRun {
		session.dryRun()
	}
	m, warnings, err := r.runBackup(ctx, src, meta, *o, session)
	if err != nil {
		if serr := session.salvage(ctx); serr != nil {
			r.logger.WarnContext(ctx, "failed to list the packs of the failed backup", "error", serr)
		}
		return nil, err
	}
	snap := manifestToSnapshot(m)
	snap.Warnings = warnings
	return snap, nil
}

// Restore streams the snapshot into sink. snapshotID is a full snapshot ID
// or a unique prefix.
func (r *Repository) Restore(
	ctx context.Context,
	snapshotID SnapshotID,
	sink Sink,
	opts ...RestoreOption,
) (*RestoreResult, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	ctx, lock, err := r.acquire(ctx, false, accessRead)
	if err != nil {
		return nil, err
	}
	defer lock.release(ctx)

	id, err := r.resolveID(ctx, snapshotID)
	if err != nil {
		return nil, err
	}
	o := &restoreOptions{}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(o)
	}
	o.progress = r.observer(OperationRestore, o.progress)
	stats, err := r.runRestore(ctx, id, sink, *o)
	if err != nil {
		return nil, err
	}
	return &RestoreResult{
		FilesRestored: stats.FilesRestored,
		BytesRestored: stats.BytesRestored,
		Skipped:       stats.Skipped,
		Warnings:      stats.Warnings,
	}, nil
}

// resolveID turns a full snapshot ID or a unique prefix into the full ID,
// the name the manifest is stored under. It returns ErrSnapshotNotFound when nothing
// matches and ErrAmbiguousID, naming the candidates, when more than one does.
func (r *Repository) resolveID(ctx context.Context, snapshotID SnapshotID) (SnapshotID, error) {
	id := string(snapshotID)
	if id == "" {
		return "", fmt.Errorf("%w: empty snapshot id", ErrSnapshotNotFound)
	}
	// Every id ark writes is lower case; a pasted upper-case one still resolves.
	// An exact hit costs one Stat; only a prefix needs the full listing.
	lower := strings.ToLower(id)
	if _, err := r.backend.Stat(ctx, Handle{Type: SnapshotFile, Name: lower}); err == nil {
		return SnapshotID(lower), nil
	}

	var matches []string
	err := r.backend.List(ctx, SnapshotFile, func(info BlobInfo) error {
		if len(info.Name) >= len(id) && strings.EqualFold(info.Name[:len(id)], id) {
			matches = append(matches, info.Name)
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("ark: failed to list snapshots: %w", err)
	}

	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %s", ErrSnapshotNotFound, id)
	case 1:
		return SnapshotID(matches[0]), nil
	default:
		sort.Strings(matches)
		return "", fmt.Errorf("%w: %s matches %s", ErrAmbiguousID, id, strings.Join(matches, ", "))
	}
}

// Snapshots returns all snapshots matching filter, newest first.
func (r *Repository) Snapshots(ctx context.Context, filter SnapshotFilter) ([]*Snapshot, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	out, _, err := r.matchSnapshots(ctx, filter)
	return out, err
}

// matchSnapshots is Snapshots, with the tree object each snapshot starts at.
func (r *Repository) matchSnapshots(
	ctx context.Context, filter SnapshotFilter,
) ([]*Snapshot, map[SnapshotID]string, error) {
	if len(filter.IDs) > 0 {
		// Resolve into a copy: the caller's slice stays untouched.
		resolved := make([]SnapshotID, len(filter.IDs))
		for i, id := range filter.IDs {
			full, err := r.resolveID(ctx, id)
			if err != nil {
				return nil, nil, err
			}
			resolved[i] = full
		}
		filter.IDs = resolved
	}

	// A manifest named by id is not passed over: asking for it by id and
	// getting nothing back would hide it. One that is not named is.
	manifests, err := r.readManifests(ctx, true, filter.IDs...)
	if err != nil {
		return nil, nil, err
	}

	var out []*Snapshot
	roots := make(map[SnapshotID]string)
	for _, m := range manifests {
		s := manifestToSnapshot(m)
		if !filter.Match(s) {
			continue
		}
		out = append(out, s)
		roots[s.ID] = cmp.Or(m.Root, m.RootTree)
	}
	return out, roots, nil
}

// Snapshot returns one snapshot. snapshotID is a full snapshot ID or a
// unique prefix.
func (r *Repository) Snapshot(ctx context.Context, snapshotID SnapshotID) (*Snapshot, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	id, err := r.resolveID(ctx, snapshotID)
	if err != nil {
		return nil, err
	}
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return nil, err
	}
	return manifestToSnapshot(m), nil
}

// deleteSnapshot removes one manifest. Its objects stay in the CAS until
// Prune sweeps them, which is why this is not part of the public surface:
// callers go through Forget.
func (r *Repository) deleteSnapshot(ctx context.Context, id SnapshotID) error {
	if err := checkLock(ctx); err != nil {
		return err
	}
	if err := r.backend.Delete(ctx, Handle{Type: SnapshotFile, Name: string(id)}); err != nil {
		return fmt.Errorf("ark: failed to delete snapshot %s: %w", id, err)
	}
	return nil
}

// Forget removes the snapshots that policy does not keep among those matching
// filter. Chunks stay until Prune.
//
// The policy is applied once per series, the matching snapshots that share
// source type, source name and host, so an empty filter keeps what the policy
// says of every series in the repository.
//
// The period rules count hours, days, weeks, months and years in the local
// time zone, or in the one WithForgetLocation names, and a keep-within window
// steps its years, months and days back there.
//
// A policy without a rule removes every match, so it is only accepted
// together with filter.IDs; otherwise Forget returns ErrEmptyPolicy and
// deletes nothing. A count of Unlimited is a rule; any other negative count
// fails with ErrInvalidPolicy, and so does a keep-within window with a
// number outside the bounds of [Within]: below zero, above 11 months or above
// a million.
//
// A snapshot dated after the time of the run is kept whatever the policy
// says, and no rule sees it; ForgetResult.Future lists these. See
// [ForgetPolicy].
//
// A snapshot whose root tree is not stored is kept as well, and no rule sees
// it either: it restores nothing, so it takes the place of no snapshot that
// does. ForgetResult.MissingTree lists these; Check says what is missing.
// Only the root tree is looked up, in the tree index: a snapshot that lost a
// tree below its root, or a chunk, is counted like any other, and a policy
// run whose tree index does not load fails and removes nothing, a dry run
// too.
//
// A policy that keeps no snapshot of one of the series, as KeepTags alone
// can, removes nothing of any series, in a dry run too: Forget returns
// ErrNoSnapshotKept. A snapshot kept for its future date does not count
// there, and the error names those of the series.
//
// A Forget that removes, named ids included, takes the exclusive lock, so it
// decides from snapshots no other Forget is removing: two runs with
// different policies never empty a series between them, and a Forget fails
// with ErrRepoLocked beside a running backup unless WithLockWait lets it
// wait. A dry run takes the shared lock and runs beside backups.
//
// Removing named ids without a policy reads only those manifests, and one
// that fails with ErrCorruptManifest is still removed, reported with its ID
// alone. So is one whose tag verifies and whose JSON does not decode, which
// fails with ErrUnsupportedFormat everywhere else, and one stored under a
// name that is not a snapshot ID of this format. This is how such a manifest
// leaves the repository. One that states another version or has a key this
// build does not know is refused instead, whatever else in it does not decode.
func (r *Repository) Forget(
	ctx context.Context,
	policy ForgetPolicy,
	filter SnapshotFilter,
	opts ...ForgetOption,
) (*ForgetResult, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	if err := policy.validate(); err != nil {
		return nil, err
	}
	if policy.Empty() && len(filter.IDs) == 0 {
		return nil, ErrEmptyPolicy
	}

	cfg := &forgetConfig{loc: time.Local}
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(cfg)
	}
	progress := r.observer(OperationForget, nil)
	progress(ProgressEvent{Phase: PhaseLoad})

	ctx, lock, err := r.acquire(ctx, !cfg.dryRun, removeUnless(cfg.dryRun))
	if err != nil {
		return nil, err
	}
	defer lock.release(ctx)

	var result *ForgetResult
	if policy.Empty() {
		result, err = r.forgetNamed(ctx, filter)
	} else {
		result, err = r.forgetByPolicy(ctx, policy, filter, cfg.loc)
	}
	if err != nil {
		return nil, err
	}
	result.DryRun = cfg.dryRun
	done := ProgressEvent{Phase: PhaseFinalize, FilesTotal: int64(len(result.Remove))}
	if cfg.dryRun {
		done.FilesDone = done.FilesTotal
		progress(done)
		return result, nil
	}
	if cfg.confirm != nil {
		chosen := make(map[*Snapshot]SnapshotID, len(result.Remove))
		for _, s := range result.Remove {
			chosen[s] = s.ID
		}
		if err := cfg.confirm(result); err != nil {
			return nil, err
		}
		var added []string
		seen := make(map[*Snapshot]bool, len(result.Remove))
		for _, s := range result.Remove {
			id, ok := chosen[s]
			if !ok || s.ID != id || seen[s] {
				added = append(added, string(s.ID))
			}
			seen[s] = true
		}
		if len(added) > 0 {
			return nil, fmt.Errorf("forget: the confirmation added snapshots the policy did not choose: %s",
				strings.Join(added, ", "))
		}
	}

	// A failed removal does not stop the others, an expired lock does; Forget
	// still fails.
	var errs []error
	for _, s := range result.Remove {
		err := r.deleteSnapshot(ctx, s.ID)
		if errors.Is(err, errLockExpired) {
			// The removals made so far stay removed before a prune that takes
			// over the stale lock sweeps their objects. Syncing deletes
			// nothing, and the lock's context is cancelled by now.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockDropTimeout)
			defer cancel()
			if syncErr := r.backend.Sync(cleanup); syncErr != nil {
				errs = append(errs, fmt.Errorf("failed to sync snapshot removals: %w", syncErr))
			}
			return nil, fmt.Errorf("forget: %w", errors.Join(append(errs, err)...))
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		done.FilesDone++
	}
	// A removed snapshot has to stay removed before a prune sweeps its
	// objects, so the removals are durable before Forget returns.
	if err := r.backend.Sync(ctx); err != nil {
		return nil, fmt.Errorf("forget: failed to sync snapshot removals: %w", err)
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("forget: %w", errors.Join(errs...))
	}
	progress(done)
	return result, nil
}

// forgetByPolicy picks what policy keeps and removes among the snapshots that
// filter matches. A snapshot whose root tree no index lists in a stored pack
// restores nothing. A rule that counted it would give it the place of a
// snapshot that restores and remove that one, so no rule sees it. It is kept
// all the same and listed in MissingTree: the tree may come back with its
// pack or with a rebuilt index, and removing what is damaged is the user's
// call, by ID.
//
// Only the root tree is looked up: a snapshot that lost a tree below its root,
// or a chunk, counts like any other, and Check alone finds it. The lookup
// needs the tree index, so a policy run fails, a dry run too, when the index
// does not load, and removes nothing.
func (r *Repository) forgetByPolicy(
	ctx context.Context, policy ForgetPolicy, filter SnapshotFilter, loc *time.Location,
) (*ForgetResult, error) {
	all, roots, err := r.matchSnapshots(ctx, filter)
	if err != nil {
		return nil, err
	}
	_, trees := r.stores()
	if len(all) > 0 {
		// One load serves every lookup below. Without the index no rule can
		// tell which snapshot restores, so a load that fails stops the run.
		if _, err := trees.index.load(ctx); err != nil {
			return nil, fmt.Errorf("forget: failed to load the tree index: %w", err)
		}
	}
	var snapshots, missing []*Snapshot
	for _, s := range all {
		_, _, err := trees.locate(ctx, roots[s.ID])
		switch {
		case errors.Is(err, ErrMissingTree):
			missing = append(missing, s)
		case err != nil:
			return nil, fmt.Errorf("forget: snapshot %s: %w", s.ID, err)
		default:
			snapshots = append(snapshots, s)
		}
	}
	result := applyForgetPolicy(snapshots, policy, loc, r.now())
	if err := checkSeriesKept(snapshots, result); err != nil {
		return nil, err
	}
	for _, s := range missing {
		result.KeepReasons[s.ID] = []string{reasonMissingTree}
	}
	result.Keep = append(result.Keep, missing...)
	sortNewestFirst(result.Keep)
	result.MissingTree = missing
	return result, nil
}

// forgetNamed selects the snapshots in filter.IDs for removal, loading only
// their manifests. The other filter fields still narrow the healthy ones.
func (r *Repository) forgetNamed(ctx context.Context, filter SnapshotFilter) (*ForgetResult, error) {
	rest := filter
	rest.IDs = nil
	result := &ForgetResult{}
	seen := make(map[SnapshotID]bool, len(filter.IDs))
	for _, id := range filter.IDs {
		full, err := r.resolveID(ctx, id)
		if err != nil {
			return nil, err
		}
		if seen[full] {
			continue
		}
		seen[full] = true
		if !isHexSnapshotID(string(full)) {
			result.Remove = append(result.Remove, &Snapshot{ID: full})
			continue
		}
		m, err := r.loadManifest(ctx, full)
		if errors.Is(err, ErrCorruptManifest) || errors.Is(err, errManifestUndecodable) || errors.Is(err, errTooLarge) {
			result.Remove = append(result.Remove, &Snapshot{ID: full})
			continue
		}
		if err != nil {
			return nil, err
		}
		if s := manifestToSnapshot(m); rest.Match(s) {
			result.Remove = append(result.Remove, s)
		}
	}
	sortNewestFirst(result.Remove)
	return result, nil
}

// pruneConfig holds configuration for a Prune call.
type pruneConfig struct{ dryRun bool }

// PruneOption configures a Prune call.
type PruneOption func(*pruneConfig)

// WithPruneDryRun makes Prune report what would be removed without deleting
// anything.
func WithPruneDryRun() PruneOption { return func(c *pruneConfig) { c.dryRun = true } }

// Prune deletes the packs that hold no object a snapshot references, and the
// packs no index lists. From a pack that holds both it copies the referenced
// objects into a new pack and deletes the old one: every such tree pack, and
// data packs, those with the largest unused share first, until at most 5% of
// the object bytes in the repository are unused. An object that does not
// open while it is copied fails the call with nothing deleted.
//
// It deletes nothing when a snapshot references an object no index lists:
// the error names RebuildIndex, which restores the index from the packs.
// A backend that implements [Leftovers] first removes the temporary files of
// cut-off writes. Pass WithPruneDryRun to report what would be removed without
// deleting anything. A dry run whose load of the data index finds a lost pack still
// stores the lost-pack marker, the one object it may write.
func (r *Repository) Prune(ctx context.Context, opts ...PruneOption) (*PruneResult, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	cfg := &pruneConfig{}
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(cfg)
	}
	progress := r.observer(OperationPrune, nil)
	progress(ProgressEvent{Phase: PhaseLoad})

	ctx, lock, err := r.acquire(ctx, true, removeUnless(cfg.dryRun))
	if err != nil {
		return nil, err
	}
	defer lock.release(ctx)

	if l, ok := r.backend.(Leftovers); ok && !cfg.dryRun {
		if err := l.RemoveTemp(ctx); err != nil {
			return nil, fmt.Errorf("gc: remove temporary files: %w", err)
		}
	}
	manifests, err := r.readManifests(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("gc: failed to list manifests: %w", err)
	}
	return r.runGC(ctx, manifests, cfg.dryRun, progress)
}

// rebuildIndexConfig holds configuration for a RebuildIndex call.
type rebuildIndexConfig struct{}

// RebuildIndexOption configures a RebuildIndex call. No option exists yet: the type is there so
// that one can be added without changing the signature of RebuildIndex.
type RebuildIndexOption func(*rebuildIndexConfig)

// RebuildIndex replaces the index of the repository with what the stored
// packs say about themselves: every pack is read whole, a new index is
// written and the old index objects are deleted. It is the repair for a lost
// or damaged index object, which Check and Prune report. It needs the
// repository to itself, like Prune.
//
// A pack whose own table does not open is named in the result. The new index
// lists in it what the old one did, so a rebuild never loses a blob the old
// index could locate, except for the blobs a pack that opens holds as well:
// those are read from there.
func (r *Repository) RebuildIndex(ctx context.Context, _ ...RebuildIndexOption) (*RebuildIndexResult, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	ctx, lock, err := r.acquire(ctx, true, accessRemove)
	if err != nil {
		return nil, err
	}
	defer lock.release(ctx)

	return r.runRebuildIndex(ctx)
}

// exportConfig holds configuration for an Export call.
type exportConfig struct{}

// ExportOption configures an Export call. No option exists yet: the type is there so
// that one can be added without changing the signature of Export.
type ExportOption func(*exportConfig)

// Export writes one snapshot to w as an uncompressed tar archive in the PAX
// format, which carries each mtime to the nanosecond. snapshotID
// is a full snapshot ID or a unique prefix.
func (r *Repository) Export(ctx context.Context, snapshotID SnapshotID, w io.Writer, _ ...ExportOption) error {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	ctx, lock, err := r.acquire(ctx, false, accessRead)
	if err != nil {
		return err
	}
	defer lock.release(ctx)

	id, err := r.resolveID(ctx, snapshotID)
	if err != nil {
		return err
	}
	return r.runExport(ctx, id, w)
}

// importConfig holds configuration for an Import call.
type importConfig struct{}

// ImportOption configures an Import call. No option exists yet: the type is there so
// that one can be added without changing the signature of Import.
type ImportOption func(*importConfig)

// Import reads an archive from reader and re-indexes it. The archive is a
// plain tar as Export writes it, or that tar gzip-compressed; Import tells
// the two apart by sniffing the first bytes.
// It fails when the snapshot the archive names is already in the
// repository, so an import never replaces a snapshot.
func (r *Repository) Import(ctx context.Context, reader io.Reader, _ ...ImportOption) (*Snapshot, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	ctx, lock, err := r.acquire(ctx, false, accessWrite)
	if err != nil {
		return nil, err
	}
	defer lock.release(ctx)

	m, err := r.runImport(ctx, reader, r.writeSession())
	if err != nil {
		return nil, err
	}
	return manifestToSnapshot(m), nil
}

// verifyConfig holds configuration for a Verify call.
type verifyConfig struct{}

// VerifyOption configures a Verify call. No option exists yet: the type is there so
// that one can be added without changing the signature of Verify.
type VerifyOption func(*verifyConfig)

// Verify checks one snapshot: manifest, tree and every chunk.
// snapshotID is a full snapshot ID or a unique prefix.
func (r *Repository) Verify(ctx context.Context, snapshotID SnapshotID, _ ...VerifyOption) (*VerifyResult, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	progress := r.observer(OperationVerify, nil)
	progress(ProgressEvent{Phase: PhaseLoad})

	ctx, lock, err := r.acquire(ctx, false, accessRead)
	if err != nil {
		return nil, err
	}
	defer lock.release(ctx)

	id, err := r.resolveID(ctx, snapshotID)
	if err != nil {
		return nil, err
	}
	chunks, trees := r.stores()
	result, err := r.runVerify(ctx, id, chunks, trees, nil, progress)
	if err != nil {
		return result, err
	}
	progress(ProgressEvent{Phase: PhaseFinalize, CurrentPath: string(id)})
	return result, nil
}

// checkConfig holds configuration for a Check call.
type checkConfig struct{ readPacks bool }

// CheckOption configures a Check call.
type CheckOption func(*checkConfig)

// WithCheckReadPacks makes Check read every stored pack whole as well and
// compare the SHA-256 of its bytes with its name. That finds the damage a
// Check without it passes over, since no snapshot reads there: a changed
// blob table, a changed blob no snapshot references, a pack that was cut
// behind its last referenced blob or that grew. It reads every pack of the
// repository a second time.
func WithCheckReadPacks() CheckOption { return func(c *checkConfig) { c.readPacks = true } }

// Check verifies every snapshot in the repository, reading and authenticating
// every object they reference, and compares the index with the packs that are
// stored. An object several snapshots share is read once and what was found
// is reported for each of them. What it finds is in the result; the error is
// for a check that could not run.
func (r *Repository) Check(ctx context.Context, opts ...CheckOption) (*CheckResult, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	var cfg checkConfig
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(&cfg)
	}
	progress := r.observer(OperationCheck, nil)
	progress(ProgressEvent{Phase: PhaseLoad})

	ctx, lock, err := r.acquire(ctx, false, accessRead)
	if err != nil {
		return nil, err
	}
	defer lock.release(ctx)

	// Names, not manifests: a manifest that does not open is a finding of the
	// check, not a reason to stop it.
	var ids []SnapshotID
	err = r.backend.List(ctx, SnapshotFile, func(info BlobInfo) error {
		ids = append(ids, SnapshotID(info.Name))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ark: failed to list snapshots: %w", err)
	}
	slices.Sort(ids)
	slices.Reverse(ids)

	_, unreadable, refused, err := r.loadLocks(ctx)
	if err = cmp.Or(err, refused); err != nil {
		return nil, err
	}
	result := &CheckResult{SnapshotsChecked: int64(len(ids))}
	for _, name := range unreadable {
		result.Warnings = append(
			result.Warnings,
			fmt.Sprintf(
				"lock %s does not open and is ignored, Unlock with WithUnlockForce removes it unless a feature this build does not know refuses that",
				name,
			),
		)
	}
	if l, ok := r.backend.(Leftovers); ok {
		locks := LockFile.String() + "/"
		err := l.ListAside(ctx, func(p string) error {
			// Another process's lock refresh moves its lock aside for a moment.
			if strings.HasPrefix(p, locks) {
				return nil
			}
			orig := path.Join(path.Dir(p), strings.TrimPrefix(path.Base(p), ".ark-old-"))
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"aside file %s holds an earlier copy of %s; if %s is missing, restore it in the repository: mv %s %s",
				p, orig, orig, p, orig))
			return nil
		})
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("aside files not fully listed: %v", err))
		}
	}
	// One pair of stores for the check: the indexes load once and a tree pack
	// several snapshots share is fetched once.
	chunks, trees := r.stores()
	stores := []*objectStore{chunks, trees}
	for _, s := range stores {
		s.suspects = make(map[string][]packEntry)
		if err := s.checkPacks(ctx, result); err != nil {
			return nil, err
		}
	}
	// ponytail: one verdict per chunk of the repository stays in memory, about
	// 60 bytes each. Verify the union of all references pack by pack and keep
	// only the failures once a repository is too large for that.
	settled := make(map[[sha256.Size]byte]chunkVerdict)
	for i, id := range ids {
		// The inner verify reports as check, counters restart per snapshot.
		vr, err := r.runVerify(ctx, id, chunks, trees, settled, func(e ProgressEvent) {
			e.FilesDone, e.FilesTotal = int64(i), int64(len(ids))
			progress(e)
		})
		if ctx.Err() != nil {
			return nil, ctx.Err() //nolint:wrapcheck // the caller's own cancellation
		}
		progress(ProgressEvent{
			Phase: PhaseFetch, CurrentPath: string(id), FilesDone: int64(i + 1), FilesTotal: int64(len(ids)),
		})
		if errors.Is(err, ErrUnsupportedFormat) {
			// Not a finding: a build that does not read what is stored
			// cannot say whether it is sound.
			return nil, fmt.Errorf("check: snapshot %s: %w", id, err)
		}
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("snapshot %s: %v", id, err))
			continue
		}
		for _, c := range vr.MissingChunks {
			result.Errors = append(result.Errors, fmt.Sprintf("snapshot %s: missing chunk %s", id, c))
		}
		for _, c := range vr.CorruptChunks {
			result.Errors = append(result.Errors, fmt.Sprintf("snapshot %s: corrupt chunk %s", id, c))
		}
		for _, b := range vr.BrokenEntries {
			result.Errors = append(result.Errors, fmt.Sprintf("snapshot %s: %s", id, b))
		}
	}
	for _, s := range stores {
		if err := s.checkSuspects(ctx, result); err != nil {
			return nil, err
		}
	}
	if cfg.readPacks {
		var read int64
		for _, s := range stores {
			err := s.readPacks(ctx, result, func(pack string, size int) {
				read += int64(size)
				// No total: the packs are not counted, and one of the
				// snapshots would read as this pass being finished.
				progress(
					ProgressEvent{Phase: PhaseFetch, CurrentPath: pack, FilesDone: int64(len(ids)), BytesDone: read},
				)
			})
			if err != nil {
				return nil, err
			}
		}
	}
	progress(ProgressEvent{Phase: PhaseFinalize, FilesDone: int64(len(ids)), FilesTotal: int64(len(ids))})
	return result, nil
}

// WalkOption configures a Walk call. No option exists yet; the parameter is
// there so one can be added without breaking a caller.
type WalkOption func(*walkConfig)

type walkConfig struct{}

// Walk calls fn for every entry of a snapshot in tree order, parents before
// children, without materialising the list. snapshotID is a full snapshot
// ID or a unique prefix. An error from fn ends the walk and is returned.
//
// Directory paths carry a trailing slash, the way tar names them; every other
// entry carries the plain path a Source yielded. A snapshot whose source
// yielded its root directory starts with that entry, under the path "./".
func (r *Repository) Walk(
	ctx context.Context,
	snapshotID SnapshotID,
	fn func(FileInfo) error,
	opts ...WalkOption,
) error {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	ctx, lock, err := r.acquire(ctx, false, accessRead)
	if err != nil {
		return err
	}
	defer lock.release(ctx)

	id, err := r.resolveID(ctx, snapshotID)
	if err != nil {
		return err
	}
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return err
	}
	_, trees := r.stores()
	cache := newNodeCache(treeNodeCacheEntries)
	return walkEntries(ctx, func(hash string) (*treeNode, error) {
		return cache.load(hash, func() (*treeNode, error) { return loadTreeNode(ctx, trees, hash) })
	}, m, fn)
}

// walkEntries is the walk of Repository.Walk and Reader.Walk over the tree
// nodes of m, read through load. It checks ctx before every call of fn, so a
// walk over cached nodes ends on cancellation too.
func walkEntries(
	ctx context.Context,
	load func(hash string) (*treeNode, error),
	m *manifest,
	fn func(FileInfo) error,
) error {
	call := fn
	fn = func(fi FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return call(fi)
	}
	root, stored, err := snapshotRoot(load, m)
	if err != nil {
		return fmt.Errorf("walk: %w", err)
	}
	if stored {
		if err := fn(root.fileInfo(walkRootPath)); err != nil {
			return err
		}
	}
	return walkTree(load, root.TreeHash, func(e fileEntry) error {
		if e.Type == FileTypeHardlink {
			var err error
			if e.Size, err = linkSize(load, root.TreeHash, e.LinkDest); err != nil {
				return fmt.Errorf("walk: hardlink %s: %w", e.Path, err)
			}
		}
		return fn(e.FileInfo)
	})
}

// Close cancels the calls in progress, closes the Readers still open, waits
// until those calls have returned, then releases the resources held by the
// repository and closes the backend. A backup it stops first lists the packs
// it stored, which can take up to 30 seconds. A call it stops returns an
// error that wraps [context.Canceled] or [fs.ErrClosed]. Every call on the
// Repository, its Readers and their file systems after Close returns an error
// that wraps [fs.ErrClosed]. A second Close returns nil.
//
// Close must not be called from a callback of a running call, such as a
// Source, a Sink, a progress observer or the fn of a Walk: it would wait for
// the call that runs it and never return.
func (r *Repository) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	halt := r.halt
	readers := slices.Collect(maps.Keys(r.readers))
	r.mu.Unlock()
	if halt != nil {
		halt()
	}
	for _, rd := range readers {
		_ = rd.Close()
	}
	r.ops.Wait()
	r.codec.Close()
	return r.backend.Close()
}

// Match returns true if the snapshot matches all non-zero fields of f.
// IDs are compared verbatim; Snapshots resolves prefixes before calling this.
func (f SnapshotFilter) Match(s *Snapshot) bool {
	if len(f.IDs) > 0 && !slices.Contains(f.IDs, s.ID) {
		return false
	}
	if f.Source != "" && s.SourceName != f.Source {
		return false
	}
	if f.Type != "" && s.SourceType != f.Type {
		return false
	}
	if f.Host != "" && s.Host != f.Host {
		return false
	}
	for k, v := range f.Labels {
		if got, ok := s.Labels[k]; !ok || got != v {
			return false
		}
	}
	if !f.Before.IsZero() && !s.CreatedAt.Before(f.Before) {
		return false
	}
	if !f.After.IsZero() && s.CreatedAt.Before(f.After) {
		return false
	}
	if len(f.Tags) > 0 {
		tagSet := make(map[string]struct{}, len(s.Tags))
		for _, t := range s.Tags {
			tagSet[t] = struct{}{}
		}
		for _, ft := range f.Tags {
			if _, ok := tagSet[ft]; !ok {
				return false
			}
		}
	}
	return true
}

package ark

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/user"
	"sort"
	"sync"
	"time"
)

// Lock timings. A lock is refreshed every lockRefreshInterval
// and counts as stale once it is lockStaleAge old, so a holder that stops
// refreshing is reclaimed after five missed refreshes. An operation whose own
// lock has not refreshed within lockRefreshTimeout gives up rather than keep
// writing under a lock others may already treat as stale.
const lockStaleAge = 30 * time.Minute

// lockRefreshInterval is how often a held lock rewrites its object,
// lockRefreshTimeout how long it may go without, lockCheckInterval how often
// its age is checked against that and lockDropTimeout how long removing it
// after an operation or a failed attempt may take, as may the other cleanups
// that outlive a cancelled operation. Like lockSettleDelay they are variables
// so the test binary can shorten them; nothing outside the package can.
var (
	lockRefreshInterval = 5 * time.Minute
	lockRefreshTimeout  = 22*time.Minute + 30*time.Second
	lockCheckInterval   = time.Second
	lockDropTimeout     = time.Minute
)

// lockSettleDelay is the pause between publishing our own lock and re-reading
// the namespace, long enough for a concurrent writer's Put to become visible.
// It is a variable so the test binary can shorten it; nothing outside the
// package can.
var lockSettleDelay = defaultLockSettleDelay

const defaultLockSettleDelay = 200 * time.Millisecond

// LockEventKind says what happened to a lock, see LockEvent. Its value is
// the kind's name.
type LockEventKind string

// The lock events WithLockEvent reports.
const (
	// LockAcquired: the operation holds its lock and starts.
	LockAcquired LockEventKind = "acquired"
	// LockRejected: an attempt found conflicting locks and backed off. Under
	// WithLockWait every attempt reports one.
	LockRejected LockEventKind = "rejected"
	// LockReleased: the operation is done, its lock object is about to be
	// deleted.
	LockReleased LockEventKind = "released"
	// LockLeftOver: deleting this repository's lock object failed, after a
	// release, an attempt that backed off or a lock write that failed. The
	// object may be left behind, a failed write may also have stored none; one
	// that is left blocks others until it is stale or Unlock removes it.
	LockLeftOver LockEventKind = "left-over"
)

// LockEvent is one change of a lock this repository takes, see WithLockEvent.
type LockEvent struct {
	Kind      LockEventKind
	Exclusive bool // the class of this repository's lock
	// LockID names this repository's lock object, as Locks lists it. It is
	// empty on a rejection found before the object was written.
	LockID string
	// Holders are the conflicting locks a rejected attempt listed, nil on
	// every other kind.
	Holders []LockInfo
}

// reportLock calls the repository's lock hook, if any.
func (r *Repository) reportLock(ev LockEvent) {
	if r.lockEvent != nil {
		r.lockEvent(ev)
	}
}

// lockObject is the JSON body of a lock, frozen by the v1 format. The three
// ids are 32 bits on every build, so a lock reads the same where int has 32
// bits as where it has 64.
type lockObject struct {
	Time      time.Time `json:"time"`
	Exclusive bool      `json:"exclusive"`
	Hostname  string    `json:"hostname"`
	Username  string    `json:"username"`
	PID       uint32    `json:"pid"`
	UID       uint32    `json:"uid"`
	GID       uint32    `json:"gid"`
}

// LockInfo describes one lock object in the repository.
//
// PID is the stored process ID, 0 to 4294967295.
type LockInfo struct {
	ID        string
	Time      time.Time
	Exclusive bool
	Hostname  string
	Username  string
	PID       uint32
	Stale     bool
}

// newLockObject fills in the identity of this process.
func newLockObject(now time.Time, exclusive bool) lockObject {
	host, _ := os.Hostname()
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	return lockObject{
		Time:      now.UTC(),
		Exclusive: exclusive,
		Hostname:  host,
		Username:  name,
		// The 32 bits of each id, as a tree node stores an owner: an id above
		// the positive range of a 32-bit int is a negative int of the same
		// bits, and the -1 of a platform without user IDs is 4294967295.
		PID: uint32(os.Getpid()),
		UID: uint32(os.Getuid()),
		GID: uint32(os.Getgid()),
	}
}

// stale reports whether the lock may be ignored and removed: once it is
// lockStaleAge old, whatever host wrote it. Host name and pid do not identify
// a process across PID namespaces, so they never make a lock stale.
func (l lockObject) stale(now time.Time) bool {
	return now.Sub(l.Time) >= lockStaleAge
}

func (l lockObject) info(id string, now time.Time) LockInfo {
	return LockInfo{
		ID:        id,
		Time:      l.Time,
		Exclusive: l.Exclusive,
		Hostname:  l.Hostname,
		Username:  l.Username,
		PID:       l.PID,
		Stale:     l.stale(now),
	}
}

// putLock seals a lock object and writes it under name.
func (r *Repository) putLock(ctx context.Context, name string, l lockObject) error {
	l.Hostname, l.Username = StoredString(l.Hostname), StoredString(l.Username)
	data, err := json.Marshal(l)
	if err != nil {
		return fmt.Errorf("lock: failed to marshal: %w", err)
	}
	return r.putSealed(ctx, Handle{Type: LockFile, Name: name}, data)
}

// loadLocks reads every lock object in the repository, newest first.
//
// A zero-byte object is another writer's Put in flight, not a lock, and is
// skipped; so is one whose tag does not verify, which would otherwise block
// the repository forever. Those are returned by name for the warnings, and so
// is a zero-byte object named older than lockStaleAge or not named like a
// lock: that is a truncated lock (or, briefly, a refresh in flight on a
// backend whose Put is not atomic).
//
// Any other failed read is returned, unless the object is gone by then: a
// lock that could not be read may be one that conflicts, and passing over it
// would let a prune delete what a running backup needs.
//
// A lock whose tag verifies and that this build does not read is not skipped:
// one under a format byte or with a JSON key it does not know, or whose JSON
// does not decode. Only a holder of the key wrote it, and what it guards is
// unknown here. It is returned by name like the others and as refused, the
// ErrUnsupportedFormat of the first one, which stops every caller but Unlock.
// Its time is not read, so it never counts as stale.
func (r *Repository) loadLocks(ctx context.Context) (
	locks map[string]lockObject, unreadable []string, refused, err error,
) {
	now := r.now()
	var names []string
	err = r.backend.List(ctx, LockFile, func(info BlobInfo) error {
		if info.Size == 0 {
			if t, ok := idTime(info.Name); !ok || now.Sub(t) >= lockStaleAge {
				unreadable = append(unreadable, info.Name)
			}
			return nil
		}
		names = append(names, info.Name)
		return nil
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("lock: failed to list locks: %w", err)
	}

	locks = make(map[string]lockObject, len(names))
	for _, name := range names {
		l, err := r.loadLock(ctx, name)
		switch {
		case errors.Is(err, ErrObjectNotFound):
			continue // released since the listing
		case errors.Is(err, ErrUnsupportedFormat) && refused == nil:
			refused = fmt.Errorf(
				"%w; a forced unlock removes it with every other lock, so no operation of any build may be running; "+
					"where the features object names one this build does not know, only a build that knows it may unlock",
				err,
			)
			fallthrough
		case errors.Is(err, ErrUnsupportedFormat), errors.Is(err, errSealBroken):
			unreadable = append(unreadable, name)
			continue
		case err != nil:
			// A body that breaks off while its holder deletes the object is
			// a release too, not a lock that may conflict.
			if ok, xerr := r.backend.Exists(ctx, Handle{Type: LockFile, Name: name}); xerr == nil && !ok {
				continue
			}
			return nil, nil, nil, err
		}
		locks[name] = l
	}
	return locks, unreadable, refused, nil
}

// loadLock reads and opens one lock. One whose tag verifies and whose JSON
// does not decode is ErrUnsupportedFormat, like one with an unknown key: no
// torn write authenticates, so a holder of the key stored it that way.
func (r *Repository) loadLock(ctx context.Context, name string) (lockObject, error) {
	data, err := r.getSealed(ctx, Handle{Type: LockFile, Name: name})
	if err != nil {
		return lockObject{}, err
	}
	var l lockObject
	if err := decodeStrict("lock "+name, data, &l); err != nil {
		if errors.Is(err, ErrUnsupportedFormat) {
			return lockObject{}, err
		}
		return lockObject{}, fmt.Errorf("%w: lock %s does not decode: %w", ErrUnsupportedFormat, name, err)
	}
	if l.Hostname, err = loadedString(l.Hostname); err == nil {
		l.Username, err = loadedString(l.Username)
	}
	if err != nil {
		return lockObject{}, fmt.Errorf("%w: lock %s does not decode: %w", ErrUnsupportedFormat, name, err)
	}
	l.Time = l.Time.UTC()
	return l, nil
}

// conflict returns the locks that block a new one of this class, sorted by
// name, or nil when none does. An exclusive lock needs an empty namespace; a
// shared lock only needs no exclusive holder. Stale locks are ignored, ours is
// skipped by name.
func conflict(locks map[string]lockObject, own string, exclusive bool, now time.Time) []LockInfo {
	names := make([]string, 0, len(locks))
	for name := range locks {
		names = append(names, name)
	}
	sort.Strings(names) // a stable answer beats whichever the map yields first

	var held []LockInfo
	for _, name := range names {
		if name == own {
			continue
		}
		l := locks[name]
		if !exclusive && !l.Exclusive {
			continue
		}
		if info := l.info(name, now); !info.Stale {
			held = append(held, info)
		}
	}
	return held
}

// lockedError wraps ErrRepoLocked with the holder's identity, so an operator
// reading the message knows which process to look at.
func lockedError(h LockInfo, now time.Time) error {
	return fmt.Errorf("%w: %s lock held by %s pid %d for %s",
		ErrRepoLocked, lockClass(h.Exclusive), h.Hostname, h.PID, now.Sub(h.Time).Round(time.Second))
}

// lockClass names the class of a lock.
func lockClass(exclusive bool) string {
	if exclusive {
		return "exclusive"
	}
	return "shared"
}

// repoLock is a held lock. Its refresh goroutine keeps the object young, its
// watch goroutine cancels the operation's context once the object is too old.
type repoLock struct {
	repo      *Repository
	name      string
	exclusive bool
	obj       lockObject      // as first written; a refresh changes only Time
	timeout   time.Duration   // lockRefreshTimeout when the lock was taken
	ctx       context.Context // the operation's
	cancel    context.CancelFunc
	done      chan struct{} // closed when keepAlive returns

	abortOnce sync.Once
	expired   chan struct{} // closed by abort

	mu sync.Mutex
	// stored is the time the stored lock object carries, which the others
	// count its age from; started is when its write began, on the monotonic
	// clock, which goes on counting while a refresh hangs or the wall clock
	// steps back.
	stored, started time.Time
	gaveUp          bool // release stopped waiting for a hung refresh

	// noWrite is set on the lock of an operation that only reads, in a
	// repository that names a feature this build would need to write.
	noWrite error
}

// acquire takes a lock of the requested class and returns it together with a
// context that is cancelled when refreshing fails for lockRefreshTimeout.
// a says what the operation does beside taking this lock: one that writes is
// refused in a repository whose features object names a feature to write that
// this build does not know, one that removes also where it names such a
// feature to remove. One that only reads runs there, and checkLock refuses
// what it tries to store after all.
//
// The protocol is list, put, wait, list again: the second listing catches a
// writer whose Put was not yet visible during the first, and both sides then
// back off, so no pair of conflicting locks survives.
func (r *Repository) acquire(ctx context.Context, exclusive bool, a access) (context.Context, *repoLock, error) {
	deadline := r.now().Add(r.lockWait)
	for attempt := 0; ; attempt++ {
		lockCtx, l, err := r.tryAcquire(ctx, exclusive, a)
		if err == nil {
			return lockCtx, l, nil
		}
		left := deadline.Sub(r.now())
		if !errors.Is(err, ErrRepoLocked) || left <= 0 {
			return nil, nil, err
		}
		if waitErr := sleepCtx(ctx, min(lockBackoff(attempt), left)); waitErr != nil {
			return nil, nil, waitErr
		}
	}
}

// Backoff bounds for a waiting acquire, so a queue of waiters spreads out
// instead of hammering the backend. With jitter a sleep lasts up to twice the
// bound; acquire never sleeps past its deadline.
const (
	lockBackoffFloor = 500 * time.Millisecond
	lockBackoffMax   = 8 * time.Second
)

// lockBackoff doubles the wait with every failed attempt, up to lockBackoffMax,
// and adds a random jitter of up to that wait, so waiters that collided do not
// retry in lockstep. The shift is capped so a long wait never overflows into a
// zero or negative delay.
func lockBackoff(attempt int) time.Duration {
	d := min(lockBackoffFloor<<min(attempt, 16), lockBackoffMax)
	return d + rand.N(d) //nolint:gosec // jitter, not a secret
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // the caller's own cancellation
	case <-t.C:
		return nil
	}
}

// lockNow reads the repository clock without its monotonic part. Lock ages
// are wall clock differences, as the others compute them: a monotonic reading
// would not count the time a suspended host slept.
func (r *Repository) lockNow() time.Time { return r.now().Round(0) }

func (r *Repository) tryAcquire(
	ctx context.Context, exclusive bool, a access,
) (context.Context, *repoLock, error) {
	now := r.lockNow()

	locks, unreadable, refused, err := r.loadLocks(ctx)
	if err = cmp.Or(err, refused); err != nil {
		return nil, nil, err
	}
	for _, name := range unreadable {
		r.logger.WarnContext(
			ctx,
			"ignoring a lock that does not open, Unlock with WithUnlockForce removes it unless a feature this build does not know refuses that",
			"lock",
			name,
		)
	}
	if held := conflict(locks, "", exclusive, now); held != nil {
		err := lockedError(held[0], now)
		r.reportLock(LockEvent{Kind: LockRejected, Exclusive: exclusive, Holders: held})
		return nil, nil, err
	}

	name, started, obj := generateID(now), time.Now(), newLockObject(now, exclusive)
	if err := r.putLock(ctx, name, obj); err != nil {
		// A put that failed may still have stored the object.
		r.dropLock(ctx, name, exclusive)
		return nil, nil, err
	}
	stored := now

	if err := sleepCtx(ctx, lockSettleDelay); err != nil {
		r.dropLock(ctx, name, exclusive)
		return nil, nil, err
	}

	locks, _, refused, err = r.loadLocks(ctx)
	if err = cmp.Or(err, refused); err != nil {
		r.dropLock(ctx, name, exclusive)
		return nil, nil, err
	}
	now = r.lockNow()
	if held := conflict(locks, name, exclusive, now); held != nil {
		err := lockedError(held[0], now)
		gone := r.removeLock(ctx, name)
		r.reportLock(LockEvent{Kind: LockRejected, Exclusive: exclusive, LockID: name, Holders: held})
		if !gone {
			r.reportLock(LockEvent{Kind: LockLeftOver, Exclusive: exclusive, LockID: name})
		}
		return nil, nil, err
	}

	// A build that turns a feature on stores the features object under the
	// exclusive lock, so a read after the second listing sees it: a handle
	// that stays open learns of it here, not only in Open.
	gate, err := checkFeatures(ctx, r.backend, r.codec, r.key)
	if err == nil {
		err = gate.refuse(a)
	}
	if err != nil {
		r.dropLock(ctx, name, exclusive)
		return nil, nil, err
	}

	if age := r.lockNow().Sub(stored); age >= lockRefreshTimeout {
		r.dropLock(ctx, name, exclusive)
		return nil, nil, fmt.Errorf("lock: acquiring took %s, others may treat the lock as stale", age)
	}

	lockCtx, cancel := context.WithCancel(ctx)
	l := &repoLock{
		repo: r, name: name, exclusive: exclusive, obj: obj, timeout: lockRefreshTimeout,
		ctx: lockCtx, cancel: cancel, done: make(chan struct{}), expired: make(chan struct{}),
		stored: stored, started: started, noWrite: gate.write,
	}
	go l.keepAlive(lockCtx)
	go l.watch(lockCheckInterval)
	r.reportLock(LockEvent{Kind: LockAcquired, Exclusive: exclusive, LockID: name})
	return context.WithValue(lockCtx, heldLockKey{}, l), l, nil
}

type heldLockKey struct{}

// errLockExpired is what a write or delete returns when the lock of its
// operation reached the timeout.
var errLockExpired = errors.New("ark: the lock went unrefreshed past its timeout, others may treat it as stale")

// checkLock fails when the lock the operation holds through ctx reached its
// timeout, and aborts the operation then. Every index, manifest, key file or
// lost-pack marker write and every delete calls it first: the watch sees a
// suspend only on its next tick, and a write before that would land after a
// prune may have taken over the stale lock. It reads the lock's own clock,
// never the backend. Pack writes go unchecked: an orphan pack is what the
// next prune collects. A request already in flight it cannot stop.
//
// It also fails under the lock of an operation that only reads, in a
// repository that requires a feature to write: the lost-pack marker is the
// one object such an operation would store.
func checkLock(ctx context.Context) error {
	l, ok := ctx.Value(heldLockKey{}).(*repoLock)
	if !ok {
		return nil
	}
	if l.expire() {
		return errLockExpired
	}
	return l.noWrite
}

// keepAlive rewrites the lock object every lockRefreshInterval. It never
// refreshes a lock whose timeout has passed: others may already have broken
// it, and a new object would hand it back to an operation that is about to
// abort.
func (l *repoLock) keepAlive(ctx context.Context) {
	defer close(l.done)
	defer l.removeAbandoned()

	t := time.NewTicker(lockRefreshInterval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// select picks either case once both are ready
		if ctx.Err() != nil {
			return
		}

		// One reading serves the check and the object: a second one could
		// land after a suspend and store the time the host slept.
		start, now, obj := time.Now(), l.repo.lockNow(), l.obj
		if l.expireAt(now, start) {
			return
		}
		obj.Time = now.UTC()
		if err := l.repo.putLock(ctx, l.name, obj); err != nil {
			l.repo.logger.WarnContext(ctx, "lock refresh failed", "lock", l.name, "error", err)
			continue
		}
		l.mu.Lock()
		l.stored, l.started = now, start
		l.mu.Unlock()
	}
}

// watch aborts the operation once its lock object reaches the timeout, until
// keepAlive returns. It never waits on the backend, so it fires while a
// refresh hangs, also after release. It checks every lockCheckInterval
// because tickers stop while a host is suspended: after a resume only the
// next check sees the time slept on the wall clock.
func (l *repoLock) watch(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-t.C:
		}
		if l.expire() {
			return
		}
	}
}

// expire aborts the operation and reports true when the stored lock object
// is the timeout old: by the wall clock, which counts the time a suspended
// host slept, or by the monotonic one since its write began.
func (l *repoLock) expire() bool {
	return l.expireAt(l.repo.lockNow(), time.Now())
}

// expireAt is expire for readings of the repository clock (now, without its
// monotonic part) and of the monotonic one (start) taken by the caller.
func (l *repoLock) expireAt(now, start time.Time) bool {
	l.mu.Lock()
	since := max(now.Sub(l.stored), start.Sub(l.started))
	l.mu.Unlock()
	if since < l.timeout {
		return false
	}
	l.abort(since)
	return true
}

// left is how long the lock goes on before it reaches its timeout.
func (l *repoLock) left() time.Duration {
	now, start := l.repo.lockNow(), time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.timeout - max(now.Sub(l.stored), start.Sub(l.started))
}

// stopOnExpiry calls cancel once the lock reaches its timeout, until ctx ends.
// It checks every interval as watch does, for a call that runs on after the
// operation's cancellation ended keepAlive and with it watch.
func (l *repoLock) stopOnExpiry(ctx context.Context, cancel context.CancelFunc, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.expired:
			cancel()
			return
		case <-t.C:
			l.expire()
		}
	}
}

// abort cancels the operation whose lock went without a refresh for since and
// lets release stop waiting for a refresh in flight. Only the first call
// counts, and it logs only for an operation neither its caller nor a release
// has ended.
func (l *repoLock) abort(since time.Duration) {
	l.abortOnce.Do(func() {
		close(l.expired)
		if l.ctx.Err() == nil {
			l.repo.logger.ErrorContext(l.ctx, "lock could not be refreshed, aborting operation",
				"lock", l.name, "since", since)
		}
		l.cancel()
	})
}

// release stops the refresh goroutine and removes the lock object. It runs
// after the operation, including a cancelled one, so it does not inherit the
// operation's context. A refresh that hangs is waited for only until the lock
// expires; keepAlive removes the object again should that refresh land later.
func (l *repoLock) release(ctx context.Context) {
	l.cancel()
	select {
	case <-l.done:
	case <-l.expired:
		l.mu.Lock()
		l.gaveUp = true
		l.mu.Unlock()
	}
	l.repo.reportLock(LockEvent{Kind: LockReleased, Exclusive: l.exclusive, LockID: l.name})
	l.repo.dropLock(ctx, l.name, l.exclusive)
}

// removeAbandoned deletes the lock object once a refresh returns that release
// gave up waiting for. Release has reported already and its caller may be
// gone, so a failure is only logged.
func (l *repoLock) removeAbandoned() {
	l.mu.Lock()
	gaveUp := l.gaveUp
	l.mu.Unlock()
	if gaveUp {
		l.repo.removeLock(l.ctx, l.name)
	}
}

// dropLock removes our lock object name and reports LockLeftOver when it
// stays behind.
func (r *Repository) dropLock(ctx context.Context, name string, exclusive bool) {
	if !r.removeLock(ctx, name) {
		r.reportLock(LockEvent{Kind: LockLeftOver, Exclusive: exclusive, LockID: name})
	}
}

// removeLock deletes the lock object name and reports whether it is gone.
// The delete outlives a cancelled operation but not lockDropTimeout, so a
// stalled backend cannot hold up the caller. A failure is only logged: the
// lock goes stale and Unlock removes it.
func (r *Repository) removeLock(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockDropTimeout)
	defer cancel()
	if err := r.backend.Delete(ctx, Handle{Type: LockFile, Name: name}); err != nil {
		r.logger.WarnContext(ctx, "failed to remove lock", "lock", name, "error", err)
		return false
	}
	return true
}

// Locks lists the lock objects in the repository, newest first, stale ones
// included.
func (r *Repository) Locks(ctx context.Context) ([]LockInfo, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	locks, _, refused, err := r.loadLocks(ctx)
	if err = cmp.Or(err, refused); err != nil {
		return nil, err
	}
	now := r.now()

	out := make([]LockInfo, 0, len(locks))
	for name, l := range locks {
		out = append(out, l.info(name, now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

// unlockConfig holds the options of an Unlock call.
type unlockConfig struct{ force bool }

// UnlockOption configures an Unlock call.
type UnlockOption func(*unlockConfig)

// WithUnlockForce makes Unlock remove every lock, not only the stale ones. It breaks
// locks that running operations still hold, so the caller has to know that no
// such operation exists.
func WithUnlockForce() UnlockOption { return func(c *unlockConfig) { c.force = true } }

// Unlock removes stale locks and returns how many it removed.
// Pass WithUnlockForce to remove every lock by its listed name without reading it,
// so one that fails to read goes too. Without it a lock this build does not
// read stays, like a held one, and is no error here: Locks returns it.
//
// It removes the locks of others, so it reads the features object first and
// removes nothing when the repository requires a feature this build does not
// know, to remove, to write or at all.
func (r *Repository) Unlock(ctx context.Context, opts ...UnlockOption) (int64, error) {
	ctx, leave, err := r.enter(ctx)
	if err != nil {
		return 0, err
	}
	defer leave()
	cfg := &unlockConfig{}
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(cfg)
	}
	gate, err := checkFeatures(ctx, r.backend, r.codec, r.key)
	if err = cmp.Or(err, gate.refuse(accessRemove)); err != nil {
		return 0, err
	}

	var names []string
	if cfg.force {
		err := r.backend.List(ctx, LockFile, func(info BlobInfo) error {
			names = append(names, info.Name)
			return nil
		})
		if err != nil {
			return 0, fmt.Errorf("lock: failed to list locks: %w", err)
		}
	} else {
		locks, _, _, err := r.loadLocks(ctx)
		if err != nil {
			return 0, err
		}
		now := r.now()
		for name, l := range locks {
			if l.stale(now) {
				names = append(names, name)
			}
		}
	}
	for i, name := range names {
		if err := r.backend.Delete(ctx, Handle{Type: LockFile, Name: name}); err != nil {
			return int64(i), fmt.Errorf("lock: failed to remove %s: %w", name, err)
		}
	}
	return int64(len(names)), nil
}

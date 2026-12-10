package ark_test

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

var errLockReadDown = errors.New("lock read failed in transport")

// lockReadFails fails every Get of a lock object while armed, the way a
// backend whose connection drops does, and counts the lock Gets it sees. With
// armOnPut it arms itself once a lock object is stored.
type lockReadFails struct {
	ark.Backend
	armed, armOnPut atomic.Bool
	gets            atomic.Int32
}

func (b *lockReadFails) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	if h.Type == ark.LockFile {
		b.gets.Add(1)
		if b.armed.Load() {
			return nil, errLockReadDown
		}
	}
	return b.Backend.Get(ctx, h)
}

func (b *lockReadFails) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	err := b.Backend.Put(ctx, h, r)
	if h.Type == ark.LockFile && b.armOnPut.Load() {
		b.armed.Store(true)
	}
	return err
}

// prunable stores two snapshots and forgets the first, so a prune has
// something to delete.
func prunable(t *testing.T, b ark.Backend) *ark.Repository {
	t.Helper()
	repo := openRepo(t, b)
	first := mustBackup(t, repo, smallFiles("one", 4))
	mustBackup(t, repo, smallFiles("two", 4))
	if _, err := repo.Forget(context.Background(), ark.ForgetPolicy{},
		ark.SnapshotFilter{IDs: []ark.SnapshotID{first.ID}}); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	return repo
}

// stored names every object outside locks/.
func stored(t *testing.T, b ark.Backend) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, typ := range []ark.HandleType{
		ark.DataPackFile, ark.TreePackFile, ark.DataIndexFile, ark.TreeIndexFile, ark.SnapshotFile,
	} {
		out[typ.String()] = slices.Sorted(slices.Values(objectNames(t, b, typ)))
	}
	return out
}

func openOn(t *testing.T, b ark.Backend, opts ...ark.Option) *ark.Repository {
	t.Helper()
	repo, err := ark.Open(context.Background(), b, testPassword, opts...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

// TestPruneStopsWhenALockDoesNotRead: a lock that fails to read may be the
// shared lock of a running reader. A prune that passed over it would delete
// what the reader needs, so it stops and deletes nothing.
func TestPruneStopsWhenALockDoesNotRead(t *testing.T) {
	ctx := context.Background()
	b := &lockReadFails{Backend: arkmem.New()}
	repo := prunable(t, b)
	rd, err := openOn(t, b).OpenReader(ctx)
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer rd.Close()

	before := stored(t, b)
	b.armed.Store(true)
	if _, err := repo.Prune(ctx); !errors.Is(err, errLockReadDown) {
		t.Fatalf("Prune beside a lock that fails to read = %v, want the read error", err)
	}
	b.armed.Store(false)
	if after := stored(t, b); !maps.EqualFunc(before, after, slices.Equal) {
		t.Errorf("objects after the stopped prune = %v, want %v", after, before)
	}
	if locks := objectNames(t, b, ark.LockFile); len(locks) != 1 {
		t.Errorf("locks after the stopped prune = %v, want only the reader's", locks)
	}
}

// TestReaderStopsWhenTheExclusiveLockDoesNotRead: a shared lock is never
// taken beside an exclusive one that could not be read.
func TestReaderStopsWhenTheExclusiveLockDoesNotRead(t *testing.T) {
	ctx := context.Background()
	b := &lockReadFails{Backend: arkmem.New()}
	repo := prunable(t, b)

	parked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	pruner := openOn(t, b, ark.WithLockEvent(func(ev ark.LockEvent) {
		if ev.Kind == ark.LockAcquired && ev.Exclusive {
			once.Do(func() { close(parked) })
			<-release
		}
	}))
	pruned := make(chan error, 1)
	go func() {
		_, err := pruner.Prune(ctx)
		pruned <- err
	}()
	<-parked

	b.armed.Store(true)
	rd, err := repo.OpenReader(ctx)
	b.armed.Store(false)
	close(release)
	if err == nil {
		_ = rd.Close()
	}
	if !errors.Is(err, errLockReadDown) {
		t.Errorf("OpenReader beside an exclusive lock that fails to read = %v, want the read error", err)
	}
	if err := <-pruned; err != nil {
		t.Errorf("Prune: %v", err)
	}
}

// TestReadErrorStopsALockWait: a read error is not a conflict, so a wait for
// the lock does not retry it.
func TestReadErrorStopsALockWait(t *testing.T) {
	ctx := context.Background()
	b := &lockReadFails{Backend: arkmem.New()}
	prunable(t, b)
	rd, err := openOn(t, b).OpenReader(ctx)
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer rd.Close()

	repo := openOn(t, b, ark.WithLockWait(time.Minute))
	b.gets.Store(0)
	b.armed.Store(true)
	start := time.Now()
	_, err = repo.Prune(ctx)
	b.armed.Store(false)
	if !errors.Is(err, errLockReadDown) || errors.Is(err, ark.ErrRepoLocked) {
		t.Fatalf("Prune with a lock wait = %v, want the read error", err)
	}
	if n := b.gets.Load(); n != 1 {
		t.Errorf("Prune read a lock %d times, want 1: no retry", n)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Prune returned after %s, want at once", d)
	}
}

// TestReadErrorAfterTheOwnLockDeletesIt: a read error in the second listing
// stops the acquisition, and the lock written before it goes, as for one
// that was refused.
func TestReadErrorAfterTheOwnLockDeletesIt(t *testing.T) {
	ctx := context.Background()
	b := &lockReadFails{Backend: arkmem.New()}
	repo := openRepo(t, b)
	b.armOnPut.Store(true)
	_, err := repo.Backup(ctx, smallFiles("app", 2))
	b.armOnPut.Store(false)
	b.armed.Store(false)
	if !errors.Is(err, errLockReadDown) {
		t.Fatalf("Backup = %v, want the read error of the second listing", err)
	}
	if locks := objectNames(t, b, ark.LockFile); len(locks) != 0 {
		t.Errorf("locks left after the stopped acquisition: %v", locks)
	}
}

// goneLock lists a lock that a Get no longer finds, as one released between
// the listing and the read.
type goneLock struct{ ark.Backend }

func (b goneLock) List(ctx context.Context, typ ark.HandleType, fn func(ark.BlobInfo) error) error {
	if typ == ark.LockFile {
		if err := fn(ark.BlobInfo{Name: "released-since-the-listing", Size: 100}); err != nil {
			return err
		}
	}
	return b.Backend.List(ctx, typ, fn)
}

func TestLockGoneBeforeItsReadIsPassedOver(t *testing.T) {
	ctx := context.Background()
	b := goneLock{arkmem.New()}
	repo := prunable(t, b)
	if _, err := repo.Prune(ctx); err != nil {
		t.Errorf("Prune beside a lock released since the listing: %v", err)
	}
}

// TestLockThatDoesNotDecodeStopsTheOperation: a lock whose tag verifies was
// stored that way by a holder of the key, so one whose JSON does not decode is
// no torn write, and what it guards is unknown. Every operation that takes a
// lock stops, also under a lock wait. The lock never goes stale, since its
// time is not read; only a forced Unlock removes it.
func TestLockThatDoesNotDecodeStopsTheOperation(t *testing.T) {
	const old = `"time":"2026-01-01T00:00:00Z"` // stale long ago, were it read
	for name, body := range map[string]string{
		"not JSON":      `{"exclusive":tru`,
		"another type":  `{` + old + `,"exclusive":"yes"}`,
		"not an object": `[]`,
		"trailing data": `{` + old + `,"exclusive":true}{}`,
		// What a build wrote on a platform without user IDs, before the ids
		// had a range.
		"uid and gid of -1": `{` + old + `,"exclusive":false,"hostname":"h","username":"u","pid":1,"uid":-1,"gid":-1}`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			b := arkmem.New()
			plain := prunable(t, b)
			snaps, err := plain.Snapshots(ctx, ark.SnapshotFilter{})
			if err != nil || len(snaps) != 1 {
				t.Fatalf("Snapshots = %v, %v, want one snapshot", snaps, err)
			}
			id := []ark.SnapshotID{snaps[0].ID}
			h := ark.Handle{Type: ark.LockFile, Name: "crafted"}
			if err := ark.PutObject(ctx, plain, h, []byte(body)); err != nil {
				t.Fatalf("store the lock: %v", err)
			}
			before := stored(t, b)

			repo := openOn(t, b, ark.WithLockWait(time.Minute))
			start := time.Now()
			for op, run := range map[string]func() error{
				"Backup": func() error {
					_, err := repo.Backup(ctx, smallFiles("three", 1))
					return err
				},
				"Prune": func() error {
					_, err := repo.Prune(ctx)
					return err
				},
				"Forget": func() error {
					_, err := repo.Forget(ctx, ark.ForgetPolicy{}, ark.SnapshotFilter{IDs: id})
					return err
				},
				"Forget, dry run": func() error {
					_, err := repo.Forget(ctx, ark.ForgetPolicy{}, ark.SnapshotFilter{IDs: id}, ark.WithForgetDryRun())
					return err
				},
				"OpenReader": func() error {
					rd, err := repo.OpenReader(ctx)
					if err == nil {
						rd.Close()
					}
					return err
				},
				"Locks": func() error {
					_, err := repo.Locks(ctx)
					return err
				},
			} {
				err := run()
				wantUnsupported(t, op, err, "lock crafted does not decode")
				if errors.Is(err, ark.ErrRepoLocked) {
					t.Errorf("%s = %v, which a lock wait retries", op, err)
				}
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("the operations returned after %s, want at once: no wait for this lock", d)
			}
			if after := stored(t, b); !maps.EqualFunc(before, after, slices.Equal[[]string]) {
				t.Errorf("objects changed beside the lock:\nbefore %v\nafter  %v", before, after)
			}

			if n, err := repo.Unlock(ctx); n != 0 || err != nil {
				t.Errorf("Unlock removed %d locks and returned %v, want it to leave the lock", n, err)
			}
			if locks := objectNames(t, b, ark.LockFile); !slices.Equal(locks, []string{h.Name}) {
				t.Fatalf("locks after Unlock: %v, want the crafted one alone", locks)
			}
			if n, err := repo.Unlock(ctx, ark.WithUnlockForce()); n != 1 || err != nil {
				t.Fatalf("Unlock WithUnlockForce removed %d locks and returned %v, want 1", n, err)
			}
			if _, err := repo.Prune(ctx); err != nil {
				t.Errorf("Prune after the forced Unlock: %v", err)
			}
		})
	}
}

// releasedMidRead deletes a lock while its body is read, as a holder that
// releases on a streaming backend does: the Get opens, the read breaks off.
type releasedMidRead struct{ ark.Backend }

func (b releasedMidRead) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	if h.Type != ark.LockFile || h.Name != "held-by-a-reader" {
		return b.Backend.Get(ctx, h)
	}
	if err := b.Backend.Delete(ctx, h); err != nil {
		return nil, err
	}
	return io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)), nil
}

func TestLockReleasedDuringItsReadIsPassedOver(t *testing.T) {
	ctx := context.Background()
	mem := arkmem.New()
	repo := prunable(t, releasedMidRead{mem})
	h := ark.Handle{Type: ark.LockFile, Name: "held-by-a-reader"}
	if err := mem.Put(ctx, h, strings.NewReader("a lock body")); err != nil {
		t.Fatalf("store the lock: %v", err)
	}
	if _, err := repo.Prune(ctx); err != nil {
		t.Errorf("Prune beside a lock released during its read: %v", err)
	}
}

// TestForcedUnlockRemovesALockThatDoesNotRead: a lock that always fails to
// read blocks every operation, so a forced Unlock removes it unread.
func TestForcedUnlockRemovesALockThatDoesNotRead(t *testing.T) {
	ctx := context.Background()
	b := &lockReadFails{Backend: arkmem.New()}
	repo := prunable(t, b)
	rd, err := openOn(t, b).OpenReader(ctx)
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer rd.Close()

	b.armed.Store(true)
	if _, err := repo.Unlock(ctx); !errors.Is(err, errLockReadDown) {
		t.Errorf("Unlock without force = %v, want the read error", err)
	}
	n, err := repo.Unlock(ctx, ark.WithUnlockForce())
	b.armed.Store(false)
	if err != nil || n != 1 {
		t.Fatalf("Unlock WithUnlockForce = %d, %v, want 1 lock removed", n, err)
	}
	if locks := objectNames(t, b, ark.LockFile); len(locks) != 0 {
		t.Errorf("locks after the forced Unlock: %v", locks)
	}
}

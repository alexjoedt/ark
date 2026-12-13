package ark

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"
)

// orderBackend notes every Put by namespace and every Sync, in order.
type orderBackend struct {
	*stubBackend
	mu  sync.Mutex
	log []string
}

func (b *orderBackend) note(event string) {
	b.mu.Lock()
	b.log = append(b.log, event)
	b.mu.Unlock()
}

func (b *orderBackend) Put(ctx context.Context, h Handle, r io.Reader) error {
	err := b.stubBackend.Put(ctx, h, r)
	b.note("put " + h.Type.String())
	return err
}

func (b *orderBackend) Sync(ctx context.Context) error {
	err := b.stubBackend.Sync(ctx)
	b.note("sync")
	return err
}

func (b *orderBackend) events() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.log)
}

// recordCap is the 50 000 records the format page gives an index object, as a
// literal so that a changed recordCap is caught.
const recordCap = 50_000

// TestSessionCheckpointsAtTheRecordCap fills packs until the stored ones hold
// recordCap blobs no index lists: the pack that crosses the cap is
// followed by a Sync and one index object, while the run goes on.
func TestSessionCheckpointsAtTheRecordCap(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	b := &orderBackend{stubBackend: newStubBackend()}
	session := testSession(b, codec, newMasterKey("repo"))
	store := session.chunks
	store.writer.target = 4 << 10 // a few dozen blobs to a pack

	put := func(from, to int) {
		t.Helper()
		for i := from; i < to; i++ {
			data := fmt.Appendf(nil, "blob %d", i)
			if _, err := store.putNamed(ctx, store.name(data), data); err != nil {
				t.Fatalf("putNamed: %v", err)
			}
		}
	}
	indexPuts := func() int {
		n := 0
		for _, e := range b.events() {
			if e == "put "+DataIndexFile.String() {
				n++
			}
		}
		return n
	}

	put(0, recordCap-1)
	if n := indexPuts(); n != 0 {
		t.Fatalf("%d index objects below the cap, want none", n)
	}
	const total = recordCap + 500
	put(recordCap-1, total)
	events := b.events()
	at := slices.Index(events, "put "+DataIndexFile.String())
	if indexPuts() != 1 || at < 2 || events[at-1] != "sync" || events[at-2] != "put "+DataPackFile.String() {
		t.Fatalf("%d index objects after crossing the cap, want one right after a Sync that follows a pack",
			indexPuts())
	}
	if slices.Index(events, "sync") != at-1 {
		t.Error("a Sync ran before the checkpoint was due")
	}
	x := newPackIndex(b, store.space, session.chunks.index.logger)
	table, err := x.load(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if n := table.count(); n < recordCap || n >= total {
		t.Errorf("the checkpoint lists %d blobs, want at least %d and not the %d of the run", n, recordCap, total)
	}

	if err := session.finish(ctx); err != nil {
		t.Fatalf("finish: %v", err)
	}
	table, err = newPackIndex(b, store.space, session.chunks.index.logger).load(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if n := table.count(); n != total || indexPuts() != 2 {
		t.Errorf("after finish %d index objects list %d blobs, want 2 and %d", indexPuts(), n, total)
	}
}

// failingSyncBackend fails the next Sync while fail is set.
type failingSyncBackend struct {
	*stubBackend
	fail bool
}

func (b *failingSyncBackend) Sync(ctx context.Context) error {
	if b.fail {
		b.fail = false
		return context.Canceled
	}
	return b.stubBackend.Sync(ctx)
}

// TestFlushKeepsThePacksItDidNotList: a flush cut short before its index
// object leaves its packs to the next flush, which lists them all.
func TestFlushKeepsThePacksItDidNotList(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	b := &failingSyncBackend{stubBackend: newStubBackend()}
	session := testSession(b, codec, newMasterKey("repo"))
	store := session.chunks
	store.writer.target = 4 << 10
	const total = 500
	for i := range total {
		data := fmt.Appendf(nil, "blob %d", i)
		if _, err := store.putNamed(ctx, store.name(data), data); err != nil {
			t.Fatalf("putNamed: %v", err)
		}
	}
	if err := store.writer.flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	b.fail = true
	if err := session.flushIndex(ctx, true); err == nil {
		t.Fatal("flushIndex with a failing Sync returned nil")
	}
	if err := session.flushIndex(ctx, true); err != nil {
		t.Fatalf("second flushIndex: %v", err)
	}
	table, err := newPackIndex(b, store.space, store.index.logger).load(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if n := table.count(); n != total {
		t.Errorf("the index lists %d blobs, want all %d", n, total)
	}
}

// blockingSyncBackend blocks every Sync until its context ends, and signals
// entered when one starts.
type blockingSyncBackend struct {
	Backend
	entered chan struct{}
}

func (b *blockingSyncBackend) Sync(ctx context.Context) error {
	b.entered <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

// TestSalvageStopsWhenTheLockExpires: after the caller's cancellation the
// lock is no longer refreshed or watched, and a host that sleeps through the
// last flush wakes up with the lock past its timeout. The flush in flight
// then stops, not only at salvageTimeout.
func TestSalvageStopsWhenTheLockExpires(t *testing.T) {
	restore := lockCheckInterval
	lockCheckInterval = time.Millisecond
	defer func() { lockCheckInterval = restore }()

	repo, _, clock := lockRepo(t)
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, lock, err := repo.acquire(parent, false, accessWrite)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer releaseAndWait(context.Background(), lock)

	b := &blockingSyncBackend{Backend: repo.backend, entered: make(chan struct{}, 1)}
	repo.backend = b
	session := repo.writeSession()
	store := session.chunks
	data := []byte("blob")
	if _, err := store.putNamed(ctx, store.name(data), data); err != nil {
		t.Fatalf("putNamed: %v", err)
	}
	if err := store.writer.flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	cancelParent()
	<-lock.done

	done := make(chan error, 1)
	go func() { done <- session.salvage(ctx) }()
	<-b.entered
	clock.advance(lockRefreshTimeout)
	select {
	case err := <-done:
		if err == nil {
			t.Error("salvage returned nil after the lock expired")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the last flush runs on after the lock expired")
	}
}

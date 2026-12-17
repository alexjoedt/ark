package ark

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"sync"
	"time"
)

// checkpointInterval is the longest a stored pack waits for its index object
// while a run goes on: what an interrupted run uploaded before its last
// checkpoint, the next run finds in the index and does not upload again.
const checkpointInterval = 10 * time.Minute

// heldBlobs is the set of blobs a run put into packs. No index lists them
// before the run's next checkpoint, so the run asks here first.
//
// ponytail: the set keeps every blob of the run, about 80 bytes each, also
// those a checkpoint has listed since. Release them after the index write
// once a run of many million chunks shows the memory.
type heldBlobs struct {
	mu    sync.Mutex
	names map[[sha256.Size]byte]struct{}
}

// claim adds name and reports whether it was new.
func (h *heldBlobs) claim(name [sha256.Size]byte) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.names[name]; ok {
		return false
	}
	h.names[name] = struct{}{}
	return true
}

// holds reports whether name was claimed.
func (h *heldBlobs) holds(name [sha256.Size]byte) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.names[name]
	return ok
}

func (h *heldBlobs) release(name [sha256.Size]byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.names, name)
}

// packSession is the write side of one backup or import: the chunk and tree
// stores it writes through, and the order that makes their objects present.
// Packs are stored first, then Sync, then the index objects that list them:
// an index object is never stored before a Sync that followed the Put of
// every pack it lists, so a power loss cannot leave an index entry without
// its blob. A crash before the index object leaves packs no index lists,
// which nothing reads and prune deletes.
type packSession struct {
	backend       Backend
	now           func() time.Time
	chunks, trees *objectStore
	// checkpointBlobs is how many blobs wait for their index object at most.
	checkpointBlobs int

	// flushing holds a token while a caller syncs and writes index objects.
	flushing chan struct{}

	mu sync.Mutex
	// stored lists the packs whose Put returned and no index object lists
	// yet, data packs then tree packs; pending counts their blobs.
	stored  [2][]indexedPack
	pending int
	last    time.Time
	// indexed names the index objects the session stored, by side. Only
	// flushIndex appends, under flushing.
	indexed [2][]string
}

// writeSession returns the session of a run that is about to start.
func (r *Repository) writeSession() *packSession {
	p := &packSession{
		backend: r.backend, now: r.now, flushing: make(chan struct{}, 1), last: r.now(),
		checkpointBlobs: cmp.Or(r.checkpointBlobs, indexMaxRecords),
	}
	p.chunks, p.trees = r.stores()
	// A backup or import fails when it cannot store the marker: the backups
	// after it would take files unread that reference what is lost.
	p.chunks.index.lost = r.markLostPacks
	uploads := newPackUploads()
	for i, s := range []*objectStore{p.chunks, p.trees} {
		s.held = &heldBlobs{names: make(map[[sha256.Size]byte]struct{})}
		s.writer = newPackWriter(r.backend, s.space, uploads,
			func(ctx context.Context, pack string, entries []packEntry) error {
				return p.packStored(ctx, i, indexedPack{name: pack, entries: entries})
			})
		if r.packTarget > 0 {
			s.writer.target = r.packTarget
		}
	}
	return p
}

// dryRun makes the session store nothing: its packs, index objects and
// syncs go to a backend that drops them, and a load that finds a lost pack
// stores no marker. Lookups still see what the run put, through held and the
// index the run wrote in memory.
func (p *packSession) dryRun() {
	b := dryRunBackend{p.backend}
	p.backend = b
	for _, s := range []*objectStore{p.chunks, p.trees} {
		s.writer.backend, s.index.backend = b, b
		s.index.lost = nil
	}
}

// dryRunBackend drops every write and passes reads through.
type dryRunBackend struct{ Backend }

func (dryRunBackend) Put(context.Context, Handle, io.Reader) error { return nil }
func (dryRunBackend) Delete(context.Context, Handle) error         { return nil }
func (dryRunBackend) Sync(context.Context) error                   { return nil }

// packStored records a pack whose Put returned and writes a checkpoint when
// one is due.
func (p *packSession) packStored(ctx context.Context, side int, pack indexedPack) error {
	p.mu.Lock()
	p.stored[side] = append(p.stored[side], pack)
	p.pending += len(pack.entries)
	due := p.due()
	p.mu.Unlock()
	if !due {
		return nil
	}
	return p.flushIndex(ctx, false)
}

// due reports whether the stored packs are to be listed now. The caller
// holds p.mu.
func (p *packSession) due() bool {
	return p.pending >= p.checkpointBlobs || p.now().Sub(p.last) >= checkpointInterval
}

// flushIndex syncs and then stores index objects for the packs stored before
// the Sync began. Without force it does so only while a checkpoint is due. It
// runs under the context of the operation, which only salvage detaches from
// the caller's cancellation: a writer whose lock went stale must not publish
// an index for packs a prune may have deleted, and checkLock refuses every
// index object it would store. Packs it did not list stay for the next flush.
func (p *packSession) flushIndex(ctx context.Context, force bool) error {
	if err := take(ctx, p.flushing); err != nil {
		return err
	}
	defer func() { <-p.flushing }()

	p.mu.Lock()
	if p.pending == 0 || !force && !p.due() {
		p.mu.Unlock()
		return nil
	}
	packs := p.stored
	p.stored, p.pending, p.last = [2][]indexedPack{}, 0, p.now()
	p.mu.Unlock()

	if err := p.backend.Sync(ctx); err != nil {
		p.keep(packs, 0)
		return fmt.Errorf("ark: failed to sync packs: %w", err)
	}
	for i, s := range []*objectStore{p.chunks, p.trees} {
		if len(packs[i]) == 0 {
			continue
		}
		names, err := s.index.write(ctx, packs[i])
		p.indexed[i] = append(p.indexed[i], names...)
		if err != nil {
			// An index object that was stored lists some packs of this
			// side; which, write does not say, so only a side it stored
			// nothing for goes back.
			if len(names) > 0 {
				i++
			}
			p.keep(packs, i)
			return err
		}
	}
	return nil
}

// keep returns the packs a flush did not list to the stored ones, the sides
// from from on.
func (p *packSession) keep(packs [2][]indexedPack, from int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := from; i < len(packs); i++ {
		p.stored[i] = append(p.stored[i], packs[i]...)
		for _, pack := range packs[i] {
			p.pending += len(pack.entries)
		}
	}
}

// salvageTimeout is how long the last flush of a backup that ends without a
// manifest may take. A variable so the test binary can shorten it.
var salvageTimeout = 30 * time.Second

// salvage lists the packs of a backup that ends without a manifest, so the
// next run does not store their blobs again, and syncs the index objects of the
// session, since that run relies on them. The caller's cancellation does
// not stop it, the loss of the lock does: it ends when the lock held through
// ctx reaches its timeout, also by the wall clock after a suspend, and
// checkLock refuses every index object after that. After salvageTimeout it
// gives up and leaves the packs unlisted, as a crash would.
func (p *packSession) salvage(ctx context.Context) error {
	l, _ := ctx.Value(heldLockKey{}).(*repoLock)
	d := salvageTimeout
	if l != nil {
		d = min(d, l.left())
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	defer cancel()
	if l != nil {
		go l.stopOnExpiry(ctx, cancel, lockCheckInterval)
	}
	if err := checkLock(ctx); err != nil {
		return err
	}
	err := p.flushIndex(ctx, true)
	if len(p.indexed[0])+len(p.indexed[1]) > 0 {
		if syncErr := p.backend.Sync(ctx); err == nil && syncErr != nil {
			err = fmt.Errorf("ark: failed to sync the index: %w", syncErr)
		}
	}
	return err
}

// finish stores the open packs and lists every pack of the run in the index.
// It is called once every write of the run returned, before the manifest.
func (p *packSession) finish(ctx context.Context) error {
	for _, s := range []*objectStore{p.chunks, p.trees} {
		if err := s.writer.flush(ctx); err != nil {
			return err
		}
	}
	return p.flushIndex(ctx, true)
}

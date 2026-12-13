package ark_test

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// operationsBound is the most backend operations one call has in flight, as
// the Backend godoc states it: WithConcurrency for the stage that moves data,
// one for the walk and index loads beside it, one for the lock refresh.
func operationsBound(concurrency int) int32 { return int32(concurrency) + 2 }

// inFlightBackend keeps the peak of the operations in flight. Each holds its
// slot for a moment, so that the operations of different stages meet.
type inFlightBackend struct {
	ark.Backend
	now, peak atomic.Int32
}

func (b *inFlightBackend) enter() func() {
	n := b.now.Add(1)
	for p := b.peak.Load(); n > p; p = b.peak.Load() {
		if b.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(200 * time.Microsecond)
	return func() { b.now.Add(-1) }
}

func (b *inFlightBackend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	defer b.enter()()
	return b.Backend.Put(ctx, h, r)
}

func (b *inFlightBackend) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	defer b.enter()()
	return b.Backend.Get(ctx, h)
}

func (b *inFlightBackend) GetRange(ctx context.Context, h ark.Handle, offset, length int64) ([]byte, error) {
	defer b.enter()()
	return b.Backend.GetRange(ctx, h, offset, length)
}

func (b *inFlightBackend) Exists(ctx context.Context, h ark.Handle) (bool, error) {
	defer b.enter()()
	return b.Backend.Exists(ctx, h)
}

func (b *inFlightBackend) Delete(ctx context.Context, h ark.Handle) error {
	defer b.enter()()
	return b.Backend.Delete(ctx, h)
}

func (b *inFlightBackend) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	defer b.enter()()
	return b.Backend.List(ctx, t, fn)
}

func (b *inFlightBackend) Stat(ctx context.Context, h ark.Handle) (ark.BlobInfo, error) {
	defer b.enter()()
	return b.Backend.Stat(ctx, h)
}

func (b *inFlightBackend) Sync(ctx context.Context) error {
	defer b.enter()()
	return b.Backend.Sync(ctx)
}

// TestBackendOperationsInFlight pins the bound the Backend godoc states. Each
// call runs on a repository opened fresh, so its index loads overlap the rest,
// and the lock is refreshed every millisecond, so the refresh overlaps too.
func TestBackendOperationsInFlight(t *testing.T) {
	defer ark.SetLockRefreshInterval(time.Millisecond)()
	for _, n := range []int{1, 4} {
		t.Run(fmt.Sprintf("concurrency %d", n), func(t *testing.T) {
			ctx := context.Background()
			b := &inFlightBackend{Backend: arkmem.New()}
			cfg := ark.ChunkerConfig{Min: 4 << 10, Avg: 8 << 10, Max: 16 << 10}
			if err := ark.Init(ctx, b, testPassword, ark.WithChunkerConfig(cfg)); err != nil {
				t.Fatalf("Init: %v", err)
			}
			open := func() *ark.Repository {
				repo, err := ark.Open(ctx, b, testPassword, ark.WithConcurrency(n))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				t.Cleanup(func() { _ = repo.Close() })
				ark.SetPackLimits(repo, 32<<10, 8)
				return repo
			}
			measure := func(what string, run func(repo *ark.Repository) error) {
				t.Helper()
				repo := open()
				b.peak.Store(b.now.Load())
				if err := run(repo); err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				peak := b.peak.Load()
				t.Logf("%s: peak of %d operations in flight", what, peak)
				if peak > operationsBound(n) {
					t.Errorf("%s: peak of %d operations in flight, want at most %d", what, peak, operationsBound(n))
				}
			}

			files := concFiles(60)
			var snap *ark.Snapshot
			backup := func(repo *ark.Repository) (err error) {
				snap, err = repo.Backup(ctx, &concSource{name: "src", concurrent: true, files: files})
				return err
			}
			measure("first backup", backup)
			for i := range files {
				if i%3 == 0 {
					files[i].content = append(files[i].content, byte(i))
				}
			}
			measure("backup with a parent", backup)
			measure("restore", func(repo *ark.Repository) error {
				_, err := repo.Restore(ctx, snap.ID, discardSink{}, ark.WithRestoreCache(0))
				return err
			})
			measure("export", func(repo *ark.Repository) error {
				return repo.Export(ctx, snap.ID, io.Discard)
			})
			measure("verify", func(repo *ark.Repository) error {
				_, err := repo.Verify(ctx, snap.ID)
				return err
			})
			measure("check", func(repo *ark.Repository) error {
				_, err := repo.Check(ctx)
				return err
			})
			measure("prune", func(repo *ark.Repository) error {
				_, err := repo.Prune(ctx)
				return err
			})
		})
	}
}

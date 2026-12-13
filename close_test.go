package ark_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
)

// TestCallsAfterCloseFailClosed calls every exported Repository method after
// Close, plus a Reader, its file system and a file opened before Close. A new
// method missing from the table fails the test.
func TestCallsAfterCloseFailClosed(t *testing.T) {
	b, err := arklocal.New(t.TempDir())
	if err != nil {
		t.Fatalf("arklocal.New: %v", err)
	}
	repo, id := backupFixture(t, b)
	ctx := context.Background()
	rd, err := repo.OpenReader(ctx)
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	fsys, err := rd.FS(id)
	if err != nil {
		t.Fatalf("FS: %v", err)
	}
	f, err := fsys.Open("alpha.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := repo.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := repo.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}

	second := func(_ any, err error) error { return err }
	methods := map[string]func() error{
		"Backup":         func() error { return second(repo.Backup(ctx, nil)) },
		"ChangePassword": func() error { return repo.ChangePassword(ctx, testPassword) },
		"Check":          func() error { return second(repo.Check(ctx)) },
		"Export":         func() error { return repo.Export(ctx, id, nil) },
		"Forget": func() error {
			return second(repo.Forget(ctx, ark.ForgetPolicy{KeepLast: 1}, ark.SnapshotFilter{}))
		},
		"Import":       func() error { return second(repo.Import(ctx, nil)) },
		"Info":         func() error { return second(repo.Info(ctx)) },
		"Locks":        func() error { return second(repo.Locks(ctx)) },
		"OpenReader":   func() error { return second(repo.OpenReader(ctx)) },
		"Prune":        func() error { return second(repo.Prune(ctx)) },
		"RebuildIndex": func() error { return second(repo.RebuildIndex(ctx)) },
		"Restore":      func() error { return second(repo.Restore(ctx, id, nil)) },
		"Snapshot":     func() error { return second(repo.Snapshot(ctx, id)) },
		"Snapshots":    func() error { return second(repo.Snapshots(ctx, ark.SnapshotFilter{})) },
		"Unlock":       func() error { return second(repo.Unlock(ctx)) },
		"Verify":       func() error { return second(repo.Verify(ctx, id)) },
		"Walk":         func() error { return repo.Walk(ctx, id, func(ark.FileInfo) error { return nil }) },
	}
	for m := range reflect.TypeFor[*ark.Repository]().Methods() {
		name := m.Name
		if _, ok := methods[name]; !ok && name != "Close" && name != "ID" {
			t.Errorf("Repository.%s is not in the table", name)
		}
	}

	calls := map[string]func() error{
		"Reader.Snapshots": func() error { return second(rd.Snapshots(ctx, ark.SnapshotFilter{})) },
		"Reader.Walk":      func() error { return rd.Walk(ctx, id, func(ark.FileInfo) error { return nil }) },
		"Reader.FS":        func() error { return second(rd.FS(id)) },
		"SnapshotFS.Open":  func() error { return second(fsys.Open("alpha.txt")) },
		"file.Read":        func() error { return second(f.Read(make([]byte, 1))) },
	}
	for name, call := range methods {
		calls["Repository."+name] = call
	}
	for name, call := range calls {
		err := call()
		if !errors.Is(err, fs.ErrClosed) {
			t.Errorf("%s after Close = %v, want fs.ErrClosed", name, err)
			continue
		}
		if errors.Is(err, ark.ErrUnsupportedFormat) || strings.Contains(err.Error(), "bad file descriptor") {
			t.Errorf("%s after Close = %v", name, err)
		}
	}
	if err := rd.Close(); err != nil {
		t.Errorf("Reader.Close after Close = %v, want nil", err)
	}
}

// closeOpErr fails t unless err is the error of an operation Close stopped.
func closeOpErr(t *testing.T, op string, err error) {
	t.Helper()
	if !errors.Is(err, context.Canceled) && !errors.Is(err, fs.ErrClosed) {
		t.Errorf("%s stopped by Close = %v, want context.Canceled or fs.ErrClosed", op, err)
	}
	if err == nil {
		return
	}
	if errors.Is(err, ark.ErrUnsupportedFormat) || strings.Contains(err.Error(), "bad file descriptor") {
		t.Errorf("%s stopped by Close = %v", op, err)
	}
}

// closeDuring calls Close once started is closed and returns the error
// the operation sends on done once Close has returned.
func closeDuring(t *testing.T, repo *ark.Repository, started <-chan struct{}, done <-chan error) error {
	t.Helper()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("operation ended before Close: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- repo.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not return")
	}
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("operation still running after Close returned")
		return nil
	}
}

func TestCloseDuringBackupStopsIt(t *testing.T) {
	dir := t.TempDir()
	b, err := arklocal.New(dir)
	if err != nil {
		t.Fatalf("arklocal.New: %v", err)
	}
	ctx := context.Background()
	if err := ark.Init(ctx, b, testPassword); err != nil {
		t.Fatalf("Init: %v", err)
	}
	repo, err := ark.Open(ctx, b, testPassword)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	started := make(chan struct{})
	src := &dedupSource{size: 256 << 20, open: func() (io.ReadCloser, error) {
		return &startedReader{started: started, r: rand.New(rand.NewPCG(1, 2))}, nil
	}}
	done := make(chan error, 1)
	go func() {
		_, err := repo.Backup(ctx, src)
		done <- err
	}()
	closeOpErr(t, "Backup", closeDuring(t, repo, started, done))

	b, err = arklocal.New(dir)
	if err != nil {
		t.Fatalf("arklocal.New: %v", err)
	}
	repo, err = ark.Open(ctx, b, testPassword)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer repo.Close()
	if snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{}); err != nil || len(snaps) != 0 {
		t.Errorf("Snapshots after the stopped backup = %d, %v, want none", len(snaps), err)
	}
	if res := mustCheck(t, repo); len(res.Errors) != 0 {
		t.Errorf("Check after the stopped backup: %v", res.Errors)
	}
}

// startedReader yields pseudo-random bytes and closes started on its first
// Read.
type startedReader struct {
	started chan struct{}
	once    sync.Once
	r       *rand.Rand
}

func (s *startedReader) Read(p []byte) (int, error) {
	s.once.Do(func() { close(s.started) })
	for i := range p {
		p[i] = byte(s.r.Uint32())
	}
	return len(p), nil
}

func (s *startedReader) Close() error { return nil }

func TestCloseDuringRestoreStopsIt(t *testing.T) {
	b, err := arklocal.New(t.TempDir())
	if err != nil {
		t.Fatalf("arklocal.New: %v", err)
	}
	repo, id := backupFixture(t, b)
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := repo.Restore(context.Background(), id, &blockingSink{started: started})
		done <- err
	}()
	closeOpErr(t, "Restore", closeDuring(t, repo, started, done))
}

// blockingSink blocks in its first Receive until ctx is done.
type blockingSink struct{ started chan struct{} }

func (s *blockingSink) Open(context.Context, ark.SourceMeta) error { return nil }

func (s *blockingSink) Receive(ctx context.Context, _ ark.FileInfo, r io.Reader) error {
	close(s.started)
	<-ctx.Done()
	return ctx.Err()
}

func (s *blockingSink) Close() error { return nil }

func TestCloseWithAnOpenReaderStopsIt(t *testing.T) {
	b, err := arklocal.New(t.TempDir())
	if err != nil {
		t.Fatalf("arklocal.New: %v", err)
	}
	repo, id := backupFixture(t, b)
	rd, err := repo.OpenReader(context.Background())
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		first := true
		done <- rd.Walk(context.Background(), id, func(ark.FileInfo) error {
			if first {
				first = false
				close(started)
				time.Sleep(100 * time.Millisecond)
			}
			return nil
		})
	}()
	closeOpErr(t, "Reader.Walk", closeDuring(t, repo, started, done))
	if _, err := rd.Snapshots(context.Background(), ark.SnapshotFilter{}); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Reader.Snapshots after Close = %v, want fs.ErrClosed", err)
	}
}

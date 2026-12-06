// Command v1fixture writes the stored repositories of format version 1 under
// testdata/repo-v1 and testdata/repo-v1-nopassword from the synthetic source
// in internal/v1fixture: Init with the fixture's chunker, with the fixture's
// password in the first and without one in the second, then a backup of each
// snapshot, a held lock, a lost-pack marker and a check.
//
// Three entries carry an extended attribute under ark.ReservedXattrPrefix,
// which no build of version 1 stores: the backups run as a later build would
// (internal/laterbuild), so the fixture pins that version 1 reads past them.
//
// The lock is the one the last backup took: its delete never reaches the
// backend, as when the holder dies. It records the host name, user name and
// process ID the script ran with. The marker is stored by a check that is not
// shown one data pack; the pack is stored, so the marker stands for no loss.
//
// The stored fixture was written in a container, on the host fixture-host as
// the user fixture with the process ID 1, and fixture_v1_test.go reads those
// back from the lock:
//
//	CGO_ENABLED=0 go build -buildvcs=false -o DIR/v1fixture ./scripts/v1fixture
//	docker run --rm --network none --hostname fixture-host --user "$(id -u):$(id -g)" \
//	    -e USER=fixture -e HOME=/tmp -v DIR:/t alpine /t/v1fixture -root /t
//
// The repositories are written once and committed; the tests that read them
// and write them again pin the chunk and tree-node names version 1 stores.
// Keys, salts, nonces and IDs are random, so a second run stores another
// fixture. They may be stored again only before v1.1.0 is tagged, and then
// with every format change of the release in: never after the tag. A build
// that can no longer read them, or that writes other names for the same
// input, breaks every repository out there.
//
// A plain go run stores another writer and lock owner than the tests expect;
// use it only for local experiments.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/internal/laterbuild"
	"github.com/alexjoedt/ark/internal/v1fixture"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "v1fixture:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("v1fixture", flag.ContinueOnError)
	root := fs.String("root", ".", "module root; the fixture directories under it must not exist")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	repos := v1fixture.Repos()
	for _, fx := range repos {
		out := filepath.Join(*root, fx.Dir)
		switch _, err := os.Lstat(out); {
		case err == nil:
			return fmt.Errorf("%s exists: the fixture is written once, remove it only before v1.1.0 is tagged", out)
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("stat %s: %w", out, err)
		}
	}
	var created []string
	for _, fx := range repos {
		out := filepath.Join(*root, fx.Dir)
		created = append(created, out)
		if err := write(ctx, out, fx.Password); err != nil {
			err = fmt.Errorf("%s: %w", out, err)
			for _, c := range created {
				if rmErr := os.RemoveAll(c); rmErr != nil {
					err = errors.Join(err, fmt.Errorf("remove partial %s: %w", c, rmErr))
				}
			}
			return err
		}
	}
	return nil
}

// staged is the backend the fixture is written through. It stores what ark
// stores and leaves two states behind that no public call produces.
type staged struct {
	ark.Backend
	// keepLocks drops the delete of a lock: the holder died with it.
	keepLocks bool
	// hidePack leaves the first data pack out of a listing: a lost pack.
	hidePack bool
}

func (s *staged) Delete(ctx context.Context, h ark.Handle) error {
	if s.keepLocks && h.Type == ark.LockFile {
		return nil
	}
	return s.Backend.Delete(ctx, h)
}

func (s *staged) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	hide := s.hidePack && t == ark.DataPackFile
	return s.Backend.List(ctx, t, func(bi ark.BlobInfo) error {
		if hide {
			hide = false
			return nil
		}
		return fn(bi)
	})
}

func write(ctx context.Context, out string, pw ark.Password) (err error) {
	if err := os.MkdirAll(out, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", out, err)
	}
	local, err := arklocal.New(out)
	if err != nil {
		return fmt.Errorf("open backend %s: %w", out, err)
	}
	b := &staged{Backend: local}
	if err := ark.Init(ctx, b, pw, ark.WithChunkerConfig(v1fixture.Chunker())); err != nil {
		return errors.Join(fmt.Errorf("init repository: %w", err), b.Close())
	}
	repo, err := ark.Open(ctx, b, pw)
	if err != nil {
		return errors.Join(fmt.Errorf("open repository: %w", err), b.Close())
	}
	defer func() {
		if cerr := repo.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close repository: %w", cerr))
		}
	}()

	snaps := v1fixture.Snapshots()
	for i, s := range snaps {
		b.keepLocks = i == len(snaps)-1
		// As a later build: the xattrs under ark.ReservedXattrPrefix are stored.
		snap, err := repo.Backup(laterbuild.WithReservedXattrs(ctx), s.Source(), s.Options()...)
		if err != nil {
			return fmt.Errorf("backup snapshot %d: %w", i, err)
		}
		fmt.Fprintf(
			os.Stdout,
			"%s: snapshot %s at %s: %d entries, %d warnings\n",
			out,
			snap.ID,
			snap.CreatedAt.UTC().Format(time.RFC3339Nano),
			len(s.Files),
			len(snap.Warnings),
		)
	}
	b.keepLocks = false

	b.hidePack = true
	if _, err := repo.Check(ctx); err != nil {
		return fmt.Errorf("check without one data pack: %w", err)
	}
	b.hidePack = false

	res, err := repo.Check(ctx, ark.WithCheckReadPacks())
	if err != nil {
		return fmt.Errorf("check repository: %w", err)
	}
	if len(res.Errors)+len(res.Warnings) > 0 || res.SnapshotsChecked != len(snaps) {
		return fmt.Errorf("check of the new repository: %+v", res)
	}
	locks, err := repo.Locks(ctx)
	if err != nil {
		return fmt.Errorf("list locks: %w", err)
	}
	markers := 0
	if err := b.List(ctx, ark.LostPackFile, func(ark.BlobInfo) error { markers++; return nil }); err != nil {
		return fmt.Errorf("list the lost-pack marker: %w", err)
	}
	if len(locks) != 1 || markers != 1 {
		return fmt.Errorf("the new repository holds %d locks and %d lost-pack markers, want one of each",
			len(locks), markers)
	}
	fmt.Fprintf(os.Stdout, "%s: lock %+v\n", out, locks[0])
	return nil
}

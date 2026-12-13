// Command v1fixture writes the stored repositories of format version 1 under
// testdata/repo-v1 and testdata/repo-v1-nopassword from the synthetic source
// in internal/v1fixture: Init with the fixture's chunker, with the fixture's
// password in the first and without one in the second, then a backup of each
// snapshot, a held lock, a lost-pack marker and a check.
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
// Three entries of the file series carry an extra field in their tree nodes,
// which no build of version 1 writes: the backups run as a later build would
// (internal/laterbuild), so the fixture pins that version 1 keeps the field
// and shows it to nobody.
//
// The repositories are written once and committed; the tests that read them
// and write them again pin the chunk and tree-node names version 1 stores.
// Keys, salts, nonces and IDs are random, so a second run stores another
// fixture. They are never stored again since v0.5.0, the release that froze
// format 1; the generator stays to document how they came about. A build
// that can no longer read them, or that writes other names for the same
// input, breaks every repository out there.
//
// It then stores the export archive at testdata/archive-v1.tar from the
// repository without a password, see v1fixture.Archive. With -archive it
// stores only the archive, from the repository already stored; the export
// runs on a copy in memory, so the stored repository is not written to. The
// archive holds the writer and the snapshot ID of that repository, so it is
// stored again with it, and only then.
//
// A plain go run stores another writer and lock owner than the tests expect;
// use it only for local experiments.
package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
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
	archiveOnly := fs.Bool("archive", false, "store only the export archive, from the stored repository")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *archiveOnly {
		return writeArchive(ctx, *root)
	}
	repos := v1fixture.Repos()
	outs := []string{filepath.Join(*root, v1fixture.Archive)}
	for _, fx := range repos {
		outs = append(outs, filepath.Join(*root, fx.Dir))
	}
	for _, out := range outs {
		switch _, err := os.Lstat(out); {
		case err == nil:
			return fmt.Errorf("%s exists: the fixture is written once and never stored again since v0.5.0", out)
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
	return writeArchive(ctx, *root)
}

// writeArchive stores v1fixture.Archive under root: the export of the second
// snapshot of the repository under v1fixture.DirNoPassword, with the link of
// data/data/big.hard2 pointed at data/data/big.hard.
func writeArchive(ctx context.Context, root string) error {
	out := filepath.Join(root, v1fixture.Archive)
	switch _, err := os.Lstat(out); {
	case err == nil:
		return fmt.Errorf("%s exists: the archive is written once and never stored again since v0.5.0", out)
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("stat %s: %w", out, err)
	}
	b, err := copyToMemory(ctx, filepath.Join(root, v1fixture.DirNoPassword))
	if err != nil {
		return err
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		return fmt.Errorf("open the repository without a password: %w", err)
	}
	defer repo.Close()
	snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{})
	if err != nil {
		return fmt.Errorf("list snapshots: %w", err)
	}
	slices.SortFunc(snaps, func(a, b *ark.Snapshot) int { return a.CreatedAt.Compare(b.CreatedAt) })
	if len(snaps) != len(v1fixture.Snapshots()) {
		return fmt.Errorf("the repository holds %d snapshots, want %d", len(snaps), len(v1fixture.Snapshots()))
	}
	var export bytes.Buffer
	if err := repo.Export(ctx, snaps[1].ID, &export); err != nil {
		return fmt.Errorf("export snapshot %s: %w", snaps[1].ID, err)
	}

	var archive bytes.Buffer
	tr, tw := tar.NewReader(&export), tar.NewWriter(&archive)
	chained := false
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the export: %w", err)
		}
		if h.Name == "data/data/big.hard2" && h.Linkname == "data/data/big.bin" {
			h.Linkname, chained = "data/data/big.hard", true
		}
		if err := tw.WriteHeader(h); err != nil {
			return fmt.Errorf("write %s: %w", h.Name, err)
		}
		if _, err := io.Copy(tw, tr); err != nil { //nolint:gosec // a tar of ark's own export, no decompression
			return fmt.Errorf("copy %s: %w", h.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close the archive: %w", err)
	}
	if !chained {
		return errors.New("the export holds no data/data/big.hard2 linked to data/data/big.bin")
	}
	if err := os.WriteFile(out, archive.Bytes(), 0o644); err != nil { //nolint:gosec // a fixture anyone reads
		return fmt.Errorf("write %s: %w", out, err)
	}
	fmt.Fprintf(os.Stdout, "%s: snapshot %s, %d bytes\n", out, snaps[1].ID, archive.Len())
	return nil
}

// copyToMemory copies the stored repository at dir into a memory backend.
func copyToMemory(ctx context.Context, dir string) (ark.Backend, error) {
	src, err := arklocal.New(dir)
	if err != nil {
		return nil, fmt.Errorf("open backend %s: %w", dir, err)
	}
	defer src.Close()
	dst := arkmem.New()
	for typ := ark.ConfigFile; typ.String() != ark.UnknownNamespace; typ++ {
		var names []string
		if err := src.List(ctx, typ, func(bi ark.BlobInfo) error {
			names = append(names, bi.Name)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("list %s: %w", typ, err)
		}
		for _, name := range names {
			h := ark.Handle{Type: typ, Name: name}
			rc, err := src.Get(ctx, h)
			if err != nil {
				return nil, fmt.Errorf("get %s/%s: %w", typ, name, err)
			}
			err = dst.Put(ctx, h, rc)
			if cerr := rc.Close(); err == nil && cerr != nil {
				err = cerr
			}
			if err != nil {
				return nil, fmt.Errorf("copy %s/%s: %w", typ, name, err)
			}
		}
	}
	return dst, nil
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
		// As a later build: the extra fields of the fixture's entries are stored.
		snap, err := repo.Backup(s.Context(ctx), s.Source(), s.Options()...)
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
	if len(res.Errors)+len(res.Warnings)+len(res.Unread) > 0 || res.SnapshotsChecked != int64(len(snaps)) {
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

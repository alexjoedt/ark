// Command restoreone restores a single file of a snapshot to a path of your
// choice. Restore has no option that strips leading directories or renames
// the target, so oneFileSink wraps arkfs.NewSink and rewrites the path of the
// one entry it lets through. Owner, mode, mtime and extended attributes come
// from the wrapped sink as for any restore.
//
//	go run ./restoreone
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/arkmem"
)

// oneFileSink passes the regular file at snapshot path from to the sink under
// the base name of to, and drops every entry before it, the file's parent
// directories.
type oneFileSink struct {
	ark.Sink
	from string // slash-separated path in the snapshot, as ls prints it
	name string // file name the entry gets under the wrapped sink's root
}

// newOneFileSink restores the file at snapshot path from to the file to. The
// directory of to is made if it is missing, with the mode 0755 under the
// umask.
func newOneFileSink(from, to string) (*oneFileSink, error) {
	dir, err := arkfs.NewSink(filepath.Dir(to))
	if err != nil {
		return nil, err
	}
	return &oneFileSink{Sink: dir, from: path.Clean(from), name: filepath.Base(to)}, nil
}

// Receive rewrites the path of the wanted file, and with it the path of its
// content, then hands it on. The wrapped sink keeps the owner, mode, mtime
// and xattrs of e.
func (s *oneFileSink) Receive(ctx context.Context, e ark.FileInfo, r io.Reader) error {
	if path.Clean(e.Path) != s.from {
		return nil
	}
	if e.Type != ark.FileTypeRegular {
		// A hardlink names its target through LinkDest, which this wrapper does
		// not rewrite, and nothing but the one file is restored.
		return fmt.Errorf("%s is not a regular file (%v)", e.Path, e.Type)
	}
	e.Path = s.name
	return s.Sink.Receive(ctx, e, r)
}

// restoreOne restores the file at snapshot path from to the file to.
func restoreOne(ctx context.Context, repo *ark.Repository, id ark.SnapshotID, from, to string) error {
	sink, err := newOneFileSink(from, to)
	if err != nil {
		return err
	}
	// WithRestorePaths prunes the walk, so only the file's chunks are read.
	_, err = repo.Restore(ctx, id, sink, ark.WithRestorePaths(from))
	return err
}

func main() {
	ctx := context.Background()

	dir, err := os.MkdirTemp("", "ark-restoreone-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)

	src := filepath.Join(dir, "site")
	if err := os.MkdirAll(filepath.Join(src, "css"), 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "css", "site.css"), []byte("h1 { color: teal }\n"), 0o640); err != nil {
		log.Fatal(err)
	}

	b := arkmem.New()
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		log.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		log.Fatal(err)
	}
	defer repo.Close()

	snap, err := arkfs.Backup(ctx, repo, src)
	if err != nil {
		log.Fatal(err)
	}

	to := filepath.Join(dir, "out", "style.css")
	if err := restoreOne(ctx, repo, snap.ID, "css/site.css", to); err != nil {
		log.Fatal(err)
	}
	fi, err := os.Stat(to)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("css/site.css restored as out/style.css, mode %v, %d bytes\n", fi.Mode().Perm(), fi.Size())
}

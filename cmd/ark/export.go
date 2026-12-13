package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/urfave/cli/v3"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

func exportCommand() *cli.Command {
	return &cli.Command{
		Name:      "export",
		Usage:     "write a snapshot as a tar archive",
		ArgsUsage: "<id> [file|-]",
		UsageText: `ark export <id> [file]

   Writes snapshot <id> as an uncompressed tar stream to [file] or stdout, and to
   stdout for a file of "-"; ./- names a file called -.
   Layout: metadata.json first, then data/<path>. Pipe through gzip if wanted.`,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.NArg() < 1 || cmd.NArg() > 2 {
				return exitcode.Usagef("usage: ark export <id> [file]")
			}
			id, file := ark.SnapshotID(cmd.Args().Get(0)), cmd.Args().Get(1)
			if file == "-" {
				file = ""
			}

			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()

			// Resolve the id first so a typo fails before a file is created.
			snap, err := repo.Snapshot(ctx, id)
			if err != nil {
				return fmt.Errorf("export %s: %w", id, err)
			}

			w := out.Stdout
			var n countingWriter
			var f *os.File
			regular := false
			if file != "" {
				f, err = os.Create(file)
				if err != nil {
					return fmt.Errorf("export: %w", err)
				}
				// a pipe, FIFO or device takes no fsync and is not ours to remove
				if fi, serr := f.Stat(); serr == nil {
					regular = fi.Mode().IsRegular()
				}
				w = f
			}
			n.w = w

			p := printer(cmd)
			pr := startProgress(p, "export "+out.ShortID(snap.ID))
			err = repo.Export(ctx, snap.ID, &n)
			if f != nil {
				err = finishExport(f, regular, err)
			}
			if err != nil {
				pr.Fail()
				if regular {
					_ = os.Remove(file)
				}
				return fmt.Errorf("export %s: %w", snap.ID, err)
			}
			pr.Done(out.R("size", "%s", out.Bytes(n.n)))

			// stdout carries the archive, nothing else may land there
			if file != "" && p.Mode().JSON {
				return p.JSON(map[string]any{"snapshot_id": snap.ID, "file": file, "bytes": n.n})
			}
			return nil
		},
	}
}

// finishExport syncs a regular export file and closes it after err, the
// export's own result; a close on a local file system never reports a deferred
// write error, only fsync does. The first error wins and the file is closed
// either way.
func finishExport(f interface {
	Sync() error
	Close() error
}, sync bool, err error) error {
	if err == nil && sync {
		if err = f.Sync(); err != nil {
			err = fmt.Errorf("sync export file: %w", err)
		}
	}
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("close export file: %w", cerr)
	}
	return err
}

// countingWriter counts the bytes written through it.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

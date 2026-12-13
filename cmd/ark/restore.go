package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/urfave/cli/v3"

	ark "github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkdocker"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

func restoreCommand() *cli.Command {
	return &cli.Command{
		Name:      "restore",
		Usage:     "restore a snapshot into a directory",
		ArgsUsage: "<id> <dest>",
		UsageText: `ark restore [options] <id> <dest>

   Restores snapshot <id> (full id or unique prefix) into directory <dest>.
   <dest> is created if missing. Existing files are overwritten.
   Docker volume snapshots are refused here: use ark docker restore, or
   ark export <id> | tar x to unpack one into a directory. A stream
   snapshot is refused too: ark export <id> writes it out.`,
		Flags: []cli.Flag{
			&cli.StringSliceFlag{
				Name:    "path",
				Aliases: []string{"p"},
				Usage:   "restore only entries under `PREFIX`, repeatable",
			},
			&cli.BoolFlag{Name: "dry-run", Aliases: []string{"n"}, Usage: "list what would be restored, write nothing"},
			&cli.StringFlag{Name: "cache", Usage: "chunk cache `SIZE` during restore, 0 disables", Value: "256MiB"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 2 {
				return exitcode.Usagef("usage: ark restore [options] <id> <dest>")
			}
			id, dest := ark.SnapshotID(cmd.Args().Get(0)), cmd.Args().Get(1)
			cache, err := cacheSize(cmd.String("cache"))
			if err != nil {
				return err
			}
			paths := restorePaths(cmd.StringSlice("path"))

			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()

			// Resolve the id first so a typo fails before <dest> is created.
			snap, err := repo.Snapshot(ctx, id)
			if err != nil {
				return fmt.Errorf("restore %s: %w", id, err)
			}
			if snap.SourceType == arkdocker.SourceTypeDockerVolume {
				return fmt.Errorf(
					"restore %s: snapshot is a docker volume, use ark docker restore or ark export %s | tar x",
					snap.ID,
					snap.ID,
				)
			}
			if snap.SourceType == ark.SourceTypeStream {
				return fmt.Errorf(
					"restore %s: snapshot is a stream, not a directory, use ark export %s",
					snap.ID,
					snap.ID,
				)
			}

			p := printer(cmd)
			if cmd.Bool("dry-run") {
				return dryRunRestore(ctx, repo, p, snap.ID, paths)
			}

			sink, err := arkfs.NewSink(dest)
			if err != nil {
				return fmt.Errorf("restore %s: %w", snap.ID, err)
			}
			pr := startProgress(p, "restore "+out.ShortID(snap.ID))
			res, err := repo.Restore(ctx, snap.ID, sink,
				ark.WithRestorePaths(paths...),
				ark.WithRestoreCache(cache),
			)
			if err != nil {
				pr.Fail()
				return fmt.Errorf("restore %s: %w", snap.ID, err)
			}
			pr.Done(out.R("files", "%s", out.Count(res.FilesRestored)),
				out.R("size", "%s", out.Bytes(res.BytesRestored)),
				out.R("into", "%s", dest))
			// arkfs sets no owner without root; the count of such entries
			// is not known, so the line comes with every such restore.
			if os.Geteuid() != 0 {
				p.Notef("owners were not set: only root can set them")
			}
			skipped, warnings := warnAll(p, res.Skipped), warnAll(p, res.Warnings)

			if p.Mode().JSON {
				if err := p.JSON(map[string]any{
					"snapshot_id":    snap.ID,
					"files_restored": res.FilesRestored,
					"bytes_restored": res.BytesRestored,
					"skipped":        skipped,
					"warnings":       warnings,
				}); err != nil {
					return err
				}
			}
			return restoreExit(res)
		},
	}
}

// warnAll warns about each entry a restore skipped or restored without all
// of its metadata and returns their messages for --json, an empty list when
// there are none. They explain exit 7, so --quiet shows them.
func warnAll(p *out.Printer, errs []error) []string {
	msgs := make([]string, 0, len(errs))
	for _, err := range errs {
		p.WarnAlwaysf("%v", err)
		msgs = append(msgs, err.Error())
	}
	return msgs
}

// restoreExit is exit 7 for a restore that skipped an entry or left metadata
// unset: only a restore that put back everything as stored exits 0, owners
// without root aside.
func restoreExit(res *ark.RestoreResult) error {
	if len(res.Skipped) > 0 || len(res.Warnings) > 0 {
		return exitcode.Warned()
	}
	return nil
}

// cacheSize parses --cache. "0" disables the cache, which ParseBytes alone
// would reject.
func cacheSize(s string) (int64, error) {
	if strings.TrimSpace(s) == "0" {
		return 0, nil
	}
	n, err := out.ParseBytes(s)
	if err != nil {
		return 0, exitcode.Usagef("--cache: %v", err)
	}
	return n, nil
}

// restorePaths trims the slashes a shell completion leaves on --path so the
// prefixes match the snapshot's own paths. Empty entries and ".", the
// root, are dropped, as the library does.
func restorePaths(paths []string) []string {
	kept := make([]string, 0, len(paths))
	for _, s := range paths {
		if s = strings.Trim(strings.TrimPrefix(s, "./"), "/"); s != "" && s != "." {
			kept = append(kept, s)
		}
	}
	return kept
}

// pathsExist returns an error wrapping ark.ErrPathNotFound for the first of
// paths, as restorePaths left them, that matches no entry of the snapshot: the
// check Restore makes before it opens a sink, for a dry run that has none.
func pathsExist(ctx context.Context, repo *ark.Repository, id ark.SnapshotID, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	missing := make(map[string]bool, len(paths))
	for _, p := range paths {
		missing[p] = true
	}
	err := repo.Walk(ctx, id, func(f ark.FileInfo) error {
		name := strings.TrimSuffix(f.Path, "/")
		delete(missing, name)
		for p := range missing {
			if strings.HasPrefix(name, p+"/") {
				delete(missing, p)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("restore %s: %w", id, err)
	}
	for _, p := range paths {
		if missing[p] {
			return fmt.Errorf("restore %s: %w: %q", id, ark.ErrPathNotFound, p)
		}
	}
	return nil
}

// dryRunRestore lists the entries a restore would write, one per line, with
// the same prefix rule the library applies. No sink is involved.
func dryRunRestore(
	ctx context.Context,
	repo *ark.Repository,
	p *out.Printer,
	id ark.SnapshotID,
	prefixes []string,
) error {
	if err := pathsExist(ctx, repo, id, prefixes); err != nil {
		return err
	}
	keep := func(path string) bool {
		if len(prefixes) == 0 {
			return true
		}
		path = strings.TrimSuffix(path, "/")
		for _, pre := range prefixes {
			if path == pre || strings.HasPrefix(path, pre+"/") {
				return true
			}
		}
		return false
	}
	err := repo.Walk(ctx, id, func(f ark.FileInfo) error {
		if isRootEntry(f) || !keep(f.Path) {
			return nil
		}
		if p.Mode().JSON {
			return p.JSONLine(newEntryJSON(f))
		}
		p.Linef("%s", p.Name(f.Path))
		return nil
	})
	if err != nil {
		return fmt.Errorf("restore %s: %w", id, err)
	}
	return nil
}

package main

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

func checkCommand() *cli.Command {
	return &cli.Command{
		Name:  "check",
		Usage: "verify every snapshot",
		UsageText: `ark check [--read-packs]

   Verifies every snapshot and reports missing or corrupt objects. Exit 5 on problems.
   A pack no index lists, which an unfinished backup leaves, and an index object that
   does not open are reported as warnings; prune removes both. So is an aside file a
   failed write over an object can leave on an SFTP server without posix-rename, with
   the mv that restores the object if it is missing.

   --read-packs also reads every pack whole and compares its SHA-256 with its name.
   That finds damage no snapshot reads: in the table of a pack, in an object no
   snapshot uses, a pack that was cut or grew. It reads the whole repository.`,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "read-packs", Usage: "also read every pack whole and compare its hash with its name"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()

			p := printer(cmd)
			pr := startProgress(p, "check")
			var opts []ark.CheckOption
			if cmd.Bool("read-packs") {
				opts = append(opts, ark.WithCheckReadPacks())
			}
			res, err := repo.Check(ctx, opts...)
			if err != nil {
				pr.Fail()
				return fmt.Errorf("check: %w", err)
			}
			pr.Done(out.R("snapshots", "%d", res.SnapshotsChecked),
				out.R("errors", "%d", len(res.Errors)),
				out.R("warnings", "%d", len(res.Warnings)))

			// Damage exits 5 and wins over a pack that could not be read,
			// which leaves the check incomplete and exits 1.
			unread := fmt.Errorf("%d packs could not be read", len(res.Unread))
			if p.Mode().JSON {
				if err := p.JSON(map[string]any{
					"snapshots_checked": res.SnapshotsChecked,
					"errors":            nonNil(res.Errors),
					"warnings":          nonNil(res.Warnings),
					"unread":            nonNil(res.Unread),
				}); err != nil {
					return err
				}
				switch {
				case len(res.Errors) > 0:
					return exitcode.Reported()
				case len(res.Unread) > 0:
					return &exitcode.Error{Code: exitcode.Failure, Kind: exitcode.KindError, Err: unread, Silent: true}
				}
				return nil
			}
			for _, w := range res.Warnings {
				p.Warnf("%s", w)
			}
			for _, u := range res.Unread {
				p.Warnf("%s", u)
			}
			for _, e := range res.Errors {
				p.Linef("%s", p.Text(e))
			}
			switch {
			case len(res.Errors) > 0:
				return exitcode.Verify(fmt.Errorf("%d problems in %d snapshots", len(res.Errors), res.SnapshotsChecked))
			case len(res.Unread) > 0:
				return fmt.Errorf("check: %w", unread)
			}
			p.Linef("%d snapshots ok", res.SnapshotsChecked)
			return nil
		},
	}
}

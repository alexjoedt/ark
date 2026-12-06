package main

import (
	"context"
	"fmt"

	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
	"github.com/urfave/cli/v3"
)

func checkCommand() *cli.Command {
	return &cli.Command{
		Name:  "check",
		Usage: "verify every snapshot",
		UsageText: `ark check

   Verifies every snapshot and reports missing or corrupt objects. Exit 5 on problems.
   A pack no index lists, which an unfinished backup leaves, and an index object that
   does not open are reported as warnings; prune removes both. So is an aside file a
   failed write over an object can leave on an SFTP server without posix-rename, with
   the mv that restores the object if it is missing.`,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()

			p := printer(cmd)
			pr := startProgress(p, "check")
			res, err := repo.Check(ctx)
			if err != nil {
				pr.Fail()
				return fmt.Errorf("check: %w", err)
			}
			pr.Done(out.R("snapshots", "%d", res.SnapshotsChecked),
				out.R("errors", "%d", len(res.Errors)),
				out.R("warnings", "%d", len(res.Warnings)))

			if p.Mode().JSON {
				if err := p.JSON(map[string]any{
					"snapshots_checked": res.SnapshotsChecked,
					"errors":            nonNil(res.Errors),
					"warnings":          nonNil(res.Warnings),
				}); err != nil {
					return err
				}
				if len(res.Errors) > 0 {
					return exitcode.Reported()
				}
				return nil
			}
			for _, w := range res.Warnings {
				p.Warnf("%s", w)
			}
			for _, e := range res.Errors {
				p.Linef("%s", p.Text(e))
			}
			if len(res.Errors) > 0 {
				return exitcode.Verify(fmt.Errorf("%d problems in %d snapshots", len(res.Errors), res.SnapshotsChecked))
			}
			p.Linef("%d snapshots ok", res.SnapshotsChecked)
			return nil
		},
	}
}

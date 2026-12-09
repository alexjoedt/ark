package main

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

// verifyJSON is the shape of ark verify --json, frozen for 1.x.
type verifyJSON struct {
	SnapshotID    ark.SnapshotID `json:"snapshot_id"`
	ChunksChecked int64          `json:"chunks_checked"`
	MissingChunks []string       `json:"missing_chunks"`
	CorruptChunks []string       `json:"corrupt_chunks"`
	BrokenEntries []string       `json:"broken_entries"`
	OK            bool           `json:"ok"`
}

func verifyCommand() *cli.Command {
	return &cli.Command{
		Name:      "verify",
		Usage:     "verify one snapshot",
		ArgsUsage: "<id>",
		UsageText: `ark verify <id>

   Reads every chunk of the snapshot and checks hashes, and resolves the target
   of every hardlink. Exit 5 when problems are found.`,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 1 {
				return exitcode.Usagef("usage: ark verify <id>")
			}
			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()

			p := printer(cmd)
			pr := startProgress(p, "verify "+cmd.Args().First())
			res, err := repo.Verify(ctx, ark.SnapshotID(cmd.Args().First()))
			if err != nil {
				pr.Fail()
				return fmt.Errorf("verify %s: %w", cmd.Args().First(), err)
			}
			pr.Done(out.R("snapshot", "%s", out.ShortID(res.SnapshotID)),
				out.R("chunks", "%d", res.ChunksChecked),
				out.R("missing", "%d", len(res.MissingChunks)),
				out.R("corrupt", "%d", len(res.CorruptChunks)),
				out.R("broken", "%d", len(res.BrokenEntries)))

			if p.Mode().JSON {
				if err := p.JSON(verifyJSON{
					SnapshotID:    res.SnapshotID,
					ChunksChecked: res.ChunksChecked,
					MissingChunks: nonNil(res.MissingChunks),
					CorruptChunks: nonNil(res.CorruptChunks),
					BrokenEntries: nonNil(res.BrokenEntries),
					OK:            res.OK,
				}); err != nil {
					return err
				}
				if !res.OK {
					return exitcode.Reported()
				}
				return nil
			}
			for _, b := range res.BrokenEntries {
				p.Linef("%s", p.Text(b))
			}
			if !res.OK {
				return exitcode.Verify(fmt.Errorf("snapshot %s: %d missing, %d corrupt chunks, %d broken hardlinks",
					res.SnapshotID, len(res.MissingChunks), len(res.CorruptChunks), len(res.BrokenEntries)))
			}
			p.Linef("snapshot %s ok, %d chunks", p.Name(string(res.SnapshotID)), res.ChunksChecked)
			return nil
		},
	}
}

// nonNil keeps an empty list as [] in JSON, never null.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

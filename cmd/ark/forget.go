package main

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"

	ark "github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

func forgetCommand() *cli.Command {
	return &cli.Command{
		Name:      "forget",
		Usage:     "remove snapshots by id or policy",
		ArgsUsage: "[<id>...]",
		UsageText: `ark forget [options] [<id>...]
   ark forget --keep-last N [--source NAME] [--prune]
   ark forget --keep-daily 7 --keep-weekly 4 --keep-monthly 6
   ark forget --keep-within 30d
   ark forget --keep-within-daily 14d --keep-within-monthly 1y
   ark forget --keep-daily 7 --keep-yearly unlimited
   ark forget --keep-last 5 --keep-tag pinned

   Removes snapshots. Either name ids, or give a policy that says what to keep;
   the policy is applied per series (source type, source name and host). A policy that
   keeps nothing is refused, use --all to remove every matching snapshot on purpose.
   --keep-tag keeps what carries all tags of a list and is the one rule that can keep
   nothing of a series: the run then fails and removes nothing.
   Hours, days, weeks, months and years count in local time (TZ).
   A period rule with count left at the end of a series keeps its oldest snapshot too.
   --keep-within-hourly to --keep-within-yearly are the period rules bounded by a
   DURATION instead of a count: the newest of every period younger than it.
   Takes the exclusive lock, so it exits 3 beside a running backup; a scheduled run
   that may overlap one wants --lock-wait. --dry-run takes the shared lock.
   Chunks stay until prune.`,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "keep-last", Usage: "keep the `N` newest, unlimited for all"},
			&cli.StringFlag{Name: "keep-hourly", Usage: "keep the newest of `N` hours, unlimited for all"},
			&cli.StringFlag{Name: "keep-daily", Usage: "keep the newest of `N` days, unlimited for all"},
			&cli.StringFlag{Name: "keep-weekly", Usage: "keep the newest of `N` weeks, unlimited for all"},
			&cli.StringFlag{Name: "keep-monthly", Usage: "keep the newest of `N` months, unlimited for all"},
			&cli.StringFlag{Name: "keep-yearly", Usage: "keep the newest of `N` years, unlimited for all"},
			&cli.StringFlag{
				Name:  "keep-within",
				Usage: "keep everything younger than `DURATION` in years, months, days and hours, e.g. 30d, 72h, 1y6m (m is months)",
			},
			&cli.StringFlag{
				Name:  "keep-within-hourly",
				Usage: "keep the newest of every hour within `DURATION`, m is months",
			},
			&cli.StringFlag{
				Name:  "keep-within-daily",
				Usage: "keep the newest of every day within `DURATION`, m is months",
			},
			&cli.StringFlag{
				Name:  "keep-within-weekly",
				Usage: "keep the newest of every week within `DURATION`, m is months",
			},
			&cli.StringFlag{
				Name:  "keep-within-monthly",
				Usage: "keep the newest of every month within `DURATION`, m is months",
			},
			&cli.StringFlag{
				Name:  "keep-within-yearly",
				Usage: "keep the newest of every year within `DURATION`, m is months",
			},
			&listFlag{
				Name:  "keep-tag",
				Usage: "keep what carries all of `TAG[,TAG...]`, '' for untagged, repeatable: any list keeps",
			},
			&cli.BoolFlag{Name: "all", Usage: "remove every snapshot matching the filter"},
			&cli.StringFlag{Name: "source", Aliases: []string{"s"}, Usage: "filter by source `NAME`"},
			&cli.StringFlag{
				Name:  "type",
				Usage: "filter by source `TYPE`, file, docker-volume or stream, other values exit 2, embedder types are listed without the flag",
			},
			&cli.StringSliceFlag{
				Name:      "tag",
				Aliases:   []string{"t"},
				Usage:     "filter by `TAG`, repeatable",
				Validator: noEmptyTag,
			},
			&cli.StringFlag{Name: "host", Usage: "filter by host `NAME`"},
			labelFlag("must carry the label `KEY=VALUE`, repeatable, all must match"),
			&cli.BoolFlag{Name: "prune", Usage: "run prune afterwards"},
			&cli.BoolFlag{Name: "dry-run", Aliases: []string{"n"}, Usage: "show keep and remove lists, delete nothing"},
			&cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "skip the confirmation prompt"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			lp := profileFrom(ctx)
			var ids []ark.SnapshotID
			for _, arg := range cmd.Args().Slice() {
				ids = append(ids, ark.SnapshotID(arg))
			}
			// named ids are removed as named: the profile's policy and
			// snapshot scope do not apply to them
			scope := lp
			if len(ids) > 0 {
				scope = nil
			}
			policy, err := forgetPolicy(cmd, scope)
			if err != nil {
				return err
			}
			labels, err := labelValue(cmd, true)
			if err != nil {
				return err
			}
			typ, err := typeValue(cmd)
			if err != nil {
				return err
			}
			filter := ark.SnapshotFilter{
				Labels: labels,
				IDs:    ids,
				Source: cmd.String("source"),
				Type:   typ,
				Tags:   cmd.StringSlice("tag"),
				Host:   cmd.String("host"),
			}
			prune := cmd.Bool("prune")
			if scope != nil {
				pf, err := profileScope(cmd, scope, &filter)
				if err != nil {
					return err
				}
				if !cmd.IsSet("host") {
					if filter.Host, err = profileHost(ctx, cmd, scope, pf); err != nil {
						return err
					}
				}
			}
			if lp != nil && !cmd.IsSet("prune") {
				prune = lp.Forget.Prune
			}
			hasPolicy := !policy.Empty()
			given, err := forgetPolicy(cmd, nil)
			if err != nil {
				return err
			}
			switch {
			case cmd.Bool("all") && !given.Empty():
				return exitcode.Usagef("--all removes every matching snapshot, do not give --keep-* rules")
			case len(ids) > 0 && hasPolicy:
				return exitcode.Usagef("give snapshot ids or a policy, not both")
			case len(ids) > 0 && cmd.Bool("all"):
				return exitcode.Usagef("--all removes by filter, do not name ids")
			}
			run := func(ctx context.Context) error { return runForget(ctx, cmd, policy, filter, prune) }
			// a dry run removes nothing, so the hooks around a removal do not run
			if cmd.Bool("dry-run") {
				return run(ctx)
			}
			return withHooks(ctx, lp, "forget", run)
		},
	}
}

// runForget removes what policy or the ids in filter select, after a
// confirmation, and prunes afterwards when prune is set.
func runForget(
	ctx context.Context,
	cmd *cli.Command,
	policy ark.ForgetPolicy,
	filter ark.SnapshotFilter,
	prune bool,
) error {
	repo, err := openRepo(ctx, cmd)
	if err != nil {
		return err
	}
	defer repo.Close()

	// --all turns the filter into an id list, the library refuses an empty
	// policy; a profile's policy does not apply to it
	if cmd.Bool("all") {
		policy = ark.ForgetPolicy{}
		matches, err := repo.Snapshots(ctx, filter)
		if err != nil {
			return fmt.Errorf("forget: %w", err)
		}
		for _, s := range matches {
			filter.IDs = append(filter.IDs, s.ID)
		}
		if len(filter.IDs) == 0 {
			dry := cmd.Bool("dry-run")
			return nothingRemoved(ctx, cmd, repo, prune && !dry,
				&ark.ForgetResult{Keep: nil, Remove: nil, DryRun: dry})
		}
	}

	p := printer(cmd)
	if cmd.Bool("dry-run") {
		res, err := repo.Forget(ctx, policy, filter, ark.WithForgetDryRun())
		if err != nil {
			return fmt.Errorf("forget: %w", err)
		}
		warnSetAside(p, res)
		warnFilteredNamed(p, filter, res)
		return printForget(cmd, res)
	}

	// The prompt runs under the exclusive lock: what it names is what goes,
	// and a running backup fails the run before anyone is asked.
	asks := p.Asks()
	var pr *out.Progress
	var declined error
	res, err := repo.Forget(ctx, policy, filter, ark.WithForgetConfirm(func(res *ark.ForgetResult) error {
		warnSetAside(p, res)
		warnFilteredNamed(p, filter, res)
		if len(res.Remove) == 0 {
			return nil
		}
		// only a question shows the list first; --yes and scripts keep the
		// per-snapshot lines after the removal
		if asks {
			printRemoveLines(p, "remove", res.Remove)
		}
		question := fmt.Sprintf("remove %d snapshots", len(res.Remove))
		if prune {
			question += " and prune unreferenced data"
		}
		if declined = p.Confirm(ctx, question); declined != nil {
			return declined
		}
		pr = startProgress(p, "forget")
		return nil
	}))
	if declined != nil {
		return declined
	}
	if err != nil {
		if pr != nil {
			pr.Fail()
		}
		return fmt.Errorf("forget: %w", err)
	}
	if pr == nil {
		return nothingRemoved(ctx, cmd, repo, prune, res)
	}
	pr.Done()
	if asks {
		p.Linef("removed %d snapshots, kept %d", len(res.Remove), len(res.Keep))
	} else if err := printForget(cmd, res); err != nil {
		return err
	}
	if prune {
		return runPrune(ctx, cmd, repo, false)
	}
	return nil
}

// nothingRemoved ends a forget that removed nothing. With prune the prune
// still runs, and the question of the removal never ran, so ask for the prune
// as ark prune does, before anything is printed: without a terminal a missing
// --yes exits 2 and leaves stdout empty.
func nothingRemoved(
	ctx context.Context,
	cmd *cli.Command,
	repo *ark.Repository,
	prune bool,
	res *ark.ForgetResult,
) error {
	if prune {
		if err := printer(cmd).Confirm(ctx, "prune unreferenced data"); err != nil {
			return err
		}
	}
	if err := printForget(cmd, res); err != nil {
		return err
	}
	if !prune {
		return nil
	}
	return runPrune(ctx, cmd, repo, false)
}

// forgetPolicy is the profile's forget policy with every --keep-* flag given
// on the command line put over its rule; --keep-tag replaces the profile's
// lists. A bad count or duration is a usage error.
func forgetPolicy(cmd *cli.Command, lp *loadedProfile) (ark.ForgetPolicy, error) {
	var policy ark.ForgetPolicy
	if lp != nil {
		policy = lp.ForgetPolicy()
	}
	for _, f := range []struct {
		name string
		dst  *ark.KeepCount
	}{
		{"keep-last", &policy.KeepLast},
		{"keep-hourly", &policy.KeepHourly},
		{"keep-daily", &policy.KeepDaily},
		{"keep-weekly", &policy.KeepWeekly},
		{"keep-monthly", &policy.KeepMonthly},
		{"keep-yearly", &policy.KeepYearly},
	} {
		if cmd.IsSet(f.name) {
			n, err := ark.ParseKeepCount(cmd.String(f.name))
			if err != nil {
				return policy, exitcode.Usagef("--%s: %v", f.name, err)
			}
			*f.dst = n
		}
	}
	for _, f := range []struct {
		name string
		dst  *ark.Within
	}{
		{"keep-within", &policy.KeepWithin},
		{"keep-within-hourly", &policy.KeepWithinHourly},
		{"keep-within-daily", &policy.KeepWithinDaily},
		{"keep-within-weekly", &policy.KeepWithinWeekly},
		{"keep-within-monthly", &policy.KeepWithinMonthly},
		{"keep-within-yearly", &policy.KeepWithinYearly},
	} {
		if !cmd.IsSet(f.name) {
			continue
		}
		// an empty value drops the profile's rule
		*f.dst = ark.Within{}
		if s := cmd.String(f.name); s != "" {
			w, err := ark.ParseWithin(s)
			if err != nil {
				return policy, exitcode.Usagef("--%s: %v", f.name, err)
			}
			*f.dst = w
		}
	}
	if cmd.IsSet("keep-tag") {
		policy.KeepTags = nil
		for _, list := range listValue(cmd, "keep-tag") {
			policy.KeepTags = append(policy.KeepTags, ark.ParseTagList(list))
		}
	}
	return policy, nil
}

// warnSetAside names the snapshots a policy run kept without a rule seeing
// them: those dated in the future and those whose tree is not stored.
// warnFilteredNamed says so when a filter flag beside named ids kept some of
// them, which would otherwise read as a removal that did nothing.
func warnFilteredNamed(p *out.Printer, filter ark.SnapshotFilter, res *ark.ForgetResult) {
	if len(filter.IDs) == 0 ||
		(filter.Source == "" && filter.Type == "" && filter.Host == "" &&
			len(filter.Tags) == 0 && len(filter.Labels) == 0) {
		return
	}
	named := make(map[ark.SnapshotID]bool, len(filter.IDs))
	for _, id := range filter.IDs {
		named[id] = true
	}
	if kept := len(named) - len(res.Remove); kept > 0 {
		p.Warnf("the filter flags keep %d of the %d named snapshots, they are not removed", kept, len(named))
	}
}

func warnSetAside(p *out.Printer, res *ark.ForgetResult) {
	for _, s := range res.Future {
		warnFuture(p, s)
	}
	for _, s := range res.MissingTree {
		p.Warnf("snapshot %s (%s): tree missing, run check; "+
			"forget keeps it and counts it in no rule, name its id to remove it",
			out.ShortID(s.ID), timeAndHost(s))
	}
	// A kept snapshot whose backup warned may lack entries and counts in the
	// rules like any other, so the plan names it. The stored count also holds
	// a parent the backup did not use, which leaves the snapshot complete.
	for _, s := range res.Keep {
		if s.Stats.Warnings > 0 {
			p.Warnf("snapshot %s (%s) is kept and carries %s from its backup: "+
				"entries left out or cut short, or a parent not used",
				out.ShortID(s.ID), timeAndHost(s), out.Warnings(s.Stats.Warnings))
		}
	}
}

func printForget(cmd *cli.Command, res *ark.ForgetResult) error {
	p := printer(cmd)
	if p.Mode().JSON {
		return p.JSON(map[string]any{
			"keep":    out.KeptSnapshots(res.Keep, res.KeepReasons),
			"remove":  out.Snapshots(res.Remove),
			"dry_run": res.DryRun,
		})
	}
	verb := "removed"
	if res.DryRun {
		verb = "would remove"
	}
	printRemoveLines(p, verb, res.Remove)
	p.Linef("%s %d snapshots, kept %d", verb, len(res.Remove), len(res.Keep))
	return nil
}

func printRemoveLines(p *out.Printer, verb string, snaps []*ark.Snapshot) {
	for _, s := range snaps {
		if s.CreatedAt.IsZero() {
			p.Linef("%s %s (unread manifest)", verb, p.Name(string(s.ID)))
			continue
		}
		note := ""
		if s.Stats.Warnings > 0 {
			note = ", " + out.Warnings(s.Stats.Warnings)
		}
		p.Linef("%s %s %s (%s%s)", verb, p.Name(string(s.ID)), out.Time(s.CreatedAt), p.Name(s.SourceName), note)
	}
}

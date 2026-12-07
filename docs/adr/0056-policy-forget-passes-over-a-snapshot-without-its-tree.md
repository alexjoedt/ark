# 0056: Policy forget passes over a snapshot without its tree

Status: accepted
Date: 2026-12-07

## Context

A forget by policy judged manifests only. A snapshot whose root tree was not stored, because its
pack was deleted or damaged, still took the newest place of its series: `--keep-last 1` kept it,
a snapshot that restores nothing, and removed the newest one that did. The next prune then swept
the data of the only snapshot worth having. The principle that ark never loses data applies: a
policy must not trade a snapshot that restores for one that does not.

Two snapshots of one `created_at` were a second loose end. The walk took them in the order they
came, and `forget_impl.go` sorted with a stable sort by time alone, so which of the two a rule
kept was left to the order of the input.

## Decision

Before the rules run, forget looks up the tree each snapshot starts at in the index. A snapshot
whose tree no index lists in a stored pack takes no place: no rule counts it, no period takes it,
no window starts at it, and it does not count as the snapshot that keeps its series. Policy never
removes it either. It is kept with the one reason `tree missing, run check`, listed in
`ForgetResult.MissingTree`, and `ark forget` warns about each one.

Snapshots are ordered by time and then by ID, the larger first, wherever forget orders them, so
of two snapshots of one instant every run counts the same one as the newer.

- Not the behaviour as it was, documented, because it removes a snapshot that restores to keep one
  that does not.
- Not removing the damaged snapshot with the unkept ones, because the tree can come back: a pack
  restored from a copy, or an index rebuilt by `ark repair index`. A policy that deletes on a
  lookup that failed turns one lost pack into lost history. Removing it stays the user's call,
  `ark forget <id>`.
- Not a walk of the whole tree per snapshot, because that is what `ark check` does, and it would
  make every forget read every tree node. The root is one lookup in an index that is loaded once.

## Consequences

A forget by policy loads the tree index under the lock it
already holds. When the index does not load, the run fails and removes nothing, a dry run too:
going on would count every snapshot again, which is the behaviour this decision ends
(`TestForgetPolicyStopsWhenTheTreeIndexDoesNotLoad`). A snapshot that lost a tree below its root,
or a chunk, is still counted like any
other: only `ark check` finds those. `TestForgetPolicyPassesOverASnapshotWithoutItsTree` pins the
rule for a dry run and a real one, `TestForgetWarnsAboutASnapshotWithoutItsTree` the warning.

The tie follows the ID, which is random, so it carries no meaning beyond being the same in every
run: `TestForgetPicksTheSameOfTwoSnapshotsOfOneInstant` shuffles the listing. No stored fixture
changed its keep set.

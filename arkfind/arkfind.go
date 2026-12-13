// Package arkfind searches the snapshots of a repository for entries whose
// path matches a glob pattern. It is built only on [ark.Reader.Snapshots]
// and [ark.Reader.Walk], and matches with [arkglob] under the same rules
// as excludes, which are restic's: a pattern without a "/" matches a base
// name anywhere, a pattern with one matches any run of path components, a
// leading "/" anchors it at the snapshot root, and a matched directory yields
// every entry below it too.
package arkfind

import (
	"context"
	"errors"
	"fmt"
	"path"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkglob"
)

var errLimit = errors.New("arkfind: limit reached")

// Match is one entry of one snapshot whose path matched a pattern.
type Match struct {
	Snapshot *ark.Snapshot
	// File is the entry as Walk yields it: a directory's path carries a
	// trailing slash.
	File ark.FileInfo
}

// Option configures a Find call.
type Option func(*config)

type config struct{ limit int }

// WithLimit ends the search after n matches: fn ran n times and Find returns
// nil, and no later snapshot is read. Find returns nil also when exactly n
// matches exist, so a caller that must tell a cut search from a complete one
// asks for n+1 and takes the extra match as the sign of a cut. n <= 0 means no
// limit. To stop on a condition of its own, fn returns an error, which Find
// returns unchanged.
func WithLimit(n int) Option { return func(c *config) { c.limit = n } }

// Find calls fn for every entry of the snapshots selected by filter whose path
// matches any of patterns. It opens one Reader for the search and closes it
// before it returns; see FindReader for the rest.
//
// fn runs on the calling goroutine while the Reader holds the repository's
// shared lock, so fn must not call an operation that takes the exclusive lock,
// such as Prune, RebuildIndex or ChangePassword: it waits out the lock timeout
// and fails with [ark.ErrRepoLocked].
//
// The lock is held for the whole search, so a Forget, Prune, RebuildIndex or
// ChangePassword from another process waits for its end or fails with
// [ark.ErrRepoLocked] once its lock timeout runs out.
//
// Cost: one shared lock and one tree index load for the whole search, then
// what FindReader costs.
func Find(
	ctx context.Context,
	repo *ark.Repository,
	filter ark.SnapshotFilter,
	patterns []string,
	fn func(Match) error,
	opts ...Option,
) error {
	matcher, err := compile(patterns)
	if err != nil {
		return err
	}
	rd, err := repo.OpenReader(ctx)
	if err != nil {
		return fmt.Errorf("arkfind: open reader: %w", err)
	}
	defer rd.Close()
	return find(ctx, rd, filter, matcher, fn, opts)
}

// FindReader calls fn for every entry of the snapshots selected by filter
// whose path matches any of patterns, through an open Reader, so a caller that
// holds one searches under its lock and with its tree cache.
//
// Snapshots are searched newest first, the order of Reader.Snapshots. The
// matches of one snapshot arrive one after another in tree order, parents
// before children, so a caller groups them by watching Match.Snapshot change.
// fn runs on the calling goroutine and may call rd.
//
// The Reader loads each index once, at its first read, so a snapshot stored
// after that is listed but its trees are not found: the search ends with an
// error wrapping [ark.ErrMissingTree]. A search that must see new snapshots
// uses a new Reader, or Find.
//
// WithLimit ends the search after that many matches.
//
// No patterns, or a pattern arkglob rejects, return an error wrapping
// [path.ErrBadPattern] before the repository is touched. An error from fn ends
// the search and is returned unchanged. A snapshot forgotten after the
// snapshot list was read is skipped; any other error from walking a snapshot
// ends the search and names the snapshot. A cancelled ctx ends the search with
// ctx.Err().
//
// Cost: one read of every snapshot manifest, then one Walk per selected
// snapshot, reading every tree node of it the Reader has not read yet. No file
// content is read.
func FindReader(
	ctx context.Context,
	rd *ark.Reader,
	filter ark.SnapshotFilter,
	patterns []string,
	fn func(Match) error,
	opts ...Option,
) error {
	matcher, err := compile(patterns)
	if err != nil {
		return err
	}
	return find(ctx, rd, filter, matcher, fn, opts)
}

func compile(patterns []string) (*arkglob.Matcher, error) {
	if len(patterns) == 0 {
		return nil, fmt.Errorf("arkfind: no pattern: %w", path.ErrBadPattern)
	}
	return arkglob.New(patterns...)
}

func find(
	ctx context.Context,
	rd *ark.Reader,
	filter ark.SnapshotFilter,
	matcher *arkglob.Matcher,
	fn func(Match) error,
	opts []Option,
) error {
	var cfg config
	for _, o := range opts {
		o(&cfg)
	}
	n := 0
	snaps, err := rd.Snapshots(ctx, filter)
	if err != nil {
		return fmt.Errorf("arkfind: list snapshots: %w", err)
	}
	for _, snap := range snaps {
		var fnErr error
		err := rd.Walk(ctx, snap.ID, func(fi ark.FileInfo) error {
			if !matcher.Match(fi.Path) {
				return nil
			}
			fnErr = fn(Match{Snapshot: snap, File: fi})
			if fnErr == nil {
				n++
				if cfg.limit > 0 && n >= cfg.limit {
					return errLimit
				}
			}
			return fnErr
		})
		if fnErr != nil {
			return fnErr
		}
		if errors.Is(err, errLimit) {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err == nil || vanished(ctx, rd, snap.ID, err) {
			continue
		}
		return fmt.Errorf("arkfind: snapshot %s: %w", snap.ID, err)
	}
	return nil
}

// vanished reports whether err comes from a snapshot that was forgotten after
// the list was read: its manifest is gone, or a tree of it a prune removed.
// A missing tree can be data loss too, so the snapshot is looked up again
// before its error is dropped.
func vanished(ctx context.Context, rd *ark.Reader, id ark.SnapshotID, err error) bool {
	if !errors.Is(err, ark.ErrSnapshotNotFound) && !errors.Is(err, ark.ErrMissingTree) {
		return false
	}
	_, err = rd.Snapshots(ctx, ark.SnapshotFilter{IDs: []ark.SnapshotID{id}})
	return errors.Is(err, ark.ErrSnapshotNotFound)
}

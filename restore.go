package ark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"
)

type restoreStats struct {
	FilesRestored int64
	BytesRestored int64
	Skipped       []error
	Warnings      []error
	ChunksFetched int64
	Duration      time.Duration
}

// runRestore streams a snapshot into sink, one file at a time in tree order,
// with the chunks of the upcoming files fetched while the sink writes the
// current one (streamSnapshot).
func (r *Repository) runRestore(
	ctx context.Context,
	snapshotID SnapshotID,
	sink Sink,
	opts restoreOptions,
) (*restoreStats, error) {
	logger := r.logger.With("component", "restore", "snapshot", snapshotID)

	start := time.Now()

	m, err := r.loadManifest(ctx, snapshotID)
	if err != nil {
		return nil, err
	}

	// Fetches report from their own goroutines while the sink reports from
	// this one; the handler sees one call at a time.
	var progressMu sync.Mutex
	report := opts.progress
	opts.progress = func(e ProgressEvent) {
		progressMu.Lock()
		defer progressMu.Unlock()
		report(e)
	}
	opts.progress(ProgressEvent{Phase: PhaseLoad})

	if err := r.checkRestorePaths(ctx, m, opts.paths); err != nil {
		return nil, err
	}

	meta := SourceMeta{
		Name:     m.SourceName,
		Type:     m.SourceType,
		Labels:   m.Labels,
		Excludes: m.Excludes,
	}
	if err := sink.Open(ctx, meta); err != nil {
		return nil, fmt.Errorf("restore: sink rejected snapshot: %w", err)
	}

	limit := defaultRestoreCache
	if opts.cacheSet {
		limit = opts.cacheLimit
	}
	chunks, trees := r.stores()
	fetcher := r.newChunkFetcher(ctx, chunks, newChunkCache(limit))
	defer fetcher.close()
	fetcher.onRead = func(read int64) {
		opts.progress(ProgressEvent{Phase: PhaseFetch, ChunksDone: read, ChunksTotal: m.Stats.ChunksTotal})
	}

	logger.InfoContext(ctx, "starting restore", "files", m.Stats.FileCount, "chunks", m.Stats.ChunksTotal)

	var stats restoreStats
	err = streamSnapshot(ctx, trees, fetcher, m, newPathFilter(opts.paths), func(entry openEntry) error {
		return receive(ctx, sink, entry, m, &stats, opts)
	})
	if err != nil {
		// Close follows a successful Open on abort too; a streaming sink
		// otherwise waits on input that never comes.
		if closeErr := sink.Close(); closeErr != nil {
			logger.WarnContext(ctx, "sink close after failed restore", "error", closeErr)
		}
		return nil, err
	}

	warnings, err := sortMetadata(sink.Close())
	if err != nil {
		return nil, fmt.Errorf("restore: sink close failed: %w", err)
	}
	stats.Warnings = append(stats.Warnings, warnings...)

	stats.ChunksFetched = fetcher.read
	stats.Duration = time.Since(start)
	opts.progress(ProgressEvent{
		Phase:       PhaseFinalize,
		FilesTotal:  m.Stats.FileCount,
		FilesDone:   stats.FilesRestored,
		BytesTotal:  m.Stats.TotalSize,
		BytesDone:   stats.BytesRestored,
		ChunksTotal: m.Stats.ChunksTotal,
		ChunksDone:  stats.ChunksFetched,
	})
	logger.InfoContext(ctx, "restore completed",
		"files", stats.FilesRestored,
		"bytes", stats.BytesRestored,
		"skipped", len(stats.Skipped),
		"warnings", len(stats.Warnings),
		"duration", stats.Duration,
	)
	return &stats, nil
}

// errAllMatched stops the walk of checkRestorePaths once every path matched.
var errAllMatched = errors.New("every path matched")

// checkRestorePaths returns an error wrapping ErrPathNotFound for the first of
// paths that matches no entry of the snapshot. A path that normalizes to the
// empty string, the root, is no restriction (newPathFilter) and always
// matches.
func (r *Repository) checkRestorePaths(ctx context.Context, m *manifest, paths []string) error {
	filter := newPathFilter(paths)
	if filter.all() {
		return nil
	}
	missing := map[string]string{} // normalized path to the path as given
	for _, p := range paths {
		if n := normEntryPath(p); n != "" {
			missing[n] = p
		}
	}
	_, trees := r.stores()
	err := walkSnapshot(ctx, trees, m, filter, nil, func(fe fileEntry) error {
		delete(missing, normEntryPath(fe.Path))
		if len(missing) == 0 {
			return errAllMatched
		}
		return nil
	})
	if err != nil && !errors.Is(err, errAllMatched) {
		return err
	}
	for _, p := range paths {
		for _, orig := range missing {
			if orig == p {
				return fmt.Errorf("restore: %w: %q", ErrPathNotFound, p)
			}
		}
	}
	return nil
}

// openEntry is one entry of the snapshot with its content stream opened ahead
// of time, nil when the entry carries no content.
type openEntry struct {
	fe     fileEntry
	stream *chunkStream
}

func (e openEntry) close() {
	if e.stream != nil {
		_ = e.stream.Close() // never fails, only cancels
	}
}

// restoreLookahead is the most entries a restore opens ahead of the sink.
// ponytail: a fixed count, a few MiB of entries at most; bound by bytes if
// entries with long paths or many xattrs make that matter.
const restoreLookahead = 4096

// streamSnapshot hands every entry of the snapshot to fn in tree order with
// its content already streaming. One goroutine walks the tree and opens the
// chunk streams of the upcoming files, so their fetches run while fn writes
// the current one; the bytes held ahead are bounded by the fetcher's budget
// and the cache, whatever the size of the snapshot. fn's error, or a
// cancelled ctx, stops the walk; the streams opened ahead are drained and
// closed before streamSnapshot returns, so only the reads that already run are
// left for the caller to stop with fetcher.close.
func streamSnapshot(
	ctx context.Context,
	trees *objectStore,
	fetcher *chunkFetcher,
	m *manifest,
	filter pathFilter,
	fn func(entry openEntry) error,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The queue holds the files opened ahead of fn. The byte budget bounds
	// the files with content: the walk opens a stream only once the one before
	// has its chunks, so a pack read takes the chunks of many small files.
	// Its depth bounds the rest (directories, empty files).
	queue := make(chan openEntry, restoreLookahead)
	walkErr := make(chan error, 1)
	go func() {
		defer close(queue)
		walkErr <- walkSnapshot(ctx, trees, m, filter, nil, func(fe fileEntry) error {
			entry := openEntry{fe: fe}
			if fe.Type == FileTypeRegular {
				if err := fetcher.ready(ctx); err != nil {
					return err
				}
				entry.stream = fetcher.reader(fe.Chunks)
			}
			select {
			case queue <- entry:
				return nil
			case <-ctx.Done():
				entry.close()
				return ctx.Err()
			}
		})
	}()

	var err error
	for entry := range queue {
		if err == nil {
			err = ctx.Err() // a cancelled caller stops even when everything is fetched
		}
		if err != nil {
			entry.close() // drain the files opened ahead of the failure
			continue
		}
		err = fn(entry)
		entry.close() // gives up the chunks fn left unread
		if err != nil {
			cancel() // stop the walk before draining
		}
	}
	if err == nil {
		err = <-walkErr
	}
	return err
}

// receive hands one entry to the sink.
func receive(
	ctx context.Context,
	sink Sink,
	entry openEntry,
	m *manifest,
	stats *restoreStats,
	opts restoreOptions,
) error {
	fe := entry.fe
	var rd io.Reader
	var files int64
	switch fe.Type {
	case FileTypeRegular:
		// The sink sees a plain reader and never learns about the CAS.
		rd = entry.stream
		files = 1

	case FileTypeHardlink:
		// No bytes move, but a file appears on disk.
		files = 1

	case FileTypeDirectory, FileTypeSymlink, FileTypeFifo, FileTypeCharDevice, FileTypeBlockDevice,
		FileTypeUnsupported:
		// Metadata only.
	}

	err := sink.Receive(ctx, fe.FileInfo, rd)
	switch {
	case rd == nil && errors.Is(err, ErrEntrySkipped):
		// An entry without content the sink cannot create, a device node
		// without the privilege, costs that entry and not the restore. It
		// goes first: an entry not created has no metadata to warn about.
		stats.Skipped = append(stats.Skipped, fmt.Errorf("restore: skipped %s: %w", fe.Path, err))
	case err == nil || errors.Is(err, ErrEntryMetadata) && metadataOnly(err):
		stats.FilesRestored += files
		if rd != nil {
			stats.BytesRestored += fe.Size
		}
		if err != nil {
			stats.Warnings = append(stats.Warnings, fmt.Errorf("restore: %s: %w", fe.Path, err))
		}
	default:
		// Metadata leaves next to a failure are dropped, as sortMetadata
		// drops them for Close: the failure alone fails the restore.
		if _, failed := sortMetadata(err); failed != nil {
			err = failed
		}
		return fmt.Errorf("restore: sink error for %s: %w", fe.Path, err)
	}

	opts.progress(ProgressEvent{
		Phase:       PhaseWrite,
		CurrentPath: fe.Path,
		FilesTotal:  m.Stats.FileCount,
		FilesDone:   stats.FilesRestored,
		BytesTotal:  m.Stats.TotalSize,
		BytesDone:   stats.BytesRestored,
	})
	return nil
}

// metadataOnly reports whether err holds nothing but [ErrEntryMetadata]
// leaves, so a Receive error that joins one with a real failure is not one.
func metadataOnly(err error) bool {
	_, failed := sortMetadata(err)
	return failed == nil
}

// wrapErrorsType is the type [fmt.Errorf] returns for two or more %w.
var wrapErrorsType = reflect.TypeOf(fmt.Errorf("%w%w", ErrEntryMetadata, ErrEntryMetadata))

// sortMetadata sorts the error of Sink.Close into the entries it restored
// without all of their metadata, the leaves wrapping ErrEntryMetadata, and
// what fails the restore, everything else. An error from [fmt.Errorf] with
// two or more %w wraps the sentinel, however deep, next to its cause and is
// one leaf. Any other error wrapping several, [errors.Join] among them, also
// below a single %w, is sorted leaf by leaf, so a failure next to a warning
// still fails, even next to the bare sentinel.
func sortMetadata(err error) (warnings []error, failed error) {
	var failures []error
	var sort func(err error)
	sort = func(err error) {
		if !errors.Is(err, ErrEntryMetadata) {
			failures = append(failures, err)
			return
		}
		for e := err; e != nil; e = errors.Unwrap(e) {
			j, ok := e.(interface{ Unwrap() []error })
			if !ok {
				continue
			}
			if reflect.TypeOf(e) == wrapErrorsType {
				break
			}
			for _, leaf := range j.Unwrap() {
				sort(leaf)
			}
			return
		}
		warnings = append(warnings, fmt.Errorf("restore: %w", err))
	}
	if err != nil {
		sort(err)
	}
	return warnings, errors.Join(failures...)
}

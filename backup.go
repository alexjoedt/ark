package ark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/alexjoedt/ark/internal/chunker"
	"github.com/alexjoedt/ark/internal/laterbuild"
)

// backupManifest returns the manifest of a backup of meta with opts as it
// starts: without the parent, the time, the root and the stats.
func backupManifest(meta SourceMeta, opts backupOptions) *manifest {
	return &manifest{
		Version:    manifestVersion,
		ID:         newSnapshotID(),
		SourceName: meta.Name,
		SourceType: meta.Type,
		Labels:     mergeLabels(meta.Labels, opts.labels),
		Excludes:   slices.Clone(meta.Excludes),
		Tags:       opts.tags,
		Host:       opts.host,
		Comment:    opts.comment,
	}
}

// runBackup executes the CDC backup pipeline by walking src and chunking
// every regular file into the CAS. Returns the completed manifest and the
// warnings: that no parent was found or the one found did not load, then
// the entries that changed while the backup ran.
func (r *Repository) runBackup(
	ctx context.Context, src Source, meta SourceMeta, opts backupOptions, session *packSession,
) (*manifest, []error, error) {
	start := time.Now()

	logger := r.logger.With("component", "backup", "source", meta.Name, "host", opts.host)
	parentID := opts.parent
	var lookupWarning []error
	if parentID == "" {
		var err error
		parentID, err = r.latestSnapshotID(ctx, seriesKey{meta.Type, meta.Name, opts.host})
		if err != nil {
			logger.DebugContext(ctx, "failed to resolve the parent snapshot", "error", err)
			lookupWarning = []error{fmt.Errorf(
				"no parent snapshot, so every file is read again and the snapshot has no parent: %w", err)}
		}
	}

	parent, checked, err := r.parentFiles(ctx, session, parentID, meta)
	// A node is named by its content alone, so a backup beside a damaged one
	// stores none in its place: it reuses the damaged blob wherever its tree
	// holds the same node. A node that opens but decodes badly is no blob the
	// new tree can share, so it only costs the parent.
	if errors.As(err, new(damagedNodeError)) {
		return nil, nil, fmt.Errorf("parent snapshot %s has a damaged tree, which a new snapshot would share, "+
			"so nothing is stored; find the damaged pack with ark check --read-packs and move it out of the "+
			"repository, as the troubleshooting steps for corrupt objects describe: %w", parentID, err)
	}
	if err != nil {
		logger.DebugContext(ctx, "failed to load the parent snapshot, reading every file",
			"parent", parentID, "error", err)
		const then = "so every file is read again and the snapshot has no parent"
		if errors.As(err, new(otherSourceError)) {
			err = fmt.Errorf("parent snapshot %s %w, %s", parentID, err, then)
		} else {
			err = fmt.Errorf("parent snapshot %s did not load, %s: %w", parentID, then, err)
		}
		lookupWarning = append(lookupWarning, err)
		parentID = ""
	}

	createdAt := time.Now()
	if opts.timeSet {
		createdAt = opts.time
	}
	m := backupManifest(meta, opts)
	m.ParentID, m.CreatedAt = parentID, createdAt

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var cr *chunker.Chunker
	w := newChunkWriter(ctx, session.chunks, r.concurrency)
	var scannedEntries []fileEntry
	// reused numbers the entries that kept their parent's chunks unread and
	// unchecked: taken before a finished load of the data index could tell
	// that one of them is lost. checkReused looks them up before the commit.
	var reused []int
	var stats SnapshotStats
	// changes holds the read of every entry that changed while the backup
	// ran, by its number in scannedEntries.
	changes := map[int]fileRead{}

	// Progress calls never overlap, but the readers finish files concurrently.
	// An empty path counts a hardlink, which reads nothing and reports nothing;
	// one that dropChanged takes out later stays counted until PhaseFinalize.
	// A changed entry is logged here, as soon as it is seen, so a backup that
	// fails later still leaves a trace of it; one dropped at open counts as no
	// file.
	var progressMu sync.Mutex
	var filesDone int64
	var bytesDone int64
	var scan *backupScan
	fileDone := func(path string, read fileRead) {
		if read.changed != nil {
			// The message is the one for a changed entry, also for an
			// unreadable one: a log reader tells them apart by the error.
			logger.WarnContext(ctx, "entry changed during the backup",
				"path", path, "dropped", read.dropped, "error", read.changed)
		}
		if read.dropped {
			return
		}
		progressMu.Lock()
		defer progressMu.Unlock()
		filesDone++
		if path == "" {
			return
		}
		bytesDone += refsSize(read.chunks)
		filesTotal, bytesTotal := scan.totals()
		opts.progress(ProgressEvent{
			Phase: PhaseStore, CurrentPath: path,
			FilesDone: filesDone, BytesDone: bytesDone, FilesTotal: filesTotal, BytesTotal: bytesTotal,
		})
	}

	var readers *fileReaders
	var pending []pendingFile
	// chunkErr is the first file that failed to chunk, on either path;
	// indexErr a lookup of the parent's chunks that failed in the walk.
	var chunkErr, indexErr error
	if cs, ok := src.(ConcurrentSource); ok && cs.ConcurrentOpen() {
		readers = newFileReaders(ctx, cancel, w, r.chunker, r.concurrency, fileDone)
	}
	// A wrapper that does not forward ConcurrentOpen silently costs the
	// parallel read, so the chosen path is logged.
	logger.DebugContext(ctx, "reading files", "parallel", readers != nil)

	opts.progress(ProgressEvent{Phase: PhaseScan})
	// The scan only feeds progress events: the store neither waits for it
	// nor reads its result, and stops it once every file is stored.
	scan = startScan(ctx, src, opts, &progressMu, logger)
	defer scan.stop()

	taken := sourcePaths{}
	// extra stays nil in every backup but the one a fixture or a test runs
	// as a later build.
	var extra map[string]map[string][]byte
	for path, pairs := range laterbuild.EntryExtra(ctx) {
		if extra == nil {
			extra = map[string]map[string][]byte{}
		}
		extra[normEntryPath(path)] = pairs
	}
	// fnErr is the first error fn returned. A Source that ignores it and ends
	// Walk with nil must not turn the refused entry into a snapshot without it.
	var fnErr error
	walkEntry := func(entry FileInfo, open func() (io.ReadCloser, error)) error {
		if open != nil && entry.Type != FileTypeRegular {
			// The source could not read the entry and says so through open
			// (WalkFunc). It keeps a place until dropChanged, as a file
			// dropped at its open does.
			reason, err := taken.unreadable(entry.Path, open)
			if err != nil {
				return err
			}
			read := fileRead{changed: reason, dropped: true}
			fileDone(entry.Path, read)
			changes[len(scannedEntries)] = read
			scannedEntries = append(scannedEntries, fileEntry{Path: entry.Path})
			return nil
		}
		entry, err := taken.add(entry)
		if err != nil {
			return err
		}
		fe := fileEntry{FileInfo: entry}
		if extra != nil {
			fe.Extra = extra[normEntryPath(entry.Path)]
		}

		switch entry.Type {
		case FileTypeDirectory:
			// The root is no entry of the snapshot's tree and is not counted.
			if normEntryPath(entry.Path) != "" {
				stats.DirCount++
			}

		case FileTypeSymlink, FileTypeFifo, FileTypeCharDevice, FileTypeBlockDevice:
			// no extra stats

		case FileTypeHardlink:
			// A second name for content already stored under fe.LinkDest.
			// It restores as a file, so it counts once the walk is done, but
			// it reads no bytes.
			fileDone("", fileRead{})

		case FileTypeRegular:
			prev, take := parent[normEntryPath(entry.Path)]
			take = take && unchanged(entry, prev.FileInfo)
			unchecked := take && !checked
			// Once this backup's own load has found a loss, a file is looked
			// up before it is taken, and read when a chunk of it is gone. The
			// walk never waits for that load.
			if unchecked && session.chunks.index.sawLoss() {
				lost, err := unstoredChunk(ctx, session.chunks, prev.Chunks)
				if err != nil {
					indexErr = fmt.Errorf("failed to look up the chunks of %s: %w", entry.Path, err)
					return indexErr
				}
				take, unchecked = !lost, false
			}
			switch {
			case take:
				// The chunks are in the repository already, so they are
				// reused, exactly as a re-read would have found them.
				fe.Chunks = prev.Chunks
				// The extra field of a later build stays with the chunks. A
				// run as a later build stores what it names and no more.
				if extra == nil {
					fe.Extra = prev.Extra
				}
				if unchecked {
					reused = append(reused, len(scannedEntries))
				}
				stats.FilesUnchanged++
				fileDone(entry.Path, fileRead{chunks: fe.Chunks})
			case readers != nil:
				// The entry keeps its place in the walk order; its chunks
				// are filled in once the readers are done.
				p := pendingFile{index: len(scannedEntries), read: new(fileRead)}
				if err := readers.submit(fileJob{path: entry.Path, open: open, read: p.read}); err != nil {
					return err
				}
				pending = append(pending, p)
			default:
				if cr == nil {
					cr = chunker.New(nil, r.chunker)
				}
				read, err := chunkFile(w, cr, open)
				if err != nil {
					chunkErr = fmt.Errorf("failed to chunk file %s: %w", entry.Path, err)
					return chunkErr
				}
				fe.Chunks = read.chunks
				fileDone(entry.Path, read)
				// A dropped entry keeps its place until dropChanged, as on the
				// readers' path.
				if read.changed != nil {
					changes[len(scannedEntries)] = read
				}
			}

		case FileTypeUnsupported:
			// Sockets and the like: the format does not model them. Drop
			// the entry and count it.
			stats.Skipped++
			return nil

		default:
			stats.Skipped++
			return nil
		}

		scannedEntries = append(scannedEntries, fe)
		return nil
	}
	err = src.Walk(ctx, func(entry FileInfo, open func() (io.ReadCloser, error)) error {
		if fnErr != nil {
			return fnErr
		}
		err := walkEntry(entry, open)
		if err != nil && fnErr == nil {
			fnErr = err
		}
		return err
	})
	// A file that failed first stopped the walk and is the cause; a walk that
	// failed on its own stops the readers.
	fileFailed := chunkErr != nil || indexErr != nil || readers != nil && readers.failure() != nil
	if err != nil || fnErr != nil {
		cancel()
	}
	if readers != nil {
		chunkErr = readers.wait()
	}
	werr := w.wait()
	scan.stop()
	if fnErr != nil && !fileFailed {
		return nil, nil, fmt.Errorf("backup: walk failed: %w", fnErr)
	}
	if err != nil && !fileFailed {
		return nil, nil, fmt.Errorf("backup: walk failed: %w", err)
	}
	if indexErr != nil {
		return nil, nil, fmt.Errorf("backup: %w", indexErr)
	}
	if chunkErr != nil {
		return nil, nil, fmt.Errorf("backup: %w", chunkErr)
	}
	if werr != nil {
		return nil, nil, fmt.Errorf("backup: failed to store chunks: %w", werr)
	}
	for _, p := range pending {
		fe := &scannedEntries[p.index]
		fe.Chunks = p.read.chunks
		if p.read.changed != nil {
			changes[p.index] = *p.read
		}
	}
	if err := r.checkReused(ctx, session, scannedEntries, reused); err != nil {
		return nil, nil, fmt.Errorf("backup: %w", err)
	}
	// After checkReused, which numbers the entries as the walk appended them.
	scannedEntries, warnings := dropChanged(scannedEntries, changes)
	// A backup that dropped entries and kept no file would store a snapshot
	// that retention counts like the good one before it: directories,
	// symlinks and the like kept beside it hold no content. An honestly empty
	// source drops nothing and still stores its snapshot.
	if len(changes) > 0 && !slices.ContainsFunc(scannedEntries, func(fe fileEntry) bool {
		return fe.Type == FileTypeRegular || fe.Type == FileTypeHardlink
	}) {
		return nil, nil, fmt.Errorf("backup: no file below the root could be read, so nothing is stored; "+
			"%d dropped, the first: %w", len(warnings), warnings[0])
	}
	warnings = append(lookupWarning, warnings...)
	stats.Warnings = int64(len(warnings))
	for i := range scannedEntries {
		fe := &scannedEntries[i]
		if fe.Type == FileTypeHardlink {
			stats.FileCount++
		}
		if fe.Type != FileTypeRegular {
			continue
		}
		// A file that shrank while it was read yields fewer bytes than its
		// stat size; the snapshot records the bytes it stored.
		fe.Size = refsSize(fe.Chunks)
		stats.FileCount++
		stats.TotalSize += fe.Size
	}
	w.stats(&stats, scannedEntries)

	m.Root, m.RootTree, err = storeSnapshotTree(ctx, session.trees, scannedEntries, r.concurrency)
	if err != nil {
		return nil, nil, fmt.Errorf("backup: failed to build snapshot tree: %w", err)
	}
	if err := session.finish(ctx); err != nil {
		return nil, nil, fmt.Errorf("backup: failed to store packs: %w", err)
	}

	stats.Duration = time.Since(start)

	stats.computeRatios()

	m.Stats = storedStats(stats)

	if opts.dryRun {
		m.ID = ""
		m.CreatedAt, m.Writer = m.CreatedAt.UTC(), writer
	} else if err := r.saveManifest(ctx, m); err != nil {
		return nil, nil, err
	}
	opts.progress(ProgressEvent{
		Phase:     PhaseFinalize,
		FilesDone: stats.FileCount, FilesTotal: stats.FileCount,
		BytesDone: stats.TotalSize, BytesTotal: stats.TotalSize,
	})

	logger.InfoContext(ctx, "backup completed",
		"id", m.ID,
		"files", stats.FileCount,
		"files_unchanged", stats.FilesUnchanged,
		"chunks_total", stats.ChunksTotal,
		"chunks_new", stats.ChunksNew,
		"chunks_reused", stats.ChunksReused,
		"skipped", stats.Skipped,
		"warnings", stats.Warnings,
		"total_size", stats.TotalSize,
		"stored_size", stats.StoredSize,
		"duration", stats.Duration,
	)

	return m, warnings, nil
}

// dropChanged takes the entries that changed out of what the walk appended and
// returns the rest with one warning per changed entry, in walk order. An entry
// dropped at open goes, and with it every hardlink that names it or a dropped
// hardlink, whichever of them the source yielded first; each gets a warning
// of its own, which wraps the sentinel of the entry it led to. An entry whose
// Close reported the change stays, without its ModTime: a later backup then
// never takes its torn chunks unread (unchanged).
func dropChanged(entries []fileEntry, changes map[int]fileRead) ([]fileEntry, []error) {
	if len(changes) == 0 {
		return entries, nil
	}
	// dropped holds, per path that leaves, the sentinel of the entry at the
	// head of its hardlink chain.
	dropped := map[string]error{}
	var queue []string
	for i, read := range changes {
		if read.dropped {
			path := normEntryPath(entries[i].Path)
			queue = append(queue, path)
			dropped[path] = dropReason(read.changed)
		}
	}
	links := map[string][]string{}
	if len(queue) > 0 {
		for _, fe := range entries {
			if fe.Type == FileTypeHardlink {
				links[fe.LinkDest] = append(links[fe.LinkDest], normEntryPath(fe.Path))
			}
		}
	}
	for len(queue) > 0 {
		path := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, link := range links[path] {
			if dropped[link] == nil {
				dropped[link] = dropped[path]
				queue = append(queue, link)
			}
		}
	}

	var warnings []error
	kept := entries[:0]
	for i, fe := range entries {
		read, changed := changes[i]
		gone := dropped[normEntryPath(fe.Path)]
		switch {
		case changed:
			warnings = append(warnings, fmt.Errorf("%s: %w", fe.Path, read.changed))
			fe.ModTime = time.Time{}
		case gone != nil:
			warnings = append(warnings, fmt.Errorf("%s: hardlink to %s, which was dropped: %w",
				fe.Path, fe.LinkDest, gone))
		}
		if gone == nil {
			kept = append(kept, fe)
		}
	}
	return kept, warnings
}

// checkReused fails the backup when a file it took unread and unchecked from
// the parent references a chunk that no stored pack holds and that it did not
// store again. Such a file was taken before the backup knew of the loss, and
// it can no longer be read. Unless this backup's own load found a loss, the
// marker is asked for again, since another operation may have stored it after
// parentFiles asked or after this backup's load, and when it is there the
// index is loaded, or a loaded one lists the packs again, before the files
// are looked up. The marker is stored then, so the next backup reads them.
func (r *Repository) checkReused(ctx context.Context, session *packSession, entries []fileEntry, reused []int) error {
	if len(reused) == 0 {
		return nil
	}
	idx := session.chunks.index
	if !idx.sawLoss() {
		if !r.lostPacksMarked(ctx) {
			return nil
		}
		var err error
		if idx.loaded() {
			err = idx.relist(ctx)
		} else {
			_, err = idx.load(ctx)
		}
		if err != nil {
			return err
		}
	}
	n := 0
	for _, i := range reused {
		lost, err := unstoredChunk(ctx, session.chunks, entries[i].Chunks)
		if err != nil {
			return err
		}
		if lost {
			n++
		}
	}
	if n > 0 {
		return fmt.Errorf("%d files taken unchanged from the parent snapshot reference chunks that no stored "+
			"pack holds; the lost-pack marker is stored, so the next backup reads them again", n)
	}
	return nil
}

// unstoredChunk reports whether a chunk of chunks is in no stored pack and
// not stored again by this run.
func unstoredChunk(ctx context.Context, s *objectStore, chunks []chunkRef) (bool, error) {
	for _, c := range chunks {
		_, present, err := s.present(ctx, c.ID)
		if err != nil {
			return false, err
		}
		if !present {
			return true, nil
		}
	}
	return false, nil
}

// parentFiles loads the regular files of snapshot id that a backup of source
// may take unread, keyed by path. An empty id has no parent and returns no
// files. A parent of another source name or type is refused: with only Size
// and ModTime to compare, its files could match another volume's by accident.
// While the lost-pack marker is stored, a file with a chunk that no stored
// pack holds is left out, so the backup reads it again; checked reports that
// this was done.
func (r *Repository) parentFiles(
	ctx context.Context, session *packSession, id SnapshotID, source SourceMeta,
) (files map[string]fileEntry, checked bool, err error) {
	if id == "" {
		return map[string]fileEntry{}, false, nil
	}
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if m.SourceName != source.Name || m.SourceType != source.Type {
		return nil, false, otherSourceError{m.SourceType, m.SourceName}
	}
	// A rewrite in the same timestamp tick as the parent's read leaves the
	// stat unchanged, so a file whose mtime is not clearly older than the
	// parent's start is read again. Two seconds cover 1 s ticks (tar headers,
	// ext3, NFS) and 2 s ticks (FAT).
	racy := m.CreatedAt.Add(-2 * time.Second)
	files = make(map[string]fileEntry)
	// Nothing reads a tree node after this walk: its whole packs go with it
	// and do not stay in the store for the length of the run.
	walk := *session.trees
	walk.packs = newPackCache()
	load := func(hash string) (*treeNode, error) {
		data, err := walk.Get(ctx, hash)
		if errors.Is(err, ErrCorruptTree) {
			return nil, damagedNodeError{fmt.Errorf("tree: failed to load node %s: %w", hash, err)}
		}
		if err != nil {
			return nil, fmt.Errorf("tree: failed to load node %s: %w", hash, err)
		}
		node, err := decodeTreeNode(data)
		if err != nil {
			return nil, fmt.Errorf("tree: node %s: %w", hash, err)
		}
		return node, nil
	}
	root, _, err := snapshotRoot(load, m)
	if err != nil {
		return nil, false, err
	}
	err = walkTree(load, root.TreeHash, func(e fileEntry) error {
		// A clamped mtime does not say when the file was written. Its ctime
		// does, which no tool sets back; without one the file is read.
		at := e.ModTime
		if mtimeClamped(at) {
			at = e.ChangeTime
		}
		if e.Type == FileTypeRegular && !at.IsZero() && at.Before(racy) {
			files[e.Path] = e
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	// The tree nodes were looked up, a reused file's chunks are not: only the
	// marker says whether one of them may be gone.
	if len(files) == 0 || !r.lostPacksMarked(ctx) {
		return files, false, nil
	}
	for path, e := range files {
		lost, err := unstoredChunk(ctx, session.chunks, e.Chunks)
		if err != nil {
			return nil, false, err
		}
		if lost {
			delete(files, path)
		}
	}
	return files, true, nil
}

// damagedNodeError is a parent tree node whose blob does not open.
type damagedNodeError struct{ err error }

func (e damagedNodeError) Error() string { return e.err.Error() }
func (e damagedNodeError) Unwrap() error { return e.err }

// otherSourceError is the refusal of a parent of another source type or name.
type otherSourceError struct {
	typ  SourceType
	name string
}

func (e otherSourceError) Error() string {
	return fmt.Sprintf("belongs to %s source %q", e.typ, e.name)
}

// unchanged reports whether cur can take prev's chunks without being read.
// ChangeTime and Inode only count when both sides carry them, and a zero
// ModTime never matches: a source that reports no time cannot be trusted to
// report a change. An mtime is compared as the tree stores it, so one past
// the stored range equals the bound it was clamped to. Every other time past
// that bound does too, so a clamped mtime alone never matches: ChangeTime and
// Inode have to say that the file is the one the parent read. A ChangeTime is
// compared as it is, and one past the range never matches.
func unchanged(cur, prev FileInfo) bool {
	if cur.Size != prev.Size || cur.ModTime.IsZero() || mtimeNano(cur.ModTime) != mtimeNano(prev.ModTime) {
		return false
	}
	if cur.ChangeTime.IsZero() || prev.ChangeTime.IsZero() || cur.Inode == 0 || prev.Inode == 0 {
		return !mtimeClamped(cur.ModTime)
	}
	return cur.ChangeTime.Equal(prev.ChangeTime) && cur.Inode == prev.Inode
}

// fileRead is what chunkFile made of one regular file.
type fileRead struct {
	chunks []chunkRef
	// changed is the source's error wrapping ErrEntryChanged, from open or
	// from the reader's Close, or ErrEntryUnreadable, from open.
	changed error
	// dropped reports that changed came from open: nothing was read and the
	// entry leaves the snapshot. Otherwise the entry stays, torn.
	dropped bool
}

// dropReason returns the sentinel an open error wraps when it makes the backup
// drop the entry, ErrEntryUnreadable or ErrEntryChanged, and nil for any other
// error.
func dropReason(err error) error {
	switch {
	case errors.Is(err, ErrEntryUnreadable):
		return ErrEntryUnreadable
	case errors.Is(err, ErrEntryChanged):
		return ErrEntryChanged
	}
	return nil
}

// chunkFile opens a regular file the source yielded and chunks it. An open
// error wrapping ErrEntryUnreadable, or an open or Close error wrapping
// ErrEntryChanged, is no failure but read.changed. Such a
// Close also outranks a failed read: the entry keeps the chunks cut before it.
// A read error alone fails, whatever it wraps.
func chunkFile(w *chunkWriter, cr *chunker.Chunker, open func() (io.ReadCloser, error)) (fileRead, error) {
	if open == nil {
		return fileRead{}, errors.New("source yielded no reader for a regular file")
	}
	rc, err := open()
	if errors.Is(err, ErrEntryChanged) || errors.Is(err, ErrEntryUnreadable) {
		return fileRead{changed: err, dropped: true}, nil
	}
	if err != nil {
		return fileRead{}, err
	}
	chunks, readErr, err := chunkFileData(w, cr, rc)
	cerr := rc.Close()
	switch {
	case err != nil:
		return fileRead{}, err
	case errors.Is(cerr, ErrEntryChanged) && readErr != nil:
		return fileRead{chunks: chunks, changed: fmt.Errorf("%w (read failed: %w)", cerr, readErr)}, nil
	case errors.Is(cerr, ErrEntryChanged):
		return fileRead{chunks: chunks, changed: cerr}, nil
	case readErr != nil:
		return fileRead{}, readErr
	case cerr != nil:
		return fileRead{}, cerr
	}
	return fileRead{chunks: chunks}, nil
}

// chunkFileData reads r through cr, hands every chunk to w, and returns the
// chunk references. A failed read is readErr and comes with the references
// made before it; a chunk that w does not take is err. cr is built from the
// repository config, never from the code defaults, so a later change to the
// defaults keeps deduplication working.
func chunkFileData(w *chunkWriter, cr *chunker.Chunker, r io.Reader) (refs []chunkRef, readErr, err error) {
	cr.Reset(r)
	for {
		chunk, err := cr.Next()
		if errors.Is(err, io.EOF) {
			return refs, nil, nil
		}
		if err != nil {
			return refs, err, nil
		}

		if err := w.put(chunk); err != nil {
			return nil, nil, fmt.Errorf("failed to store chunk: %w", err)
		}
		refs = append(refs, chunkRef{
			ID:     chunk.Hash,
			Length: int64(chunk.Length),
			Offset: int64(chunk.Start),
		})
	}
}

// refsSize is the number of bytes the chunk references cover.
func refsSize(refs []chunkRef) int64 {
	var n int64
	for _, c := range refs {
		n += c.Length
	}
	return n
}

// pendingFile is a scanned entry whose read a reader fills in.
type pendingFile struct {
	index int
	read  *fileRead
}

// fileJob is one file a reader opens, chunks and stores, what it read written
// to read.
type fileJob struct {
	path string
	open func() (io.ReadCloser, error)
	read *fileRead
}

// fileReaders reads, chunks and hashes the files of a ConcurrentSource on a
// bounded set of goroutines with one chunker each, so memory stays at workers
// times the chunker buffer. The first error cancels the backup's context.
type fileReaders struct {
	firstError
	ctx  context.Context
	jobs chan fileJob
	wg   sync.WaitGroup
}

func newFileReaders(
	ctx context.Context, cancel context.CancelFunc, w *chunkWriter, cfg chunker.Config, workers int,
	done func(path string, read fileRead),
) *fileReaders {
	fr := &fileReaders{cancel: cancel, ctx: ctx, jobs: make(chan fileJob)}
	for range max(workers, 1) {
		fr.wg.Go(func() {
			cr := chunker.New(nil, cfg)
			for job := range fr.jobs {
				if fr.ctx.Err() != nil {
					_ = fr.fail(fr.ctx.Err())
					continue
				}
				read, err := chunkFile(w, cr, job.open)
				if err != nil {
					_ = fr.fail(fmt.Errorf("failed to chunk file %s: %w", job.path, err))
					continue
				}
				*job.read = read
				done(job.path, read)
			}
		})
	}
	return fr
}

// submit hands job to the next idle reader, blocking while all are busy. It
// returns the error that stopped the readers.
func (fr *fileReaders) submit(job fileJob) error {
	select {
	case fr.jobs <- job:
		return nil
	case <-fr.ctx.Done():
		return fr.fail(fr.ctx.Err())
	}
}

// wait lets the readers finish the submitted files, stops them and returns the
// first error. It must be called once, after the last submit.
func (fr *fileReaders) wait() error {
	close(fr.jobs)
	fr.wg.Wait()
	return fr.failure()
}

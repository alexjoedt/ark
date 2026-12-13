package arkdocker

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"

	ark "github.com/alexjoedt/ark"
)

// dockerVolumeSink assembles the entries into a tar stream and pipes it into
// a helper container that extracts it into the volume.
//
// Open rejects incompatible source types, empties the volume, then opens an
// [io.Pipe] and starts the restore goroutine. Receive writes one entry per call. Close flushes the
// tar stream, closes the pipe and waits for the goroutine.
//
// The restore replaces what the volume holds, so the root directory of the
// snapshot, its owner, mode and mtime, is set on the root of the volume once
// everything below it is extracted.
type dockerVolumeSink struct {
	client *Client
	volume string

	// root is the root directory's own entry, when the snapshot stores one.
	// Receive sets it and the restore goroutine reads it after the stream ended.
	root *ark.FileInfo

	// set in Open
	tw   *tar.Writer
	pw   *io.PipeWriter
	done chan error

	// special holds, per fifo and device type, whether the daemon creates
	// such an entry in the volume. Receive probes at the first one.
	special map[ark.FileType]bool
}

// checkSourceType fails with ark.ErrIncompatibleSourceType for a snapshot
// that is not of a Docker volume.
func checkSourceType(meta ark.SourceMeta) error {
	if meta.Type != SourceTypeDockerVolume {
		return fmt.Errorf("%w: expected %q, got %q",
			ark.ErrIncompatibleSourceType, SourceTypeDockerVolume, meta.Type)
	}
	return nil
}

// errChecked ends the preflight restore of RestoreVolume at the sink's Open.
var errChecked = errors.New("arkdocker: restore checked")

// checkSink is the Sink of the preflight in RestoreVolume. Restore resolves
// the snapshot and checks WithRestorePaths before it opens the sink, so an
// Open that fails ends it there, before any chunk is read: the source type
// it checks itself, anything else ends in errChecked.
type checkSink struct{}

func (checkSink) Open(_ context.Context, meta ark.SourceMeta) error {
	if err := checkSourceType(meta); err != nil {
		return err
	}
	return errChecked
}

func (checkSink) Receive(context.Context, ark.FileInfo, io.Reader) error { return errChecked }

func (checkSink) Close() error { return nil }

// SinkOption configures NewVolumeSink. None exists yet.
type SinkOption func(*sinkConfig)

type sinkConfig struct{}

// NewVolumeSink returns a Sink that restores into the named volume, for
// callers that compose with ark.Repository directly. Engine.RestoreVolume
// adds the container stop and restart around it.
func NewVolumeSink(client *Client, volume string, opts ...SinkOption) ark.Sink {
	var cfg sinkConfig
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(&cfg)
	}
	return &dockerVolumeSink{client: client, volume: volume}
}

// Open validates the snapshot source type, empties the volume and starts the
// Docker restore goroutine. The volume is empty before the first entry
// arrives, so the probe in Receive never races the clearing.
func (s *dockerVolumeSink) Open(ctx context.Context, meta ark.SourceMeta) error {
	if err := checkSourceType(meta); err != nil {
		return err
	}
	if err := s.client.clearVolume(ctx, s.volume); err != nil {
		return err
	}

	pr, pw := io.Pipe()
	tw := tar.NewWriter(pw)
	done := make(chan error, 1)

	go func() {
		// The reader goes in without its Close: the transport closes a
		// request body when the request ends, and Receive would then report
		// a closed pipe instead of what ended the extraction.
		err := s.client.extractVolume(ctx, s.volume, struct{ io.Reader }{pr})
		if err != nil {
			// The next Receive fails with the cause. Draining instead would
			// fetch the rest of the snapshot for nothing.
			_ = pr.CloseWithError(err)
		}
		// A daemon that answers before the stream ends must not block Receive.
		_, _ = io.Copy(io.Discard, pr)
		if err == nil && s.root != nil {
			err = s.client.setVolumeRoot(ctx, s.volume, *s.root)
		}
		done <- err
	}()

	s.root = nil
	s.tw = tw
	s.pw = pw
	s.done = done
	return nil
}

// Receive writes one filesystem entry into the tar stream. Unsupported
// entries never reach a sink, the core drops them during backup. A fifo or a
// device node the daemon does not create in this volume is skipped with
// ark.ErrEntrySkipped: the extraction would leave it out without a word in a
// user namespace, and fail as a whole on a filesystem that cannot hold it.
func (s *dockerVolumeSink) Receive(ctx context.Context, entry ark.FileInfo, r io.Reader) error {
	if path.Clean(entry.Path) == "." {
		// The root's own entry. The daemon passes over an entry that names the
		// directory it extracts into, so it is set apart for the end.
		if entry.Type == ark.FileTypeDirectory {
			s.root = &entry
		}
		return nil
	}
	switch entry.Type {
	case ark.FileTypeUnsupported:
		return nil
	case ark.FileTypeFifo, ark.FileTypeCharDevice, ark.FileTypeBlockDevice:
		if s.special == nil {
			special, err := s.client.specialFiles(ctx, s.volume)
			if err != nil {
				return err
			}
			s.special = special
		}
		if !s.special[entry.Type] {
			return fmt.Errorf("arkdocker: the daemon creates no %s in volume %s, %s is left out (%w)",
				entry.Type, s.volume, entry.Path, ark.ErrEntrySkipped)
		}
	case ark.FileTypeRegular, ark.FileTypeDirectory, ark.FileTypeSymlink, ark.FileTypeHardlink:
	}
	hdr := fileInfoToTarHeader(entry)
	if err := s.tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("arkdocker: sink write header for %s: %w", entry.Path, err)
	}
	if entry.Type == ark.FileTypeRegular && r != nil {
		if _, err := io.Copy(s.tw, r); err != nil {
			return fmt.Errorf("arkdocker: sink write data for %s: %w", entry.Path, err)
		}
	}
	return nil
}

// Close flushes the tar footer, closes the pipe, and waits for Docker to
// finish, also on a failed flush, so the restore container is gone when it
// returns.
func (s *dockerVolumeSink) Close() error {
	if err := s.tw.Close(); err != nil {
		_ = s.pw.CloseWithError(err)
		<-s.done
		return fmt.Errorf("arkdocker: sink tar close: %w", err)
	}
	if err := s.pw.Close(); err != nil {
		return fmt.Errorf("arkdocker: sink pipe close: %w", err)
	}
	return <-s.done
}

// fileInfoToTarHeader converts an ark.FileInfo to a [tar.Header]. Paths are
// relative to the volume root, the restore container extracts into it.
func fileInfoToTarHeader(fi ark.FileInfo) *tar.Header {
	hdr := &tar.Header{
		Name:    fi.Path,
		Mode:    int64(ark.UnixMode(fi.Mode)),
		Uid:     fi.UID,
		Gid:     fi.GID,
		ModTime: fi.ModTime,
	}
	switch fi.Type {
	case ark.FileTypeDirectory:
		hdr.Typeflag = tar.TypeDir
		hdr.Name += "/"
	case ark.FileTypeSymlink:
		hdr.Typeflag = tar.TypeSymlink
		hdr.Linkname = fi.LinkDest
	case ark.FileTypeHardlink:
		// LinkDest names an entry already restored; the core hands hardlinks
		// to the sink after their target.
		hdr.Typeflag = tar.TypeLink
		hdr.Linkname = fi.LinkDest
	case ark.FileTypeFifo:
		hdr.Typeflag = tar.TypeFifo
	case ark.FileTypeCharDevice:
		hdr.Typeflag = tar.TypeChar
		hdr.Devmajor, hdr.Devminor = int64(fi.DevMajor), int64(fi.DevMinor)
	case ark.FileTypeBlockDevice:
		hdr.Typeflag = tar.TypeBlock
		hdr.Devmajor, hdr.Devminor = int64(fi.DevMajor), int64(fi.DevMinor)
	case ark.FileTypeRegular, ark.FileTypeUnsupported:
		hdr.Typeflag = tar.TypeReg
		hdr.Size = fi.Size
	}
	return hdr
}

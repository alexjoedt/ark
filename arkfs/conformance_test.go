package arkfs_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/arktest"
)

func TestSourceSinkConformance(t *testing.T) {
	arktest.RunSourceSinkTests(t, ark.SourceTypeFile,
		func(t *testing.T, location string) ark.Source {
			t.Helper()
			src, err := arkfs.NewSource(location)
			if err != nil {
				t.Fatalf("NewSource(%s): %v", location, err)
			}
			return src
		},
		func(t *testing.T) (ark.Sink, string) {
			t.Helper()
			dir := filepath.Join(t.TempDir(), "restore")
			sink, err := arkfs.NewSink(dir)
			if err != nil {
				t.Fatalf("NewSink(%s): %v", dir, err)
			}
			return sink, dir
		},
	)
}

// TestSourceSinkConformanceWithoutXattrs runs the suite over a sink that
// takes no extended attributes and reports each entry that had some, from
// Receive or from Close: the suite passes, and still checks Rewalk.
func TestSourceSinkConformanceWithoutXattrs(t *testing.T) {
	for _, atClose := range []bool{false, true} {
		t.Run(fmt.Sprintf("atClose=%v", atClose), func(t *testing.T) {
			rewalked := false
			arktest.RunSourceSinkTests(t, ark.SourceTypeFile,
				func(t *testing.T, location string) ark.Source {
					t.Helper()
					src, err := arkfs.NewSource(location)
					if err != nil {
						t.Fatalf("NewSource(%s): %v", location, err)
					}
					return rewalkSpy{src.(rewalkSource), &rewalked}
				},
				func(t *testing.T) (ark.Sink, string) {
					t.Helper()
					dir := filepath.Join(t.TempDir(), "restore")
					sink, err := arkfs.NewSink(dir)
					if err != nil {
						t.Fatalf("NewSink(%s): %v", dir, err)
					}
					return &noXattrSink{Sink: sink, atClose: atClose}, dir
				},
			)
			if !rewalked {
				t.Error("the suite did not check Rewalk")
			}
		})
	}
}

type rewalkSource interface {
	ark.Source
	ark.RewalkSource
}

type rewalkSpy struct {
	rewalkSource
	called *bool
}

func (s rewalkSpy) Rewalk(ctx context.Context, fn func(ark.FileInfo) error) error {
	*s.called = true
	return s.rewalkSource.Rewalk(ctx, fn)
}

// noXattrSink drops extended attributes and reports each entry that had
// some, as a medium without them does.
type noXattrSink struct {
	ark.Sink
	atClose bool
	unset   []error
}

func (s *noXattrSink) Receive(ctx context.Context, entry ark.FileInfo, r io.Reader) error {
	if len(entry.Xattrs) == 0 {
		return s.Sink.Receive(ctx, entry, r)
	}
	entry.Xattrs = nil
	if err := s.Sink.Receive(ctx, entry, r); err != nil {
		return err
	}
	err := fmt.Errorf("%s: xattrs (%w): %w", entry.Path, unix.ENOTSUP, ark.ErrEntryMetadata)
	if s.atClose {
		s.unset = append(s.unset, err)
		return nil
	}
	return err
}

func (s *noXattrSink) Close() error {
	return errors.Join(append(s.unset, s.Sink.Close())...)
}

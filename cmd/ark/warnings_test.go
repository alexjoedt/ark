package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

func warnedSnapshot() *ark.Snapshot {
	return &ark.Snapshot{
		ID:       "0123456789abcdef0123456789abcdef",
		Stats:    ark.SnapshotStats{Warnings: 1},
		Warnings: []error{fmt.Errorf("victim: swapped: %w", ark.ErrEntryChanged)},
	}
}

func TestReportBackupExitsSevenWithWarnings(t *testing.T) {
	tests := []struct {
		name     string
		json     bool
		snap     *ark.Snapshot
		wantCode int
	}{
		{"clean", false, &ark.Snapshot{ID: "abc"}, exitcode.OK},
		{"warned", false, warnedSnapshot(), exitcode.Incomplete},
		{"warned json", true, warnedSnapshot(), exitcode.Incomplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			p := out.NewWriter(out.Mode{JSON: tt.json}, &stdout, &stderr, nil)
			err := reportBackup(p, tt.snap)
			if code, _ := exitcode.Of(err); code != tt.wantCode {
				t.Fatalf("exit %d (%v), want %d", code, err, tt.wantCode)
			}
			if len(tt.snap.Warnings) > 0 {
				if want := "warning: victim: swapped: ark: entry changed during backup\n"; stderr.String() != want {
					t.Errorf("stderr %q, want %q", stderr.String(), want)
				}
				if !exitcode.IsSilent(err) {
					t.Error("exit 7 must not print a second line")
				}
			} else if stderr.Len() > 0 {
				t.Errorf("clean backup wrote %q to stderr", stderr.String())
			}
			if tt.json {
				var res struct{ Warnings []string }
				if err := json.Unmarshal(stdout.Bytes(), &res); err != nil || len(res.Warnings) != 1 {
					t.Errorf("--json %q: warnings %v, %v, want one", stdout.String(), res.Warnings, err)
				}
			}
		})
	}
}

type changedSource struct{}

func (changedSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "changed", Type: ark.SourceTypeFile}
}

func (changedSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	return fn(ark.FileInfo{Path: "a.txt", Size: 4, Mode: 0o644, Type: ark.FileTypeRegular},
		func() (io.ReadCloser, error) {
			return nil, fmt.Errorf("a.txt swapped: %w", ark.ErrEntryChanged)
		})
}

func TestInspectShowsTheWarningCount(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", "")
	b, err := arklocal.New(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(context.Background(), b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Backup(context.Background(), changedSource{})
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCaptureAll(t, "-r", repo, "inspect", string(snap.ID))
	if code != 0 || !strings.Contains(stdout, "(1 warning)") {
		t.Errorf("inspect: exit %d, stdout %q, stderr %q, want (1 warning)", code, stdout, stderr)
	}
}

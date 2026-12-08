package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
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
		mode     out.Mode
		snap     *ark.Snapshot
		wantCode int
	}{
		{"clean", out.Mode{}, &ark.Snapshot{ID: "abc"}, exitcode.OK},
		{"warned", out.Mode{}, warnedSnapshot(), exitcode.Incomplete},
		{"warned json", out.Mode{JSON: true}, warnedSnapshot(), exitcode.Incomplete},
		{"warned quiet", out.Mode{Quiet: true}, warnedSnapshot(), exitcode.Incomplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			p := out.NewWriter(tt.mode, &stdout, &stderr, nil)
			err := backupExit(reportBackup(p, tt.snap))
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
			if tt.mode.JSON {
				var res struct{ Warnings []string }
				if err := json.Unmarshal(stdout.Bytes(), &res); err != nil || len(res.Warnings) != 1 {
					t.Errorf("--json %q: warnings %v, %v, want one", stdout.String(), res.Warnings, err)
				}
			}
		})
	}
}

// TestBackupExitKeepsAHookFailure: the warnings of a stored snapshot never
// reach the hooks as an error, and a hook that failed is not hidden behind the
// silent exit 7.
func TestBackupExitKeepsAHookFailure(t *testing.T) {
	hook := errors.New("run-finally: exit status 1")
	err := backupExit(true, hook)
	if code, _ := exitcode.Of(err); code != 1 || exitcode.IsSilent(err) || !errors.Is(err, hook) {
		t.Errorf("backupExit = %v (exit %d, silent %v), want the hook error printed with exit 1",
			err, code, exitcode.IsSilent(err))
	}
}

// TestChangedEntryOfAFailedBackupIsWarnedOf: the library's record of a
// changed entry stays out of the log, also with --quiet, and is what a backup
// that stores no snapshot prints.
func TestChangedEntryOfAFailedBackupIsWarnedOf(t *testing.T) {
	b, err := arklocal.New(initRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	quiet := slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelError})
	changedLog.take()
	r, err := ark.Open(context.Background(), b, ark.NoPassword(),
		ark.WithLogger(slog.New(changedEntryFilter{quiet})))
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Backup(context.Background(), changedSource{})
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	warnChanged(out.NewWriter(out.Mode{Quiet: true}, io.Discard, &stderr, nil))
	if want := "warning: a.txt: a.txt swapped: ark: entry changed during backup\n"; stderr.String() != want {
		t.Errorf("stderr %q, want %q", stderr.String(), want)
	}
	if log.Len() > 0 {
		t.Errorf("the log holds %q, want nothing", log.String())
	}
}

type changedSource struct{}

func (changedSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "changed", Type: ark.SourceTypeFile}
}

func (changedSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	if err := fn(ark.FileInfo{Path: "sock", Type: ark.FileTypeUnsupported}, nil); err != nil {
		return err
	}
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
	if code != 0 || !strings.Contains(stdout, "(1 skipped, 1 warning)") {
		t.Errorf("inspect: exit %d, stdout %q, stderr %q, want (1 skipped, 1 warning)", code, stdout, stderr)
	}
}

// TestBackupBesideADamagedParentTree: a parent whose tree pack has a flipped
// byte stops the backup with exit 5 before it stores anything, and the error
// points to the repair. Once the pack is moved out and check has marked it
// lost, the parent's tree does not load: the backup warns, under --quiet
// too, exits 7 and stores the nodes again, so the repository checks clean
// after a prune.
func TestBackupBesideADamagedParentTree(t *testing.T) {
	t.Setenv("ARK_REPOSITORY", "")
	repo, src := initRepo(t), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runCapture(t, "-r", repo, "backup", src); code != 0 {
		t.Fatalf("backup exit %d: %s", code, out)
	}
	treePacks := func() []string {
		var packs []string
		err := filepath.WalkDir(filepath.Join(repo, "treepacks"), func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				packs = append(packs, path)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return packs
	}
	damaged := treePacks()
	for _, path := range damaged {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data[0] ^= 1 // a pack starts with its blob section
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	code, _, logs := runCaptureAll(t, "-q", "-r", repo, "backup", src)
	if code != exitcode.VerifyFailed || !strings.Contains(logs, "has a damaged tree") ||
		!strings.Contains(logs, "ark check --read-packs") {
		t.Fatalf("beside the damaged tree: exit %d, stderr %q", code, logs)
	}
	var list []json.RawMessage
	if code, out := runCapture(t, "--json", "-r", repo, "snapshots"); code != 0 ||
		json.Unmarshal([]byte(out), &list) != nil || len(list) != 1 || len(treePacks()) != len(damaged) {
		t.Fatalf("after the refused backup: snapshots exit %d %q, %d tree packs, want 1 snapshot and %d packs",
			code, out, len(treePacks()), len(damaged))
	}

	moved := t.TempDir()
	for _, path := range damaged {
		if err := os.Rename(path, filepath.Join(moved, filepath.Base(path))); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := runCapture(t, "-q", "-r", repo, "check"); code != exitcode.VerifyFailed {
		t.Fatalf("check with the pack moved out: exit %d, %s", code, out)
	}
	code, out, logs := runCaptureAll(t, "-q", "--json", "-r", repo, "backup", src)
	var res struct {
		ID       string
		Warnings []string
	}
	if code != exitcode.Incomplete || strings.Count(logs, "warning: parent snapshot ") != 1 ||
		!strings.Contains(logs, "did not load, so every file is read again") ||
		json.Unmarshal([]byte(out), &res) != nil || len(res.Warnings) != 1 {
		t.Fatalf("after the repair: exit %d, stdout %q, stderr %q", code, out, logs)
	}
	if code, out := runCapture(t, "-q", "-r", repo, "restore", res.ID, t.TempDir()); code != 0 {
		t.Errorf("restore after the repair: exit %d, %s", code, out)
	}
	if code, out := runCapture(t, "-q", "-r", repo, "prune", "--yes"); code != 0 {
		t.Fatalf("prune: exit %d, %s", code, out)
	}
	if code, out := runCapture(t, "-q", "-r", repo, "check"); code != 0 {
		t.Errorf("check after the repair: exit %d, %s", code, out)
	}
}

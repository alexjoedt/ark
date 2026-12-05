package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkprofile"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

// errRestart stands in for the error arkdocker returns beside a result when
// a container did not come back.
var errRestart = errors.New("arkdocker: start web: port is already allocated")

// checkRestartExit wants exit 1 with the restart error printed by main.
func checkRestartExit(t *testing.T, err error) {
	t.Helper()
	if code, _ := exitcode.Of(err); code != exitcode.Failure || exitcode.IsSilent(err) || !errors.Is(err, errRestart) {
		t.Fatalf("got %v (exit %d, silent %v), want the restart error with exit 1",
			err, code, exitcode.IsSilent(err))
	}
}

func TestVolumeBackupReportsSnapshotThenRestartError(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode out.Mode
		snap *ark.Snapshot
	}{
		{"text", out.Mode{}, &ark.Snapshot{ID: "0123456789abcdef0123456789abcdef"}},
		{"json", out.Mode{JSON: true}, &ark.Snapshot{ID: "0123456789abcdef0123456789abcdef"}},
		{"warned", out.Mode{}, warnedSnapshot()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			p := out.NewWriter(tc.mode, &stdout, &stderr, nil)
			err := backupExit(reportVolumeBackup(p, p.Progress("backup volume v"), "v", tc.snap, errRestart))
			checkRestartExit(t, err)
			if !strings.Contains(stdout.String(), string(tc.snap.ID)) {
				t.Errorf("stdout %q lacks the snapshot", stdout.String())
			}
			if tc.mode.JSON {
				var res struct{ ID string }
				if err := json.Unmarshal(stdout.Bytes(), &res); err != nil || res.ID != string(tc.snap.ID) {
					t.Errorf("--json %q: id %q, %v", stdout.String(), res.ID, err)
				}
			}
		})
	}

	t.Run("no snapshot", func(t *testing.T) {
		var stdout bytes.Buffer
		p := out.NewWriter(out.Mode{}, &stdout, &bytes.Buffer{}, nil)
		checkRestartExit(t, backupExit(reportVolumeBackup(p, p.Progress("backup volume v"), "v", nil, errRestart)))
		if stdout.Len() > 0 {
			t.Errorf("a failed backup printed %q", stdout.String())
		}
	})
}

func TestVolumeRestoreReportsResultThenRestartError(t *testing.T) {
	res := &ark.RestoreResult{FilesRestored: 3, BytesRestored: 42}
	for _, mode := range []out.Mode{{}, {JSON: true}} {
		var stdout, stderr bytes.Buffer
		p := out.NewWriter(mode, &stdout, &stderr, nil)
		err := reportVolumeRestore(p, p.Progress("restore"), "abc", "v", res, errRestart)
		checkRestartExit(t, err)
		if mode.JSON {
			var got struct {
				FilesRestored int64 `json:"files_restored"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || got.FilesRestored != 3 {
				t.Errorf("--json %q: files_restored %d, %v", stdout.String(), got.FilesRestored, err)
			}
		} else if !strings.Contains(stderr.String(), "files") {
			t.Errorf("stderr %q lacks the restore summary", stderr.String())
		}
	}

	// a result that cannot be written does not hide the container that is down
	pr, pw := io.Pipe()
	pr.Close()
	closed := out.NewWriter(out.Mode{JSON: true}, pw, &bytes.Buffer{}, nil)
	checkRestartExit(t, reportVolumeRestore(closed, closed.Progress("restore"), "abc", "v", res, errRestart))

	var stdout bytes.Buffer
	p := out.NewWriter(out.Mode{JSON: true}, &stdout, &bytes.Buffer{}, nil)
	checkRestartExit(t, reportVolumeRestore(p, p.Progress("restore"), "abc", "v", nil, errRestart))
	if stdout.Len() > 0 {
		t.Errorf("a failed restore printed %q", stdout.String())
	}
}

// TestFailedRestartRunsAfterFail: a stored snapshot whose container did not
// come back is a failure for the profile's hooks.
func TestFailedRestartRunsAfterFail(t *testing.T) {
	dir := t.TempDir()
	lp := &loadedProfile{dir: dir, Profile: &arkprofile.Profile{Name: "db", Backup: arkprofile.Backup{
		Hooks: arkprofile.Hooks{
			RunAfter:     "touch after.txt",
			RunAfterFail: `printf %s "$ARK_ERROR" > failed.txt`,
		},
	}}}
	p := out.NewWriter(out.Mode{}, &bytes.Buffer{}, &bytes.Buffer{}, nil)
	snap := &ark.Snapshot{ID: "0123456789abcdef0123456789abcdef"}

	err := withHooks(context.Background(), lp, "backup", func(context.Context) error {
		_, err := reportVolumeBackup(p, p.Progress("backup volume v"), "v", snap, errRestart)
		return err
	})
	checkRestartExit(t, err)
	got, ferr := os.ReadFile(filepath.Join(dir, "failed.txt"))
	if ferr != nil || !strings.Contains(string(got), "start web") {
		t.Errorf("ARK_ERROR = %q (%v), want the restart error", got, ferr)
	}
	if _, err := os.Stat(filepath.Join(dir, "after.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("run-after ran: %v", err)
	}
}

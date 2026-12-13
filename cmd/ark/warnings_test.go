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

	"golang.org/x/sys/unix"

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
	err := fn(ark.FileInfo{Path: "a.txt", Size: 4, Mode: 0o644, Type: ark.FileTypeRegular},
		func() (io.ReadCloser, error) {
			return nil, fmt.Errorf("a.txt swapped: %w", ark.ErrEntryChanged)
		})
	if err != nil {
		return err
	}
	// A backup that kept no entry stores nothing.
	return fn(ark.FileInfo{Path: "b.txt", Size: 1, Mode: 0o644, Type: ark.FileTypeRegular},
		func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("b")), nil })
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

// TestBackupSkipsUnreadableEntries: a file and a directory the user may not
// read leave the snapshot, each with one warning on stderr; the result still
// goes to stdout with the count, the exit code is 7 and inspect shows the
// count. A root that cannot be listed fails with exit 1 and stores nothing.
func TestBackupSkipsUnreadableEntries(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file and lists a mode-000 directory")
	}
	repo := initRepo(t)
	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "locked"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "x", "locked/c"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"x", "locked"} {
		if err := os.Chmod(filepath.Join(src, name), 0); err != nil {
			t.Fatal(err)
		}
		// TempDir cannot remove what it cannot list.
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(src, name), 0o700) })
	}

	code, stdout, stderr := runCaptureAll(t, "--json", "-r", repo, "backup", src)
	var snap struct {
		ID    string `json:"id"`
		Stats struct {
			Files    int `json:"total_files"`
			Warnings int `json:"warnings"`
		} `json:"stats"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(stdout), &snap); err != nil {
		t.Fatalf("backup --json: exit %d, stdout %q is no result: %v; stderr %q", code, stdout, err, stderr)
	}
	if code != exitcode.Incomplete || snap.Stats.Files != 1 || snap.Stats.Warnings != 2 || len(snap.Warnings) != 2 {
		t.Errorf("backup --json: exit %d, result %+v; want exit 7, 1 file, 2 warnings", code, snap)
	}
	for _, name := range []string{"locked", "x"} {
		if strings.Count(stderr, "warning: "+name+": ") != 1 || !strings.Contains(stderr, "entry unreadable") {
			t.Errorf("stderr %q, want one warning naming %s as unreadable", stderr, name)
		}
	}

	if code, stdout, _ := runCaptureAll(t, "-r", repo, "ls", snap.ID); code != 0 || stdout != "a\n" {
		t.Errorf("ls: exit %d, stdout %q, want only a", code, stdout)
	}
	if code, stdout, _ := runCaptureAll(t, "-r", repo, "inspect", snap.ID); code != 0 ||
		!strings.Contains(stdout, "(2 warnings)") {
		t.Errorf("inspect: exit %d, stdout %q, want (2 warnings)", code, stdout)
	}

	// Without --json the exit code is the same.
	if code, _, _ := runCaptureAll(t, "-r", repo, "backup", src); code != exitcode.Incomplete {
		t.Errorf("backup: exit %d, want 7", code)
	}

	if err := os.Chmod(src, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(src, 0o700) })
	code, stdout, stderr = runCaptureAll(t, "--json", "-r", repo, "backup", src)
	if code != 1 || !strings.Contains(stdout, `"error"`) {
		t.Errorf(
			"backup of an unreadable root: exit %d, stdout %q, stderr %q; want exit 1 and an error",
			code,
			stdout,
			stderr,
		)
	}
	if code, stdout, _ := runCaptureAll(t, "--json", "-r", repo, "snapshots"); code != 0 ||
		strings.Count(stdout, `"id"`) != 2 {
		t.Errorf("snapshots: exit %d, stdout %q, want the two snapshots from before", code, stdout)
	}
}

// TestHollowBackupKeepsTheGoodSnapshot: a backup whose every directory turned
// unreadable stores nothing and exits 1, so forget --keep-last 1 --prune keeps
// the good snapshot and its data. One that read a file beside the locked
// directories is stored with its warnings, which snapshots marks and the plan
// of forget names for the kept snapshot.
func TestHollowBackupKeepsTheGoodSnapshot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists a mode-000 directory")
	}
	repo := initRepo(t)
	src := t.TempDir()
	for _, dir := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(src, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, dir, "f"), []byte(dir), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, good, stderr := runCaptureAll(t, "-q", "--json", "-r", repo, "backup", src)
	if code != 0 {
		t.Fatalf("backup: exit %d, %s", code, stderr)
	}
	var snap struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(good), &snap); err != nil {
		t.Fatalf("backup --json: %q: %v", good, err)
	}
	for _, dir := range []string{"a", "b"} {
		if err := os.Chmod(filepath.Join(src, dir), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(src, dir), 0o700) })
	}

	code, stdout, stderr := runCaptureAll(t, "-r", repo, "backup", src)
	if code != 1 || !strings.Contains(stderr, "nothing is stored") {
		t.Errorf("hollow backup: exit %d, stdout %q, stderr %q; want exit 1, nothing stored", code, stdout, stderr)
	}
	if code, out := runCapture(t, "-q", "-r", repo, "forget", "--keep-last", "1", "--prune", "--yes"); code != 0 {
		t.Fatalf("forget: exit %d, %s", code, out)
	}
	code, stdout, _ = runCaptureAll(t, "--json", "-r", repo, "snapshots")
	var left []struct {
		ID string `json:"id"`
	}
	err := json.Unmarshal([]byte(stdout), &left)
	if code != 0 || err != nil || len(left) != 1 || left[0].ID != snap.ID {
		t.Fatalf("snapshots: exit %d, %q, %v; want only %s", code, stdout, err, snap.ID)
	}
	if code, out := runCapture(t, "-q", "-r", repo, "verify", snap.ID); code != 0 {
		t.Errorf("verify of the good snapshot: exit %d, %s", code, out)
	}

	if err := os.WriteFile(filepath.Join(src, "top"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runCaptureAll(t, "-q", "-r", repo, "backup", src); code != exitcode.Incomplete {
		t.Fatalf("backup beside locked directories: exit %d, %s; want 7", code, stderr)
	}
	code, stdout, _ = runCaptureAll(t, "-r", repo, "snapshots")
	lines := strings.Split(stdout, "\n")
	col := strings.Index(lines[0], "WARN")
	cell := func(line string) string { return strings.TrimSpace(line[col : col+len("WARN")]) }
	if code != 0 || len(lines) != 4 || col < 0 || cell(lines[1]) != "2" || cell(lines[2]) != "" {
		t.Errorf("snapshots: exit %d, %q; want a WARN column marking the newest snapshot with 2", code, stdout)
	}
	code, stdout, stderr = runCaptureAll(t, "-r", repo, "forget", "--keep-last", "1", "--dry-run")
	if code != 0 || !strings.Contains(stderr, "is kept and carries 2 warnings") ||
		!strings.Contains(stdout, "would remove "+snap.ID) {
		t.Errorf("forget --dry-run: exit %d, stdout %q, stderr %q; want the kept snapshot with warnings named",
			code, stdout, stderr)
	}
}

// TestRestoreSaysOnceThatOwnersWereNotSet: without root a restore sets no
// owner. One line on stderr says so, the exit code is 0 and --json prints one
// document on stdout; --quiet hides the line.
func TestRestoreSaysOnceThatOwnersWereNotSet(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root sets owners")
	}
	repo := initRepo(t)
	src := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, id := runCapture(t, "-r", repo, "backup", src)
	if code != 0 {
		t.Fatalf("backup exit %d", code)
	}
	id = strings.TrimSpace(id)
	const line = "owners were not set"

	code, stdout, stderr := runCaptureAll(t, "--json", "-r", repo, "restore", id, filepath.Join(t.TempDir(), "out"))
	var res map[string]any
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Errorf("restore --json: stdout %q is not one document: %v", stdout, err)
	}
	if code != 0 || strings.Count(stderr, line) != 1 {
		t.Errorf("restore --json: exit %d, stderr %q; want exit 0 and the owner line once", code, stderr)
	}
	code, _, stderr = runCaptureAll(t, "-r", repo, "restore", id, filepath.Join(t.TempDir(), "out"))
	if code != 0 || strings.Count(stderr, line) != 1 {
		t.Errorf("restore: exit %d, stderr %q; want exit 0 and the owner line once", code, stderr)
	}
	code, _, stderr = runCaptureAll(t, "-q", "-r", repo, "restore", id, filepath.Join(t.TempDir(), "out"))
	if code != 0 || strings.Contains(stderr, line) {
		t.Errorf("restore -q: exit %d, stderr %q; want exit 0 and no owner line", code, stderr)
	}
}

// xattrSource is one file with an extended attribute Linux refuses to set.
type xattrSource struct{}

const refusedXattr = "system.ark-refused"

func (xattrSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "xattr", Type: ark.SourceTypeFile}
}

func (xattrSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	info := ark.FileInfo{Path: "f", Size: 4, Mode: 0o644, Type: ark.FileTypeRegular,
		UID: os.Getuid(), GID: os.Getgid(), Xattrs: map[string][]byte{refusedXattr: []byte("v")}}
	return fn(info, func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("keep")), nil })
}

// TestRestoreWarnsOfMetadataItCannotSet: the file is restored, its xattr is
// not; one warning names both, under --quiet too, --json lists it and the
// exit code is 7.
func TestRestoreWarnsOfMetadataItCannotSet(t *testing.T) {
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if setxattr(probe, refusedXattr) == nil {
		t.Skipf("the file system takes %s", refusedXattr)
	}
	ctx := context.Background()
	repo := initRepo(t)
	b, err := arklocal.New(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Backup(ctx, xattrSource{})
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir()
	code, stdout, stderr := runCaptureAll(t, "-q", "--json", "-r", repo, "restore", string(snap.ID), dest)
	var res struct {
		FilesRestored int64 `json:"files_restored"`
		Skipped       []string
		Warnings      []string
	}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("--json %q: %v", stdout, err)
	}
	if code != exitcode.Incomplete || res.FilesRestored != 1 || len(res.Warnings) != 1 ||
		res.Skipped == nil || len(res.Skipped) != 0 {
		t.Fatalf("exit %d, stdout %q, want 7, one file and one warning", code, stdout)
	}
	if strings.Count(stderr, "warning: ") != 1 || !strings.Contains(stderr, "warning: restore: f: ") ||
		!strings.Contains(stderr, refusedXattr) {
		t.Errorf("stderr %q, want one warning naming f and %s", stderr, refusedXattr)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "f")); err != nil || string(b) != "keep" {
		t.Errorf("f holds %q, %v, want its content", b, err)
	}
}

// TestRestoreExitsSevenForSkippedEntries: a skipped entry or a warning exits
// 7, in ark restore and in ark docker restore; a clean result exits 0.
func TestRestoreExitsSevenForSkippedEntries(t *testing.T) {
	skipped := fmt.Errorf("restore: skipped null: %w", ark.ErrEntrySkipped)
	warned := fmt.Errorf("restore: f: %w", ark.ErrEntryMetadata)
	for _, c := range []struct {
		name string
		res  ark.RestoreResult
		want int
	}{
		{"clean", ark.RestoreResult{FilesRestored: 1}, exitcode.OK},
		{"skipped", ark.RestoreResult{Skipped: []error{skipped}}, exitcode.Incomplete},
		{"warned", ark.RestoreResult{Warnings: []error{warned}}, exitcode.Incomplete},
	} {
		t.Run(c.name, func(t *testing.T) {
			if code, _ := exitcode.Of(restoreExit(&c.res)); code != c.want {
				t.Errorf("restore: exit %d, want %d", code, c.want)
			}
			var stdout, stderr bytes.Buffer
			p := out.NewWriter(out.Mode{JSON: true, Quiet: true}, &stdout, &stderr, nil)
			err := reportVolumeRestore(p, p.Progress("restore"), "abc", "v", &c.res, nil)
			if code, _ := exitcode.Of(err); code != c.want {
				t.Errorf("docker restore: exit %d (%v), want %d", code, err, c.want)
			}
			var got struct{ Skipped, Warnings []string }
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || got.Skipped == nil || got.Warnings == nil ||
				len(got.Skipped)+len(got.Warnings) != len(c.res.Skipped)+len(c.res.Warnings) {
				t.Errorf("docker restore --json %q, %v", stdout.String(), err)
			}
			if n := strings.Count(stderr.String(), "warning: "); n != len(c.res.Skipped)+len(c.res.Warnings) {
				t.Errorf("docker restore -q: stderr %q, want every warning", stderr.String())
			}
		})
	}
}

func setxattr(path, name string) error {
	return unix.Setxattr(path, name, []byte("v"), 0)
}

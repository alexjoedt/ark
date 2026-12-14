package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupDryRun(t *testing.T) {
	repo := initRepo(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := runCapture(t, "-r", repo, "backup", src); code != 0 {
		t.Fatalf("backup: exit %d, %s", code, out)
	}
	if err := os.WriteFile(filepath.Join(src, "b"), []byte("second file"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runCaptureAll(t, "-r", repo, "backup", "-n", src)
	if code != 0 || stdout != "" ||
		!strings.Contains(stderr, "would add") || !strings.Contains(stderr, "none, dry run") {
		t.Fatalf("backup -n: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	code, stdout, stderr = runCaptureAll(t, "--json", "-r", repo, "backup", "--dry-run", src)
	var res struct {
		ID     *string `json:"id"`
		DryRun bool    `json:"dry_run"`
		Stats  struct {
			ChunksNew int64 `json:"chunks_new"`
		} `json:"stats"`
	}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil || code != 0 ||
		res.ID == nil || *res.ID != "" || !res.DryRun || res.Stats.ChunksNew != 1 {
		t.Fatalf("backup --dry-run --json: exit %d, stdout %q, stderr %q, %v", code, stdout, stderr, err)
	}

	marker := filepath.Join(t.TempDir(), "hooks")
	profile := writeProfile(t, t.TempDir(), "p", "repo: "+repo+"\nbackup:\n  path: "+src+
		"\n  run-before: echo before >> "+marker+"\n  run-finally: echo finally >> "+marker+"\n")
	if code, out := runCapture(t, "backup", "-f", profile, "-n"); code != 0 {
		t.Fatalf("backup -f -n: exit %d, %s", code, out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("hooks ran in a dry run: %v", err)
	}

	code, stdout = runCapture(t, "--json", "-r", repo, "snapshots")
	var snaps []json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &snaps); err != nil || code != 0 || len(snaps) != 1 {
		t.Fatalf("snapshots after dry runs: exit %d, %d snapshots, %v", code, len(snaps), err)
	}
}

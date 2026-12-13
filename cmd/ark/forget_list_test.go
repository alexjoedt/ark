package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ark "github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
)

func forgetListRepo(t *testing.T, n int) (repo string, ids []string) {
	t.Helper()
	t.Setenv("ARK_REPOSITORY", "")
	repo = initRepo(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range n {
		code, out := runCapture(t, "--json", "-r", repo, "backup", "--source", "docs", src)
		if code != 0 {
			t.Fatalf("backup exit %d: %s", code, out)
		}
		var snap struct{ ID string }
		if err := json.Unmarshal([]byte(out), &snap); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, snap.ID)
	}
	return repo, ids
}

func countLines(out, prefix string) int {
	n := 0
	for l := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func TestForgetWithoutATerminal(t *testing.T) {
	repo, _ := forgetListRepo(t, 3)

	// a non-tty run without --yes names one question, lists nothing on
	// stdout, since nothing is removed, and removes nothing
	code, out, logs := runCaptureAll(t, "-r", repo, "forget", "--keep-last", "1", "--prune")
	if code != 2 {
		t.Fatalf("exit %d, want 2: %q", code, logs)
	}
	if !strings.Contains(logs, "remove 2 snapshots and prune unreferenced data: confirmation needed") {
		t.Fatalf("stderr %q", logs)
	}
	if out != "" {
		t.Fatalf("stdout %q", out)
	}
	if _, out := runCapture(t, "--json", "-r", repo, "snapshots"); strings.Count(out, `"id"`) != 3 {
		t.Fatalf("snapshots removed before confirmation: %q", out)
	}

	// --yes asks nothing: each removed snapshot once after the removal, the
	// summary, then the prune result
	code, out = runCapture(t, "-r", repo, "forget", "--keep-last", "1", "--prune", "--yes")
	if code != 0 {
		t.Fatalf("exit %d: %q", code, out)
	}
	if countLines(out, "remove ") != 0 || strings.Count(out, "(docs)\n") != 2 ||
		!strings.Contains(out, "removed 2 snapshots, kept 1") ||
		strings.Contains(out, "would") {
		t.Fatalf("output %q", out)
	}
	if !strings.Contains(out, "unused") {
		t.Fatalf("no prune result: %q", out)
	}
}

func TestForgetByIDWithoutATerminal(t *testing.T) {
	repo, ids := forgetListRepo(t, 2)
	code, out, logs := runCaptureAll(t, "-r", repo, "forget", ids[0])
	if code != 2 || !strings.Contains(logs, "remove 1 snapshots: confirmation needed") || out != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, logs)
	}
	code, out = runCapture(t, "-r", repo, "forget", "--yes", ids[0])
	if code != 0 || !strings.Contains(out, "removed "+ids[0]) || strings.Count(out, ids[0]) != 1 ||
		!strings.Contains(out, "removed 1 snapshots, kept 0") {
		t.Fatalf("exit %d: %q", code, out)
	}
}

func TestForgetNothingToRemoveStillPrunes(t *testing.T) {
	repo, _ := forgetListRepo(t, 1)
	code, out := runCapture(t, "-r", repo, "forget", "--keep-last", "1")
	if code != 0 || !strings.Contains(out, "removed 0 snapshots, kept 1") {
		t.Fatalf("exit %d: %q", code, out)
	}

	// no removal question runs, so the prune asks for itself, before any output
	code, out, logs := runCaptureAll(t, "-r", repo, "forget", "--keep-last", "1", "--prune")
	if code != 2 || out != "" || !strings.Contains(logs, "prune unreferenced data: confirmation needed") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, logs)
	}
	code, out = runCapture(t, "--json", "-r", repo, "forget", "--keep-last", "1", "--prune")
	if code != 2 || strings.Contains(out, `"keep"`) || !strings.Contains(out, "confirmation needed") {
		t.Fatalf("--json: exit %d, stdout %q", code, out)
	}

	code, out = runCapture(t, "-r", repo, "forget", "--keep-last", "1", "--prune", "--yes")
	if code != 0 || !strings.Contains(out, "removed 0 snapshots, kept 1") || !strings.Contains(out, "unused") {
		t.Fatalf("--yes: exit %d: %q", code, out)
	}
	// a dry run prunes nothing
	code, out = runCapture(t, "-r", repo, "forget", "--keep-last", "1", "--prune", "--dry-run")
	if code != 0 || strings.Contains(out, "unused") {
		t.Fatalf("--dry-run: exit %d: %q", code, out)
	}
}

func TestForgetAllRefusesKeepRules(t *testing.T) {
	repo, _ := forgetListRepo(t, 3)
	code, _, logs := runCaptureAll(t, "-r", repo, "forget", "--all", "--keep-last", "1", "--dry-run")
	if code != 2 || !strings.Contains(logs, "--all") {
		t.Fatalf("exit %d: %q", code, logs)
	}
	code, _, _ = runCaptureAll(t, "-r", repo, "forget", "--all", "--keep-within", "30d", "--yes")
	if code != 2 {
		t.Fatalf("--keep-within: exit %d, want 2", code)
	}
	if _, out := runCapture(t, "--json", "-r", repo, "snapshots"); strings.Count(out, `"id"`) != 3 {
		t.Fatalf("snapshots removed: %q", out)
	}
}

func TestForgetAllIgnoresTheProfilePolicy(t *testing.T) {
	dir := profileDirFor(t)
	repo := initRepo(t)
	docs := t.TempDir()
	writeProfile(t, dir, "docs", "repo: "+repo+"\nbackup:\n  path: "+docs+"\nforget:\n  keep-last: 2\n")
	for range 3 {
		profileBackup(t, "-P", "docs")
	}
	code, out := runCapture(t, "-P", "docs", "forget", "--all", "--yes")
	if code != 0 || !strings.Contains(out, "removed 3 snapshots, kept 0") {
		t.Fatalf("exit %d: %q", code, out)
	}
	if list := snapshotsJSON(t, "-r", repo); len(list) != 0 {
		t.Fatalf("%d snapshots left", len(list))
	}
}

func TestForgetJSONUnchanged(t *testing.T) {
	repo, _ := forgetListRepo(t, 2)
	code, out := runCapture(t, "--json", "-r", repo, "forget", "--keep-last", "1", "--yes")
	var res struct {
		Keep, Remove []json.RawMessage
		DryRun       bool `json:"dry_run"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || code != 0 ||
		len(res.Remove) != 1 || len(res.Keep) != 1 || res.DryRun {
		t.Fatalf("exit %d, err %v: %q", code, err, out)
	}
}

// TestForgetBesideAReaderFailsBeforeTheQuestion: the question runs under the
// exclusive lock, so a running reader fails the run before anyone is asked.
func TestForgetBesideAReaderFailsBeforeTheQuestion(t *testing.T) {
	repo, ids := forgetListRepo(t, 2)
	b, err := arklocal.New(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(context.Background(), b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	rd, err := r.OpenReader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()

	code, out, logs := runCaptureAll(t, "-r", repo, "forget", ids[0])
	if code != 3 || strings.Contains(logs, "confirmation needed") || out != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, logs)
	}
}

func TestForgetByIDAppliesAFilterFlagAndWarnsOnAKeptID(t *testing.T) {
	repo, ids := forgetListRepo(t, 2)
	code, out, logs := runCaptureAll(t, "-r", repo, "forget", ids[0], "--yes", "--host", "nosuch")
	if code != 0 || !strings.Contains(logs, "keep 1 of the 1 named snapshots") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, logs)
	}
	if code, out := runCapture(t, "--json", "-r", repo, "snapshots"); code != 0 || !strings.Contains(out, ids[0]) {
		t.Fatalf("a filtered-out id was removed: %d %q", code, out)
	}
	code, out, logs = runCaptureAll(t, "-r", repo, "forget", ids[0], "--yes", "--source", "nosuch")
	if code != 0 || !strings.Contains(logs, "keep 1 of the 1 named snapshots") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, logs)
	}
	if code, out, logs = runCaptureAll(t, "-r", repo, "forget", ids[0], "--yes", "--source", "docs"); code != 0 || strings.Contains(logs, "named snapshots") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, logs)
	}
	if code, out := runCapture(t, "--json", "-r", repo, "snapshots"); code != 0 || strings.Contains(out, `"id": "`+ids[0]) {
		t.Fatalf("a matching id was not removed: %d %q", code, out)
	}
}

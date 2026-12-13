package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestFiveMMeansMonthsInKeepWithinAndMinutesInLockWait pins the one unit rule
// the CLI has two readings of: in a keep-within flag m is months, in
// --lock-wait it is minutes (docs/cli/index.md, Durations).
func TestFiveMMeansMonthsInKeepWithinAndMinutesInLockWait(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", "")
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, age := range []time.Duration{0, 100 * 24 * time.Hour, 250 * 24 * time.Hour} {
		code, out := runCapture(t, "--json", "-r", repo, "backup", "--time",
			time.Now().Add(-age-time.Minute).UTC().Format(time.RFC3339), src)
		var s struct{ ID string }
		if err := json.Unmarshal([]byte(out), &s); code != 0 || err != nil {
			t.Fatalf("backup: exit %d, %v: %s", code, err, out)
		}
		ids = append(ids, s.ID)
	}
	code, out := runCapture(t, "--json", "-r", repo, "forget", "--keep-within", "5m", "--dry-run")
	var r struct {
		Keep   []struct{ ID string }
		Remove []struct{ ID string }
	}
	if err := json.Unmarshal([]byte(out), &r); code != 0 || err != nil {
		t.Fatalf("forget: exit %d, %v: %s", code, err, out)
	}
	if len(r.Keep) != 2 || len(r.Remove) != 1 || r.Remove[0].ID != ids[2] {
		t.Errorf("--keep-within 5m kept %v and removed %v, want the snapshots of 0 and 100 days kept (5 months), "+
			"the one of 250 days removed", r.Keep, r.Remove)
	}

	dir := profileDirFor(t)
	writeProfile(t, dir, "docs", "lock-wait: 5m\n")
	for _, args := range [][]string{
		{"profile", "show", "docs"},
		{"profile", "show", "docs", "--lock-wait", "5m"},
	} {
		code, out := runCapture(t, append([]string{"--json"}, args...)...)
		var res struct{ Values []struct{ Key, Value string } }
		if err := json.Unmarshal([]byte(out), &res); code != 0 || err != nil {
			t.Fatalf("%v: exit %d, %v: %s", args, code, err, out)
		}
		for _, v := range res.Values {
			if v.Key == "lock-wait" && v.Value != "5m0s" {
				t.Errorf("%v: lock-wait %q, want 5m0s: five minutes", args, v.Value)
			}
		}
	}
}

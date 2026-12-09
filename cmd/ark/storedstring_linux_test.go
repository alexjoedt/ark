package main

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type storedSnapshot struct {
	ID         string
	SourceName string `json:"source_name"`
	Host       string
	Tags       []string
	Comment    string
}

// Two directories whose names differ in one byte that is not UTF-8 are two
// series. --json prints the stored form of a string, a flag takes the bytes
// as they are and never reads "hex:", and a terminal shows the name escaped
// once.
func TestOddSourceNamesAreTwoSeries(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", repo)
	parent := t.TempDir()
	dirs := []string{filepath.Join(parent, "d\xe9"), filepath.Join(parent, "d\xe8")}
	for _, dir := range dirs {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if code, out := runCapture(t, "--json", "backup", dir); code != 0 {
				t.Fatalf("backup exit %d: %s", code, out)
			}
		}
	}

	code, out := runCapture(t, "--json", "forget", "--keep-last", "1", "--yes")
	var res struct {
		Keep   []storedSnapshot
		Remove []storedSnapshot
	}
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil {
		t.Fatalf("forget exit %d: %s", code, out)
	}
	if strings.Contains(out, "\ufffd") {
		t.Errorf("--json holds U+FFFD: %s", out)
	}
	if len(res.Keep) != 2 || len(res.Remove) != 2 {
		t.Fatalf("forget keeps %d and removes %d, want 2 and 2", len(res.Keep), len(res.Remove))
	}
	kept := map[string]bool{}
	for _, s := range res.Keep {
		kept[s.SourceName] = true
	}
	for _, dir := range dirs {
		if stored := "hex:" + hex.EncodeToString([]byte(dir)); !kept[stored] {
			t.Errorf("no snapshot of %q is kept as %s: %v", dir, stored, kept)
		}
		var list []storedSnapshot
		code, out := runCapture(t, "--json", "snapshots", "--source", dir)
		if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 1 {
			t.Errorf("snapshots --source with the raw bytes: exit %d, %s", code, out)
		}
		// The stored form is no input: it names another source, one with no snapshot.
		code, out = runCapture(t, "--json", "snapshots", "--source", "hex:"+hex.EncodeToString([]byte(dir)))
		if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 0 {
			t.Errorf("snapshots --source with the stored form: exit %d, %s", code, out)
		}
	}

	code, out = runCapture(t, "--json", "backup", "--source", "hex:64e9", "--host", "h\xf6st",
		"--tag", "t\xe4g", "--comment", "c\xfc", dirs[0])
	var snap storedSnapshot
	if code != 0 || json.Unmarshal([]byte(out), &snap) != nil {
		t.Fatalf("backup exit %d: %s", code, out)
	}
	want := storedSnapshot{snap.ID, "hex:6865783a36346539", "hex:68f67374", []string{"hex:74e467"}, "hex:63fc"}
	if snap.SourceName != want.SourceName || snap.Host != want.Host || snap.Comment != want.Comment ||
		len(snap.Tags) != 1 || snap.Tags[0] != want.Tags[0] {
		t.Errorf("backup --json = %+v, want %+v", snap, want)
	}
	var list []storedSnapshot
	code, out = runCapture(t, "--json", "snapshots", "--source", "hex:64e9", "--host", "h\xf6st", "--tag", "t\xe4g")
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 1 || list[0].ID != snap.ID {
		t.Errorf("snapshots by the flags the backup took: exit %d, %s", code, out)
	}

	code, out = runCapture(t, "snapshots")
	for _, text := range []string{dirs[0], dirs[1], "h\xf6st"} {
		if code != 0 || !strings.Contains(out, text) {
			t.Errorf("a pipe gets the raw bytes, %q among them: exit %d, %q", text, code, out)
		}
	}
	out, code = onTerminal(t, "snapshots")
	if code != 0 {
		t.Errorf("snapshots on a terminal: exit %d, %q", code, out)
	}
	for _, text := range []string{`d\xe9`, `d\xe8`, `h\xf6st`, "hex:64e9"} {
		if !strings.Contains(out, text) {
			t.Errorf("no %s on the terminal: %q", text, out)
		}
	}
	if strings.Contains(out, `\\x`) || strings.Contains(out, "hex:68") || strings.Contains(out, "\ufffd") {
		t.Errorf("the terminal shows a name escaped twice, stored or replaced: %q", out)
	}
}

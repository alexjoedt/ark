package main

import (
	"archive/tar"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// importRootedSnapshot imports an archive whose data prefix is a directory
// entry, the root, above one file, and returns the snapshot's ID.
func importRootedSnapshot(t *testing.T, repo string) string {
	t.Helper()
	const meta = `{"version":1,"created_at":"2024-03-01T12:00:00Z","source_name":"app","source_type":"file"}`
	archive := filepath.Join(t.TempDir(), "in.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	for _, e := range []struct {
		h    tar.Header
		body string
	}{
		{tar.Header{Name: "metadata.json", Mode: 0o644}, meta},
		{tar.Header{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o750, Uid: 472, Gid: 472}, ""},
		{tar.Header{Name: "data/a.txt", Mode: 0o644}, "a"},
	} {
		e.h.Size = int64(len(e.body))
		if err := tw.WriteHeader(&e.h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	code, out := runCapture(t, "--json", "-r", repo, "import", archive)
	var snap struct{ ID string }
	if err := json.Unmarshal([]byte(out), &snap); code != 0 || err != nil || snap.ID == "" {
		t.Fatalf("import exit %d, %v: %q", code, err, out)
	}
	return snap.ID
}

// A listing shows the entries of a snapshot, not the root directory they are
// in: ls in every form and the dry run of a restore leave the root out.
func TestListingsLeaveOutTheStoredRoot(t *testing.T) {
	repo := initRepo(t)
	id := importRootedSnapshot(t, repo)
	if code, out := runCapture(t, "-r", repo, "debug", "node", id); code != 0 || !strings.Contains(out, "root") {
		t.Fatalf("debug node: exit %d, the snapshot stores no root: %q", code, out)
	}
	for _, args := range [][]string{
		{"ls", id},
		{"ls", "--long", id},
		{"--json", "ls", id},
		{"restore", "--dry-run", id, filepath.Join(t.TempDir(), "out")},
		{"--json", "restore", "--dry-run", id, filepath.Join(t.TempDir(), "out")},
	} {
		code, out := runCapture(t, append([]string{"-r", repo}, args...)...)
		if code != 0 || !strings.Contains(out, "a.txt") {
			t.Fatalf("%v: exit %d: %q", args, code, out)
		}
		if strings.Contains(out, "./") {
			t.Errorf("%v lists the root directory: %q", args, out)
		}
	}
}

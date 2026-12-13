package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/arkmem"
)

// backupSite backs up dir/site, which holds css/site.css with the mode 0640
// and an mtime in the past, and returns the repository and the snapshot.
func backupSite(t *testing.T, dir string, prepare func(file string)) (*ark.Repository, ark.SnapshotID, time.Time) {
	t.Helper()
	ctx := t.Context()
	src := filepath.Join(dir, "site")
	if err := os.MkdirAll(filepath.Join(src, "css"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(src, "css", "site.css")
	if err := os.WriteFile(file, []byte("h1 { color: teal }\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>hi</h1>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o640); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(file, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if prepare != nil {
		prepare(file)
	}

	b := arkmem.New()
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	snap, err := arkfs.Backup(ctx, repo, src)
	if err != nil {
		t.Fatal(err)
	}
	return repo, snap.ID, mtime
}

// TestRestoreOneKeepsModeAndMtime restores one file under another name and
// checks that nothing else comes back and the metadata does.
func TestRestoreOneKeepsModeAndMtime(t *testing.T) {
	dir := t.TempDir()
	repo, id, mtime := backupSite(t, dir, nil)

	to := filepath.Join(dir, "out", "style.css")
	if err := restoreOne(t.Context(), repo, id, "css/site.css", to); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(to)
	if err != nil || string(got) != "h1 { color: teal }\n" {
		t.Fatalf("content = %q, %v", got, err)
	}
	fi, err := os.Stat(to)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want 0640", fi.Mode().Perm())
	}
	if !fi.ModTime().Equal(mtime) {
		t.Errorf("mtime = %v, want %v", fi.ModTime(), mtime)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "out"))
	if err != nil || len(entries) != 1 {
		t.Errorf("out holds %d entries, %v; want only style.css", len(entries), err)
	}
}

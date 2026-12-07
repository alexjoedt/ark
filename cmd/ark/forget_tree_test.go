package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A policy run names the snapshot whose tree is gone and removes neither it
// nor the newest snapshot that restores.
func TestForgetWarnsAboutASnapshotWithoutItsTree(t *testing.T) {
	t.Setenv("ARK_REPOSITORY", "")
	repo := initRepo(t)
	src := t.TempDir()
	packs := func() map[string]bool {
		found := map[string]bool{}
		// the directory comes with the first pack
		dir := filepath.Join(repo, "treepacks")
		_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				found[path] = true
			}
			return nil
		})
		return found
	}
	var before map[string]bool
	for _, content := range []string{"one", "two", "three"} {
		before = packs()
		if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, out := runCapture(t, "-r", repo, "backup", src); code != 0 {
			t.Fatalf("backup exit %d: %s", code, out)
		}
	}
	for pack := range packs() {
		if !before[pack] {
			if err := os.Remove(pack); err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, args := range [][]string{
		{"forget", "--keep-last", "1", "--dry-run"},
		{"forget", "--keep-last", "1", "--yes"},
	} {
		code, out, logs := runCaptureAll(t, append([]string{"-r", repo}, args...)...)
		if code != 0 || strings.Count(logs, "warning: snapshot ") != 1 ||
			!strings.Contains(logs, "tree missing, run check") || !strings.Contains(out, "1 snapshots, kept 2") {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q; want one warning naming the tree, 1 removed, 2 kept",
				args, code, out, logs)
		}
	}
}

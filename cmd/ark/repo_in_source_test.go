package main

import (
	"crypto/rand"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func dirSize(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		n += fi.Size()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestBackupLeavesOutItsRepository(t *testing.T) {
	t.Setenv("ARK_REPOSITORY", "")
	src := t.TempDir()
	data := make([]byte, 4<<20)
	_, _ = rand.Read(data)
	file := filepath.Join(src, "data.bin")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(src, "repo")
	other := filepath.Join(src, "other")
	for _, r := range []string{repo, other} {
		if code, _ := runCapture(t, "-r", r, "init"); code != 0 {
			t.Fatalf("init %s exit %d", r, code)
		}
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	dir := profileDirFor(t)
	writeProfile(t, dir, "self", "repo: "+repo+"\nbackup:\n  path: "+src+"\n")
	writeProfile(t, dir, "inside", "repo: "+repo+"\nbackup:\n  path: "+repo+"\n")

	runs := [][]string{
		{"-r", repo, "backup", src},
		{"-r", repo, "backup", src},
		{"-r", repo, "backup", src},
		{"-P", "self", "backup"},
		{"-P", "self", "backup"},
		{"-P", "self", "backup"},
		{"-r", link, "backup", src},
	}
	before := dirSize(t, repo)
	for i, args := range runs {
		code, out, logs := runCaptureAll(t, append([]string{"--json"}, args...)...)
		if code != 0 {
			t.Fatalf("run %d %v exit %d: %s", i, args, code, logs)
		}
		if !strings.Contains(logs, "skipping the repository") {
			t.Errorf("run %d %v: stderr does not name the skipped repository: %q", i, args, logs)
		}
		id := out[strings.Index(out, `"id": "`)+7:][:32]
		paths := lsPaths(t, repo, id)
		for _, p := range paths {
			if p == "repo" || strings.HasPrefix(p, "repo/") {
				t.Errorf("run %d %v: snapshot holds %s", i, args, p)
			}
		}
		if !strings.Contains(strings.Join(paths, "\n"), "other/config") {
			t.Errorf("run %d %v: the other repository is missing: %v", i, args, paths)
		}
		size := dirSize(t, repo)
		if i > 0 && size-before >= 64<<10 {
			t.Errorf("run %d %v added %d bytes, want under 64 KiB", i, args, size-before)
		}
		before = size
	}

	for _, args := range [][]string{
		{"-r", repo, "backup", repo},
		{"-r", repo, "backup", link},
		{"-P", "inside", "backup"},
	} {
		if code, _, logs := runCaptureAll(t, args...); code != 2 {
			t.Errorf("%v exit %d, want 2: %s", args, code, logs)
		}
	}
}

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestAPathThatMatchesNothingExitsFour: ls below a path nothing lies under,
// and a restore or its dry run with a path that matches no entry, exit 4;
// a restore writes nothing then, with one such path among others too.
func TestAPathThatMatchesNothingExitsFour(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", "")
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "sub", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := runCapture(t, "--json", "-r", repo, "backup", src)
	var s struct{ ID string }
	if err := json.Unmarshal([]byte(out), &s); code != 0 || err != nil {
		t.Fatalf("backup: exit %d, %v: %s", code, err, out)
	}

	for _, c := range []struct {
		name string
		args []string
		want int
	}{
		{"ls below a directory", []string{"ls", s.ID, "sub"}, 0},
		{"ls below an empty directory", []string{"ls", s.ID, "sub/empty/"}, 0},
		{"ls of a file", []string{"ls", s.ID, "sub/b.txt"}, 0},
		{"ls of the root", []string{"ls", s.ID, "."}, 0},
		{"ls below a directory, dot slash", []string{"ls", s.ID, "./sub"}, 0},
		{"ls below nothing", []string{"ls", s.ID, "nosuch"}, 4},
		{"ls below a part of a name", []string{"ls", s.ID, "su"}, 4},
		{"ls below nothing, json", []string{"--json", "ls", s.ID, "sub/nosuch"}, 4},
		{"dry run of a path", []string{"restore", "--dry-run", "--path", "sub", s.ID, "x"}, 0},
		{"dry run of the root", []string{"restore", "--dry-run", "--path", ".", s.ID, "x"}, 0},
		{"dry run of a path, dot slash", []string{"restore", "-n", "--path", "./sub", s.ID, "x"}, 0},
		{"dry run of nothing", []string{"restore", "--dry-run", "--path", "nosuch", s.ID, "x"}, 4},
		{"dry run of one of two", []string{"restore", "-n", "--path", "sub", "--path", "nosuch", s.ID, "x"}, 4},
		{"dry run of nothing, json", []string{"--json", "restore", "-n", "--path", "nosuch", s.ID, "x"}, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out := runCapture(t, append([]string{"-r", repo}, c.args...)...)
			if code != c.want {
				t.Errorf("exit %d, want %d: %s", code, c.want, out)
			}
		})
	}

	for _, paths := range [][]string{{"nosuch"}, {"sub", "nosuch"}} {
		dest := filepath.Join(t.TempDir(), "out")
		args := []string{"-r", repo, "restore"}
		for _, p := range paths {
			args = append(args, "--path", p)
		}
		if code, out := runCapture(t, append(args, s.ID, dest)...); code != 4 {
			t.Errorf("restore --path %v: exit %d, want 4: %s", paths, code, out)
		}
		if _, err := os.Stat(dest); err == nil {
			t.Errorf("restore --path %v created %s", paths, dest)
		}
	}
	dest := filepath.Join(t.TempDir(), "out")
	if code, out := runCapture(t, "-r", repo, "restore", "--path", "sub/b.txt", s.ID, dest); code != 0 {
		t.Errorf("restore --path of a file: exit %d: %s", code, out)
	}
}

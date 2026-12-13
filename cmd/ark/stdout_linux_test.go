package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTextCommandsFailOnAFailedStdout: the text of a command that a full
// device cut short is a failure, exit 1, as the JSON form of it is; the
// printers drop the error of a line, so the run checks stdout once at the end.
func TestTextCommandsFailOnAFailedStdout(t *testing.T) {
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip("no /dev/full")
	}
	defer full.Close()
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", "")
	writeProfile(t, profileDirFor(t), "docs", "repo: "+repo+"\n")
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := runCapture(t, "--json", "-r", repo, "backup", src)
	var s struct{ ID string }
	if err := json.Unmarshal([]byte(out), &s); code != 0 || err != nil {
		t.Fatalf("backup: exit %d, %v: %s", code, err, out)
	}

	for _, args := range [][]string{
		{"snapshots"},
		{"info"},
		{"ls", s.ID},
		{"ls", "-l", s.ID},
		{"find", "a.txt"},
		{"inspect", s.ID},
		{"check"},
		{"verify", s.ID},
		{"forget", "-n", "--keep-last", "1"},
		{"prune", "-n"},
		{"version"},
		{"unlock"},
		{"profile", "list"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			full := full
			args := append([]string{"-r", repo}, args...)
			stdout := os.Stdout
			os.Stdout = full
			code := run(append([]string{"ark"}, args...))
			os.Stdout = stdout
			if code != 1 {
				t.Errorf("ark %v > /dev/full: exit %d, want 1", args, code)
			}
			if code, out := runCapture(t, args...); code != 0 {
				t.Errorf("ark %v: exit %d without the failing stdout: %s", args, code, out)
			}
		})
	}
}

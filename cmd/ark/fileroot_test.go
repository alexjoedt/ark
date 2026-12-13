package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestBackupOfAFile: ark backup FILE stores the file under its name in a
// series named by its absolute path; excludes on a file root exit 2, from
// flags and from a profile.
func TestBackupOfAFile(t *testing.T) {
	dir := profileDirFor(t)
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", "")
	file := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	snap := profileBackup(t, "-r", repo, file)
	if snap.Name != file {
		t.Errorf("source name %q, want %q", snap.Name, file)
	}
	if got := storedLabels(t, repo, snap.ID)["ark/path"]; got != file {
		t.Errorf("ark/path = %q, want %q", got, file)
	}
	if got := lsPaths(t, repo, snap.ID); !slices.Equal(got, []string{"hosts"}) {
		t.Errorf("ls %q, want only hosts", got)
	}

	writeProfile(t, dir, "ex", "repo: "+repo+"\nbackup:\n  path: "+file+"\n  exclude: [\"*.tmp\"]\n")
	for _, args := range [][]string{
		{"--json", "-r", repo, "backup", "-e", "*.tmp", file},
		{"--json", "-r", repo, "backup", "--exclude-file", file, file},
		{"--json", "backup", "-P", "ex"},
	} {
		if code, out := runCapture(t, args...); code != 2 || !strings.Contains(out, "is a file") {
			t.Errorf("%v: exit %d, want 2: %s", args, code, out)
		}
	}
}

// TestBackupOfASymlinkRoot: ark backup LINK follows a link at the root and
// names the series by the link's path; a dangling link exits 1.
func TestBackupOfASymlinkRoot(t *testing.T) {
	profileDirFor(t)
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", "")
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	snap := profileBackup(t, "-r", repo, link)
	if snap.Name != link {
		t.Errorf("source name %q, want %q", snap.Name, link)
	}
	if got := lsPaths(t, repo, snap.ID); !slices.Contains(got, "a") {
		t.Errorf("ls %q, want a below the link", got)
	}

	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "gone"), dangling); err != nil {
		t.Fatal(err)
	}
	code, out := runCapture(t, "--json", "-r", repo, "backup", dangling)
	if code == 0 || !strings.Contains(out, "symlink") {
		t.Errorf("dangling link: exit %d: %s", code, out)
	}
}

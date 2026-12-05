package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func passwordFile(t *testing.T, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(p, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInitWithoutPasswordWarns(t *testing.T) {
	t.Setenv("ARK_REPOSITORY", "")
	dir := filepath.Join(t.TempDir(), "repo")
	code, out, logs := runCaptureAll(t, "--json", "-r", dir, "init")
	if code != 0 || !strings.Contains(logs, "warning: the repository has no password") {
		t.Fatalf("exit %d, stderr %q", code, logs)
	}
	if !strings.HasPrefix(strings.TrimSpace(out), "{") || strings.Contains(out, "warning") {
		t.Fatalf("stdout %q", out)
	}
	code, _, logs = runCaptureAll(t, "--quiet", "-r", filepath.Join(t.TempDir(), "r2"), "init")
	if code != 0 || logs != "" {
		t.Fatalf("--quiet: exit %d, stderr %q", code, logs)
	}
	code, _, logs = runCaptureAll(t, "--insecure-no-password", "-r", filepath.Join(t.TempDir(), "r3"), "init")
	if code != 0 || !strings.Contains(logs, "has no password") {
		t.Fatalf("flag: exit %d, stderr %q", code, logs)
	}
}

func TestReadablePasswordFileWarns(t *testing.T) {
	t.Setenv("ARK_REPOSITORY", "")
	t.Setenv("ARK_INSECURE_NO_PASSWORD", "")
	open, closed := passwordFile(t, 0o644), passwordFile(t, 0o600)

	repo := filepath.Join(t.TempDir(), "repo")
	code, _, logs := runCaptureAll(t, "-r", repo, "--password-file", closed, "init")
	if code != 0 || logs != "" {
		t.Fatalf("0600 init: exit %d, stderr %q", code, logs)
	}

	want := "warning: password file " + open + " is readable by others (mode 0644), run chmod 600 on it"
	for _, tt := range []struct {
		name string
		env  [2]string
		args []string
	}{
		{"flag", [2]string{"X", ""}, []string{"--password-file", open}},
		{"env", [2]string{"ARK_PASSWORD_FILE", open}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.env[0], tt.env[1])
			args := append([]string{"-r", repo}, tt.args...)
			code, _, logs := runCaptureAll(t, append(args, "snapshots")...)
			if code != 0 || strings.Count(logs, want) != 1 {
				t.Fatalf("exit %d, stderr %q", code, logs)
			}
			quiet := append([]string{"--quiet"}, args...)
			if code, _, logs = runCaptureAll(t, append(quiet, "snapshots")...); code != 0 || logs != "" {
				t.Fatalf("--quiet: exit %d, stderr %q", code, logs)
			}
		})
	}

	dir := profileDirFor(t)
	writeProfile(t, dir, "p", "repo: "+repo+"\npassword-file: "+open+"\n")
	if code, _, logs := runCaptureAll(t, "-P", "p", "snapshots"); code != 0 || strings.Count(logs, want) != 1 {
		t.Fatalf("profile: exit %d, stderr %q", code, logs)
	}

	code, _, logs = runCaptureAll(t, "-r", repo, "--password-file", closed,
		"key", "passwd", "--new-password-file", open)
	if code != 0 || !strings.Contains(logs, "warning: password file "+open) {
		t.Fatalf("new password file: exit %d, stderr %q", code, logs)
	}
}

func TestGroupReadablePasswordFileWarnsWithoutChmod(t *testing.T) {
	t.Setenv("ARK_REPOSITORY", "")
	t.Setenv("ARK_INSECURE_NO_PASSWORD", "")
	group := passwordFile(t, 0o640)
	repo := filepath.Join(t.TempDir(), "repo")
	code, _, logs := runCaptureAll(t, "-r", repo, "--password-file", group, "init")
	want := "warning: password file " + group + " is readable by its group (mode 0640)"
	if code != 0 || !strings.Contains(logs, want) || strings.Contains(logs, "chmod") {
		t.Fatalf("exit %d, stderr %q", code, logs)
	}
}

func TestReadableEnvFileDoesNotWarn(t *testing.T) {
	t.Setenv("ARK_REPOSITORY", "")
	envFile := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(envFile, []byte("ARK_TEST_OTHER=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(envFile, 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, logs := runCaptureAll(t, "--env-file", envFile, "-r", filepath.Join(t.TempDir(), "repo"), "init")
	if code != 0 || strings.Contains(logs, "readable") {
		t.Fatalf("exit %d, stderr %q", code, logs)
	}
}

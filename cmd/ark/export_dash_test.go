package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExportDashWritesToStdout(t *testing.T) {
	repo, ids := forgetListRepo(t, 1)
	dir := t.TempDir()
	t.Chdir(dir)

	code, archive, logs := runCaptureAll(t, "-r", repo, "export", ids[0], "-")
	if code != 0 || !strings.Contains(archive, "metadata.json") {
		t.Fatalf("exit %d, %d bytes on stdout, stderr %q", code, len(archive), logs)
	}
	if _, err := os.Stat("-"); err == nil {
		t.Fatal("export - created a file")
	}

	in := filepath.Join(t.TempDir(), "in.tar")
	if err := os.WriteFile(in, []byte(archive), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()
	if code, out := runCapture(t, "-r", initRepo(t), "import", "-"); code != 0 {
		t.Fatalf("import of the stream: exit %d: %q", code, out)
	}

	code, out := runCapture(t, "-r", repo, "export", ids[0], "./-")
	if code != 0 || out != "" {
		t.Fatalf("export ./-: exit %d, stdout %d bytes", code, len(out))
	}
	if fi, err := os.Stat("-"); err != nil || fi.Size() != int64(len(archive)) {
		t.Fatalf("file -: %v", err)
	}
}

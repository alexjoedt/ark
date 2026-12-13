package main

import (
	"os"
	"testing"
)

func TestExportDashNamesAFile(t *testing.T) {
	repo, ids := forgetListRepo(t, 1)
	t.Chdir(t.TempDir())

	code, out := runCapture(t, "-r", repo, "export", ids[0], "-")
	if code != 0 || out != "" {
		t.Fatalf("export -: exit %d, stdout %d bytes", code, len(out))
	}
	if fi, err := os.Stat("-"); err != nil || fi.Size() == 0 {
		t.Fatalf("file -: %v", err)
	}
}

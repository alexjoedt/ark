package fspath_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alexjoedt/ark/internal/fspath"
)

func TestWithin(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "src", "repo")
	other := filepath.Join(root, "other")
	for _, d := range []string{filepath.Join(repo, "data"), other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		dir, parent string
		want        bool
	}{
		{repo, filepath.Join(root, "src"), true},
		{repo, repo, true},
		{filepath.Join(repo, "data"), repo, true},
		{link, filepath.Join(root, "src"), true},
		{filepath.Join(link, "data"), repo, true},
		{filepath.Join(root, "src"), repo, false},
		{other, repo, false},
		{repo, other, false},
		{filepath.Join(root, "missing"), repo, false},
		{repo, filepath.Join(root, "missing"), false},
	} {
		got, err := fspath.Within(c.dir, c.parent)
		if err != nil || got != c.want {
			t.Errorf("Within(%s, %s) = %v, %v, want %v", c.dir, c.parent, got, err, c.want)
		}
	}
}

package arkfs_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/alexjoedt/ark/arkfs"
)

func TestWithExcludeDirSkipsByInode(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "keep.txt", "repo/data/pack", "other/repo/x", "a/y")
	outside := t.TempDir()
	link := filepath.Join(outside, "alias")
	if err := os.Symlink(filepath.Join(root, "repo"), link); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		dirs []string
		want []string
	}{
		{
			"path",
			[]string{filepath.Join(root, "repo")},
			[]string{"a", "a/y", "keep.txt", "other", "other/repo", "other/repo/x"},
		},
		{
			"another path to the same inode",
			[]string{link},
			[]string{"a", "a/y", "keep.txt", "other", "other/repo", "other/repo/x"},
		},
		{"missing", []string{filepath.Join(root, "nope")}, nil},
		{"outside the root", []string{outside}, nil},
		{"the root itself", []string{root}, nil},
		{"a file", []string{filepath.Join(root, "keep.txt")}, nil},
	}
	all := []string{
		"a",
		"a/y",
		"keep.txt",
		"other",
		"other/repo",
		"other/repo/x",
		"repo",
		"repo/data",
		"repo/data/pack",
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, err := arkfs.NewSource(root, arkfs.WithExcludeDir(tc.dirs...))
			if err != nil {
				t.Fatal(err)
			}
			got, err := walkPaths(t, src)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == nil {
				want = all
			}
			if !slices.Equal(got, want) {
				t.Errorf("walk yielded %q, want %q", got, want)
			}
		})
	}
}

func TestWithExcludeDirRelativeIsFixedAtNewSource(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, "keep.txt", "repo/data/pack")
	t.Chdir(root)
	src, err := arkfs.NewSource(root, arkfs.WithExcludeDir("repo"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	got, err := walkPaths(t, src)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"keep.txt"}; !slices.Equal(got, want) {
		t.Errorf("walk yielded %q, want %q", got, want)
	}
}

func TestWithExcludeDirFailsOnStatError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	writeTree(t, root, "keep.txt")
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(locked, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	src, err := arkfs.NewSource(root, arkfs.WithExcludeDir(filepath.Join(locked, "repo")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := walkPaths(t, src); err == nil {
		t.Error("walk with an unreadable exclude dir succeeded, want an error")
	}
}

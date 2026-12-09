package ark_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io/fs"
	"os"
	"slices"
	"testing"
)

// pinnedFixtureSum is the SHA-256 over the stored v1 repositories, the v1
// archive and docs/format/vectors.md. It is never updated: format 1 is frozen
// since v0.5.0, so a different sum means the format changed, and the fix is to
// undo that change, not to edit this value.
const pinnedFixtureSum = "5ea2ce39e2205962f22c90cc43d5156a093fcadf09a23ad20e260c6d7f2592b3"

func TestFixturesArePinnedByOneSum(t *testing.T) {
	var paths []string
	for _, root := range []string{"testdata/repo-v1", "testdata/repo-v1-nopassword"} {
		err := fs.WalkDir(os.DirFS("."), root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				paths = append(paths, p)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	paths = append(paths, "testdata/archive-v1.tar", "docs/format/vectors.md")
	slices.Sort(paths)

	h := sha256.New()
	put := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		put([]byte(p))
		put(b)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != pinnedFixtureSum {
		t.Errorf("fixture sum = %s, want %s: a stored fixture or vectors.md changed, which changes format 1", got, pinnedFixtureSum)
	}
}

package ark_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/alexjoedt/ark/internal/v1fixture"
)

const vectorsFile = "docs/format/vectors.md"

// pinnedFixtureSum is the SHA-256 over the git-tracked files of the stored v1
// repositories, the v1 archive and the fenced code blocks of
// docs/format/vectors.md (its prose is free to change). It is never updated:
// format 1 is frozen since v0.5.0, so a different sum means the format
// changed, and the fix is to undo that change, not to edit this value.
const pinnedFixtureSum = "195f41f214a78ad61bfac26533ea93432948d5473b589492c62200a8980f2dd5"

func fencedBlocks(doc []byte) []byte {
	var out []byte
	in := false
	for line := range strings.SplitSeq(string(doc), "\n") {
		if strings.HasPrefix(line, "```") {
			in = !in
			continue
		}
		if in {
			out = append(out, line...)
			out = append(out, '\n')
		}
	}
	return out
}

func TestFixturesArePinnedByOneSum(t *testing.T) {
	out, err := exec.Command("git", "ls-files", "-z", "--", v1fixture.Dir, v1fixture.DirNoPassword).Output()
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for p := range bytes.SplitSeq(out, []byte{0}) {
		if len(p) > 0 {
			paths = append(paths, string(p))
		}
	}
	paths = append(paths, v1fixture.Archive, vectorsFile)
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
		if p == vectorsFile {
			b = fencedBlocks(b)
		}
		put([]byte(p))
		put(b)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != pinnedFixtureSum {
		t.Errorf(
			"fixture sum = %s, want %s: a stored fixture or a code block of vectors.md changed, which changes format 1",
			got,
			pinnedFixtureSum,
		)
	}
}

package arkfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
)

// partialReader yields some content, then the error of a cancelled restore.
// during runs between the two, when the sink has been handed the content.
type partialReader struct {
	sent   bool
	during func()
}

func (p *partialReader) Read(b []byte) (int, error) {
	if p.sent {
		if p.during != nil {
			p.during()
		}
		return 0, context.Canceled
	}
	p.sent = true
	return copy(b, "partial"), nil
}

// TestSinkLeavesNoPartFileUnderTheFinalName: a read that dies mid-file leaves
// neither the final name nor a temp file, and an earlier file of that name
// keeps its content. Mid-write only a temp name holds the part, which is what
// a killed restore leaves: a sink that removes the final name on an error
// passes the rest.
func TestSinkLeavesNoPartFileUnderTheFinalName(t *testing.T) {
	root := t.TempDir()
	sink := openSink(t, root)
	file := ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644}

	ran := false
	midWrite := func() {
		ran = true
		got := names(t, root)
		if len(got) != 1 || !strings.HasPrefix(got[0], tmpPrefix) {
			t.Errorf("mid-write the directory holds %q, want one temp file", got)
			return
		}
		if b, _ := os.ReadFile(filepath.Join(root, got[0])); string(b) != "partial" {
			t.Errorf("mid-write the temp file holds %q, want the part", b)
		}
	}
	err := sink.Receive(context.Background(), file, &partialReader{during: midWrite})
	if !ran {
		t.Error("the mid-write check never ran")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive = %v, want context.Canceled", err)
	}
	if got := names(t, root); len(got) != 0 {
		t.Errorf("the failed restore left %q", got)
	}

	if err := os.WriteFile(filepath.Join(root, "f"), []byte("earlier"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sink.Receive(context.Background(), file, &partialReader{}); err == nil {
		t.Fatal("Receive passed")
	}
	if got, _ := os.ReadFile(filepath.Join(root, "f")); string(got) != "earlier" {
		t.Errorf("the earlier file holds %q", got)
	}
	if got := names(t, root); len(got) != 1 {
		t.Errorf("the directory holds %q, want only f", got)
	}
}

// TestSinkRenamesTheTempFileOntoWhatHoldsTheName: a restore replaces a file, a
// symlink and an empty directory under the name, and leaves no temp file.
func TestSinkRenamesTheTempFileOntoWhatHoldsTheName(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	sink := openSink(t, root)
	for _, n := range []string{"file", "link", "dir"} {
		e := ark.FileInfo{Path: n, Type: ark.FileTypeRegular, Mode: 0o640}
		if err := sink.Receive(context.Background(), e, strings.NewReader("new "+n)); err != nil {
			t.Fatalf("Receive(%s): %v", n, err)
		}
		got, err := os.ReadFile(filepath.Join(root, n))
		if err != nil || string(got) != "new "+n {
			t.Errorf("%s holds %q, %v", n, got, err)
		}
	}
	if got, _ := os.ReadFile(victim); string(got) != "kept" {
		t.Errorf("the file outside the root holds %q", got)
	}
	if got := names(t, root); len(got) != 3 {
		t.Errorf("the directory holds %q, want file, link and dir", got)
	}
}

func TestTmpNameFitsAFileName(t *testing.T) {
	long := strings.Repeat("ä", 200)
	n := tmpName(long)
	if len(n) > 255 || !strings.HasPrefix(n, tmpPrefix) {
		t.Errorf("tmpName = %d bytes %q", len(n), n)
	}
	if a, b := tmpName("a"), tmpName("a"); a == b {
		t.Error("two temp names are equal")
	}
}

// TestSinkLinksOverWhatHoldsTheName: a hardlink replaces a file under its
// name through a temp name, and one whose name is a link to the target
// already, which rename leaves alone, leaves no temp name behind.
func TestSinkLinksOverWhatHoldsTheName(t *testing.T) {
	root := t.TempDir()
	target, link := filepath.Join(root, "target"), filepath.Join(root, "link")
	if err := os.WriteFile(target, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte("earlier"), 0o644); err != nil {
		t.Fatal(err)
	}
	sink := openSink(t, root)
	e := ark.FileInfo{Path: "link", Type: ark.FileTypeHardlink, Mode: 0o644, LinkDest: "target"}
	for _, state := range []string{"an earlier file", "a link to the target"} {
		if err := sink.Receive(context.Background(), e, nil); err != nil {
			t.Fatalf("Receive over %s: %v", state, err)
		}
		a, errA := os.Stat(target)
		b, errB := os.Stat(link)
		if errA != nil || errB != nil || !os.SameFile(a, b) {
			t.Errorf("over %s: link is not the target: %v, %v", state, errA, errB)
		}
		if got := names(t, root); len(got) != 2 {
			t.Errorf("over %s: the directory holds %q, want target and link", state, got)
		}
	}
}

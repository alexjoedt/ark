package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
)

// A stream snapshot is refused before the target is made, as a docker volume
// snapshot is, with ark export as the way out.
func TestRestoreRefusesAStreamSnapshot(t *testing.T) {
	ctx := context.Background()
	repo := initRepo(t)
	b, err := arklocal.New(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Backup(ctx, ark.NewStreamSource("db", strings.NewReader("dump")))
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}

	for _, extra := range [][]string{nil, {"--dry-run"}} {
		dest := filepath.Join(t.TempDir(), "dest")
		args := append(append([]string{"-r", repo, "restore"}, extra...), string(snap.ID), dest)
		code, _, stderr := runCaptureAll(t, args...)
		hint := "ark export " + string(snap.ID)
		if code != 1 || !strings.Contains(stderr, "is a stream") || !strings.Contains(stderr, hint) {
			t.Fatalf("%v: exit %d, stderr %q, want exit 1 naming the stream and ark export", extra, code, stderr)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("%v: %s exists after the refusal: %v", extra, dest, err)
		}
	}
}

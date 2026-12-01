package ark_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// linksSource yields a file, a directory and hardlinks to the file that the
// test then points at what no backup stores.
type linksSource struct{ links []string }

func (linksSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "links", Type: ark.SourceTypeFile}
}

func (s linksSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	if err := fn(ark.FileInfo{Path: "d/", Mode: 0o755, Type: ark.FileTypeDirectory}, nil); err != nil {
		return err
	}
	ok := ark.FileInfo{Path: "ok.txt", Size: 2, Mode: 0o644, Type: ark.FileTypeRegular}
	if err := fn(ok, openReader(strings.NewReader("ok"))); err != nil {
		return err
	}
	for _, l := range s.links {
		link := ark.FileInfo{Path: l, Mode: 0o644, Type: ark.FileTypeHardlink, LinkDest: "ok.txt"}
		if err := fn(link, nil); err != nil {
			return err
		}
	}
	return nil
}

func TestCheckReportsEveryHardlinkARestoreCannotResolve(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t, arkmem.New())
	links := map[string]string{
		"missing": "gone", "dir": "d", "dotdot": "d/../ok.txt", "abs": "/ok.txt", "fine": "ok.txt",
		// A snapshot written before link targets were normalised can hold
		// these two, and restores.
		"dot": "./ok.txt", "slash": "ok.txt/",
	}
	sound := func(n string) bool { return n == "fine" || n == "dot" || n == "slash" }
	var names []string
	for n := range links {
		names = append(names, n)
	}
	snap := mustBackup(t, repo, linksSource{links: names})
	for n, dest := range links {
		if err := ark.PointLinkAt(ctx, repo, snap.ID, n, dest); err != nil {
			t.Fatalf("PointLinkAt(%s): %v", n, err)
		}
	}

	res := mustCheck(t, repo)
	for n := range links {
		want := !sound(n)
		if got := naming(res.Errors, "snapshot "+string(snap.ID), "hardlink "+n+":"); got != want {
			t.Errorf("Check names %s = %v, want %v; errors: %q", n, got, want, res.Errors)
		}
	}
	if len(res.Errors) != len(links)-3 {
		t.Errorf("Check found %d errors, want %d: %q", len(res.Errors), len(links)-3, res.Errors)
	}

	// Like a missing chunk, a broken link is a finding, not an error.
	vr, err := repo.Verify(ctx, snap.ID)
	if err != nil || vr.OK || len(vr.BrokenEntries) != len(links)-3 {
		t.Errorf("Verify = %+v, %v, want %d broken entries, not OK and no error", vr, err, len(links)-3)
	}
	_, err = repo.Restore(ctx, snap.ID, discardSink{})
	if !errors.Is(err, ark.ErrCorruptTree) || !strings.Contains(err.Error(), "hardlink ") {
		t.Errorf("Restore = %v, want ErrCorruptTree naming a hardlink", err)
	}
}

func TestCheckOfSoundLinksIsClean(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t, arkmem.New())
	snap := mustBackup(t, repo, linksSource{links: []string{"l"}})
	if res := mustCheck(t, repo); len(res.Errors) != 0 {
		t.Errorf("Check errors = %q, want none", res.Errors)
	}

	// The spelling a source could store before targets were normalised.
	if err := ark.PointLinkAt(ctx, repo, snap.ID, "l", "./ok.txt"); err != nil {
		t.Fatalf("PointLinkAt: %v", err)
	}
	if res := mustCheck(t, repo); len(res.Errors) != 0 {
		t.Errorf("Check errors with ./ok.txt = %q, want none", res.Errors)
	}
	if vr, err := repo.Verify(ctx, snap.ID); err != nil || !vr.OK {
		t.Errorf("Verify with ./ok.txt = %+v, %v, want OK", vr, err)
	}
	if _, err := repo.Restore(ctx, snap.ID, discardSink{}); err != nil {
		t.Errorf("Restore with ./ok.txt: %v", err)
	}
}

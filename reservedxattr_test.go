package ark_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// reservedSource yields a root, two files and a socket, each with an xattr
// under ark.ReservedXattrPrefix; the files have one or two others.
func reservedSource() entrySource {
	reserved := ark.ReservedXattrPrefix + "later"
	return entrySource{opened: new(int), entries: []ark.FileInfo{
		{Path: ".", Type: ark.FileTypeDirectory, Mode: 0o755, Xattrs: map[string][]byte{reserved: {1}}},
		{Path: "a", Type: ark.FileTypeRegular, Mode: 0o644, Size: 3, Xattrs: map[string][]byte{
			reserved: {2}, ark.ReservedXattrPrefix: nil, "user.keep": []byte("kept"), "arkive": {3},
		}},
		{Path: "b", Type: ark.FileTypeRegular, Mode: 0o644, Size: 3, Xattrs: map[string][]byte{"user.keep": {4}}},
		{Path: "s", Type: ark.FileTypeUnsupported, Xattrs: map[string][]byte{reserved: {5}}},
	}}
}

// wantReservedDropped checks the snapshot of reservedSource: a warning for the
// root and for a, none for b and the socket, and every other xattr restored.
func wantReservedDropped(t *testing.T, repo *ark.Repository, snap *ark.Snapshot, warned int) {
	t.Helper()
	if len(snap.Warnings) != warned || snap.Stats.Warnings != int64(warned) {
		t.Fatalf("%d warnings, %d counted, want %d: %v", len(snap.Warnings), snap.Stats.Warnings, warned, snap.Warnings)
	}
	for _, w := range snap.Warnings {
		if !errors.Is(w, ark.ErrReservedXattr) || errors.Is(w, ark.ErrEntryChanged) {
			t.Errorf("warning %v, want one wrapping ErrReservedXattr only", w)
		}
	}
	listed, err := repo.Snapshot(context.Background(), snap.ID)
	if err != nil || listed.Stats.Warnings != int64(warned) {
		t.Errorf("the stored snapshot counts %+v warnings (%v), want %d", listed, err, warned)
	}
	sink := &entrySink{}
	if _, err := repo.Restore(context.Background(), snap.ID, sink); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got := map[string]map[string][]byte{}
	for _, f := range sink.entries {
		got[f.Path] = f.Xattrs
	}
	want := map[string]map[string][]byte{
		"./": nil,
		"a":  {"user.keep": []byte("kept"), "arkive": {3}},
		"b":  {"user.keep": {4}},
	}
	if !maps.EqualFunc(got, want, func(g, w map[string][]byte) bool { return maps.EqualFunc(g, w, bytes.Equal) }) {
		t.Errorf("restored xattrs %q, want %q", got, want)
	}
}

func TestBackupDropsAReservedXattrWithAWarning(t *testing.T) {
	repo := openRepo(t, arkmem.New())
	snap, err := repo.Backup(context.Background(), reservedSource())
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	wantReservedDropped(t, repo, snap, 2)
	if w := snap.Warnings[1].Error(); !strings.Contains(w, `a: `) || !strings.Contains(w, `["ark/" "ark/later"]`) {
		t.Errorf("the warning for a is %q, want its path and both names", w)
	}
}

// An entry with a reserved xattr that also changed gets one warning: a dropped
// one is not stored, so nothing says it was stored without the attribute, and
// a torn one wraps both reasons.
func TestBackupWarnsOnceForAChangedEntryWithAReservedXattr(t *testing.T) {
	reserved := map[string][]byte{ark.ReservedXattrPrefix + "later": {1}}
	gone := changeFile("gone", "outside bytes")
	gone.info.Xattrs = reserved
	gone.openErr = fmt.Errorf("swapped for a symlink: %w", ark.ErrEntryChanged)
	torn := changeFile("torn", "half")
	torn.info.Xattrs = reserved
	torn.closeErr = fmt.Errorf("rewritten while read: %w", ark.ErrEntryChanged)
	whole := changeFile("whole", "full")
	whole.info.Xattrs = reserved

	for _, concurrent := range []bool{false, true} {
		repo := openRepo(t, arkmem.New())
		src := &changeSource{concurrent: concurrent, entries: []changeEntry{gone, torn, whole}}
		snap, err := repo.Backup(context.Background(), src)
		if err != nil {
			t.Fatalf("Backup: %v", err)
		}
		if len(snap.Warnings) != 3 || snap.Stats.Warnings != 3 {
			t.Fatalf("concurrent=%v: %d warnings, %d counted, want one per entry: %v",
				concurrent, len(snap.Warnings), snap.Stats.Warnings, snap.Warnings)
		}
		for i, want := range []struct {
			path              string
			changed, reserved bool
		}{{"gone", true, false}, {"torn", true, true}, {"whole", false, true}} {
			w := snap.Warnings[i]
			if !strings.HasPrefix(w.Error(), want.path+": ") || errors.Is(w, ark.ErrEntryChanged) != want.changed ||
				errors.Is(w, ark.ErrReservedXattr) != want.reserved {
				t.Errorf("concurrent=%v: warning %d = %v, want %+v", concurrent, i, w, want)
			}
		}
		if _, stored := snapshotPaths(t, repo, snap.ID)["gone"]; stored {
			t.Errorf("concurrent=%v: the dropped entry is stored", concurrent)
		}
	}
}

// TestImportDropsAReservedXattrWithAWarning imports an archive whose entries
// carry reserved names, as a tar from elsewhere may: the export of this build
// writes none.
func TestImportDropsAReservedXattrWithAWarning(t *testing.T) {
	ctx := context.Background()
	src := reservedSource()
	for i := range src.entries {
		delete(src.entries[i].Xattrs, ark.ReservedXattrPrefix+"later")
		delete(src.entries[i].Xattrs, ark.ReservedXattrPrefix)
	}
	from := openRepo(t, arkmem.New())
	snap, err := from.Backup(ctx, src)
	if err != nil || len(snap.Warnings) != 0 {
		t.Fatalf("Backup: %v, warnings %v", err, snap.Warnings)
	}
	var exported, archive bytes.Buffer
	if err := from.Export(ctx, snap.ID, &exported); err != nil {
		t.Fatalf("Export: %v", err)
	}
	tw := tar.NewWriter(&archive)
	for tr := tar.NewReader(&exported); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(h.Name, "/a") || h.Typeflag == tar.TypeDir {
			h.PAXRecords = maps.Clone(h.PAXRecords)
			if h.PAXRecords == nil {
				h.PAXRecords = map[string]string{}
			}
			h.PAXRecords["SCHILY.xattr."+ark.ReservedXattrPrefix+"later"] = "v"
			h.Format = tar.FormatPAX
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	to := openRepo(t, arkmem.New())
	imported, err := to.Import(ctx, &archive)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	wantReservedDropped(t, to, imported, 2)
}

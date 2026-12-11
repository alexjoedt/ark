package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
)

type modeSource struct{ entries []ark.FileInfo }

func (modeSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: "modes", Type: ark.SourceTypeFile}
}

func (s modeSource) Walk(_ context.Context, fn ark.WalkFunc) error {
	for _, e := range s.entries {
		e.ModTime = time.Unix(1_700_000_000, 0)
		var open func() (io.ReadCloser, error)
		if e.Type == ark.FileTypeRegular {
			e.Size = 4
			open = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("data")), nil }
		}
		if err := fn(e, open); err != nil {
			return err
		}
	}
	return nil
}

func TestLsShowsTheTypeAndAnOctalMode(t *testing.T) {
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
	snap, err := r.Backup(ctx, modeSource{[]ark.FileInfo{
		{Path: "a-dir", Type: ark.FileTypeDirectory, Mode: 0o755},
		{Path: "a-dir/file", Type: ark.FileTypeRegular, Mode: 0o640},
		{Path: "a-dir/hard", Type: ark.FileTypeHardlink, LinkDest: "a-dir/file", Mode: 0o640},
		{Path: "a-dir/link", Type: ark.FileTypeSymlink, LinkDest: "file", Mode: 0o777},
		{Path: "b-fifo", Type: ark.FileTypeFifo, Mode: 0o600},
		{Path: "c-chr", Type: ark.FileTypeCharDevice, Mode: 0o666, DevMajor: 1, DevMinor: 3},
		{Path: "d-blk", Type: ark.FileTypeBlockDevice, Mode: 0o660, DevMajor: 7},
		{Path: "e-suid", Type: ark.FileTypeRegular, Mode: 0o755 | os.ModeSetuid},
		{Path: "f-suid-nox", Type: ark.FileTypeRegular, Mode: 0o644 | os.ModeSetuid},
		{Path: "g-sgid", Type: ark.FileTypeRegular, Mode: 0o755 | os.ModeSetgid},
		{Path: "h-sticky", Type: ark.FileTypeDirectory, Mode: 0o777 | os.ModeSticky},
		{Path: "i-sticky-nox", Type: ark.FileTypeDirectory, Mode: 0o770 | os.ModeSticky},
	}})
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}

	_, long := runCapture(t, "-r", repo, "ls", "-l", string(snap.ID))
	want := map[string]string{
		"a-dir":        "drwxr-xr-x",
		"a-dir/file":   "-rw-r-----",
		"a-dir/hard":   "-rw-r-----",
		"a-dir/link":   "lrwxrwxrwx",
		"b-fifo":       "prw-------",
		"c-chr":        "crw-rw-rw-",
		"d-blk":        "brw-rw----",
		"e-suid":       "-rwsr-xr-x",
		"f-suid-nox":   "-rwSr--r--",
		"g-sgid":       "-rwxr-sr-x",
		"h-sticky":     "drwxrwxrwt",
		"i-sticky-nox": "drwxrwx--T",
	}
	for line := range strings.SplitSeq(strings.TrimSpace(long), "\n") {
		f := strings.Fields(line)
		name := strings.TrimSuffix(f[len(f)-1], "/")
		if w, ok := want[name]; !ok || f[0] != w {
			t.Errorf("%s: got %q, want %q", name, f[0], w)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("not listed: %v", want)
	}

	modes := map[string]string{"a-dir": "0755", "a-dir/link": "0777", "e-suid": "04755", "h-sticky": "01777"}
	for _, args := range [][]string{{"ls"}, {"restore", "-n"}} {
		cmd := append([]string{"--json", "-r", repo}, args...)
		cmd = append(cmd, string(snap.ID))
		if args[0] == "restore" {
			cmd = append(cmd, t.TempDir())
		}
		_, out := runCapture(t, cmd...)
		got := map[string]string{}
		for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
			var e struct{ Path, Mode string }
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatalf("%v: %q: %v", args, line, err)
			}
			got[strings.TrimSuffix(e.Path, "/")] = e.Mode
		}
		for path, mode := range modes {
			if got[path] != mode {
				t.Errorf("%v: %s mode %q, want %q", args, path, got[path], mode)
			}
		}
	}
}

func TestModeRendering(t *testing.T) {
	if got := modeString(ark.FileInfo{Type: ark.FileTypeUnsupported, Mode: 0o644}); got != "?rw-r--r--" {
		t.Errorf("unsupported: %q", got)
	}
	for _, tc := range []struct {
		mode os.FileMode
		want string
	}{{0, "0000"}, {0o44, "0044"}, {0o755, "0755"}, {0o755 | os.ModeSetuid, "04755"}} {
		if got := octalMode(tc.mode); got != tc.want {
			t.Errorf("octalMode(%v) = %q, want %q", tc.mode, got, tc.want)
		}
	}
}

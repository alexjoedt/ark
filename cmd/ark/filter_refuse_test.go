package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBadTypeAndLastAreRefused(t *testing.T) {
	// the repository does not exist: a refusal that opened it would not exit 2
	missing := filepath.Join(t.TempDir(), "none")
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"snapshots bogus type", []string{"snapshots", "--type", "bogus"}, 2},
		{"find bogus type", []string{"find", "--type", "bogus", "x"}, 2},
		{"forget bogus type", []string{"forget", "--keep-last", "1", "--type", "bogus"}, 2},
		{"snapshots negative last", []string{"snapshots", "--last", "-1"}, 2},
		{"snapshots file", []string{"snapshots", "--type", "file"}, 1},
		{"snapshots docker-volume", []string{"snapshots", "--type", "docker-volume"}, 1},
		{"snapshots stream", []string{"snapshots", "--type", "stream"}, 1},
		{"snapshots last 0", []string{"snapshots", "--last", "0"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out := runCapture(t, append([]string{"-r", missing}, tc.args...)...)
			if code != tc.want {
				t.Fatalf("exit %d, want %d: %s", code, tc.want, out)
			}
			if tc.want == 1 && (strings.Contains(out, "--type") || strings.Contains(out, "--last")) {
				t.Fatalf("a valid value was refused: %s", out)
			}
		})
	}
}

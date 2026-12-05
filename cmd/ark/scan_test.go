package main

import (
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

func TestJSONRequested(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{[]string{"ark", "--json", "snapshots"}, true},
		{[]string{"ark", "snapshots", "-j"}, true},
		{[]string{"ark", "snapshots", "--json=true"}, true},
		{[]string{"ark", "snapshots", "--json=false"}, false},
		{[]string{"ark", "--json=true", "--json=false"}, false},
		{[]string{"ark", "--json", "snapshots", "--json=yes"}, true},
		{[]string{"ark", "snapshots", "--json=no"}, false},
		{[]string{"ark", "backup", "--comment", "--json", "dir"}, false},
		{[]string{"ark", "backup", "-c", "-j", "dir"}, false},
		{[]string{"ark", "backup", "--comment=x", "--json"}, true},
		{[]string{"ark", "backup", "--", "--json"}, false},
		{[]string{"ark", "backup", "dir", "--", "-j"}, false},
		{[]string{"ark", "snapshots"}, false},
	}
	for _, tt := range tests {
		if got := jsonRequested(tt.args); got != tt.want {
			t.Errorf("jsonRequested(%q) = %v, want %v", tt.args, got, tt.want)
		}
	}
}

// A name that is a boolean flag in one command and takes a value in another
// would make the early scans guess; none may.
func TestFlagNamesAgreeOnValues(t *testing.T) {
	seen := map[string]bool{}
	var walk func(path string, c *cli.Command)
	walk = func(path string, c *cli.Command) {
		for _, f := range c.Flags {
			v, _ := f.(interface{ TakesValue() bool })
			for _, n := range f.Names() {
				want := v != nil && v.TakesValue()
				if had, ok := seen[n]; ok && had != want {
					t.Errorf("%s: flag %q disagrees with another command on taking a value", path, n)
				}
				seen[n] = want
			}
		}
		for _, sub := range c.Commands {
			walk(path+" "+sub.Name, sub)
		}
	}
	walk("ark", newApp())
}

func TestEnvFileWithoutValueExitsTwo(t *testing.T) {
	if code, _ := runCapture(t, "--env-file"); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
}

func TestJSONEqualsTrueErrorIsJSON(t *testing.T) {
	t.Setenv("ARK_REPOSITORY", "")
	missing := t.TempDir() + "/nothing"
	code, out := runCapture(t, "-r", missing, "snapshots", "--json=true")
	if code == 0 || !strings.Contains(out, `"error"`) {
		t.Fatalf("exit %d, stdout %q, want a JSON error", code, out)
	}
}

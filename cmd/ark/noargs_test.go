package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

// takesArgs lists the leaf commands that take positional arguments, each
// with a call of the wrong count (the command counts its own). Every other
// leaf must refuse an extra argument; a new command that takes arguments
// without an entry here fails TestNoArgsRefused.
var takesArgs = map[string][]string{
	"backup":         {"a", "b"},
	"restore":        {},
	"ls":             {},
	"inspect":        {},
	"verify":         {},
	"export":         {},
	"import":         {},
	"mount":          {},
	"debug node":     {},
	"docker backup":  {},
	"docker restore": {},
	"find":           nil,
	"forget":         nil,
	"profile show":   {"a", "b"},
	"profile backup": {"a", "b"},
}

func leafPaths(cmd *cli.Command, prefix []string, fn func(path []string, c *cli.Command)) {
	for _, sub := range cmd.Commands {
		p := append(append([]string(nil), prefix...), sub.Name)
		if len(sub.Commands) == 0 {
			fn(p, sub)
			continue
		}
		leafPaths(sub, p, fn)
	}
}

func TestNoArgsRefused(t *testing.T) {
	repo := initRepo(t)
	seen := map[string]bool{}
	leafPaths(newApp(), nil, func(path []string, c *cli.Command) {
		name := strings.Join(path, " ")
		seen[name] = true
		wrong, listed := takesArgs[name]
		if !listed {
			wrong = []string{"extra"}
		} else if wrong == nil {
			return // open-ended
		}
		t.Run(name, func(t *testing.T) {
			if !listed && c.ArgsUsage != "" {
				t.Fatalf("%s names arguments but is not in takesArgs", name)
			}
			args := append(append([]string{"--json", "-r", repo}, path...), wrong...)
			code, out := runCapture(t, args...)
			var shape struct {
				Error struct{ Code, Message string }
			}
			if err := json.Unmarshal([]byte(out), &shape); err != nil || code != 2 || shape.Error.Code != "usage" {
				t.Fatalf("exit %d, stdout %q, want usage exit 2", code, out)
			}
		})
	})
	for name := range takesArgs {
		if !seen[name] {
			t.Errorf("takesArgs names %q, no such command", name)
		}
	}
}

func TestInitStrayArgumentNamesTheRepository(t *testing.T) {
	code, out := runCapture(t, "--json", "init", "/srv/ark")
	if code != 2 || !strings.Contains(out, "ARK_REPOSITORY") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
}

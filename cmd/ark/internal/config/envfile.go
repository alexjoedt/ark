// Package config loads the --env-file the CLI reads before it resolves its
// flags. The CLI has no config file; flags and environment are resolved by main.
package config

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/alexjoedt/ark/arkprofile"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
)

// LoadEnvFile reads an env file and sets each entry as an environment
// variable. Existing env vars are NOT overwritten: real env vars always win.
// The syntax is ark's own (docs/cli/index.md, Env file): KEY=VALUE, an
// optional export before KEY, # lines and blank lines ignored, no expansion.
// An error names the file and the line, never a value.
//
// Like a profile file, a file that cannot be read, that someone else could
// have written, or that holds a line that is not an entry is refused before
// any variable is set (usage error, exit 2): the file can carry
// ARK_PASSWORD_COMMAND. A character device such as /dev/null is only written
// by its kernel driver and skips the permission check.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return exitcode.Usagef("env-file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return exitcode.Usagef("env-file: %w", err)
	}
	if fi.Mode()&fs.ModeCharDevice == 0 {
		if err := arkprofile.CheckFile(fi); err != nil {
			return exitcode.Usagef("env-file %s: %w", path, err)
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return exitcode.Usagef("env-file %s: %w", path, err)
	}
	env, err := parseEnv(string(data))
	if err != nil {
		return exitcode.Usagef("env-file %s: %w", path, err)
	}
	for k, v := range env {
		if _, set := os.LookupEnv(k); !set {
			if err := os.Setenv(k, v); err != nil {
				return exitcode.Usagef("env-file %s: %w", path, err)
			}
		}
	}
	return nil
}

// parseEnv parses the text of an env file. The error names the line, never
// its value.
func parseEnv(text string) (map[string]string, error) {
	env := map[string]string{}
	lines := map[string]int{}
	for i, line := range strings.Split(text, "\n") {
		n := i + 1
		line = strings.Trim(line, " \t\r")
		if line == "" || line[0] == '#' {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			line = strings.TrimLeft(rest, " \t")
		}
		name, value, ok := strings.Cut(line, "=")
		name = strings.TrimRight(name, " \t")
		switch {
		case !ok:
			return nil, fmt.Errorf("line %d: not KEY=VALUE", n)
		case !validEnvName(name):
			return nil, fmt.Errorf("line %d: not a variable name before =", n)
		}
		value = strings.Trim(value, " \t")
		if value != "" && (value[0] == '\'' || value[0] == '"') {
			if len(value) < 2 || value[len(value)-1] != value[0] {
				return nil, fmt.Errorf("line %d: unclosed quote", n)
			}
			value = value[1 : len(value)-1]
		}
		if strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("line %d: a NUL byte in the value", n)
		}
		if first, dup := lines[name]; dup {
			return nil, fmt.Errorf("line %d: %s is set again (first on line %d)", n, name, first)
		}
		lines[name], env[name] = n, value
	}
	return env, nil
}

// validEnvName reports whether name matches [A-Za-z_][A-Za-z0-9_]*.
func validEnvName(name string) bool {
	for i, r := range name {
		letter := r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		if !letter && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return name != ""
}

// Flag is one flag found by [ScanFlags].
type Flag struct {
	Name     string
	Value    string
	HasValue bool // after "=" or in the next argument
	Missing  bool // takes a value and the arguments end
}

// ScanFlags lists the flags in args the way the parser reads them: -x and
// --x, the value after "=" or in the next argument when takesValue(name) says
// the flag takes one, so a value that looks like a flag is not one. The first
// "--" ends the flags. args[0] is the program name.
func ScanFlags(args []string, takesValue func(name string) bool) []Flag {
	var flags []Flag
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		name, _ := strings.CutPrefix(arg, "-")
		name, _ = strings.CutPrefix(name, "-")
		if name == arg || name == "" {
			continue
		}
		if name, value, ok := strings.Cut(name, "="); ok {
			flags = append(flags, Flag{Name: name, Value: value, HasValue: true})
			continue
		}
		f := Flag{Name: name}
		if takesValue(name) {
			if i+1 >= len(args) {
				f.Missing = true
			} else {
				i++
				f.Value, f.HasValue = args[i], true
			}
		}
		flags = append(flags, f)
	}
	return flags
}

// PreloadEnvFile scans args for --env-file and loads the referenced file before
// urfave/cli resolves its EnvVars sources. This must be called before app.Run
// so that [os.Setenv] calls are visible to flag resolution.
//
// It matches every spelling the parser accepts (-env-file and --env-file, with
// the path as the next argument or after =), and the last one wins, as in the
// parser. takesValue is as for [ScanFlags]. The flag without a path is a usage
// error.
//
// If --env-file is not present, PreloadEnvFile is a no-op.
// If the flag is present but the file cannot be loaded, it returns an error.
func PreloadEnvFile(args []string, takesValue func(name string) bool) error {
	path, found := "", false
	for _, f := range ScanFlags(args, takesValue) {
		if f.Name != "env-file" {
			continue
		}
		if f.Missing {
			return exitcode.Usagef("--env-file requires a file path argument")
		}
		path, found = f.Value, true
	}
	if !found {
		return nil
	}
	return LoadEnvFile(path)
}

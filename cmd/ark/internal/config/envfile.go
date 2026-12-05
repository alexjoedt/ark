// Package config loads the --env-file the CLI reads before it resolves its
// flags. The CLI has no config file; flags and environment are resolved by main.
package config

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/alexjoedt/ark/arkprofile"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/joho/godotenv"
)

// LoadEnvFile reads a .env-style file and sets each entry as an environment
// variable. Existing env vars are NOT overwritten — real env vars always win.
// Uses godotenv, which handles KEY=value, quoted values, export prefixes, and
// comment/blank lines. Never logs values to protect secrets.
//
// Like a profile file, a file that cannot be read, that someone else could
// have written, or that holds an entry the environment cannot take is refused
// before any variable is set (usage error, exit 2): the file can carry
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
	env, err := godotenv.Parse(f)
	if err != nil {
		return exitcode.Usagef("env-file %s: %w", path, err)
	}
	for k, v := range env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return exitcode.Usagef(
				"env-file %s: entry %q cannot be set: empty or invalid name, or a NUL byte in the value",
				path, k)
		}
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

// PreloadEnvFile scans args for --env-file and loads the referenced file before
// urfave/cli resolves its EnvVars sources. This must be called before app.Run
// so that [os.Setenv] calls are visible to flag resolution.
//
// It matches every spelling the parser accepts (-env-file and --env-file, with
// the path as the next argument or after =), and the last one wins, as in the
// parser.
//
// If --env-file is not present, PreloadEnvFile is a no-op.
// If the flag is present but the file cannot be loaded, it returns an error.
func PreloadEnvFile(args []string) error {
	path, found := "", false
	for i, arg := range args {
		name, _ := strings.CutPrefix(arg, "-")
		name, _ = strings.CutPrefix(name, "-")
		if name == arg {
			continue
		}
		if after, ok := strings.CutPrefix(name, "env-file="); ok {
			path, found = after, true
			continue
		}
		if name == "env-file" {
			if i+1 >= len(args) {
				return errors.New("--env-file requires a file path argument")
			}
			path, found = args[i+1], true
		}
	}
	if !found {
		return nil
	}
	return LoadEnvFile(path)
}

// Package config loads the --env-file the CLI reads before it resolves its
// flags. The CLI has no config file; flags and environment are resolved by main.
package config

import (
	"errors"
	"fmt"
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
// A file that someone else could have written is refused before any variable
// is set, like a profile file (usage error, exit 2): the file can carry
// ARK_PASSWORD_COMMAND.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("env-file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("env-file: %w", err)
	}
	if err := arkprofile.CheckFile(fi); err != nil {
		return exitcode.Usagef("env-file %s: %w", path, err)
	}
	env, err := godotenv.Parse(f)
	if err != nil {
		return fmt.Errorf("env-file: %w", err)
	}
	for k, v := range env {
		if _, set := os.LookupEnv(k); !set {
			if err := os.Setenv(k, v); err != nil {
				return fmt.Errorf("env-file: %w", err)
			}
		}
	}
	return nil
}

// PreloadEnvFile scans args for --env-file or --env-file=<path> and loads the
// referenced file before urfave/cli resolves its EnvVars sources. This must be
// called before app.Run so that [os.Setenv] calls are visible to flag resolution.
//
// If --env-file is not present, PreloadEnvFile is a no-op.
// If the flag is present but the file cannot be loaded, it returns an error.
func PreloadEnvFile(args []string) error {
	for i, arg := range args {
		// --env-file=path form
		if after, ok := strings.CutPrefix(arg, "--env-file="); ok {
			path := after
			return LoadEnvFile(path)
		}
		// --env-file path form
		if arg == "--env-file" {
			if i+1 >= len(args) {
				return errors.New("--env-file requires a file path argument")
			}
			return LoadEnvFile(args[i+1])
		}
	}
	return nil
}

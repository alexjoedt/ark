package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/urfave/cli/v3"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arksftp"
	"github.com/alexjoedt/ark/arkuri"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

func initCommand() *cli.Command {
	return &cli.Command{
		Name:  "init",
		Usage: "create an empty repository at --repo",
		UsageText: `ark init [--chunk-min SIZE] [--chunk-avg SIZE] [--chunk-max SIZE]

   Writes the repository config and a key file sealed with the password,
   asked twice at a prompt. Fails if the repository directory, local or
   over sftp, exists and is not empty.
   Chunker sizes are stored in the repository and cannot be changed later.`,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "chunk-min", Usage: "minimum chunk `SIZE`", Value: "256KiB"},
			&cli.StringFlag{Name: "chunk-avg", Usage: "average chunk `SIZE`", Value: "1MiB"},
			&cli.StringFlag{Name: "chunk-max", Usage: "maximum chunk `SIZE`", Value: "4MiB"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 0 {
				return exitcode.Usagef("ark init takes no arguments, set the repository with --repo or ARK_REPOSITORY")
			}
			uri, err := repoURI(ctx, cmd)
			if err != nil {
				return err
			}
			cfg, err := chunkerConfig(cmd)
			if err != nil {
				return err
			}
			pw, err := readRepoPassword(ctx, cmd, true)
			if err != nil {
				return err
			}

			if dir, ok := arkuri.LocalPath(uri); ok {
				if err := requireEmptyDir(dir); err != nil {
					return err
				}
				if err := createRepoDir(dir); err != nil {
					return err
				}
			}

			b, err := arkuri.Open(ctx, uri)
			if err != nil {
				return fmt.Errorf("open repository %s: %w", uri, err)
			}
			defer b.Close()

			if s, ok := b.(*arksftp.Backend); ok {
				empty, err := s.Empty(ctx)
				if err != nil {
					return fmt.Errorf("check repository %s: %w", uri, err)
				}
				if !empty {
					return fmt.Errorf("repository %s exists and is not empty", uri)
				}
			}

			err = ark.Init(ctx, b, pw, ark.WithChunkerConfig(cfg))
			switch {
			case errors.Is(err, ark.ErrAlreadyInitialized):
				return fmt.Errorf("repository %s: %w", uri, err)
			case err != nil:
				return fmt.Errorf("initialize repository %s: %w", uri, err)
			}

			p := printer(cmd)
			if pw == ark.NoPassword() {
				p.Warnf("the repository has no password, anyone with access to %s can read it", uri)
			}
			if p.Mode().JSON {
				return p.JSON(map[string]any{
					"repository": uri,
					"chunker":    map[string]int64{"min": cfg.Min, "avg": cfg.Avg, "max": cfg.Max},
				})
			}
			p.Linef("repository initialized at %s", uri)
			return nil
		},
	}
}

// requireEmptyDir refuses a local repository path that exists and holds
// anything, so init never writes into a directory it did not create.
func requireEmptyDir(dir string) error {
	f, err := os.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check repository path %s: %w", dir, err)
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err != nil:
		return fmt.Errorf("check repository path %s: %w", dir, err)
	}
	return fmt.Errorf("repository path %s exists and is not empty", dir)
}

// syncDir flushes the entries of the directory at p; tests swap it.
var syncDir = func(p string) error {
	d, err := os.Open(p)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// createRepoDir creates dir with its missing parents and flushes every
// directory that gained an entry. The backend syncs what it writes inside
// dir; without this a power loss after init could still drop dir itself.
func createRepoDir(dir string) error {
	existing := dir
	for existing != filepath.Dir(existing) {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		existing = filepath.Dir(existing)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create repository path %s: %w", dir, err)
	}
	for p := dir; p != existing; {
		p = filepath.Dir(p)
		if err := syncDir(p); err != nil {
			return fmt.Errorf("sync repository path %s: %w", p, err)
		}
	}
	return nil
}

// chunkerConfig parses the three --chunk-* flags. Sizes the library would
// refuse are a usage error, caught before any prompt or backend access.
func chunkerConfig(cmd *cli.Command) (ark.ChunkerConfig, error) {
	var cfg ark.ChunkerConfig
	for _, f := range []struct {
		name string
		dst  *int64
	}{{"chunk-min", &cfg.Min}, {"chunk-avg", &cfg.Avg}, {"chunk-max", &cfg.Max}} {
		n, err := out.ParseBytes(cmd.String(f.name))
		if err != nil {
			return cfg, exitcode.Usagef("--%s: %v", f.name, err)
		}
		*f.dst = n
	}
	if cfg.Min > cfg.Avg || cfg.Avg > cfg.Max {
		return cfg, exitcode.Usagef("chunk sizes must satisfy min <= avg <= max, got %s, %s, %s",
			out.Bytes(cfg.Min), out.Bytes(cfg.Avg), out.Bytes(cfg.Max))
	}
	if cfg.Avg <= 0 || cfg.Avg&(cfg.Avg-1) != 0 {
		return cfg, exitcode.Usagef("--chunk-avg must be a power of two, got %s", out.Bytes(cfg.Avg))
	}
	if cfg.Max > ark.MaxChunkerMax {
		return cfg, exitcode.Usagef("--chunk-max can be at most %s, got %s",
			out.Bytes(ark.MaxChunkerMax), out.Bytes(cfg.Max))
	}
	return cfg, nil
}

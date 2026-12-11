package main

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	ark "github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkdocker"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

// typeValue is the --type filter. Only the three source types of the ark
// binary can be named; a snapshot of an embedder's own type is listed without
// the flag. A bad value is refused before the repository is opened.
func typeValue(cmd *cli.Command) (ark.SourceType, error) {
	switch t := ark.SourceType(cmd.String("type")); t {
	case "", ark.SourceTypeFile, arkdocker.SourceTypeDockerVolume, ark.SourceTypeStream:
		return t, nil
	default:
		return "", exitcode.Usagef("--type %q: want %s, %s or %s",
			t, ark.SourceTypeFile, arkdocker.SourceTypeDockerVolume, ark.SourceTypeStream)
	}
}

func snapshotsCommand() *cli.Command {
	return &cli.Command{
		Name:  "snapshots",
		Usage: "list snapshots",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "source", Aliases: []string{"s"}, Usage: "source `NAME` (path or volume)"},
			&cli.StringFlag{Name: "type", Usage: "source `TYPE`, file, docker-volume or stream"},
			&cli.StringSliceFlag{
				Name:    "tag",
				Aliases: []string{"t"},
				Usage:   "must carry `TAG`, repeatable, all must match",
			},
			&cli.StringFlag{Name: "host", Usage: "host `NAME`"},
			labelFlag("must carry the label `KEY=VALUE`, repeatable, all must match"),
			&cli.IntFlag{Name: "last", Usage: "newest `N` per series (type, source, host)"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			labels, err := labelValue(cmd, true)
			if err != nil {
				return err
			}
			typ, err := typeValue(cmd)
			if err != nil {
				return err
			}
			last := cmd.Int("last")
			if last < 0 {
				return exitcode.Usagef("--last %d: want 0 (no limit) or more", last)
			}
			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()

			filter := ark.SnapshotFilter{
				Source: cmd.String("source"),
				Type:   typ,
				Tags:   cmd.StringSlice("tag"),
				Host:   cmd.String("host"),
				Labels: labels,
			}
			// A profile narrows the list to its snapshots, on every host; one with only
			// repository settings names none and lists them all.
			if lp := profileFrom(ctx); lp != nil && cmd.String("source") == "" && profileNamesSnapshots(lp) {
				if _, err := profileScope(cmd, lp, &filter); err != nil {
					return err
				}
			}
			snaps, err := repo.Snapshots(ctx, filter)
			if err != nil {
				return fmt.Errorf("snapshots: %w", err)
			}
			if last > 0 {
				snaps = lastPerSeries(snaps, last)
			}

			p := printer(cmd)
			if p.Mode().JSON {
				return p.JSON(out.Snapshots(snaps))
			}
			rows := make([][]string, 0, len(snaps))
			for _, s := range snaps {
				rows = append(rows, []string{
					out.ShortID(s.ID), out.TimeLong(s.CreatedAt), s.SourceName, string(s.SourceType), s.Host,
					out.Bytes(s.Stats.TotalSize), strings.Join(s.Tags, ","),
				})
			}
			p.Table([]string{"ID", "TIME", "SOURCE", "TYPE", "HOST", "SIZE", "TAGS"}, rows)
			return nil
		},
	}
}

// lastPerSeries keeps the newest n snapshots of every series: source type,
// source name and host, the key the library's parent selection and forget
// policy use. snaps arrive newest first and keep that order.
func lastPerSeries(snaps []*ark.Snapshot, n int) []*ark.Snapshot {
	type series struct {
		typ        ark.SourceType
		name, host string
	}
	seen := make(map[series]int)
	kept := snaps[:0]
	for _, s := range snaps {
		key := series{s.SourceType, s.SourceName, s.Host}
		if seen[key] < n {
			seen[key]++
			kept = append(kept, s)
		}
	}
	return kept
}

func lsCommand() *cli.Command {
	return &cli.Command{
		Name:      "ls",
		Usage:     "list files inside a snapshot",
		ArgsUsage: "<id> [path]",
		UsageText: `ark ls [options] <id> [path]

   Lists entries of snapshot <id>, optionally below [path]. Streams, works on any size.`,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "long", Aliases: []string{"l"}, Usage: "mode, uid, gid, size, mtime per entry"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.NArg() < 1 || cmd.NArg() > 2 {
				return exitcode.Usagef("usage: ark ls [options] <id> [path]")
			}
			id := ark.SnapshotID(cmd.Args().Get(0))
			prefix := strings.Trim(cmd.Args().Get(1), "/")
			if prefix != "" {
				prefix += "/"
			}

			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()

			p := printer(cmd)
			long := cmd.Bool("long")
			err = repo.Walk(ctx, id, func(f ark.FileInfo) error {
				if isRootEntry(f) {
					return nil
				}
				if prefix != "" && !strings.HasPrefix(f.Path, prefix) {
					return nil
				}
				if p.Mode().JSON {
					return p.JSONLine(newEntryJSON(f))
				}
				if long {
					name := p.Name(f.Path)
					p.Linef("%s %5d %5d %10d %s %s", modeString(f), f.UID, f.GID, f.Size, out.TimeLong(f.ModTime), name)
				} else {
					p.Linef("%s", p.Name(f.Path))
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("ls %s: %w", id, err)
			}
			return nil
		},
	}
}

// entryJSON is one line of ark ls --json, frozen for 1.x.
type entryJSON struct {
	Path        string    `json:"path"`
	PathRaw     string    `json:"path_raw,omitempty"`
	Type        string    `json:"type"`
	Size        int64     `json:"size"`
	Mode        string    `json:"mode"`
	UID         int       `json:"uid"`
	GID         int       `json:"gid"`
	Mtime       time.Time `json:"mtime"`
	LinkDest    string    `json:"link_dest"`
	LinkDestRaw string    `json:"link_dest_raw,omitempty"`
}

// isRootEntry reports whether f is the entry of the snapshot's root directory
// itself, which Repository.Walk yields first. A listing leaves it out: it is
// the directory the entries are in, and ark debug node shows it.
func isRootEntry(f ark.FileInfo) bool { return path.Clean(f.Path) == "." }

// octalMode renders the stored mode bits as ark debug node does, "0775".
func octalMode(m os.FileMode) string { return fmt.Sprintf("0%03o", ark.UnixMode(m)) }

// modeString renders f as ls -l does: a type character, then the permission
// bits, with s or S, s or S and t or T in the place of the execute bits of
// setuid, setgid and sticky.
func modeString(f ark.FileInfo) string {
	t := byte('-')
	switch f.Type {
	case ark.FileTypeDirectory:
		t = 'd'
	case ark.FileTypeSymlink:
		t = 'l'
	case ark.FileTypeFifo:
		t = 'p'
	case ark.FileTypeCharDevice:
		t = 'c'
	case ark.FileTypeBlockDevice:
		t = 'b'
	case ark.FileTypeUnsupported:
		t = '?'
	case ark.FileTypeRegular, ark.FileTypeHardlink:
	}
	b := []byte("----------")
	b[0] = t
	m := ark.UnixMode(f.Mode)
	for i, c := range "rwxrwxrwx" {
		if m&(1<<(8-i)) != 0 {
			b[1+i] = byte(c)
		}
	}
	special := []struct {
		bit        uint32
		at         int
		set, unset byte
	}{{0o4000, 3, 's', 'S'}, {0o2000, 6, 's', 'S'}, {0o1000, 9, 't', 'T'}}
	for _, sp := range special {
		if m&sp.bit == 0 {
			continue
		}
		b[sp.at] = sp.unset
		if m&(1<<(9-sp.at)) != 0 {
			b[sp.at] = sp.set
		}
	}
	return string(b)
}

func newEntryJSON(f ark.FileInfo) entryJSON {
	return entryJSON{
		Path: f.Path, PathRaw: out.RawName(f.Path), Type: string(f.Type), Size: f.Size,
		Mode: octalMode(f.Mode), UID: f.UID, GID: f.GID, Mtime: f.ModTime,
		LinkDest: f.LinkDest, LinkDestRaw: out.RawName(f.LinkDest),
	}
}

func inspectCommand() *cli.Command {
	return &cli.Command{
		Name:      "inspect",
		Usage:     "show one snapshot in detail",
		ArgsUsage: "<id>",
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 1 {
				return exitcode.Usagef("usage: ark inspect <id>")
			}
			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()

			s, err := repo.Snapshot(ctx, ark.SnapshotID(cmd.Args().First()))
			if err != nil {
				return fmt.Errorf("inspect %s: %w", cmd.Args().First(), err)
			}

			p := printer(cmd)
			if p.Mode().JSON {
				return p.JSON(out.NewSnapshot(s))
			}
			st := s.Stats
			files := out.Count(st.FileCount)
			var notes []string
			if st.Skipped > 0 {
				notes = append(notes, out.Count(st.Skipped)+" skipped")
			}
			if st.Warnings > 0 {
				notes = append(notes, out.Warnings(st.Warnings))
			}
			if len(notes) > 0 {
				files += " (" + strings.Join(notes, ", ") + ")"
			}
			reused := max(st.TotalSize-st.NewChunksRawSize, 0)
			rows := [][]string{
				{"ID:", string(s.ID)},
				{"Source:", fmt.Sprintf("%s (%s)", s.SourceName, s.SourceType)},
				{"Host:", s.Host},
				{"Time:", out.TimeLong(s.CreatedAt)},
				{"Parent:", orDash(string(s.ParentID))},
				{"Tags:", orDash(strings.Join(s.Tags, ", "))},
				{"Files:", files},
				{
					"Size:",
					fmt.Sprintf(
						"%s, stored %s new, %s reused",
						out.Bytes(st.TotalSize),
						out.Bytes(st.StoredSize),
						out.Bytes(reused),
					),
				},
				{
					"Ratio:",
					fmt.Sprintf(
						"dedup %s, compression %s",
						out.Ratio(st.DeduplicationRatio),
						out.Ratio(st.CompressionRatio),
					),
				},
				{"Duration:", out.Duration(st.Duration)},
			}
			if s.Comment != "" {
				rows = append(rows, []string{"Comment:", s.Comment})
			}
			if s.Writer != "" {
				rows = append(rows, []string{"Writer:", s.Writer})
			}
			for _, e := range s.Excludes {
				rows = append(rows, []string{"Excludes:", e})
			}
			p.Table(nil, rows)
			return nil
		},
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

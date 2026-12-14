package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	dockerclient "github.com/moby/moby/client"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkdocker"
	"github.com/alexjoedt/ark/arklocal"
)

// jsonPage is the reference of every key the CLI prints under --json.
var jsonPage = filepath.Join("..", "..", "docs", "cli", "json.md")

const jsonTableHeader = "| Key | Type | Meaning |"

var jsonPageLink = regexp.MustCompile(`\[([^\]]+)\]\(#[^)]+\)`)

// pageKey is a key path of a section, with the shapes it links to expanded.
// origin names the table row the key comes from, so a key of a shared object
// counts as printed when any command printed it.
type pageKey struct {
	optional bool
	isMap    bool
	origin   string
}

type pageRow struct{ key, typ string }

// readJSONPage returns the key table of every ### section of the page, and
// the sections whose text says the command prints one document per line.
func readJSONPage(t *testing.T) (map[string][]pageRow, map[string]bool) {
	t.Helper()
	f, err := os.Open(jsonPage)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sections := map[string][]pageRow{}
	perLine := map[string]bool{}
	var heading string
	inTable := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "## "):
			heading, inTable = "", false
		case strings.HasPrefix(line, "### "):
			heading, inTable = strings.ReplaceAll(strings.TrimPrefix(line, "### "), "`", ""), false
		case line == jsonTableHeader:
			if heading == "" {
				t.Fatalf("a key table outside a ### section: the test would not check it")
			}
			if _, dup := sections[heading]; dup {
				t.Fatalf("%s: a second key table, the test reads one per section", heading)
			}
			inTable = true
			sections[heading] = []pageRow{}
		case inTable && strings.HasPrefix(line, "|---"):
		case inTable && strings.HasPrefix(line, "|"):
			cells := strings.Split(strings.Trim(line, "|"), "|")
			if len(cells) != 3 {
				t.Fatalf("%s: row %q has %d cells, want 3", heading, line, len(cells))
			}
			key := strings.Trim(strings.TrimSpace(cells[0]), "`")
			sections[heading] = append(sections[heading], pageRow{key, strings.TrimSpace(cells[1])})
		case heading != "" && strings.Contains(line, " per line"):
			perLine[heading], inTable = true, false
		default:
			inTable = false
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return sections, perLine
}

func joinKey(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

// expandSection returns the key paths of heading, with every row whose type
// links to another section replaced by that section's keys below the row's
// key, and below key[] when the type is an array of it. A linked key keeps
// its own optional mark: it is checked whenever the object holding it is
// printed. visiting holds the sections being expanded, to catch a cycle.
func expandSection(
	t *testing.T,
	sections map[string][]pageRow,
	heading string,
	refs map[string]bool,
	visiting map[string]bool,
) map[string]pageKey {
	t.Helper()
	rows, ok := sections[heading]
	if !ok {
		t.Fatalf("%s: no section with a key table", heading)
	}
	if visiting[heading] {
		t.Fatalf("%s: the sections link to each other in a cycle", heading)
	}
	visiting[heading] = true
	defer delete(visiting, heading)
	keys := map[string]pageKey{}
	for _, r := range rows {
		optional := strings.HasSuffix(r.typ, ", optional")
		if r.key != "." {
			keys[r.key] = pageKey{optional, strings.HasPrefix(r.typ, "map"), heading + ": " + r.key}
		}
		m := jsonPageLink.FindStringSubmatch(r.typ)
		if m == nil {
			continue
		}
		refs[m[1]] = true
		prefix := r.key
		if prefix == "." {
			prefix = ""
		}
		if strings.HasPrefix(r.typ, "array of") {
			prefix += "[]"
		}
		for k, v := range expandSection(t, sections, m[1], refs, visiting) {
			keys[joinKey(prefix, k)] = v
		}
	}
	return keys
}

func parentKey(path string) (parent, name string) {
	if parent, name, ok := strings.CutLast(path, "."); ok {
		return parent, name
	}
	return "", path
}

// TestJSONReferenceMatchesOutput runs every command the JSON page lists and
// compares the keys each prints with the page: a printed key the page does
// not list fails, a key the page lists that no run printed fails, and a key
// not marked optional fails when an object it belongs to lacks it.
func TestJSONReferenceMatchesOutput(t *testing.T) {
	sections, perLine := readJSONPage(t)
	refs := map[string]bool{}
	expanded := map[string]map[string]pageKey{}
	for h := range sections {
		expanded[h] = expandSection(t, sections, h, refs, map[string]bool{})
	}
	printed := map[string]bool{} // origins
	ran := map[string]bool{}
	// Keys the runs below cannot print here, with the reason.
	unprovoked := map[string]string{}
	// Sections the runs below cannot reach here, with the reason.
	notRun := map[string]string{}

	check := func(heading string, doc any) {
		t.Helper()
		keys, ok := expanded[heading]
		if !ok {
			t.Fatalf("the page has no key table under %q", heading)
		}
		ran[heading] = true
		var walk func(v any, path string)
		walk = func(v any, path string) {
			switch v := v.(type) {
			case map[string]any:
				for k, pk := range keys {
					if parent, name := parentKey(k); parent == path && !pk.optional {
						if _, ok := v[name]; !ok {
							t.Errorf(
								"%s: printed %q without %q, which the page does not mark optional",
								heading,
								path,
								k,
							)
						}
					}
				}
				for name, child := range v {
					k := joinKey(path, name)
					pk, ok := keys[k]
					if !ok {
						t.Errorf("%s: printed key %q, which the page does not list", heading, k)
						continue
					}
					printed[pk.origin] = true
					if !pk.isMap {
						walk(child, k)
					}
				}
			case []any:
				for _, e := range v {
					walk(e, path+"[]")
				}
			}
		}
		walk(doc, "")
	}

	// run runs ark --json with args, wants code, and wants one document per
	// heading, each checked against the section of the same index. A single
	// heading the page prints one per line takes one or more documents.
	run := func(headings []string, code int, args ...string) string {
		t.Helper()
		var got int
		var stdout string
		capture(t, &os.Stderr, func() { got, stdout = runCapture(t, append([]string{"--json"}, args...)...) })
		if got != code {
			t.Fatalf("ark %s: exit %d, want %d: %s", strings.Join(args, " "), got, code, stdout)
		}
		dec := json.NewDecoder(strings.NewReader(stdout))
		n := 0
		for ; ; n++ {
			var doc any
			if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("ark %s: %v in %q", strings.Join(args, " "), err, stdout)
			}
			check(headings[min(n, len(headings)-1)], doc)
		}
		if len(headings) == 1 && perLine[headings[0]] {
			if n == 0 {
				t.Fatalf("ark %s: no document, want one or more", strings.Join(args, " "))
			}
		} else if n != len(headings) {
			t.Fatalf("ark %s: %d documents, want %d", strings.Join(args, " "), n, len(headings))
		}
		return stdout
	}
	one := func(heading string, code int, args ...string) string {
		t.Helper()
		return run([]string{heading}, code, args...)
	}
	id := func(stdout string) string {
		t.Helper()
		var s struct{ ID string }
		if err := json.Unmarshal([]byte(stdout), &s); err != nil || s.ID == "" {
			t.Fatalf("no snapshot id in %q", stdout)
		}
		return s.ID
	}

	t.Setenv("ARK_REPOSITORY", "")
	repo := filepath.Join(t.TempDir(), "repo")
	one("ark init", 0, "-r", repo, "init")

	src := t.TempDir()
	for name, body := range map[string]string{"a.txt": "hello", "sub/b.txt": "world"} {
		path := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		// an mtime close to the backup is read again, an older one is taken
		// from the parent as unchanged
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS == "linux" {
		odd := "odd\xff"
		if err := os.WriteFile(filepath.Join(src, odd), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(odd, filepath.Join(src, "link")); err != nil {
			t.Fatal(err)
		}
	} else {
		reason := "only Linux stores a name that is not valid UTF-8"
		unprovoked["Entry: path_raw"] = reason
		unprovoked["Entry: link_dest_raw"] = reason
		unprovoked["ark find: path_raw"] = reason
	}
	first := id(one("ark backup", 0, "-r", repo, "backup", src))

	// a new file beside unchanged ones counts them as unchanged; one that
	// cannot be read is left out with a warning, exit 7
	if err := os.WriteFile(filepath.Join(src, "new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	backupCode := 0
	if os.Geteuid() != 0 {
		locked := filepath.Join(src, "locked.txt")
		if err := os.WriteFile(locked, []byte("x"), 0o000); err != nil {
			t.Fatal(err)
		}
		backupCode = 7
	} else {
		unprovoked["Snapshot: stats.warnings"] = "root reads every file, so nothing is left out"
	}
	second := id(one("ark backup", backupCode, "-r", repo, "backup", src))
	one("ark backup", backupCode, "-r", repo, "backup", "--dry-run", src)

	one("ark snapshots", 0, "-r", repo, "snapshots")
	one("ark inspect", 0, "-r", repo, "inspect", second)
	one("ark ls", 0, "-r", repo, "ls", first)
	one("ark find", 0, "-r", repo, "find", "b.txt", "odd*")
	one("ark restore --dry-run", 0, "-r", repo, "restore", "--dry-run", first, t.TempDir())
	one("ark restore", 0, "-r", repo, "restore", first, filepath.Join(t.TempDir(), "out"))
	one("ark info", 0, "-r", repo, "info")
	one("ark info", 0, "-r", repo, "info", "--exact")
	one("ark verify", 0, "-r", repo, "verify", second)
	one("ark check", 0, "-r", repo, "check")
	one("ark repair index", 0, "-r", repo, "repair", "index")
	one("Error object", 4, "-r", repo, "verify", "nonexistent")

	archive := filepath.Join(t.TempDir(), "snap.tar")
	one("ark export", 0, "-r", repo, "export", first, archive)
	other := initRepo(t)
	one("ark import", 0, "-r", other, "import", archive)
	one("ark key passwd", 0, "-r", other, "key", "passwd", "--new-insecure-no-password")

	b, err := arklocal.New(repo)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ark.Open(context.Background(), b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close repository: %v", err)
		}
	})
	rd, err := r.OpenReader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	closeReader := func() {
		if err := rd.Close(); err != nil {
			t.Errorf("close reader: %v", err)
		}
	}
	t.Cleanup(closeReader)
	one("ark unlock", 0, "-r", repo, "unlock")
	closeReader()

	one("ark version", 0, "version")

	dir := profileDirFor(t)
	writeProfile(t, dir, "files", "repo: "+repo+"\nbackup:\n  path: "+src+"\n")
	writeProfile(t, dir, "db", "repo: "+repo+"\nbackup:\n  volume: pgdata\n")
	writeProfile(t, dir, "broken", "repo: [\n")
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	one("ark profile list", 0, "profile", "list")
	one("ark profile show", 0, "profile", "show", "files")
	one("ark profile backup", backupCode, "profile", "backup", "files")

	dockerRuns(t, one, id, repo, notRun)

	one("ark forget", 0, "-r", repo, "forget", "--keep-last", "3", "--dry-run")
	one("ark forget", 0, "-r", repo, "forget", "--keep-last", "3", "--yes")
	run([]string{"ark forget", "ark prune"}, 0, "-r", repo, "forget", "--keep-last", "1", "--prune", "--yes")
	one("ark prune", 0, "-r", repo, "prune", "--dry-run")
	one("ark prune", 0, "-r", repo, "prune", "--yes")

	for h, why := range notRun {
		t.Logf("not run: %s: %s", h, why)
	}
	for _, h := range slices.Sorted(maps.Keys(sections)) {
		if !ran[h] && !refs[h] && notRun[h] == "" {
			t.Errorf("no run checks the section %q of the page", h)
		}
		if !ran[h] {
			continue
		}
		for _, pk := range expanded[h] {
			if printed[pk.origin] {
				if why, ok := unprovoked[pk.origin]; ok {
					t.Errorf("%s is listed as not printed (%s), but a run printed it", pk.origin, why)
				}
				continue
			}
			if _, ok := unprovoked[pk.origin]; !ok {
				t.Errorf("the page lists %s, which no run printed", pk.origin)
				unprovoked[pk.origin] = "reported"
			}
		}
	}
}

// dockerRuns backs up, lists and restores a volume when a daemon answers,
// and names the docker sections in notRun otherwise.
func dockerRuns(
	t *testing.T,
	one func(string, int, ...string) string,
	id func(string) string,
	repo string,
	notRun map[string]string,
) {
	t.Helper()
	skip := func(why string) {
		for _, h := range []string{
			"ark docker volumes", "ark docker backup", "ark docker restore", "ark docker restore --dry-run",
		} {
			notRun[h] = why
		}
	}
	c, err := arkdocker.NewClient("")
	if err != nil {
		skip(fmt.Sprintf("no docker client: %v", err))
		return
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		skip(fmt.Sprintf("no docker daemon: %v", err))
		return
	}
	moby, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		skip(fmt.Sprintf("no docker client: %v", err))
		return
	}
	defer moby.Close()
	vol := fmt.Sprintf("ark-json-test-%d", time.Now().UnixNano())
	if _, err := moby.VolumeCreate(context.Background(), dockerclient.VolumeCreateOptions{Name: vol}); err != nil {
		t.Fatalf("create volume: %v", err)
	}
	for _, v := range []string{vol, vol + "-copy"} {
		defer func() {
			opts := dockerclient.VolumeRemoveOptions{Force: true}
			if _, err := moby.VolumeRemove(context.Background(), v, opts); err != nil {
				t.Errorf("remove volume %s: %v", v, err)
			}
		}()
	}

	snap := id(one("ark docker backup", 0, "-r", repo, "docker", "backup", vol))
	one("ark docker volumes", 0, "-r", repo, "docker", "volumes")
	one("ark docker volumes", 0, "docker", "volumes")
	one("ark docker restore --dry-run", 0, "-r", repo, "docker", "restore", "--dry-run", snap, vol+"-copy")
	one("ark docker restore", 0, "-r", repo, "docker", "restore", "--yes", snap, vol+"-copy")
}

package ark_test

import (
	"io/fs"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	docHeading   = regexp.MustCompile(`^#{1,6}[ \t]+(.*?)(?:[ \t]+#+)?[ \t]*$`)
	docLink      = regexp.MustCompile(`\]\(([^()\s]*)\)`)
	docCodeSpan  = regexp.MustCompile("(`+)(.*?)`+")
	docLinkText  = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	slugSpecial  = regexp.MustCompile("[\\s~`!@#$%^&*()\\-_+=\\[\\]{}|\\\\;:\"'“”‘’<>,.?/]+")
	slugEdgeDash = regexp.MustCompile(`^-+|-+$`)
)

// TestDocsAnchorsExist checks that every #anchor a page of docs/ links to,
// in the page itself or in another page of docs/, is the id VitePress gives
// one of that page's headings. VitePress checks page links, not anchors.
func TestDocsAnchorsExist(t *testing.T) {
	pages := map[string]string{}
	err := fs.WalkDir(os.DirFS("docs"), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || (p != "." && strings.HasPrefix(d.Name(), "."))) {
			return fs.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(p, ".md") {
			data, err := os.ReadFile("docs/" + p)
			if err != nil {
				return err
			}
			pages[p] = string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]map[string]bool{}
	for p, doc := range pages {
		ids[p] = headingIDs(doc)
	}
	for p, doc := range pages {
		for line, text := range proseLines(doc) {
			text = docCodeSpan.ReplaceAllString(text, "")
			for _, m := range docLink.FindAllStringSubmatch(text, -1) {
				target, anchor, ok := strings.Cut(m[1], "#")
				if !ok || strings.Contains(target, "://") {
					continue
				}
				page := p
				if target != "" {
					page = path.Join(path.Dir(p), target)
				}
				known, found := ids[page]
				if !found {
					t.Errorf("docs/%s:%d: %s links to %s, which is not a page of docs/", p, line, m[1], page)
					continue
				}
				if !known[anchor] {
					t.Errorf("docs/%s:%d: link %s: no heading of docs/%s has the id %q", p, line, m[1], page, anchor)
				}
			}
		}
	}
}

func TestDocSlug(t *testing.T) {
	for in, want := range map[string]string{
		"debug node":                         "debug-node",
		"`--json` output":                    "json-output",
		"What a reader refuses":              "what-a-reader-refuses",
		"0004: Use JSON":                     "_0004-use-json",
		"Exit codes (and `ark check`)":       "exit-codes-and-ark-check",
		"[Snapshot](#snapshot) keys":         "snapshot-keys",
		"Durations, time and no match":       "durations-time-and-no-match",
		"DOCKER_CERT_PATH and ARK_PASSWORD?": "docker-cert-path-and-ark-password",
	} {
		if got := docSlug(in); got != want {
			t.Errorf("docSlug(%q) = %q, want %q", in, got, want)
		}
	}
	ids := headingIDs("# A\n\n## Details\n\n```\n## Not\n```\n\n## Details\n## Details\n")
	for _, id := range []string{"a", "details", "details-1", "details-2"} {
		if !ids[id] {
			t.Errorf("headingIDs lacks %q: %v", id, ids)
		}
	}
	if ids["not"] {
		t.Error("headingIDs reads a heading inside a fence")
	}
}

// headingIDs returns the ids VitePress (markdown-it-anchor with the
// @mdit-vue slugify) gives the ATX headings of a page outside fences: a
// repeated slug gets -1, -2 and so on.
func headingIDs(doc string) map[string]bool {
	ids := map[string]bool{}
	for _, text := range proseLines(doc) {
		m := docHeading.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		slug := docSlug(m[1])
		id := slug
		for i := 1; ids[id]; i++ {
			id = slug + "-" + strconv.Itoa(i)
		}
		ids[id] = true
	}
	return ids
}

// docSlug is the slugify of @mdit-vue/shared over the text of a heading: link
// targets and code span backticks dropped, every run of ASCII punctuation or
// space one dash, no dash at either end, a leading digit prefixed with _.
func docSlug(heading string) string {
	s := docLinkText.ReplaceAllString(heading, "$1")
	s = docCodeSpan.ReplaceAllString(s, "$2")
	s = slugSpecial.ReplaceAllString(s, "-")
	s = slugEdgeDash.ReplaceAllString(s, "")
	if s != "" && s[0] >= '0' && s[0] <= '9' {
		s = "_" + s
	}
	return strings.ToLower(s)
}

// proseLines yields the lines of a page outside its frontmatter and fences,
// keyed by their 1-based line number.
func proseLines(doc string) func(func(int, string) bool) {
	return func(yield func(int, string) bool) {
		var fenceChar byte
		fenceLen := 0
		lines := strings.Split(doc, "\n")
		start := 0
		if len(lines) > 0 && lines[0] == "---" {
			for i := 1; i < len(lines); i++ {
				if lines[i] == "---" {
					start = i + 1
					break
				}
			}
		}
		for i := start; i < len(lines); i++ {
			trimmed := strings.TrimSpace(lines[i])
			if fenceLen > 0 {
				if n := charRun(trimmed, fenceChar); n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
					fenceLen = 0
				}
				continue
			}
			if trimmed != "" && (trimmed[0] == '`' || trimmed[0] == '~') {
				if n := charRun(trimmed, trimmed[0]); n >= 3 {
					fenceChar, fenceLen = trimmed[0], n
					continue
				}
			}
			if !yield(i+1, lines[i]) {
				return
			}
		}
	}
}

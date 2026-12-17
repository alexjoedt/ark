package arkrest

import (
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

func TestParseLocation(t *testing.T) {
	t.Parallel()
	accepted := map[string]string{
		"rest:https://host":                "https://host",
		"rest:https://host/":               "https://host",
		"rest:https://host:8000":           "https://host:8000",
		"rest:https://host/a":              "https://host/a",
		"rest:https://host/a/b/":           "https://host/a/b",
		"rest:http://127.0.0.1:8000/repo":  "http://127.0.0.1:8000/repo",
		"rest:https://[::1]:8000/x":        "https://[::1]:8000/x",
		"rest:https://host/a%20b":          "https://host/a%20b",
		"rest:https://host/.hidden/..dots": "https://host/.hidden/..dots",
	}
	for in, want := range accepted {
		cfg, err := parseLocation(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
		} else if cfg.BaseURL != want || cfg.Token != "" {
			t.Errorf("%s: got %+v, want BaseURL %s", in, cfg, want)
		}
		if err := CheckLocation(in); err != nil {
			t.Errorf("%s: CheckLocation: %v", in, err)
		}
	}

	refused := []string{
		"",
		"rest:",
		"rest:host",
		"rest://host",
		"rest:ftp://host",
		"https://host",
		"rest:https:/host",
		"rest:https://",
		"rest:https:///a",
		"rest:https://:8000",
		"rest:https://host:port",
		"rest:https://user@host",
		"rest:https://user:secret@host/a",
		"rest:https://host?x=1",
		"rest:https://host/a?",
		"rest:https://host#secret",
		"rest:https://host//",
		"rest:https://host//a",
		"rest:https://host/a//b",
		"rest:https://host/a//",
		"rest:https://host/.",
		"rest:https://host/..",
		"rest:https://host/a/../b",
		"rest:https://host/a/./b",
		"rest:https://host/%2e%2e",
		"rest:https://host/a/%2E",
		"rest:https://host/%zz",
	}
	for _, in := range refused {
		_, err := parseLocation(in)
		if err == nil {
			t.Errorf("%q: accepted", in)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: error echoes the location: %v", in, err)
		}
		if CheckLocation(in) == nil {
			t.Errorf("%q: CheckLocation accepted", in)
		}
	}
}

func TestDoesNotImportArkuri(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), e.Name(), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if strings.Contains(imp.Path.Value, "/arkuri") {
				t.Errorf("%s imports %s", e.Name(), imp.Path.Value)
			}
		}
	}
}

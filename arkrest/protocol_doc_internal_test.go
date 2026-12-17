package arkrest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
)

const protocolPage = "../docs/rest-protocol.md"

// pageRows returns the cells of the table rows of one section of the page.
func pageRows(t *testing.T, heading string) [][]string {
	t.Helper()
	data, err := os.ReadFile(protocolPage)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(data), "\n"+heading+"\n")
	if !ok {
		t.Fatalf("%s has no heading %q", protocolPage, heading)
	}
	var rows [][]string
	for line := range strings.Lines(rest) {
		if strings.HasPrefix(line, "## ") {
			break
		}
		if !strings.HasPrefix(line, "| ") || strings.HasPrefix(line, "|---") {
			continue
		}
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		for i := range cells {
			cells[i] = strings.Trim(strings.TrimSpace(cells[i]), "`")
		}
		rows = append(rows, cells)
	}
	if len(rows) < 2 {
		t.Fatalf("%s: no table under %q", protocolPage, heading)
	}
	return rows[1:] // the header row
}

// serveOnce sends one request to a handler over a fresh local backend that
// holds the object snapshots/x, and returns the answer.
func serveOnce(t *testing.T, b ark.Backend, method, path, rng string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader("body"))
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	rec := httptest.NewRecorder()
	Handler(b).ServeHTTP(rec, req)
	return rec
}

func localWithObject(t *testing.T) ark.Backend {
	t.Helper()
	b, err := arklocal.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := ark.Handle{Type: ark.SnapshotFile, Name: "x"}
	if err := b.Put(t.Context(), h, strings.NewReader("content")); err != nil {
		t.Fatal(err)
	}
	return b
}

// TestProtocolPageRoutesAreTheHandlersRoutes sends every row of the route
// table to the handler and wants the documented success status, and wants
// a 405 for the methods the page leaves out of a path.
func TestProtocolPageRoutesAreTheHandlersRoutes(t *testing.T) {
	documented := map[string][]string{}
	for _, row := range pageRows(t, "## Routes") {
		method, rng := strings.CutSuffix(row[0], " with `Range")
		method = strings.TrimSpace(strings.Trim(method, "`"))
		want, err := strconv.Atoi(row[2])
		if err != nil {
			t.Fatalf("status %q of %s %s: %v", row[2], row[0], row[1], err)
		}
		path := strings.NewReplacer("{type}", "snapshots", "{name}", "x").Replace(row[1])
		header := ""
		if rng {
			header = "bytes=0-3"
		}
		if got := serveOnce(t, localWithObject(t), method, path, header); got.Code != want {
			t.Errorf("%s %s: status %d, the page says %d", row[0], path, got.Code, want)
		}
		if !rng {
			documented[row[1]] = append(documented[row[1]], method)
		}
	}

	for path, methods := range documented {
		concrete := strings.NewReplacer("{type}", "snapshots", "{name}", "x").Replace(path)
		for _, method := range []string{"GET", "HEAD", "PUT", "DELETE", "POST", "PATCH"} {
			if method == "HEAD" && strings.Contains(path, "{name}") || slices.Contains(methods, method) {
				continue
			}
			rec := serveOnce(t, localWithObject(t), method, concrete, "")
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get(headerError) != "bad_method" {
				t.Errorf("%s %s is not on the page: status %d, code %q, want 405 bad_method",
					method, path, rec.Code, rec.Header().Get(headerError))
			}
		}
	}
}

type failing struct {
	ark.Backend
	err error
}

func (f failing) Stat(context.Context, ark.Handle) (ark.BlobInfo, error) {
	return ark.BlobInfo{}, f.err
}

// TestProtocolPageErrorsAreTheHandlersErrors makes the handler answer with
// each code of the error table and wants its documented status, and finds
// every code that handler.go declares on the page.
func TestProtocolPageErrorsAreTheHandlersErrors(t *testing.T) {
	probes := map[string]func(t *testing.T) *httptest.ResponseRecorder{
		"bad_request": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, localWithObject(t), "GET", "/v1/objects/snapshots/x", "bytes=3-")
		},
		"invalid_name": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, localWithObject(t), "GET", "/v1/objects/snapshots/.x", "")
		},
		"unknown_type": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, localWithObject(t), "GET", "/v1/objects/nothing/x", "")
		},
		"not_found": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, localWithObject(t), "GET", "/v1/objects/snapshots/gone", "")
		},
		"unknown_route": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, localWithObject(t), "GET", "/v1/nothing", "")
		},
		"bad_method": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, localWithObject(t), "POST", "/v1/empty", "")
		},
		"short_object": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, localWithObject(t), "GET", "/v1/objects/snapshots/x", "bytes=5-9")
		},
		"unsupported": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, struct{ ark.Backend }{localWithObject(t)}, "GET", "/v1/empty", "")
		},
		"permanent": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, failing{localWithObject(t), syscall.EIO}, "HEAD", "/v1/objects/snapshots/x", "")
		},
		"internal": func(t *testing.T) *httptest.ResponseRecorder {
			return serveOnce(t, failing{localWithObject(t), errors.New("any")}, "HEAD", "/v1/objects/snapshots/x", "")
		},
	}

	page := map[string]bool{}
	for _, row := range pageRows(t, "## Errors") {
		status, code := row[0], row[1]
		page[code] = true
		if strings.HasPrefix(row[2], "Reserved") {
			continue
		}
		probe, ok := probes[code]
		if !ok {
			t.Errorf("the page lists the code %q, which no probe of this test makes the handler send", code)
			continue
		}
		rec := probe(t)
		if got := rec.Header().Get(headerError); got != code || strconv.Itoa(rec.Code) != status {
			t.Errorf("%s: status %d, code %q, the page says %s", code, rec.Code, got, status)
		}
		if rec.Header().Get(headerVersion) != protocol {
			t.Errorf("%s: no %s header", code, headerVersion)
		}
	}

	src, err := os.ReadFile("handler.go")
	if err != nil {
		t.Fatal(err)
	}
	declared := regexp.MustCompile(`(?s)failure\{\s*http\.\w+,\s*"([a-z_]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(declared) < len(probes) {
		t.Fatalf("handler.go declares %d failures, found fewer than the %d probes", len(declared), len(probes))
	}
	for _, m := range declared {
		if !page[m[1]] {
			t.Errorf("handler.go declares the code %q, which the page does not list", m[1])
		}
	}

	data, err := os.ReadFile(protocolPage)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{headerVersion, headerError, headerKey, headerFailed} {
		if !strings.Contains(string(data), "`"+name+"`") {
			t.Errorf("the page does not name the header %s", name)
		}
	}
	if !strings.Contains(string(data), "remembers the last "+strconv.Itoa(maxSyncs)+";") {
		t.Errorf("the page does not say that the handler remembers %d Syncs", maxSyncs)
	}
	if !strings.Contains(string(data), listingEnd[:len(listingEnd)-1]) {
		t.Errorf("the page does not show the end line %s", listingEnd)
	}
}

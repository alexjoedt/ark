package arkuri

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

var errFakeLocation = errors.New("fake: bad location")

// fakeBackend is what the fake scheme opens, with the location it was given.
type fakeBackend struct {
	*arkmem.Backend
	location string
}

// TestMain registers the fake scheme once for the test binary; the registry
// takes a name only once.
func TestMain(m *testing.M) {
	Register("fake", Scheme{
		Check: func(location string) error {
			if !strings.HasPrefix(location, "fake:https://") {
				return errFakeLocation
			}
			return nil
		},
		Open: func(_ context.Context, location string) (ark.Backend, error) {
			return fakeBackend{arkmem.New(), location}, nil
		},
	})
	os.Exit(m.Run())
}

func TestOpenRegisteredScheme(t *testing.T) {
	const loc = "fake:https://host/bucket/prefix"
	if err := Check(loc); err != nil {
		t.Fatalf("Check: %v", err)
	}
	b, err := Open(t.Context(), loc)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	fb, ok := b.(fakeBackend)
	if !ok || fb.location != loc {
		t.Fatalf("Open returned %#v, want the fake backend for %q", b, loc)
	}
	if _, ok := LocalPath(loc); ok {
		t.Error("LocalPath is true for a registered scheme")
	}
}

func TestRegisteredSchemeCheckFails(t *testing.T) {
	for _, loc := range []string{"fake:host/bucket", "fake:http://host/bucket", "fake:"} {
		err := Check(loc)
		if !errors.Is(err, ErrInvalidLocation) || !errors.Is(err, errFakeLocation) {
			t.Errorf("Check(%q) = %v, want ErrInvalidLocation and the scheme's error", loc, err)
		}
		if b, err := Open(t.Context(), loc); !errors.Is(err, ErrInvalidLocation) {
			if b != nil {
				_ = b.Close()
			}
			t.Errorf("Open(%q) = %v, want ErrInvalidLocation", loc, err)
		}
		if _, ok := LocalPath(loc); ok {
			t.Errorf("LocalPath(%q) is true", loc)
		}
	}
}

func TestUnsupportedSchemeNamesRegistered(t *testing.T) {
	err := Check("s3:https://host/bucket")
	if err == nil || !strings.Contains(err.Error(), `unsupported scheme "s3"`) ||
		!strings.Contains(err.Error(), "fake:") || !strings.Contains(err.Error(), "sftp://") {
		t.Errorf("Check = %v, want the unsupported scheme named and the known forms listed", err)
	}
	if _, ok := LocalPath("s3:https://host/bucket"); ok {
		t.Error("LocalPath is true for an unregistered s3 location")
	}
}

func TestRegisterPanics(t *testing.T) {
	check := func(string) error { return nil }
	open := func(context.Context, string) (ark.Backend, error) { return arkmem.New(), nil }
	tests := []struct {
		name   string
		scheme string
		s      Scheme
	}{
		{"empty name", "", Scheme{check, open}},
		{"slash", "./data", Scheme{check, open}},
		{"colon", "a:b", Scheme{check, open}},
		{"leading digit", "3s", Scheme{check, open}},
		{"space", "s 3", Scheme{check, open}},
		{"local", SchemeLocal, Scheme{check, open}},
		{"sftp", SchemeSFTP, Scheme{check, open}},
		{"no check", "nocheck", Scheme{Open: open}},
		{"no open", "noopen", Scheme{Check: check}},
		{"twice", "fake", Scheme{check, open}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("Register(%q) did not panic", tc.scheme)
				}
			}()
			Register(tc.scheme, tc.s)
		})
	}
}

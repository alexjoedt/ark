package arkrest_test

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/arkrest"
)

func TestLeftoversThroughTheClient(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	under, err := arklocal.New(root)
	if err != nil {
		t.Fatal(err)
	}
	b := newClient(t, arkrest.Config{BaseURL: serve(t, arkrest.Handler(under))})
	if empty, err := b.Empty(ctx); err != nil || !empty {
		t.Fatalf("Empty on a fresh directory = %v, %v, want true, nil", empty, err)
	}
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatal(err)
	}
	if empty, err := b.Empty(ctx); err != nil || empty {
		t.Fatalf("Empty after Init = %v, %v, want false, nil", empty, err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}

	temp := filepath.Join(root, "datapacks", "aa", ".ark-tmp-1")
	aside := filepath.Join(root, "keys", ".ark-old-k1")
	for _, p := range []string{temp, aside} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("junk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	res, err := repo.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "keys/.ark-old-k1") ||
		strings.Contains(res.Warnings[0], root) {
		t.Errorf("Check warnings = %q, want one that names keys/.ark-old-k1 and no server path", res.Warnings)
	}
	if _, err := repo.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(temp); !os.IsNotExist(err) {
		t.Errorf("the temporary file after Prune: %v, want gone", err)
	}
	if _, err := os.Lstat(aside); err != nil {
		t.Errorf("the aside file after Prune: %v, want kept", err)
	}
}

func TestBackendWithoutLeftoversWorksAsItIs(t *testing.T) {
	ctx := t.Context()
	b := newClient(t, arkrest.Config{BaseURL: serve(t, arkrest.Handler(arkmem.New()))})
	if err := b.RemoveTemp(ctx); err != nil {
		t.Errorf("RemoveTemp = %v, want nil", err)
	}
	err := b.ListAside(ctx, func(string) error { t.Error("ListAside called fn"); return nil })
	if err != nil {
		t.Errorf("ListAside = %v, want nil", err)
	}
	if _, err := b.Empty(ctx); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Empty = %v, want errors.ErrUnsupported", err)
	}
	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Prune(ctx); err != nil {
		t.Errorf("Prune: %v", err)
	}
	if res, err := repo.Check(ctx); err != nil || len(res.Errors)+len(res.Warnings) != 0 {
		t.Errorf("Check = %+v, %v, want clean", res, err)
	}
}

func TestCutAsideListingIsAnError(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Ark-Rest", "1")
		_, _ = w.Write([]byte(`{"name":"keys/.ark-old-k1","size":0}` + "\n"))
	})
	b := newClient(t, arkrest.Config{BaseURL: serve(t, h)})
	called := false
	err := b.ListAside(t.Context(), func(string) error { called = true; return nil })
	if err == nil || called {
		t.Errorf("ListAside = %v, fn called %v, want an error and no call", err, called)
	}
}

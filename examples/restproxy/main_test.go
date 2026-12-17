package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/arkrest"
)

// fakeConnection reports its connection as lost once lost is closed and fails
// every read from then on. The objects stay, as on the SFTP server.
type fakeConnection struct {
	ark.Backend
	lost chan struct{}
}

func (c *fakeConnection) Lost() <-chan struct{} { return c.lost }
func (c *fakeConnection) Close() error          { return nil }

func (c *fakeConnection) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	select {
	case <-c.lost:
		return nil, errors.New("connection lost")
	default:
		return c.Backend.Get(ctx, h)
	}
}

// TestRepositoryOutlivesALostConnection cuts the connection behind an open
// repository, which then goes on over a new one.
func TestRepositoryOutlivesALostConnection(t *testing.T) {
	storage := arkmem.New()
	opened := make(chan *fakeConnection, 2)
	repo := &repository{open: func(context.Context) (connection, error) {
		c := &fakeConnection{Backend: storage, lost: make(chan struct{})}
		opened <- c
		return c, nil
	}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { repo.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	mux := http.NewServeMux()
	mount(mux, "web1", "web1-token", repo)
	mount(mux, "db1", "db1-token", http.NotFoundHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	b, err := arkrest.New(arkrest.Config{BaseURL: srv.URL + "/web1", Token: "web1-token"})
	if err != nil {
		t.Fatal(err)
	}
	pw := ark.NewPassword("correct horse")
	if err := ark.Init(ctx, b, pw); err != nil {
		t.Fatal(err)
	}
	close((<-opened).lost)
	r, err := openRepository(ctx, srv.URL+"/web1", "web1-token", pw)
	if err != nil {
		t.Fatalf("open after the loss: %v", err)
	}
	defer r.Close()
	if n := len(opened); n != 1 {
		t.Errorf("%d new connections, want 1", n)
	}

	// The token of one repository opens no other.
	for url, token := range map[string]string{"/db1": "web1-token", "/web1": "db1-token"} {
		if _, err := openRepository(ctx, srv.URL+url, token, pw); !errors.Is(err, arkrest.ErrRefused) {
			t.Errorf("%s with the token of the other repository: %v", url, err)
		}
	}
	if _, err := openRepository(ctx, srv.URL+"/web1", "", pw); !errors.Is(err, arkrest.ErrRefused) {
		t.Errorf("without a token: %v", err)
	}
}

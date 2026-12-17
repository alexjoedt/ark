// Command restproxy puts a service of its own between hosts and an SFTP
// server: each host reaches one repository over HTTP with one token, and none
// of them holds the SSH key. It mounts an arkrest.Handler per repository behind
// its own authentication and opens a new SFTP connection when one is lost.
//
//	WEB1_TOKEN=... DB1_TOKEN=... go run ./restproxy serve <sftp-host> <dir>
//	ARK_REST_TOKEN=... ARK_PASSWORD=... go run ./restproxy list http://127.0.0.1:8000/web1
//
// The ark command reaches the same repositories, as rest:http://127.0.0.1:8000/web1.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkrest"
	"github.com/alexjoedt/ark/arksftp"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch {
	case len(os.Args) == 4 && os.Args[1] == "serve":
		err = serve(ctx, os.Args[2], os.Args[3])
	case len(os.Args) == 3 && os.Args[1] == "list":
		err = list(ctx, os.Args[2])
	default:
		err = errors.New("usage: restproxy serve <sftp-host> <dir> | list <url>")
	}
	if err != nil {
		log.Fatal(err)
	}
}

// connection is a backend that tells when it gave its connection up, such as
// *arksftp.Backend.
type connection interface {
	ark.Backend
	Lost() <-chan struct{}
}

// repository serves one repository and opens its backend again after a loss.
type repository struct {
	open func(ctx context.Context) (connection, error)
	// handler serves the current backend, nil while there is none.
	handler atomic.Pointer[http.Handler]
}

// ServeHTTP answers 503 while there is no backend. The client takes that for a
// temporary failure and sends the request again.
func (r *repository) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	h := r.handler.Load()
	if h == nil {
		http.Error(w, "the storage is not reachable", http.StatusServiceUnavailable)
		return
	}
	(*h).ServeHTTP(w, req)
}

// run keeps a backend open until ctx is done.
func (r *repository) run(ctx context.Context) {
	for ctx.Err() == nil {
		b, err := r.open(ctx)
		if err != nil {
			slog.Error("open the storage", "error", err)
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
			}
			continue
		}
		// One handler per backend and not one per request: it remembers a
		// failed Sync for a client that lost the answer and asks again.
		h := arkrest.Handler(b, arkrest.WithLogger(slog.Default()))
		r.handler.Store(&h)
		select {
		case <-b.Lost():
			slog.Warn("the connection to the storage is lost, opening a new one")
		case <-ctx.Done():
		}
		r.handler.Store(nil)
		if err := b.Close(); err != nil {
			slog.Warn("close the storage", "error", err)
		}
	}
}

// requireToken passes on only what carries the token. Any check does in its
// place, such as a client certificate or a session: the handler has none.
func requireToken(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(sent))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			// net/http reads a short body before it answers, so a stranger
			// could hold the connection with one that never comes.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second))
			http.Error(w, "missing or wrong token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// mount serves repo below /name/ to whoever has the token.
func mount(mux *http.ServeMux, name, token string, repo http.Handler) {
	mux.Handle("/"+name+"/", requireToken(token, http.StripPrefix("/"+name, repo)))
}

func serve(ctx context.Context, host, dir string) error {
	tokens := map[string]string{"web1": os.Getenv("WEB1_TOKEN"), "db1": os.Getenv("DB1_TOKEN")}

	// The backends outlive ctx: open requests still need them in Shutdown.
	open, closeAll := context.WithCancel(context.WithoutCancel(ctx))
	var running sync.WaitGroup
	defer running.Wait()
	defer closeAll()
	mux := http.NewServeMux()
	for name, token := range tokens {
		if token == "" {
			return fmt.Errorf("no token for %s: set WEB1_TOKEN and DB1_TOKEN", name)
		}
		repo := &repository{open: func(ctx context.Context) (connection, error) {
			return arksftp.New(ctx, arksftp.Config{Host: host, Path: path.Join(dir, name)})
		}}
		running.Go(func() { repo.run(open) })
		mount(mux, name, token, repo)
	}

	// No ReadTimeout and no WriteTimeout: a pack on a slow line takes minutes.
	// Without an IdleTimeout a client could keep a silent connection for good,
	// also one whose token was refused. The arkrest client drops its idle ones
	// after 90 seconds, so the server has to wait longer.
	srv := &http.Server{
		Addr:              "127.0.0.1:8000",
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return srv.Shutdown(stopping)
}

// openRepository is the client side. The password stays here, the server only
// ever sees the token.
func openRepository(ctx context.Context, url, token string, pw ark.Password) (*ark.Repository, error) {
	b, err := arkrest.New(arkrest.Config{BaseURL: url, Token: token})
	if err != nil {
		return nil, err
	}
	repo, err := ark.Open(ctx, b, pw)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	return repo, nil
}

func list(ctx context.Context, url string) error {
	repo, err := openRepository(ctx, url, os.Getenv("ARK_REST_TOKEN"), ark.NewPassword(os.Getenv("ARK_PASSWORD")))
	if err != nil {
		return err
	}
	defer repo.Close()
	snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{})
	if err != nil {
		return err
	}
	for _, s := range snaps {
		fmt.Println(s.ID, s.CreatedAt.Format(time.DateTime), s.SourceName)
	}
	return nil
}

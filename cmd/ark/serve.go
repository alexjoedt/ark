package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkrest"
	"github.com/alexjoedt/ark/arkuri"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

const (
	serveHeaderTimeout = 10 * time.Second
	// serveIdleTimeout outlasts the 90 s after which the arkrest client drops
	// an idle connection, so the server never closes one the client is about
	// to use.
	serveIdleTimeout = 2 * time.Minute
	// serveRefusedTimeout is how long a request without the right token may
	// still send its body, which net/http reads before it sends the 401.
	serveRefusedTimeout = time.Second
)

func serveCommand() *cli.Command {
	return &cli.Command{
		Name:  "serve",
		Usage: "serve a local repository directory over HTTP, for rest: locations",
		UsageText: `ark serve [--listen ADDR] [--tls-cert FILE --tls-key FILE] [--token-file FILE | --insecure-no-auth]

   Serves the local directory at --repo until Ctrl-C, so that another ark
   reaches it as rest:http://host:8000, or rest:https:// with a certificate.
   The directory must exist and may be empty: ark init works over rest:.
   Needs no repository password. A client sends the token of --token-file, else
   of ARK_REST_TOKEN; whoever has it can read, replace and delete every object.`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:      "listen",
				Usage:     "listen on `ADDR`, host:port or :port",
				Value:     ":8000",
				Validator: listenAddr,
			},
			&cli.StringFlag{
				Name:  "tls-cert",
				Usage: "serve HTTPS with the PEM certificate chain in `FILE`, needs --tls-key",
			},
			&cli.StringFlag{Name: "tls-key", Usage: "the PEM private key of --tls-cert in `FILE`"},
			&cli.StringFlag{
				Name:  "token-file",
				Usage: "read the token clients must send from `FILE`, else $ARK_REST_TOKEN",
			},
			&cli.BoolFlag{
				Name:  "insecure-no-auth",
				Usage: "serve without a token, anyone who reaches the address can delete the repository",
			},
		},
		Action: runServe,
	}
}

func runServe(ctx context.Context, cmd *cli.Command) error {
	// The server outlives the reader of its log: a restarted log process must not
	// cut the clients off, nor turn a clean stop into a failure.
	out.WatchPipe(nil)
	defer out.WatchPipe(nil)

	uri, err := repoURI(ctx, cmd)
	if err != nil {
		return err
	}
	dir, ok := arkuri.LocalPath(uri)
	if !ok {
		return exitcode.Usagef("ark serve takes a local directory, not %s", uri)
	}
	certFile, keyFile := cmd.String("tls-cert"), cmd.String("tls-key")
	// IsSet, so an empty value, as from an unset variable, is no plain HTTP.
	if (cmd.IsSet("tls-cert") || cmd.IsSet("tls-key")) && (certFile == "" || keyFile == "") {
		return exitcode.Usagef("--tls-cert and --tls-key need each other, each with a file")
	}
	token, err := serveToken(cmd)
	if err != nil {
		return err
	}

	scheme := "http"
	var tlsConfig *tls.Config
	if certFile != "" {
		warnReadableFile(cmd, "TLS key file", keyFile)
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return fmt.Errorf("load the TLS certificate: %w", err)
		}
		scheme = "https"
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	}
	b, err := arklocal.New(dir)
	if err != nil {
		return fmt.Errorf("serve %s: %w", dir, err)
	}
	defer b.Close()

	h := arkrest.Handler(b, arkrest.WithLogger(slog.Default()))
	if token != "" {
		h = requireToken(token, h)
	}
	srv := &http.Server{
		Handler:           h,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: serveHeaderTimeout,
		IdleTimeout:       serveIdleTimeout,
		// Without it a panic and a failed TLS handshake would reach slog at the
		// info level, which the CLI does not print.
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cmd.String("listen"))
	if err != nil {
		return fmt.Errorf("serve %s: %w", dir, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()

	p := printer(cmd)
	if addr, ok := ln.Addr().(*net.TCPAddr); token != "" && tlsConfig == nil && ok && !addr.IP.IsLoopback() {
		p.Warnf("the token travels over plain HTTP, anyone on the network path can read it")
	}
	p.Notef("serving %s on %s://%s", dir, scheme, ln.Addr())

	if tlsConfig != nil {
		err = srv.ServeTLS(ln, "", "")
	} else {
		err = srv.Serve(ln)
	}
	if !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve %s: %w", dir, err)
	}
	return nil
}

// listenAddr refuses a --listen value without a port, as in "8000".
func listenAddr(s string) error {
	_, port, err := net.SplitHostPort(s)
	if err == nil {
		_, err = net.LookupPort("tcp", port)
	}
	if err != nil {
		return errors.New("want host:port or :port")
	}
	return nil
}

// serveToken returns the token clients must send, from --token-file, else
// ARK_REST_TOKEN, or "" with --insecure-no-auth. An empty ARK_REST_TOKEN is
// unset, as everywhere. No error holds the token.
func serveToken(cmd *cli.Command) (string, error) {
	source := "ARK_REST_TOKEN"
	token := os.Getenv(source)
	fromFile := cmd.IsSet("token-file")
	if fromFile {
		source = "--token-file"
	}
	given := fromFile || token != ""
	switch {
	case cmd.Bool("insecure-no-auth") && given:
		return "", exitcode.Usagef("--insecure-no-auth conflicts with %s", source)
	case cmd.Bool("insecure-no-auth"):
		return "", nil
	case !given:
		return "", exitcode.Usagef("no token given: set --token-file or ARK_REST_TOKEN, " +
			"or pass --insecure-no-auth to serve anyone who reaches the address")
	case fromFile:
		path := cmd.String("token-file")
		warnReadableFile(cmd, "token file", path)
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read token file: %w", err)
		}
		token = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	}
	if strings.TrimSpace(token) == "" {
		return "", exitcode.Usagef("the token of %s is empty", source)
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", exitcode.Usagef("the token of %s holds a space, a line break or another character "+
			"outside visible ASCII, which a header cannot carry", source)
	}
	return token, nil
}

// requireToken answers 401 to a request without the bearer token and passes
// every other one on to next.
func requireToken(token string, next http.Handler) http.Handler {
	// Equal lengths, so the comparison does not tell the length of the token.
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, sent, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(sent))
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			// Nothing the client chose goes into the log but its address: it
			// has not shown that it may write there.
			slog.WarnContext(r.Context(), "request without the right token refused", "client", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", "Bearer")
			// Best effort: a writer without deadlines, as in a test, has no connection.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(serveRefusedTimeout))
			http.Error(w, "missing or wrong token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

package arksftp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// hostKeys returns the callback that verifies the server host key. It reads
// KnownHostsFile, defaulting to ~/.ssh/known_hosts. A missing or unreadable
// file is an error: falling back to accepting any key would defeat the point.
// With cfg.HostKeys set, those keys are all that is trusted and no file is
// read; see [pinnedHostKeys].
func hostKeys(cfg Config) (ssh.HostKeyCallback, error) {
	if len(cfg.HostKeys) > 0 {
		switch {
		case cfg.KnownHostsFile != "":
			return nil, errors.New("arksftp: Config.HostKeys and Config.KnownHostsFile are both set; " +
				"name the trusted host keys in one of them")
		case cfg.InsecureIgnoreHostKey:
			return nil, errors.New("arksftp: Config.HostKeys and Config.InsecureIgnoreHostKey are both set; " +
				"pin the host keys or skip the verification")
		}
		return pinnedHostKeys(cfg.HostKeys)
	}

	if cfg.InsecureIgnoreHostKey {
		slog.Warn("arksftp: host key verification disabled, the connection is open to interception",
			"host", cfg.Host)
		return ssh.InsecureIgnoreHostKey(), nil //nolint:gosec // explicit opt-in
	}

	file := expandHome(cfg.KnownHostsFile)
	if file == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("arksftp: locate ~/.ssh/known_hosts: %w", err)
		}
		file = filepath.Join(home, ".ssh", "known_hosts")
	}

	verify, err := knownhosts.New(file)
	if err != nil {
		return nil, fmt.Errorf("arksftp: load known_hosts %s: %w", file, err)
	}

	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := verify(hostname, remote, key)
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) {
			return err
		}
		if len(keyErr.Want) == 0 {
			return unknownHostError(hostname, file, key)
		}
		return mismatchError(hostname, keyErr, key)
	}, nil
}

// pinnedHostKeys returns the callback that accepts exactly the host keys in
// lines, each in authorized_keys form. The host name plays no part: the
// caller stored the keys for this one server, under whatever name it reaches
// it today. A key that is not pinned fails with an error that unwraps to a
// knownhosts.KeyError listing the pinned keys, as a known_hosts mismatch
// does, so hostKeyAlgorithms asks the server for a pinned key's algorithm.
func pinnedHostKeys(lines []string) (ssh.HostKeyCallback, error) {
	pinned := make([]knownhosts.KnownKey, 0, len(lines))
	for i, line := range lines {
		key, err := parseHostKey(line)
		if err != nil {
			return nil, fmt.Errorf("arksftp: Config.HostKeys[%d]: %w", i, err)
		}
		pinned = append(pinned, knownhosts.KnownKey{Key: key})
	}

	return func(hostname string, _ net.Addr, key ssh.PublicKey) error {
		var known strings.Builder
		for _, k := range pinned {
			if bytes.Equal(k.Key.Marshal(), key.Marshal()) {
				return nil
			}
			fmt.Fprintf(&known, "\n  pinned  %s %s", k.Key.Type(), ssh.FingerprintSHA256(k.Key))
		}
		return mismatch{&knownhosts.KeyError{Want: pinned}, fmt.Errorf(
			"arksftp: host key of %s is none of Config.HostKeys\n"+
				"  offered %s %s%s\n"+
				"  pin the offered key only if you know the host key changed",
			hostname, key.Type(), ssh.FingerprintSHA256(key), known.String())}
	}, nil
}

// parseHostKey parses one host public key in authorized_keys form, the type
// and the base64 key with an optional comment. A certificate is refused, and
// so is anything before the key, which makes a known_hosts line an error
// instead of a key that silently ignores its host name.
func parseHostKey(line string) (ssh.PublicKey, error) {
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	switch {
	case err != nil:
		return nil, fmt.Errorf("want a public key such as \"ssh-ed25519 AAAA...\": %w", err)
	case len(options) > 0 || len(bytes.TrimSpace(rest)) > 0:
		return nil, errors.New("want one public key such as \"ssh-ed25519 AAAA...\", " +
			"with no host name or option before it and no second line")
	}
	if _, ok := key.(*ssh.Certificate); ok {
		return nil, fmt.Errorf("%s is a certificate, want the plain host key", key.Type())
	}
	return key, nil
}

// fetchAlgorithms are the host key algorithms HostKey asks for, in the order
// OpenSSH prefers the plain ones. The certificate algorithms are left out: a
// certificate cannot be pinned.
var fetchAlgorithms = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA,
}

// errHostKeyFetched ends the handshake of HostKey once the key is in hand.
var errHostKeyFetched = errors.New("arksftp: host key fetched")

// HostKey connects to the server of cfg, completes the key exchange and
// returns the host key the server presents, in the form Config.HostKeys takes.
// It never authenticates: the connection is closed before a user name or a
// credential is sent, and of cfg only Host, Port, Timeout and IgnoreSSHConfig
// are read.
//
// The server proved that it holds the key, and nothing more: the key is as
// trustworthy as the network it came over. Show it to a person, as
// [Fingerprint] renders it, and store it for Config.HostKeys only once they
// confirmed it against what the server's operator publishes. Of a server
// with several host keys it returns the Ed25519 key, without one the ECDSA
// key, then the RSA key. A server that has only a certificate fails.
//
// Ending ctx abandons the dial or the key exchange with an error that matches
// ctx.Err(); Config.Timeout bounds both when ctx never ends, as in [New].
func HostKey(ctx context.Context, cfg Config) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("arksftp: dial: %w", err)
	}
	cfg = resolveConfig(cfg)
	timeout := dialTimeout(cfg)

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	dialer := net.Dialer{Timeout: timeout}
	tcp, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("arksftp: fetch host key of %s: %w", addr, err)
	}
	// NewClientConn takes no context: closing the connection ends it.
	stop := context.AfterFunc(ctx, func() { _ = tcp.Close() })
	_ = tcp.SetDeadline(time.Now().Add(timeout))

	var presented ssh.PublicKey
	_, _, _, err = ssh.NewClientConn(tcp, addr, &ssh.ClientConfig{
		// Refusing the key ends the handshake after the key exchange, in
		// which the server signed with it, and before authentication.
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			presented = key
			return errHostKeyFetched
		},
		HostKeyAlgorithms: fetchAlgorithms,
		Timeout:           timeout,
	})
	stop()
	_ = tcp.Close()
	if presented == nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return "", fmt.Errorf("arksftp: fetch host key of %s: %w", addr, err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(presented))), nil
}

// Fingerprint returns the SHA256 fingerprint of a host key in the form of
// Config.HostKeys, as ssh-keygen -l and the errors of this package print it:
// "SHA256:" and the unpadded base64 hash. It is what a person compares
// before a key from [HostKey] is pinned.
func Fingerprint(hostKey string) (string, error) {
	key, err := parseHostKey(hostKey)
	if err != nil {
		return "", fmt.Errorf("arksftp: host key: %w", err)
	}
	return ssh.FingerprintSHA256(key), nil
}

// hostKeyAlgorithms lists the host key algorithms the known_hosts lines of
// cfg's host name, in file order, for ssh.ClientConfig.HostKeyAlgorithms.
// Without it x/crypto offers ECDSA and RSA before Ed25519, and a server that
// signs with the first one it is offered fails against a file that holds only
// its ed25519 key. When an @cert-authority line covers the host too, the
// certificate algorithms come first, as in the default order, so a server
// that presents a certificate is still checked against the authority. nil
// means no plain line matches (or verification is off), and the default order
// applies. Pinned keys count as the lines of every host, in the order of
// Config.HostKeys.
func hostKeyAlgorithms(verify ssh.HostKeyCallback, cfg Config) []string {
	port := cfg.Port
	if port == 0 {
		port = defaultPort
	}
	// A key no file holds makes the callback report every line of the host.
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil
	}
	probe, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(port))
	var keyErr *knownhosts.KeyError
	if !errors.As(verify(addr, &net.TCPAddr{}, probe), &keyErr) {
		return nil
	}

	var algs []string
	seen := map[string]bool{}
	authority := false
	for _, k := range keyErr.Want {
		if isCertAuthority(k) {
			authority = true
			continue
		}
		next := []string{k.Key.Type()}
		if k.Key.Type() == ssh.KeyAlgoRSA {
			next = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
		}
		for _, a := range next {
			if !seen[a] {
				seen[a] = true
				algs = append(algs, a)
			}
		}
	}
	if authority && len(algs) > 0 {
		algs = append([]string{
			ssh.CertAlgoED25519v01,
			ssh.CertAlgoECDSA256v01, ssh.CertAlgoECDSA384v01, ssh.CertAlgoECDSA521v01,
			ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01,
		}, algs...)
	}
	return algs
}

// isCertAuthority reports whether k is the key of an @cert-authority line.
// The callback lists those among the lines of a host without marking them,
// so the marker is read from the file.
func isCertAuthority(k knownhosts.KnownKey) bool {
	data, err := os.ReadFile(k.Filename)
	if err != nil {
		return false
	}
	lines := bytes.Split(data, []byte("\n"))
	if k.Line < 1 || k.Line > len(lines) {
		return false
	}
	marker, _, _, _, _, _ := ssh.ParseKnownHosts(lines[k.Line-1])
	return marker == "cert-authority"
}

// unknownHostError reports a host that has no entry in the known_hosts file,
// with the command that adds one.
func unknownHostError(hostname, file string, key ssh.PublicKey) error {
	host, port := splitHostPort(hostname)
	return fmt.Errorf("arksftp: host key for %s is not in %s\n"+
		"  offered %s %s\n"+
		"  add it with: ssh-keyscan -p %s -H %s >> %s",
		hostname, file,
		key.Type(), ssh.FingerprintSHA256(key),
		port, host, file)
}

// mismatchError reports a host key that differs from the stored one. Either
// the server was rebuilt or the connection is intercepted, so the caller has
// to resolve it by hand.
func mismatchError(hostname string, keyErr *knownhosts.KeyError, key ssh.PublicKey) error {
	known := keyErr.Want[0]
	return mismatch{keyErr, fmt.Errorf("arksftp: host key mismatch for %s\n"+
		"  offered %s %s\n"+
		"  known   %s %s (%s:%d)\n"+
		"  remove the stale line only if you know the host key changed",
		hostname,
		key.Type(), ssh.FingerprintSHA256(key),
		known.Key.Type(), ssh.FingerprintSHA256(known.Key), known.Filename, known.Line)}
}

// mismatch is a mismatch error that still unwraps to the knownhosts.KeyError,
// which hostKeyAlgorithms reads the matching lines from.
type mismatch struct {
	keyErr *knownhosts.KeyError
	error
}

func (m mismatch) Unwrap() error { return m.keyErr }

// splitHostPort splits the "host:port" form ssh hands the callback. A bare
// host, or the bracketed [host]:port form of a non-default port, both come
// back with a usable port for the ssh-keyscan hint.
func splitHostPort(hostname string) (host, port string) {
	h, p, err := net.SplitHostPort(hostname)
	if err != nil {
		return strings.Trim(hostname, "[]"), "22"
	}
	return h, p
}

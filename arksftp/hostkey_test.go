package arksftp

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// newSigner returns a fresh ed25519 host or client key.
func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	return signer
}

// writeKnownHosts writes one known_hosts file mapping addr to key and returns
// its path. An empty addr writes a file with no usable entry.
func writeKnownHosts(t *testing.T, addr string, key ssh.PublicKey) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "known_hosts")
	line := ""
	if addr != "" {
		line = knownhosts.Line([]string{knownhosts.Normalize(addr)}, key) + "\n"
	}
	if err := os.WriteFile(file, []byte(line), 0o600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	return file
}

// callback builds the host key callback for a known_hosts file.
func callback(t *testing.T, file string) ssh.HostKeyCallback {
	t.Helper()
	cb, err := hostKeys(Config{Host: "example.com", KnownHostsFile: file})
	if err != nil {
		t.Fatalf("hostKeys: %v", err)
	}
	return cb
}

func TestHostKeysAcceptsAKnownKey(t *testing.T) {
	host := newSigner(t)
	file := writeKnownHosts(t, "example.com:22", host.PublicKey())

	if err := callback(t, file)("example.com:22", &net.TCPAddr{}, host.PublicKey()); err != nil {
		t.Fatalf("known key rejected: %v", err)
	}
}

func TestHostKeysRejectsAnUnknownHost(t *testing.T) {
	host := newSigner(t)
	file := writeKnownHosts(t, "other.example.com:22", newSigner(t).PublicKey())

	err := callback(t, file)("example.com:2222", &net.TCPAddr{}, host.PublicKey())
	if err == nil {
		t.Fatal("unknown host accepted")
	}
	for _, want := range []string{
		"is not in " + file,
		ssh.FingerprintSHA256(host.PublicKey()),
		"ssh-keyscan -p 2222 -H example.com >> " + file,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%v", want, err)
		}
	}
}

func TestHostKeysRejectsAChangedKey(t *testing.T) {
	known := newSigner(t)
	offered := newSigner(t)
	file := writeKnownHosts(t, "example.com:22", known.PublicKey())

	err := callback(t, file)("example.com:22", &net.TCPAddr{}, offered.PublicKey())
	if err == nil {
		t.Fatal("changed host key accepted")
	}
	if !strings.Contains(err.Error(), "host key mismatch") {
		t.Errorf("error does not name the mismatch:\n%v", err)
	}
	for _, want := range []string{
		ssh.FingerprintSHA256(offered.PublicKey()),
		ssh.FingerprintSHA256(known.PublicKey()),
		file + ":1",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%v", want, err)
		}
	}
}

func TestHostKeysFailsOnAnUnreadableFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "known_hosts")

	cb, err := hostKeys(Config{Host: "example.com", KnownHostsFile: missing})
	if err == nil {
		t.Fatalf("missing known_hosts accepted, callback %v", cb != nil)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error does not name the file:\n%v", err)
	}
}

func TestHostKeysInsecureAcceptsAnything(t *testing.T) {
	cb, err := hostKeys(Config{Host: "example.com", InsecureIgnoreHostKey: true})
	if err != nil {
		t.Fatalf("hostKeys: %v", err)
	}
	if err := cb("example.com:22", &net.TCPAddr{}, newSigner(t).PublicKey()); err != nil {
		t.Fatalf("insecure callback rejected a key: %v", err)
	}
}

// TestHostKeysInsecureWarnsOnce: opting out of host key verification is
// logged at warn level, once per connection setup, naming the host and not
// the key.
func TestHostKeysInsecureWarnsOnce(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	cb, err := hostKeys(Config{Host: "example.com", InsecureIgnoreHostKey: true})
	if err != nil {
		t.Fatalf("hostKeys: %v", err)
	}
	for range 3 {
		if err := cb("example.com:22", &net.TCPAddr{}, newSigner(t).PublicKey()); err != nil {
			t.Fatalf("insecure callback rejected a key: %v", err)
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings, want 1:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "host=example.com") {
		t.Errorf("warning does not name the host:\n%s", logs.String())
	}
}

// writeIdentity writes a fresh PEM private key file and returns its path.
// buildSSHConfig needs one auth method before it will build a config at all,
// and the test server accepts any key.
func writeIdentity(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	file := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write identity: %v", err)
	}
	return file
}

// acceptAnyKey is a server config that lets any public key in.
func acceptAnyKey() *ssh.ServerConfig {
	return &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
}

// serveSSH starts an ssh server on loopback with cfg and returns its address.
// It completes the handshake and rejects every channel: the tests here are
// about the client config, not about serving sftp.
func serveSSH(t *testing.T, host ssh.Signer, cfg *ssh.ServerConfig) string {
	t.Helper()
	return serveSSHNotify(t, host, cfg, func() {})
}

// serveSSHNotify is serveSSH that calls handshook each time ssh.NewServerConn
// returned, which is when the server is done authenticating that connection.
func serveSSHNotify(t *testing.T, host ssh.Signer, cfg *ssh.ServerConfig, handshook func()) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	cfg.AddHostKey(host)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				handshook()
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					_ = ch.Reject(ssh.Prohibited, "no channels")
				}
			}()
		}
	}()

	return ln.Addr().String()
}

// splitAddr splits a "host:port" listener address into the Config fields.
func splitAddr(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split %s: %v", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("port %s: %v", portStr, err)
	}
	return host, port
}

// dial builds the client config the same way New does and completes a
// handshake against addr.
func dial(t *testing.T, addr, knownHosts string) error {
	t.Helper()
	host, port := splitAddr(t, addr)
	cfg, chain, err := buildSSHConfig(Config{
		Host:           host,
		Port:           port,
		User:           "ark",
		IdentityFile:   writeIdentity(t),
		KnownHostsFile: knownHosts,
	})
	if err != nil {
		return err
	}
	defer chain.close()

	conn, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return err
	}
	return conn.Close()
}

func TestHandshakeVerifiesTheServerHostKey(t *testing.T) {
	isolate(t)
	host := newSigner(t)
	addr := serveSSH(t, host, acceptAnyKey())

	t.Run("known host connects", func(t *testing.T) {
		file := writeKnownHosts(t, addr, host.PublicKey())
		if err := dial(t, addr, file); err != nil {
			t.Fatalf("dial: %v", err)
		}
	})

	t.Run("unknown host is refused", func(t *testing.T) {
		file := writeKnownHosts(t, "", nil)
		err := dial(t, addr, file)
		if err == nil {
			t.Fatal("connected to a host that is not in known_hosts")
		}
		if !strings.Contains(err.Error(), "ssh-keyscan") {
			t.Errorf("error does not point at the fix:\n%v", err)
		}
	})
}

func TestHandshakeAcceptsAnEd25519OnlyKnownHost(t *testing.T) {
	isolate(t)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ssh.NewSignerFromKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ed := newSigner(t)
	cfg := acceptAnyKey()
	cfg.AddHostKey(ec)
	addr := serveSSH(t, ed, cfg)

	file := writeKnownHosts(t, addr, ed.PublicKey())
	if err := dial(t, addr, file); err != nil {
		t.Fatalf("dial: %v", err)
	}
}

// TestHandshakeAcceptsAHostCertificateBesideAStalePlainLine pins that a plain
// known_hosts line does not hide the certificate algorithms from a host an
// @cert-authority line covers.
func TestHandshakeAcceptsAHostCertificateBesideAStalePlainLine(t *testing.T) {
	ca, host := newSigner(t), newSigner(t)
	cert := &ssh.Certificate{
		Key:             host.PublicKey(),
		CertType:        ssh.HostCert,
		ValidPrincipals: []string{"127.0.0.1"},
		ValidBefore:     ssh.CertTimeInfinity,
	}
	if err := cert.SignCert(rand.Reader, ca); err != nil {
		t.Fatal(err)
	}
	certSigner, err := ssh.NewCertSigner(cert, host)
	if err != nil {
		t.Fatal(err)
	}
	addr := serveSSH(t, certSigner, acceptAnyKey())

	file := writeKnownHosts(t, addr, newSigner(t).PublicKey())
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, ca.PublicKey())
	_, err = f.WriteString("@cert-authority " + line + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := dial(t, addr, file); err != nil {
		t.Fatalf("dial: %v", err)
	}
}

func TestHostKeyAlgorithms(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaPub, err := ssh.NewPublicKey(&rsaKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	ed := newSigner(t).PublicKey()
	file := filepath.Join(t.TempDir(), "known_hosts")
	lines := knownhosts.Line([]string{"[rsa.example]:22"}, rsaPub) + "\n" +
		knownhosts.Line([]string{"rsa.example", "both.example"}, ed) + "\n" +
		knownhosts.Line([]string{"both.example"}, rsaPub) + "\n" +
		"# a comment and a blank line, so line numbers differ from entry numbers\n\n" +
		"@cert-authority " + knownhosts.Line([]string{"ca.example", "caonly.example"}, rsaPub) + "\n" +
		knownhosts.Line([]string{"ca.example"}, ed) + "\n"
	if err := os.WriteFile(file, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	verify, err := hostKeys(Config{KnownHostsFile: file})
	if err != nil {
		t.Fatal(err)
	}

	for host, want := range map[string][]string{
		"rsa.example":  {"rsa-sha2-512", "rsa-sha2-256", "ssh-rsa", "ssh-ed25519"},
		"both.example": {"ssh-ed25519", "rsa-sha2-512", "rsa-sha2-256", "ssh-rsa"},
		"none.example": nil,
		"ca.example": {
			"ssh-ed25519-cert-v01@openssh.com",
			"ecdsa-sha2-nistp256-cert-v01@openssh.com",
			"ecdsa-sha2-nistp384-cert-v01@openssh.com",
			"ecdsa-sha2-nistp521-cert-v01@openssh.com",
			"rsa-sha2-512-cert-v01@openssh.com",
			"rsa-sha2-256-cert-v01@openssh.com",
			"ssh-ed25519",
		},
		"caonly.example": nil,
	} {
		got := hostKeyAlgorithms(verify, Config{Host: host, Port: 22})
		if !slices.Equal(got, want) {
			t.Errorf("%s: algorithms %v, want %v", host, got, want)
		}
	}
}

func TestHostKeysExpandsHomeInTheFile(t *testing.T) {
	isolate(t)
	home := os.Getenv("HOME")
	line := knownhosts.Line([]string{"example.com"}, newSigner(t).PublicKey()) + "\n"
	if err := os.WriteFile(filepath.Join(home, "kh"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := hostKeys(Config{Host: "example.com", KnownHostsFile: "~/kh"}); err != nil {
		t.Fatalf("hostKeys with ~/kh: %v", err)
	}
}

// authorized renders key the way Config.HostKeys takes it and FetchHostKey returns
// it.
func authorized(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

// dialPinned is dial with the host keys pinned in Config and a private key
// from memory, so nothing of it comes from a file.
func dialPinned(t *testing.T, addr string, hostKeys ...string) error {
	t.Helper()
	host, port := splitAddr(t, addr)
	cfg, chain, err := buildSSHConfig(Config{
		Host:     host,
		Port:     port,
		User:     "ark",
		Identity: readFile(t, writeIdentity(t)),
		HostKeys: hostKeys,
	})
	if err != nil {
		return err
	}
	defer chain.close()

	conn, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return err
	}
	return conn.Close()
}

// newECDSASigner returns a fresh ECDSA P-256 host key.
func newECDSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// newRSASigner returns a fresh RSA host key.
func newRSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// newHostCertSigner returns a host key that presents a certificate for
// 127.0.0.1, and the plain key under it.
func newHostCertSigner(t *testing.T) (cert, plain ssh.Signer) {
	t.Helper()
	ca, host := newSigner(t), newSigner(t)
	c := &ssh.Certificate{
		Key:             host.PublicKey(),
		CertType:        ssh.HostCert,
		ValidPrincipals: []string{"127.0.0.1"},
		ValidBefore:     ssh.CertTimeInfinity,
	}
	if err := c.SignCert(rand.Reader, ca); err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewCertSigner(c, host)
	if err != nil {
		t.Fatal(err)
	}
	return signer, host
}

// TestHandshakeVerifiesThePinnedHostKey runs in a home directory without a
// known_hosts file, which the handshake would otherwise fail to load.
func TestHandshakeVerifiesThePinnedHostKey(t *testing.T) {
	isolate(t)
	host := newSigner(t)
	addr := serveSSH(t, host, acceptAnyKey())

	t.Run("the pinned key connects", func(t *testing.T) {
		if err := dialPinned(t, addr, authorized(host.PublicKey())); err != nil {
			t.Fatalf("dial: %v", err)
		}
	})

	t.Run("one of several pinned keys connects", func(t *testing.T) {
		other := authorized(newSigner(t).PublicKey())
		if err := dialPinned(t, addr, other, authorized(host.PublicKey())+" a comment"); err != nil {
			t.Fatalf("dial: %v", err)
		}
	})

	t.Run("another key is refused", func(t *testing.T) {
		pinned := newSigner(t).PublicKey()
		err := dialPinned(t, addr, authorized(pinned))
		if err == nil {
			t.Fatal("connected to a host whose key is not pinned")
		}
		for _, want := range []string{
			"Config.HostKeys",
			ssh.FingerprintSHA256(host.PublicKey()),
			ssh.FingerprintSHA256(pinned),
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error is missing %q:\n%v", want, err)
			}
		}
	})

	t.Run("known_hosts does not vouch for a key that is not pinned", func(t *testing.T) {
		dir := filepath.Join(os.Getenv("HOME"), ".ssh")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, host.PublicKey()) + "\n"
		if err := os.WriteFile(filepath.Join(dir, "known_hosts"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := dialPinned(t, addr, authorized(newSigner(t).PublicKey())); err == nil {
			t.Fatal("connected to a host that only ~/.ssh/known_hosts knows")
		}
	})
}

func TestPinnedHostKeysIgnoreTheHostName(t *testing.T) {
	host := newSigner(t)
	cb, err := hostKeys(Config{Host: "example.com", HostKeys: []string{authorized(host.PublicKey())}})
	if err != nil {
		t.Fatalf("hostKeys: %v", err)
	}
	if err := cb("moved.example.net:2222", &net.TCPAddr{}, host.PublicKey()); err != nil {
		t.Fatalf("the pinned key was refused under another host name: %v", err)
	}
}

// TestHandshakeAsksForThePinnedKeyOfAServerWithSeveral: without the pinned
// key's algorithm in the client's list the server signs with the first key
// both sides know, which need not be the pinned one.
func TestHandshakeAsksForThePinnedKeyOfAServerWithSeveral(t *testing.T) {
	isolate(t)
	ec, ed, rsaKey := newECDSASigner(t), newSigner(t), newRSASigner(t)
	cfg := acceptAnyKey()
	cfg.AddHostKey(ec)
	cfg.AddHostKey(rsaKey)
	addr := serveSSH(t, ed, cfg)

	for name, key := range map[string]ssh.Signer{"ed25519": ed, "ecdsa": ec, "rsa": rsaKey} {
		if err := dialPinned(t, addr, authorized(key.PublicKey())); err != nil {
			t.Errorf("dial with the %s key pinned: %v", name, err)
		}
	}
}

// TestPinnedHostKeysTakeNoHostCertificate: a pinned key vouches for itself,
// so a server that has only a certificate to show is refused, also when the
// key under the certificate is the pinned one.
func TestPinnedHostKeysTakeNoHostCertificate(t *testing.T) {
	isolate(t)
	cert, plain := newHostCertSigner(t)
	addr := serveSSH(t, cert, acceptAnyKey())

	if err := dialPinned(t, addr, authorized(plain.PublicKey())); err == nil {
		t.Fatal("connected to a host that presented a certificate")
	}
	if err := dialPinned(t, addr, authorized(cert.PublicKey())); err == nil {
		t.Fatal("a certificate was accepted as a pinned key")
	}
	if key, err := FetchHostKey(t.Context(), hostConfig(t, addr)); err == nil {
		t.Fatalf("FetchHostKey returned %q from a host that has only a certificate", key)
	}
}

func TestHostKeysRefusesAMalformedPinnedKey(t *testing.T) {
	good := authorized(newSigner(t).PublicKey())
	cert, _ := newHostCertSigner(t)
	for name, line := range map[string]string{
		"empty":              "",
		"no key":             "ssh-ed25519 not-base64",
		"a known_hosts line": "example.com " + good,
		"an option":          `command="true" ` + good,
		"two keys":           good + "\n" + good,
		"a certificate":      authorized(cert.PublicKey()),
	} {
		_, err := hostKeys(Config{Host: "example.com", HostKeys: []string{good, line}})
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), "Config.HostKeys[1]") {
			t.Errorf("%s: error does not name the entry:\n%v", name, err)
		}
	}
}

// hostConfig is the Config FetchHostKey needs to reach addr.
func hostConfig(t *testing.T, addr string) Config {
	t.Helper()
	host, port := splitAddr(t, addr)
	return Config{Host: host, Port: port}
}

// TestFetchHostKeyReturnsTheKeyTheServerPresents: the key comes back in the form
// Config.HostKeys takes, for each key type, and pinning it connects.
func TestFetchHostKeyReturnsTheKeyTheServerPresents(t *testing.T) {
	isolate(t)
	for name, host := range map[string]ssh.Signer{
		"ed25519": newSigner(t), "ecdsa": newECDSASigner(t), "rsa": newRSASigner(t),
	} {
		t.Run(name, func(t *testing.T) {
			addr := serveSSH(t, host, acceptAnyKey())

			got, err := FetchHostKey(t.Context(), hostConfig(t, addr))
			if err != nil {
				t.Fatalf("FetchHostKey: %v", err)
			}
			if want := authorized(host.PublicKey()); got != want {
				t.Fatalf("FetchHostKey = %q, want %q", got, want)
			}
			if err := dialPinned(t, addr, got); err != nil {
				t.Fatalf("dial with the fetched key pinned: %v", err)
			}
		})
	}
}

// TestFetchHostKeyNeverAuthenticates: no credential is configured and every
// ambient one is in place; the server logs no authentication attempt, not
// even the "none" probe.
func TestFetchHostKeyNeverAuthenticates(t *testing.T) {
	isolate(t)
	t.Setenv(EnvPassword, "hunter2")
	_, stray, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serveAgent(t, stray)

	var attempts atomic.Int32
	scfg := acceptAnyKey()
	scfg.AuthLogCallback = func(ssh.ConnMetadata, string, error) { attempts.Add(1) }
	host := newSigner(t)
	handshook := make(chan struct{})
	addr := serveSSHNotify(t, host, scfg, func() { close(handshook) })

	if _, err := FetchHostKey(t.Context(), hostConfig(t, addr)); err != nil {
		t.Fatalf("FetchHostKey: %v", err)
	}
	select {
	case <-handshook:
	case <-time.After(cancelWait):
		t.Fatal("the server did not finish its handshake")
	}
	if n := attempts.Load(); n != 0 {
		t.Errorf("the server saw %d authentication attempts, want none", n)
	}
}

// TestFetchHostKeyPrefersEd25519: which key a server with several presents is up
// to the order the client asks in, and that order is fixed.
func TestFetchHostKeyPrefersEd25519(t *testing.T) {
	isolate(t)
	ed := newSigner(t)
	cfg := acceptAnyKey()
	cfg.AddHostKey(newRSASigner(t))
	cfg.AddHostKey(ed)
	addr := serveSSH(t, newECDSASigner(t), cfg)

	got, err := FetchHostKey(t.Context(), hostConfig(t, addr))
	if err != nil {
		t.Fatalf("FetchHostKey: %v", err)
	}
	if want := authorized(ed.PublicKey()); got != want {
		t.Errorf("FetchHostKey = %q, want the ed25519 key %q", got, want)
	}
}

func TestFetchHostKeyReturnsWhenTheContextEndsDuringTheHandshake(t *testing.T) {
	cfg, accepted := silentListener(t)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)

	start := time.Now()
	_, err := FetchHostKey(ctx, cfg)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchHostKey = %v, want an error matching context.Canceled", err)
	}
	if d := time.Since(start); d > cancelWait {
		t.Fatalf("FetchHostKey returned after %v, want within %v", d, cancelWait)
	}
	if accepted.Load() == 0 {
		t.Fatal("the listener saw no connection: the test never reached the handshake")
	}
}

func TestFetchHostKeyWithACancelledContextDoesNotConnect(t *testing.T) {
	cfg, accepted := silentListener(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := FetchHostKey(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchHostKey = %v, want an error matching context.Canceled", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := accepted.Load(); n != 0 {
		t.Fatalf("the listener saw %d connections, want none", n)
	}
}

func TestFetchHostKeyTimeoutBoundsAHandshakeWhoseContextNeverEnds(t *testing.T) {
	cfg, _ := silentListener(t)
	cfg.Timeout = 200 * time.Millisecond

	start := time.Now()
	if key, err := FetchHostKey(context.Background(), cfg); err == nil {
		t.Fatalf("FetchHostKey returned %q from a server that never answers", key)
	}
	if d := time.Since(start); d > cancelWait {
		t.Fatalf("FetchHostKey returned after %v, want within %v", d, cancelWait)
	}
}

func TestFingerprint(t *testing.T) {
	key := newSigner(t).PublicKey()

	got, err := Fingerprint(authorized(key) + " a comment")
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	if want := ssh.FingerprintSHA256(key); got != want {
		t.Errorf("Fingerprint = %q, want %q, what ssh-keygen -l prints", got, want)
	}
	if got, err := Fingerprint("example.com " + authorized(key)); err == nil {
		t.Errorf("Fingerprint of a known_hosts line = %q, want an error", got)
	}
}

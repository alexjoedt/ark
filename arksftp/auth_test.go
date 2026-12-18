package arksftp

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// isolate clears the ambient ssh environment so a developer's own agent, keys
// and password never leak into a test.
func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv(EnvPassword, "")
	t.Setenv(EnvKeyPassphrase, "")
}

// writeEncryptedIdentity writes a PEM key locked with passphrase and returns
// its path together with the matching signer.
//
//nolint:unparam // the passphrase is a fixture
func writeEncryptedIdentity(t *testing.T, passphrase string) (string, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	file := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write identity: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	return file, signer
}

// serveAgent starts an ssh-agent holding key on a unix socket and points
// SSH_AUTH_SOCK at it. The socket lives in a short temp dir because the path
// has to fit in a sockaddr_un.
func serveAgent(t *testing.T, key ed25519.PrivateKey) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ark") //nolint:usetesting // t.TempDir paths overflow sockaddr_un
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen %s: %v", sock, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: &key}); err != nil {
		t.Fatalf("add key: %v", err)
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = agent.ServeAgent(keyring, conn)
			}()
		}
	}()

	t.Setenv("SSH_AUTH_SOCK", sock)
}

// recorder is a server config that accepts one specific public key and
// remembers what the client offered.
type recorder struct {
	mu      sync.Mutex
	offered []string
}

func (r *recorder) config(accept ssh.PublicKey) *ssh.ServerConfig {
	return &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			r.mu.Lock()
			r.offered = append(r.offered, ssh.FingerprintSHA256(key))
			r.mu.Unlock()
			if accept != nil && string(key.Marshal()) == string(accept.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, ssh.ErrNoAuth
		},
	}
}

func (r *recorder) sawKey(key ssh.PublicKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	want := ssh.FingerprintSHA256(key)
	return slices.Contains(r.offered, want)
}

func TestAuthUsesTheAgent(t *testing.T) {
	isolate(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("public key: %v", err)
	}
	serveAgent(t, priv)

	rec := &recorder{}
	host := newSigner(t)
	addr := serveSSH(t, host, rec.config(signer))

	if err := dial(t, addr, writeKnownHosts(t, addr, host.PublicKey())); err != nil {
		t.Fatalf("dial with agent key: %v", err)
	}
	if !rec.sawKey(signer) {
		t.Error("the agent key was never offered")
	}
}

func TestAuthUsesAnEncryptedIdentityFile(t *testing.T) {
	isolate(t)
	file, signer := writeEncryptedIdentity(t, "correct horse")
	t.Setenv(EnvKeyPassphrase, "correct horse")

	rec := &recorder{}
	host := newSigner(t)
	addr := serveSSH(t, host, rec.config(signer.PublicKey()))

	cfg := Config{
		Host:           "127.0.0.1",
		User:           "ark",
		IdentityFile:   file,
		KnownHostsFile: writeKnownHosts(t, addr, host.PublicKey()),
	}
	sshCfg, chain, err := buildSSHConfig(cfg)
	if err != nil {
		t.Fatalf("buildSSHConfig: %v", err)
	}
	defer chain.close()

	conn, err := ssh.Dial("tcp", addr, sshCfg)
	if err != nil {
		t.Fatalf("dial with encrypted key: %v", err)
	}
	_ = conn.Close()
}

func TestAuthFallsBackToTheDefaultKeys(t *testing.T) {
	isolate(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	dir := filepath.Join(os.Getenv("HOME"), ".ssh")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "id_ed25519"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write identity: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}

	rec := &recorder{}
	host := newSigner(t)
	addr := serveSSH(t, host, rec.config(signer.PublicKey()))

	hostName, port := splitAddr(t, addr)
	sshCfg, chain, err := buildSSHConfig(Config{
		Host:           hostName,
		Port:           port,
		User:           "ark",
		KnownHostsFile: writeKnownHosts(t, addr, host.PublicKey()),
	})
	if err != nil {
		t.Fatalf("buildSSHConfig: %v", err)
	}
	defer chain.close()

	conn, err := ssh.Dial("tcp", addr, sshCfg)
	if err != nil {
		t.Fatalf("dial with default key: %v", err)
	}
	_ = conn.Close()
}

func TestAuthSkipsAnEncryptedDefaultKeyWithNoPassphrase(t *testing.T) {
	isolate(t)
	t.Setenv(EnvPassword, "hunter2")
	file, _ := writeEncryptedIdentity(t, "correct horse")
	dir := filepath.Join(os.Getenv("HOME"), ".ssh")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Rename(file, filepath.Join(dir, "id_ed25519")); err != nil {
		t.Fatalf("move identity: %v", err)
	}

	chain, err := buildAuthChain(Config{Host: "example.com"})
	if err != nil {
		t.Fatalf("an unusable default key blocked the password: %v", err)
	}
	defer chain.close()
	if !strings.Contains(chain.describe(), EnvKeyPassphrase) {
		t.Errorf("the skipped default key is not reported:\n%s", chain.describe())
	}
}

func TestAuthReportsAWrongPassphrase(t *testing.T) {
	isolate(t)
	file, _ := writeEncryptedIdentity(t, "correct horse")
	t.Setenv(EnvKeyPassphrase, "wrong")

	_, _, err := buildSSHConfig(Config{IdentityFile: file})
	if err == nil {
		t.Fatal("a wrong passphrase was accepted")
	}
	for _, want := range []string{file, EnvKeyPassphrase} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%v", want, err)
		}
	}
}

func TestAuthReportsAnEncryptedKeyWithNoPassphrase(t *testing.T) {
	isolate(t)
	file, _ := writeEncryptedIdentity(t, "correct horse")

	_, _, err := buildSSHConfig(Config{IdentityFile: file})
	if err == nil {
		t.Fatal("an encrypted key with no passphrase was accepted")
	}
	if !strings.Contains(err.Error(), EnvKeyPassphrase) {
		t.Errorf("error does not name the passphrase variable:\n%v", err)
	}
}

func TestAuthReportsNoUsableMethod(t *testing.T) {
	isolate(t)

	_, _, err := buildSSHConfig(Config{Host: "example.com"})
	if err == nil {
		t.Fatal("a config with no auth method was accepted")
	}
	for _, want := range []string{
		"SSH_AUTH_SOCK not set",
		"Config.IdentityFile not set",
		EnvPassword,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%v", want, err)
		}
	}
}

func TestAuthReportsWhichMethodsWereTried(t *testing.T) {
	isolate(t)
	t.Setenv(EnvPassword, "hunter2")
	file := writeIdentity(t)

	rec := &recorder{}
	hostKey := newSigner(t)
	addr := serveSSH(t, hostKey, rec.config(nil)) // rejects everything

	host, port := splitAddr(t, addr)
	_, err := New(t.Context(), Config{
		Host:           host,
		Port:           port,
		User:           "ark",
		IdentityFile:   file,
		KnownHostsFile: writeKnownHosts(t, addr, hostKey.PublicKey()),
	})
	if err == nil {
		t.Fatal("connected to a server that accepts nothing")
	}
	for _, want := range []string{
		"tried identity file " + file,
		EnvPassword,
		"skipped ssh-agent (SSH_AUTH_SOCK not set)",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%v", want, err)
		}
	}
}

func TestAuthKeepsSecretsOutOfConfig(t *testing.T) {
	isolate(t)
	t.Setenv(EnvPassword, "hunter2")

	chain, err := buildAuthChain(Config{})
	if err != nil {
		t.Fatalf("buildAuthChain: %v", err)
	}
	defer chain.close()

	if strings.Contains(chain.describe(), "hunter2") {
		t.Errorf("the password leaked into the chain description: %s", chain.describe())
	}
}

// A running agent whose keys the server refuses must not stop the identity
// file from being offered. macOS starts an agent per login session, so this
// is the default shape there.
func TestAuthFallsThroughAnAgentWithoutTheRightKey(t *testing.T) {
	isolate(t)
	_, stray, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	serveAgent(t, stray)
	file, signer := writeEncryptedIdentity(t, "correct horse")
	t.Setenv(EnvKeyPassphrase, "correct horse")

	rec := &recorder{}
	host := newSigner(t)
	addr := serveSSH(t, host, rec.config(signer.PublicKey()))

	h, port := splitAddr(t, addr)
	sshCfg, chain, err := buildSSHConfig(Config{
		Host:           h,
		Port:           port,
		User:           "ark",
		IdentityFile:   file,
		KnownHostsFile: writeKnownHosts(t, addr, host.PublicKey()),
	})
	if err != nil {
		t.Fatalf("buildSSHConfig: %v", err)
	}
	defer chain.close()

	conn, err := ssh.Dial("tcp", addr, sshCfg)
	if err != nil {
		t.Fatalf("dial past an agent with the wrong key: %v", err)
	}
	_ = conn.Close()
	if !rec.sawKey(signer.PublicKey()) {
		t.Error("the identity file key was never offered")
	}
}

// readFile returns the bytes of a key file a helper wrote.
func readFile(t *testing.T, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	return b
}

func TestAuthUsesTheIdentityFromMemory(t *testing.T) {
	isolate(t)
	pemKey := readFile(t, writeIdentity(t))
	signer, err := ssh.ParsePrivateKey(pemKey)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}

	rec := &recorder{}
	host := newSigner(t)
	addr := serveSSH(t, host, rec.config(signer.PublicKey()))

	h, port := splitAddr(t, addr)
	sshCfg, chain, err := buildSSHConfig(Config{
		Host:           h,
		Port:           port,
		User:           "ark",
		Identity:       pemKey,
		KnownHostsFile: writeKnownHosts(t, addr, host.PublicKey()),
	})
	if err != nil {
		t.Fatalf("buildSSHConfig: %v", err)
	}
	defer chain.close()

	conn, err := ssh.Dial("tcp", addr, sshCfg)
	if err != nil {
		t.Fatalf("dial with a key from memory: %v", err)
	}
	_ = conn.Close()
	if !rec.sawKey(signer.PublicKey()) {
		t.Error("the key from memory was never offered")
	}
}

// TestAuthWithAnIdentityFromMemoryOffersNothingElse has every ambient source
// in place: an agent with a key, a default key in ~/.ssh and a password. A
// server that refuses everything sees the key from Config.Identity and
// nothing more.
func TestAuthWithAnIdentityFromMemoryOffersNothingElse(t *testing.T) {
	isolate(t)
	t.Setenv(EnvPassword, "hunter2")
	_, stray, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	serveAgent(t, stray)
	dir := filepath.Join(os.Getenv("HOME"), ".ssh")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Rename(writeIdentity(t), filepath.Join(dir, "id_ed25519")); err != nil {
		t.Fatalf("move identity: %v", err)
	}
	pemKey := readFile(t, writeIdentity(t))
	signer, err := ssh.ParsePrivateKey(pemKey)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}

	rec := &recorder{}
	var password atomic.Bool
	scfg := rec.config(nil) // rejects everything
	scfg.PasswordCallback = func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
		password.Store(true)
		return nil, ssh.ErrNoAuth
	}
	host := newSigner(t)
	addr := serveSSH(t, host, scfg)

	h, port := splitAddr(t, addr)
	sshCfg, chain, err := buildSSHConfig(Config{
		Host:           h,
		Port:           port,
		User:           "ark",
		Identity:       pemKey,
		KnownHostsFile: writeKnownHosts(t, addr, host.PublicKey()),
	})
	if err != nil {
		t.Fatalf("buildSSHConfig: %v", err)
	}
	defer chain.close()

	if conn, err := ssh.Dial("tcp", addr, sshCfg); err == nil {
		_ = conn.Close()
		t.Fatal("connected to a server that accepts nothing")
	}
	want := []string{ssh.FingerprintSHA256(signer.PublicKey())}
	rec.mu.Lock()
	offered := slices.Compact(slices.Clone(rec.offered))
	rec.mu.Unlock()
	if !slices.Equal(offered, want) {
		t.Errorf("the server was offered the keys %v, want only the key from memory %v", offered, want)
	}
	if password.Load() {
		t.Errorf("the password from %s was offered", EnvPassword)
	}
	if got := chain.describe(); got != "tried Config.Identity" {
		t.Errorf("chain = %q, want only Config.Identity", got)
	}
}

func TestResolveLeavesTheSSHConfigKeyOutBesideAnIdentityFromMemory(t *testing.T) {
	got := resolve(Config{Host: "backup", Identity: []byte("key")}, fixture(t, aliasConfig))

	if got.IdentityFile != "" {
		t.Errorf("IdentityFile = %q, want none: Config.Identity is the only key", got.IdentityFile)
	}
	if got.Host != "storage.example.com" || got.Port != 2222 {
		t.Errorf("Host = %q, Port = %d, want the rest of the stanza applied", got.Host, got.Port)
	}
}

func TestAuthRefusesAnEncryptedIdentityFromMemory(t *testing.T) {
	isolate(t)
	file, _ := writeEncryptedIdentity(t, "correct horse")
	t.Setenv(EnvKeyPassphrase, "correct horse")

	_, _, err := buildSSHConfig(Config{Host: "example.com", Identity: readFile(t, file)})
	if err == nil {
		t.Fatal("an encrypted key from memory was accepted")
	}
	for _, want := range []string{"Config.Identity", "decrypt"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%v", want, err)
		}
	}
}

func TestAuthReportsAnUnusableIdentityFromMemory(t *testing.T) {
	isolate(t)
	t.Setenv(EnvPassword, "hunter2")

	_, _, err := buildSSHConfig(Config{Host: "example.com", Identity: []byte("not a key")})
	if err == nil {
		t.Fatal("bytes that are no key were accepted, or the password took their place")
	}
	if !strings.Contains(err.Error(), "Config.Identity") {
		t.Errorf("error does not name the field:\n%v", err)
	}
	if strings.Contains(err.Error(), "not a key") {
		t.Errorf("error echoes the bytes of the key:\n%v", err)
	}
}

// TestNewRefusesTheFileAndTheMemoryFormOfOneCredential: the two are no
// fallback for each other, and the refusal comes before any connection.
func TestNewRefusesTheFileAndTheMemoryFormOfOneCredential(t *testing.T) {
	base, accepted := silentListener(t)
	base.IdentityFile, base.InsecureIgnoreHostKey = "", false
	pemKey := readFile(t, writeIdentity(t))
	pinned := []string{authorized(newSigner(t).PublicKey())}

	for name, tc := range map[string]struct {
		change func(*Config)
		want   []string
	}{
		"key file and key": {
			func(c *Config) { c.Identity, c.IdentityFile, c.HostKeys = pemKey, writeIdentity(t), pinned },
			[]string{"Config.Identity", "IdentityFile"},
		},
		"pinned keys and known_hosts": {
			func(c *Config) { c.Identity, c.HostKeys, c.KnownHostsFile = pemKey, pinned, "/etc/known_hosts" },
			[]string{"Config.HostKeys", "KnownHostsFile"},
		},
		"pinned keys and no verification": {
			func(c *Config) { c.Identity, c.HostKeys, c.InsecureIgnoreHostKey = pemKey, pinned, true },
			[]string{"Config.HostKeys", "InsecureIgnoreHostKey"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			tc.change(&cfg)
			_, err := New(t.Context(), cfg)
			if err == nil {
				t.Fatal("New accepted both forms")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error is missing %q:\n%v", want, err)
				}
			}
		})
	}
	if n := accepted.Load(); n != 0 {
		t.Errorf("the listener saw %d connections, want none", n)
	}
}

// TestNewConnectsWithCredentialsFromMemoryAlone runs in an empty home
// directory with no agent: the key, the host key and the address all come
// from Config. serveSSH rejects every channel, so New gets past the host key
// check and the authentication and fails at the sftp subsystem.
func TestNewConnectsWithCredentialsFromMemoryAlone(t *testing.T) {
	isolate(t)
	pemKey := readFile(t, writeIdentity(t))
	signer, err := ssh.ParsePrivateKey(pemKey)
	if err != nil {
		t.Fatalf("parse key: %v", err)
	}
	rec := &recorder{}
	host := newSigner(t)
	addr := serveSSH(t, host, rec.config(signer.PublicKey()))

	h, port := splitAddr(t, addr)
	_, err = New(t.Context(), Config{
		Host:            h,
		Port:            port,
		User:            "ark",
		Path:            "/srv/ark",
		Identity:        pemKey,
		HostKeys:        []string{authorized(host.PublicKey())},
		IgnoreSSHConfig: true,
	})
	if err == nil || !strings.Contains(err.Error(), "open sftp subsystem") {
		t.Fatalf("New = %v, want it to fail only at the sftp subsystem", err)
	}
}

package arkuri

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arksftp"
)

// openLocal opens s and asserts it produced a local backend rooted at want.
func openLocal(t *testing.T, s, want string) {
	t.Helper()
	if err := os.MkdirAll(want, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := Open(t.Context(), s)
	if err != nil {
		t.Fatalf("Open(%q): %v", s, err)
	}
	t.Cleanup(func() { _ = b.Close() })

	local, ok := b.(*arklocal.Backend)
	if !ok {
		t.Fatalf("Open(%q) returned %T, want *arklocal.Backend", s, b)
	}
	probe := ark.Handle{Type: ark.SnapshotFile, Name: "probe"}
	if err := os.MkdirAll(filepath.Join(want, probe.Type.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(want, probe.Type.String(), probe.Name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := local.Stat(t.Context(), probe); err != nil {
		t.Errorf("Open(%q) is not rooted at %q: %v", s, want, err)
	}
}

func TestOpenBarePath(t *testing.T) {
	dir := t.TempDir()
	openLocal(t, dir, dir)
}

func TestOpenLocalURI(t *testing.T) {
	dir := t.TempDir()
	openLocal(t, "local://"+dir, dir)
}

func TestOpenPathWithAHash(t *testing.T) {
	dir := t.TempDir() + "/p#x"
	openLocal(t, dir, dir)
	escaped := t.TempDir()
	openLocal(t, "local://"+escaped+"/p%23x", escaped+"/p#x")
}

func TestOpenLocalPathWithAColon(t *testing.T) {
	t.Chdir(t.TempDir())
	abs := t.TempDir() + "/a:b"
	openLocal(t, abs, abs)
	openLocal(t, "./host:path", "./host:path")
}

func TestScpFormTouchesNoDisk(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, s := range []string{"host:/srv/ark", "host:path", "user@host:path"} {
		if _, ok := LocalPath(s); ok {
			t.Errorf("LocalPath(%q) ok, want false", s)
		}
		if b, err := Open(t.Context(), s); err == nil {
			_ = b.Close()
			t.Errorf("Open(%q) succeeded", s)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("working directory = %v, %v; want empty", entries, err)
	}
}

func TestOpenRelativePath(t *testing.T) {
	t.Chdir(t.TempDir())
	openLocal(t, "repo", "repo")
}

// sftpCfg parses an sftp URI without connecting to anything.
func sftpCfg(t *testing.T, s string) arksftp.Config {
	t.Helper()
	scheme, u, err := parse(s)
	if err != nil {
		t.Fatalf("parse(%q): %v", s, err)
	}
	if scheme != SchemeSFTP {
		t.Fatalf("scheme = %q, want %q", scheme, SchemeSFTP)
	}
	cfg, err := sftpConfig(u)
	if err != nil {
		t.Fatalf("sftpConfig(%q): %v", s, err)
	}
	return cfg
}

func TestSFTPURICarriesTheConnection(t *testing.T) {
	cfg := sftpCfg(t, "sftp://ark@storage.example.com:2222/srv/ark")

	if cfg.Host != "storage.example.com" {
		t.Errorf("Host = %q", cfg.Host)
	}
	if cfg.User != "ark" {
		t.Errorf("User = %q", cfg.User)
	}
	if cfg.Port != 2222 {
		t.Errorf("Port = %d", cfg.Port)
	}
	if cfg.Path != "/srv/ark" {
		t.Errorf("Path = %q", cfg.Path)
	}
}

func TestSFTPURILeavesAliasFieldsToSSHConfig(t *testing.T) {
	cfg := sftpCfg(t, "sftp://backup/srv/ark")

	if cfg.Host != "backup" {
		t.Errorf("Host = %q, want the alias", cfg.Host)
	}
	if cfg.User != "" || cfg.Port != 0 {
		t.Errorf("User = %q, Port = %d, want both zero so ssh_config decides", cfg.User, cfg.Port)
	}
}

func TestSFTPURIQueryParameters(t *testing.T) {
	cfg := sftpCfg(t, "sftp://ark@host/srv/ark?known_hosts=/etc/ark/known_hosts&identity=/keys/id&insecure=1")

	if cfg.KnownHostsFile != "/etc/ark/known_hosts" {
		t.Errorf("KnownHostsFile = %q", cfg.KnownHostsFile)
	}
	if cfg.IdentityFile != "/keys/id" {
		t.Errorf("IdentityFile = %q", cfg.IdentityFile)
	}
	if !cfg.InsecureIgnoreHostKey {
		t.Error("InsecureIgnoreHostKey = false, want true")
	}
}

func TestOpenRejects(t *testing.T) {
	tests := []struct {
		name string
		uri  string
		want string
	}{
		{"unknown scheme", "s3://bucket/prefix", `unsupported scheme "s3"`},
		{"unregistered s3", "s3:https://host/bucket/prefix", `unsupported scheme "s3"`},
		{"password in uri", "sftp://ark:hunter2@host/srv/ark", arksftp.EnvPassword},
		{"empty location", "", "empty repository location"},
		{"local with host", "local://host/srv/ark", "takes no host"},
		{"sftp without path", "sftp://host", "needs a repository path"},
		{"sftp without host", "sftp:///srv/ark", "needs a host"},
		{"bad insecure value", "sftp://host/srv/ark?insecure=maybe", "want 1 or 0"},
		{"scp form", "sftp:box:/home/ark-test", "not a URI"},
		{"scp form with user", "sftp:ark@box:srv/ark", "not a URI"},
		{"sftp without slashes", "sftp:/srv/ark", "not a URI"},
		{"local without slashes", "local:/srv/ark", "not a URI"},
		{"scp host and absolute path", "host:/srv/ark", "scp form"},
		{"scp host and relative path", "host:path", "scp form"},
		{"scp user host and path", "user@host:path", "scp form"},
		{"scp form with password", "ark:pw@box:srv", "scp form"},
		{"scp empty host", ":repo", "scp form"},
		{"scp ipv6 literal", "[::1]:/srv/ark", "scp form"},
		{"bad port", "sftp://host:x/srv/ark", "parse repository location"},
		{"unknown sftp parameter", "sftp://host/srv/ark?identty=/keys/id", `unknown query parameter "identty"`},
		{"local parameter", "local:///srv/ark?insecure=1", `unknown query parameter "insecure"`},
		{"local fragment", "local:///srv/ark#x", "takes no fragment"},
		{"local empty fragment", "local:///srv/ark#", "takes no fragment"},
		{"sftp fragment", "sftp://host/srv/ark#x", "takes no fragment"},
		{"sftp fragment after query", "sftp://host/srv/ark?insecure=1#x", "takes no fragment"},
		{"repeated sftp parameter", "sftp://host/srv/ark?insecure=1&insecure=0", `"insecure" given more than once`},
		{"semicolon pair", "sftp://host/srv/ark?insecure=1;x=y", "malformed query"},
		{"semicolon pair local", "local:///srv/ark?a=1;b", "malformed query"},
		{"bad escape in query", "sftp://host/srv/ark?identity=%zz", "malformed query"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := Open(t.Context(), tc.uri)
			if err == nil {
				_ = b.Close()
				t.Fatalf("Open(%q) succeeded", tc.uri)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error is missing %q:\n%v", tc.want, err)
			}
			if !errors.Is(err, ErrInvalidLocation) {
				t.Errorf("Open(%q) = %v, want ErrInvalidLocation", tc.uri, err)
			}
			if err := Check(tc.uri); !errors.Is(err, ErrInvalidLocation) {
				t.Errorf("Check(%q) = %v, want ErrInvalidLocation", tc.uri, err)
			}
		})
	}
}

func TestOpenHonoursACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := Open(ctx, t.TempDir()); err == nil {
		t.Fatal("Open ignored a cancelled context")
	}
}

// TestOpenNeverEchoesAPassword: a password in the URI is rejected with the
// variable to use instead, and no error quotes the URI back, well-formed or
// not.
func TestOpenNeverEchoesAPassword(t *testing.T) {
	for _, uri := range []string{
		"sftp://ark:hunter2@host/srv/ark",
		"sftp://ark:hunter2@host:notaport/srv/ark",
		"local://ark:hunter2@host/srv/ark",
		"ark:hunter2@host:srv/ark",
		"sftp:ark:hunter2@host:/srv/ark",
	} {
		b, err := Open(t.Context(), uri)
		if err == nil {
			_ = b.Close()
			t.Fatalf("Open(%q) succeeded", uri)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Open(%q) error quotes the password:\n%v", uri, err)
		}
	}
}

func TestOpenMissingLocalDirectoryCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if b, err := Open(t.Context(), "repo"); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			_ = b.Close()
		}
		t.Fatalf("Open of a missing dir = %v, want fs.ErrNotExist", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("working directory = %v, %v; want empty", entries, err)
	}
}

// TestSFTPConfigIsTheConfigOpenUses: the exported step gives what the parser
// behind Open gives, for a caller that adds its own credentials.
func TestSFTPConfigIsTheConfigOpenUses(t *testing.T) {
	const location = "sftp://ark@storage.example.com:2222/srv/ark?known_hosts=/etc/ark/known_hosts"

	got, err := SFTPConfig(location)
	if err != nil {
		t.Fatalf("SFTPConfig: %v", err)
	}
	want := arksftp.Config{
		Host: "storage.example.com", Port: 2222, User: "ark", Path: "/srv/ark",
		KnownHostsFile: "/etc/ark/known_hosts",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SFTPConfig = %+v, want %+v", got, want)
	}
	if viaOpen := sftpCfg(t, location); !reflect.DeepEqual(got, viaOpen) {
		t.Errorf("SFTPConfig = %+v, Open uses %+v", got, viaOpen)
	}
}

func TestSFTPConfigRejects(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"a local path", "/srv/ark", "not an sftp location"},
		{"a local uri", "local:///srv/ark", "not an sftp location"},
		{"another scheme", "s3:https://host/bucket", "not an sftp location"},
		{"empty", "", "empty repository location"},
		{"scp form", "box:/srv/ark", "scp form"},
		{"password in uri", "sftp://ark:hunter2@host/srv/ark", arksftp.EnvPassword},
		{"sftp without path", "sftp://host", "needs a repository path"},
		{"unknown parameter", "sftp://host/srv/ark?identty=/keys/id", `unknown query parameter "identty"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := SFTPConfig(tc.in)
			if !errors.Is(err, ErrInvalidLocation) {
				t.Fatalf("SFTPConfig(%q) = %v, want an error matching ErrInvalidLocation", tc.in, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error is missing %q:\n%v", tc.want, err)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("error echoes the password:\n%v", err)
			}
		})
	}
}

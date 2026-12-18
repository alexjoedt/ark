// Package arkuri opens an [ark.Backend] from a single configuration string.
//
// It knows local directories and sftp itself, so importing arkuri pulls
// [arklocal] and [arksftp] into a binary. Any other scheme reaches it through
// [Register], which a program calls once before it opens a location, so a
// backend in another module, such as arks3, needs no import here. Callers who
// construct backends directly do not need this package.
//
// Built-in forms:
//
//	/srv/ark                            a local directory
//	local:///srv/ark                    the same, written as a URI
//	sftp://host/srv/ark                 over SFTP
//	sftp://user@host:2222/srv/ark       over SFTP with user and port
//
// A location that starts with a registered scheme name and a colon, such as
// s3:https://host/bucket once "s3" is registered, goes whole to that scheme's
// [Scheme] functions.
//
// A colon before the first slash makes a location remote, so the scp form
// host:path is rejected; a local path with a colon writes it after a slash,
// such as ./host:path.
//
// Non-secret sftp options ride as query parameters: known_hosts, identity and
// insecure; any other parameter, and any parameter on local://, is refused.
// Secrets never appear in a URI; see [arksftp] for the environment variables
// that carry them. A program that keeps the SSH key itself turns the location
// into a configuration with [SFTPConfig], adds the key and calls
// [arksftp.New].
package arkuri

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arksftp"
)

// ErrInvalidLocation matches every error for a location string arkuri cannot
// use: an empty one, the scp form, an unknown scheme, a malformed URI, a
// missing host or path, or an unknown or invalid query parameter. [Open] and
// [Check] return it before any backend is touched.
var ErrInvalidLocation = errors.New("arkuri: invalid repository location")

// Supported URI schemes.
const (
	SchemeLocal = "local"
	SchemeSFTP  = "sftp"
)

// Scheme opens the locations of one registered scheme. Both functions get the
// whole location, scheme name included.
type Scheme struct {
	// Check returns an error for a location Open cannot use, without opening
	// anything. Its error must not echo the location, which may carry a
	// secret.
	Check func(location string) error
	// Open returns the backend for a location Check accepts.
	Open func(ctx context.Context, location string) (ark.Backend, error)
}

var (
	registryMu sync.RWMutex
	registry   = map[string]Scheme{}
)

// Register makes the locations that start with name and a colon open through
// s. It panics on a name that is not a URI scheme (a letter, then letters,
// digits, +, - or .), a nil Check or Open, a name registered before, and the
// built-in names local and sftp. Call it before the first
// [Open], [Check] or [LocalPath], typically from main.
func Register(name string, s Scheme) {
	switch {
	case !validScheme(name):
		panic("arkuri: Register with the invalid scheme name " + strconv.Quote(name))
	case name == SchemeLocal || name == SchemeSFTP:
		panic("arkuri: Register of the built-in scheme " + name)
	case s.Check == nil || s.Open == nil:
		panic("arkuri: Register of scheme " + name + " without Check or Open")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[name]; dup {
		panic("arkuri: Register called twice for scheme " + name)
	}
	registry[name] = s
}

// validScheme reports whether name is a URI scheme per RFC 3986: a letter,
// then letters, digits, +, - or .; so it holds no colon or slash.
func validScheme(name string) bool {
	for i, c := range name {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case i > 0 && ('0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return name != ""
}

// registered returns the scheme s starts with, if it is registered.
func registered(s string) (string, Scheme, bool) {
	name, _, ok := strings.Cut(s, ":")
	if !ok {
		return "", Scheme{}, false
	}
	registryMu.RLock()
	defer registryMu.RUnlock()
	sch, ok := registry[name]
	return name, sch, ok
}

// Option configures Open. No option exists yet; the parameter is there so one
// can be added without breaking a caller.
type Option func(*config)

type config struct{}

// Open resolves s to a backend. A string with no scheme is a local path.
// It creates no directory: a local path that does not exist is an error that
// wraps [fs.ErrNotExist]. The caller closes the returned backend.
func Open(ctx context.Context, s string, opts ...Option) (ark.Backend, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	loc, err := resolve(s)
	if err != nil {
		return nil, err
	}
	if loc.scheme != nil {
		return loc.scheme.Open(ctx, s)
	}
	if loc.sftp != nil {
		return arksftp.New(ctx, *loc.sftp)
	}
	return arklocal.New(loc.dir)
}

// LocalPath returns the directory s names when s is a local repository
// location, and false for any other scheme or an invalid s.
func LocalPath(s string) (string, bool) {
	loc, err := resolve(s)
	if err != nil || loc.sftp != nil || loc.scheme != nil {
		return "", false
	}
	return loc.dir, true
}

// Check returns the error Open gives for a location it cannot use, such as
// the scp form host:path or an unknown query parameter, without opening
// anything. Every such error matches [ErrInvalidLocation], including the
// error of a registered scheme's Check. It is the error
// Open gives for the location's form, not for a backend that fails to open:
// an unreachable host or an unreadable directory is found only by Open.
func Check(s string) error {
	_, err := resolve(s)
	return err
}

// SFTPConfig returns the [arksftp.Config] an sftp:// location names, the one
// [Open] connects with, without connecting. The caller can add to it what a
// location never carries, such as arksftp.Config.Identity and
// arksftp.Config.HostKeys, and hand it to [arksftp.New]. A location Open
// refuses and a location of another scheme are an error that matches
// [ErrInvalidLocation] and does not echo the location.
func SFTPConfig(location string) (arksftp.Config, error) {
	scheme, u, err := parse(location)
	if err != nil {
		return arksftp.Config{}, err
	}
	if scheme != SchemeSFTP {
		return arksftp.Config{}, invalidf("not an sftp location, write sftp://[user@]host[:port]/path")
	}
	return sftpConfig(u)
}

// location is a parsed repository location: a local directory, an sftp
// configuration when sftp is set, or a registered scheme when scheme is set.
type location struct {
	dir    string
	sftp   *arksftp.Config
	scheme *Scheme
}

// resolve parses s into the backend it names without touching it.
func resolve(s string) (location, error) {
	if _, sch, ok := registered(s); ok {
		if err := sch.Check(s); err != nil {
			return location{}, &invalidError{err}
		}
		return location{scheme: &sch}, nil
	}
	scheme, u, err := parse(s)
	if err != nil {
		return location{}, err
	}
	switch scheme {
	case SchemeLocal:
		dir, err := localPath(u, s)
		return location{dir: dir}, err
	case SchemeSFTP:
		cfg, err := sftpConfig(u)
		if err != nil {
			return location{}, err
		}
		return location{sftp: &cfg}, nil
	default:
		return location{}, unsupportedScheme(scheme)
	}
}

// invalidError is an error for a location arkuri cannot use; it matches its
// cause and [ErrInvalidLocation].
type invalidError struct{ err error }

func (e *invalidError) Error() string { return e.err.Error() }

func (e *invalidError) Unwrap() []error { return []error{e.err, ErrInvalidLocation} }

// invalidf formats an error that matches [ErrInvalidLocation]; %w wraps a
// cause as in [fmt.Errorf].
func invalidf(format string, args ...any) error {
	return &invalidError{fmt.Errorf("arkuri: "+format, args...)}
}

// checkQuery refuses a query parameter outside known, one given twice and a
// query [url.ParseQuery] rejects, such as a pair with a semicolon. u.Query
// would drop such a pair without a word and keep the first of a repeat.
func checkQuery(u *url.URL, known ...string) error {
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return invalidf("%s:// malformed query, a semicolon or a bad escape", u.Scheme)
	}
	for key, values := range query {
		if !slices.Contains(known, key) {
			return invalidf("%s:// unknown query parameter %q", u.Scheme, key)
		}
		if len(values) > 1 {
			return invalidf("%s:// query parameter %q given more than once", u.Scheme, key)
		}
	}
	return nil
}

// parse splits s into a scheme and, for URI forms, the parsed URL. A string
// that does not start with a known scheme is a local path and comes back with
// a nil URL.
func parse(s string) (string, *url.URL, error) {
	if s == "" {
		return "", nil, invalidf("empty repository location, %s", supportedForms())
	}
	if !hasScheme(s) {
		if err := schemeWithoutSlashes(s); err != nil {
			return "", nil, err
		}
		return SchemeLocal, nil, nil
	}

	u, err := url.Parse(s)
	if err != nil {
		// url.Error quotes the whole input, which may carry a password.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return "", nil, invalidf("parse repository location: %w", err)
	}
	if strings.Contains(s, "#") {
		return "", nil, invalidf("%s://: a URI takes no fragment, "+
			"write %%23 for a # in the path", u.Scheme)
	}
	if u.User != nil {
		if _, ok := u.User.Password(); ok {
			return "", nil, invalidf("%s://: a password must not appear in the URI, "+
				"set %s instead", u.Scheme, arksftp.EnvPassword)
		}
	}
	return u.Scheme, u, nil
}

// hasScheme reports whether s is a URI rather than a path.
func hasScheme(s string) bool { return strings.Contains(s, "://") }

// schemeWithoutSlashes rejects a known scheme written without "//", such as
// sftp:host:/path, and the scp form host:path, which would otherwise become a
// local directory named after the whole string. Like rsync, a colon before the
// first slash makes a location remote; a local path with a colon writes it
// after a slash, such as ./host:path. The errors never echo s, which may carry
// a password, and do not guess a rewrite: a relative scp path and an absolute
// sftp path name different directories.
func schemeWithoutSlashes(s string) error {
	if strings.HasPrefix(s, SchemeSFTP+":") || strings.HasPrefix(s, SchemeLocal+":") {
		return invalidf("not a URI, %s", supportedForms())
	}
	if host, _, ok := strings.Cut(s, ":"); ok && !strings.Contains(host, "/") {
		return invalidf("the location looks like an scp form, which is not supported: " +
			"write sftp://[user@]host/path, the path absolute on the server " +
			"(a local path with a colon needs a slash before it, such as ./name:x)")
	}
	return nil
}

// localPath returns the directory a local location points at. Without a URI,
// the whole string is the path.
func localPath(u *url.URL, s string) (string, error) {
	if u == nil {
		return s, nil
	}
	if u.Host != "" {
		return "", invalidf("local:// takes no host, write local:///%s", strings.TrimPrefix(u.Path, "/"))
	}
	if u.Path == "" {
		return "", invalidf("local:// needs a path, %s", supportedForms())
	}
	if err := checkQuery(u); err != nil {
		return "", err
	}
	return u.Path, nil
}

// sftpConfig maps an sftp URI onto an [arksftp.Config]. The host may be an
// ssh_config alias, so a missing user or port is left zero for arksftp to
// resolve.
func sftpConfig(u *url.URL) (arksftp.Config, error) {
	if u.Hostname() == "" {
		return arksftp.Config{}, invalidf("sftp:// needs a host, %s", supportedForms())
	}
	if u.Path == "" || u.Path == "/" {
		return arksftp.Config{}, invalidf("sftp:// needs a repository path, %s", supportedForms())
	}
	if err := checkQuery(u, "known_hosts", "identity", "insecure"); err != nil {
		return arksftp.Config{}, err
	}

	cfg := arksftp.Config{
		Host: u.Hostname(),
		Path: u.Path,
	}
	if u.User != nil {
		cfg.User = u.User.Username()
	}
	if p := u.Port(); p != "" {
		port, err := strconv.Atoi(p)
		if err != nil {
			return arksftp.Config{}, invalidf("sftp:// port %q: %w", p, err)
		}
		cfg.Port = port
	}

	q := u.Query()
	cfg.KnownHostsFile = q.Get("known_hosts")
	cfg.IdentityFile = q.Get("identity")
	if raw := q.Get("insecure"); raw != "" {
		insecure, err := strconv.ParseBool(raw)
		if err != nil {
			return arksftp.Config{}, invalidf("sftp:// insecure=%q: want 1 or 0, or true or false", raw)
		}
		cfg.InsecureIgnoreHostKey = insecure
	}

	return cfg, nil
}

// unsupportedScheme reports a scheme arkuri does not know.
func unsupportedScheme(scheme string) error {
	return invalidf("unsupported scheme %q, %s", scheme, supportedForms())
}

// supportedForms names the accepted spellings, for error messages.
func supportedForms() string {
	forms := "write /path, local:///path or sftp://[user@]host[:port]/path"
	registryMu.RLock()
	names := slices.Sorted(maps.Keys(registry))
	registryMu.RUnlock()
	if len(names) > 0 {
		forms += ", or start with " + strings.Join(names, ":, ") + ":"
	}
	return forms
}

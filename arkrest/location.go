package arkrest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/alexjoedt/ark"
)

// locationForm is the form a location takes, for error messages.
const locationForm = "rest:https://host[:port][/path] or rest:http://..."

// CheckLocation returns the error [Open] gives for a location of the form
// rest:https://host[:port][/path], or rest:http:// for plain HTTP, without
// opening anything. One trailing slash is dropped. An empty segment, a "." or
// ".." segment, a control character, a user or password, a query and a fragment
// are refused. No error holds the location, which may carry a secret.
func CheckLocation(location string) error {
	_, err := parseLocation(location)
	return err
}

// Open returns a [Backend] for a location [CheckLocation] accepts. The bearer
// token comes from the environment variable ARK_REST_TOKEN; the backend sends
// none when it is empty or unset. Like [New] it sends no request.
func Open(ctx context.Context, location string) (ark.Backend, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("arkrest: %w", err)
	}
	cfg, err := parseLocation(location)
	if err != nil {
		return nil, err
	}
	cfg.Token = os.Getenv("ARK_REST_TOKEN")
	return New(cfg)
}

// parseLocation turns a location into a Config without a token. Its errors
// never echo the location.
func parseLocation(location string) (Config, error) {
	rest, ok := strings.CutPrefix(location, "rest:")
	if !ok {
		return Config{}, fmt.Errorf("arkrest: not a rest location, write %s", locationForm)
	}
	scheme, rest, ok := strings.Cut(rest, "://")
	if !ok || (scheme != "https" && scheme != "http") {
		return Config{}, fmt.Errorf("arkrest: missing https:// or http:// after rest:, write %s", locationForm)
	}
	if strings.ContainsAny(rest, "?#") {
		return Config{}, errors.New("arkrest: a rest location takes no query and no fragment")
	}
	host, _, _ := strings.Cut(rest, "/")
	path := strings.TrimSuffix(rest[len(host):], "/")
	if strings.Contains(host, "@") {
		return Config{}, errors.New("arkrest: a rest location takes no user or password, " +
			"set ARK_REST_TOKEN for a token")
	}
	if u, err := url.Parse("//" + host); err != nil || u.Hostname() == "" {
		return Config{}, fmt.Errorf("arkrest: missing or invalid host, write %s", locationForm)
	}
	if path != "" {
		for seg := range strings.SplitSeq(path[1:], "/") {
			if err := checkSegment(seg); err != nil {
				return Config{}, fmt.Errorf("arkrest: path: %w", err)
			}
		}
	}
	base := scheme + "://" + host + path
	if _, err := url.Parse(base); err != nil {
		return Config{}, errors.New("arkrest: path: a line break, a tab or another control character is not allowed")
	}
	return Config{BaseURL: base}, nil
}

func checkSegment(seg string) error {
	plain, err := url.PathUnescape(seg)
	switch {
	case err != nil:
		return errors.New("a segment is not escaped correctly")
	case plain == "" || plain == "." || plain == "..":
		return errors.New("a segment is empty, \".\" or \"..\"")
	}
	return nil
}

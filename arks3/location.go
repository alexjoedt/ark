package arks3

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
const locationForm = "s3:https://host[:port]/bucket[/prefix] or s3:http://..."

// CheckLocation returns the error [Open] gives for a location of the form
// s3:https://host[:port]/bucket[/prefix], or s3:http:// for plain HTTP,
// without opening anything. The prefix is taken literally: one trailing slash
// is dropped, and an empty segment, a segment ark.CheckName refuses (such as
// "." or ".."), a user or password, a query and a fragment are refused.
func CheckLocation(location string) error {
	_, err := parseLocation(location)
	return err
}

// Open returns a Backend for a location CheckLocation accepts. The region
// comes from AWS_REGION, then AWS_DEFAULT_REGION, and is left to the store
// when both are empty; credentials come from the chain described in the
// package doc.
func Open(ctx context.Context, location string) (ark.Backend, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("arks3: %w", err)
	}
	cfg, err := parseLocation(location)
	if err != nil {
		return nil, err
	}
	cfg.Region = os.Getenv("AWS_REGION")
	if cfg.Region == "" {
		cfg.Region = os.Getenv("AWS_DEFAULT_REGION")
	}
	return New(ctx, cfg)
}

// parseLocation turns a location into a Config without credentials or
// region. Its errors never echo the location, which may carry a secret.
func parseLocation(location string) (Config, error) {
	rest, ok := strings.CutPrefix(location, "s3:")
	if !ok {
		return Config{}, fmt.Errorf("arks3: not an s3 location, write %s", locationForm)
	}
	var cfg Config
	switch {
	case strings.HasPrefix(rest, "https://"):
		rest = rest[len("https://"):]
	case strings.HasPrefix(rest, "http://"):
		rest = rest[len("http://"):]
		cfg.Insecure = true
	default:
		return Config{}, fmt.Errorf("arks3: missing https:// or http:// after s3:, write %s", locationForm)
	}
	if strings.ContainsAny(rest, "?#") {
		return Config{}, errors.New("arks3: an s3 location takes no query and no fragment")
	}
	host, path, _ := strings.Cut(rest, "/")
	if strings.Contains(host, "@") {
		return Config{}, errors.New("arks3: an s3 location takes no user or password, " +
			"set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY instead")
	}
	if u, err := url.Parse("//" + host); err != nil || u.Hostname() == "" {
		return Config{}, fmt.Errorf("arks3: missing or invalid host, write %s", locationForm)
	}
	cfg.Endpoint = host
	path = strings.TrimSuffix(path, "/")
	bucket, prefix, hasPrefix := strings.Cut(path, "/")
	if bucket == "" {
		return Config{}, fmt.Errorf("arks3: missing bucket, write %s", locationForm)
	}
	cfg.Bucket = bucket
	if hasPrefix {
		if err := checkSegments(prefix); err != nil {
			return Config{}, fmt.Errorf("arks3: prefix: %w", err)
		}
		cfg.Prefix = prefix
	}
	if err := checkConfig(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

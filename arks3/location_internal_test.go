package arks3

import (
	"strings"
	"testing"
)

func TestParseLocation(t *testing.T) {
	t.Parallel()
	accepted := []struct {
		in   string
		want Config
	}{
		{"s3:https://s3.example.com/bucket", Config{Endpoint: "s3.example.com", Bucket: "bucket"}},
		{"s3:https://s3.example.com/bucket/", Config{Endpoint: "s3.example.com", Bucket: "bucket"}},
		{"s3:https://s3.example.com/bucket/a/b", Config{Endpoint: "s3.example.com", Bucket: "bucket", Prefix: "a/b"}},
		{"s3:https://s3.example.com/bucket/a/b/", Config{Endpoint: "s3.example.com", Bucket: "bucket", Prefix: "a/b"}},
		{"s3:http://127.0.0.1:9000/bucket/repo", Config{
			Endpoint: "127.0.0.1:9000", Bucket: "bucket", Prefix: "repo", Insecure: true,
		}},
		{"s3:https://[::1]:9000/bucket", Config{Endpoint: "[::1]:9000", Bucket: "bucket"}},
		{"s3:https://h/bucket/a%20b", Config{Endpoint: "h", Bucket: "bucket", Prefix: "a%20b"}},
	}
	for _, tc := range accepted {
		got, err := parseLocation(tc.in)
		if err != nil {
			t.Errorf("%s: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.in, got, tc.want)
		}
	}

	refused := []string{
		"",
		"s3:",
		"s3://host/bucket",
		"s3:host/bucket",
		"s3:ftp://host/bucket",
		"https://host/bucket",
		"s3:https://user@host/bucket",
		"s3:https://user:secret@host/bucket",
		"s3:https://host/bucket?region=eu",
		"s3:https://host/bucket?",
		"s3:https://host/bucket#x",
		"s3:https://host",
		"s3:https://host/",
		"s3:https:///bucket",
		"s3:https://:9000/bucket",
		"s3:https://host//prefix",
		"s3:https://host/bucket//",
		"s3:https://host/bucket/a//b",
		"s3:https://host/bucket/.",
		"s3:https://host/bucket/..",
		"s3:https://host/bucket/a/../b",
		"s3:https://host/bucket/.hidden",
		`s3:https://host/bucket/a\b`,
		"s3:https://host/ab",
		"s3:https://host/../prefix",
	}
	for _, in := range refused {
		_, err := parseLocation(in)
		if err == nil {
			t.Errorf("%q: accepted", in)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: error echoes the location: %v", in, err)
		}
		if err := CheckLocation(in); err == nil {
			t.Errorf("%q: CheckLocation accepted", in)
		}
	}
}

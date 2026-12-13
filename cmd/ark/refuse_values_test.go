package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBadValuesExitUsage(t *testing.T) {
	dir := t.TempDir()
	// the repository does not exist: a refusal that opened it would exit 1
	missing := filepath.Join(dir, "none")
	profile := func(body string) string {
		f, err := os.CreateTemp(dir, "*.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(body); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return f.Name()
	}
	for _, tc := range []struct {
		name string
		env  string
		args []string
	}{
		{"concurrency 0", "", []string{"-r", missing, "--concurrency", "0", "snapshots"}},
		{"concurrency negative", "", []string{"-r", missing, "snapshots", "--concurrency", "-3"}},
		{"lock-wait negative", "", []string{"-r", missing, "--lock-wait", "-1s", "snapshots"}},
		{"stop-timeout negative", "", []string{"-r", missing, "docker", "backup", "--stop-timeout", "-5s", "v"}},
		{"restore stop-timeout negative", "", []string{
			"-r", missing, "docker", "restore", "--stop-timeout", "-5s", "abcd", "v",
		}},
		{"chunk-min 0", "", []string{"-r", missing, "init", "--chunk-min", "0"}},
		{"chunk-avg not a power of two", "", []string{"-r", missing, "init", "--chunk-avg", "3MiB"}},
		{"chunk-max too large", "", []string{"-r", missing, "init", "--chunk-max", "65MiB", "--chunk-avg", "1MiB"}},
		{"chunk-min above avg", "", []string{"-r", missing, "init", "--chunk-min", "2MiB"}},
		{"empty tag", "", []string{"-r", missing, "backup", "-t", "", dir}},
		{"empty tag in a list", "", []string{"-r", missing, "backup", "-t", "a,,b", dir}},
		{"snapshots empty tag", "", []string{"-r", missing, "snapshots", "-t", ""}},
		{"snapshots empty tag in a list", "", []string{"-r", missing, "snapshots", "-t", "a,,b"}},
		{"find empty tag", "", []string{"-r", missing, "find", "-t", "", "x"}},
		{"find empty tag in a list", "", []string{"-r", missing, "find", "-t", "a,,b", "x"}},
		{"forget empty tag", "", []string{"-r", missing, "forget", "-n", "-t", "", "--all"}},
		{"forget empty tag in a list", "", []string{"-r", missing, "forget", "-n", "-t", "a,,b", "--all"}},
		{"docker empty tag", "", []string{"-r", missing, "docker", "backup", "-t", "", "v"}},
		{"help topic", "", []string{"help", "nosuch"}},
		{"help flag topic", "", []string{"--help", "nosuch"}},
		{"group help topic", "", []string{"docker", "help", "nosuch"}},
		{"nested help topic", "", []string{"repair", "help", "nosuch"}},
		{"unknown scheme", "", []string{"-r", "ftp://h/p", "snapshots"}},
		{"sftp without host", "", []string{"-r", "sftp://", "snapshots"}},
		{"bad insecure", "", []string{"-r", "sftp://h/p?insecure=2", "snapshots"}},
		{"unknown sftp parameter", "", []string{"-r", "sftp://h/p?identty=/k", "snapshots"}},
		{"local parameter", "", []string{"-r", "local://" + missing + "?x=1", "init"}},
		{"env location", "ftp://h/p", []string{"snapshots"}},
		{"profile concurrency 0", "", []string{"-f", profile("repo: " + missing + "\nconcurrency: 0\n"), "snapshots"}},
		{"profile lock-wait negative", "", []string{"-f", profile("repo: " + missing + "\nlock-wait: -1s\n"), "snapshots"}},
		{"profile stop-timeout negative", "", []string{
			"-f", profile("repo: " + missing + "\nbackup:\n  volume: v\n  stop-timeout: -5s\n"), "docker", "backup",
		}},
		{"profile empty tag", "", []string{
			"-f", profile("repo: " + missing + "\nbackup:\n  path: " + dir + "\n  tag: ['']\n"), "backup",
		}},
		{"profile location", "", []string{"-f", profile("repo: sftp://h/p?foo=1\n"), "snapshots"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv("ARK_REPOSITORY", tc.env)
			}
			code, out := runCapture(t, append([]string{"--json"}, tc.args...)...)
			if code != 2 || !strings.Contains(out, `"code": "usage"`) {
				t.Fatalf("exit %d, want 2 with code usage: %s", code, out)
			}
			if _, err := os.Stat(missing); !os.IsNotExist(err) {
				t.Fatalf("the refusal wrote %s: %v", missing, err)
			}
		})
	}
}

func TestAcceptedEdgeValues(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "none")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"concurrency 1", []string{"--concurrency", "1", "snapshots"}},
		{"lock-wait 0", []string{"--lock-wait", "0", "snapshots"}},
		{"comma split tags", []string{"backup", "-t", "a,b", dir}},
		{"stop-timeout 0", []string{"docker", "backup", "--stop-timeout", "0", "v"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out := runCapture(t, append([]string{"-r", missing}, tc.args...)...)
			if code != 1 {
				t.Fatalf("exit %d, want 1 from the missing repository: %s", code, out)
			}
		})
	}
}

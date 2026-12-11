package main

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// onTerminal runs the CLI with stdin, stdout and stderr on a terminal of its
// own and returns what it wrote there and its exit code.
func onTerminal(t *testing.T, args ...string) (string, int) {
	t.Helper()
	master, tty := openPty(t)
	cmd := cliChild(t, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tty.Close() // the master reads EIO once the child is gone
	var seen strings.Builder
	buf := make([]byte, 4096)
	_ = master.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		n, err := master.Read(buf)
		seen.Write(buf[:n])
		if errors.Is(err, os.ErrDeadlineExceeded) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("ark %v still runs after 10s: %q", args, seen.String())
		}
		if err != nil {
			break
		}
	}
	code := waitCode(t, cmd.Wait())
	return seen.String(), code
}

// Text a repository carries reaches a terminal escaped, on stdout and on
// stderr, and a pipe or --json byte for byte.
//
// Escaping at print time only, with the library refusing no control character,
// is confirmed and frozen with the CLI contract.
func TestTerminalEscapesSnapshotText(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("ARK_REPOSITORY", "")
	evil := "evil\x1b]0;pwned\a\x1b[2J"
	esc := `evil\x1b]0;pwned\x07\x1b[2J`
	code, out := runCapture(t, "--json", "-r", repo, "backup", "--source", evil, "--host", evil,
		"--comment", evil, "--tag", "t\x1b[1m", t.TempDir())
	if code != 0 {
		t.Fatalf("backup exit %d: %s", code, out)
	}
	var snap struct {
		ID     string
		Source string `json:"source"`
	}
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{"snapshots"}, 0},
		{[]string{"inspect", snap.ID}, 0},
		{[]string{"forget", "--dry-run", snap.ID}, 0},
		{[]string{"inspect", evil}, -1},
	} {
		args := c.args
		got, code := onTerminal(t, append([]string{"-r", repo}, args...)...)
		if c.code == 0 && code != 0 || c.code != 0 && code == 0 {
			t.Errorf("%v: exit %d, output %q", args, code, got)
		}
		if strings.Contains(got, "\x1b]") || strings.Contains(got, "\x1b[2J") || strings.Contains(got, "\a") {
			t.Errorf("%v: raw control characters on the terminal: %q", args, got)
		}
		if !strings.Contains(got, esc) {
			t.Errorf("%v: no %q on the terminal: %q", args, esc, got)
		}
	}
}

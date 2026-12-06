//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// signalRepo is a repository with one snapshot of a 32 MiB file, which a
// backup cannot finish within the lock settle delay.
func signalRepo(t *testing.T) (repo, src, id string) {
	t.Helper()
	repo = initRepo(t)
	t.Setenv("ARK_REPOSITORY", "")
	src = t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "big"), []byte(randomBytes(t, 32<<20)), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := runCapture(t, "--json", "-r", repo, "backup", src)
	if code != 0 {
		t.Fatalf("backup exit %d: %s", code, out)
	}
	var snap struct{ ID string }
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatal(err)
	}
	return repo, src, snap.ID
}

// cliChild is the CLI in a process of its own, run by the test binary.
func cliChild(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
	cmd.Env = append(os.Environ(), envCLIChild+"=1")
	return cmd
}

// waitLock waits until the repository holds a lock: the child is mid-run.
func waitLock(t *testing.T, repo string) {
	t.Helper()
	for range 500 {
		if e, _ := os.ReadDir(filepath.Join(repo, "locks")); len(e) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the child took no lock within 5 s")
}

// exitCode waits for cmd; -1 means a signal killed it.
func exitCode(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	return waitCode(t, cmd.Wait())
}

// waitCode turns the error of cmd.Wait into the exit code.
func waitCode(t *testing.T, err error) int {
	t.Helper()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0
}

// assertReleased checks that no lock is left and prune takes the exclusive one.
func assertReleased(t *testing.T, repo string) {
	t.Helper()
	if e, _ := os.ReadDir(filepath.Join(repo, "locks")); len(e) > 0 {
		t.Fatalf("%d locks left", len(e))
	}
	if code, out := runCapture(t, "-r", repo, "prune", "--yes"); code != 0 {
		t.Fatalf("prune exit %d: %s", code, out)
	}
}

func TestSignalDuringBackup(t *testing.T) {
	repo, src, _ := signalRepo(t)
	// the hook keeps ark in its cleanup long enough for a second signal
	prof := writeProfile(t, t.TempDir(), "p", "repo: "+repo+"\nbackup:\n  path: "+src+"\n  run-finally: sleep 0.3\n")
	tests := []struct {
		name   string
		sig    syscall.Signal
		ignore bool // started as nohup starts it
		again  bool // the signal keeps coming while ark cleans up
		want   int
	}{
		{"SIGHUP stops it", syscall.SIGHUP, false, false, 1},
		// a dropped ssh session: the kernel signals the foreground job, the
		// shell its jobs
		{"SIGHUP twice stops it once", syscall.SIGHUP, false, true, 1},
		{"SIGHUP ignored under nohup", syscall.SIGHUP, true, false, 0},
		// a SIGPIPE from a socket or a pipe other than stdout and stderr
		// must not read as a closed output: the write error reports it
		{"SIGPIPE alone changes nothing", syscall.SIGPIPE, false, false, 0},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// new data per case: a run that only deduplicates could be
			// over before the signal goes out
			more := filepath.Join(src, "more"+strconv.Itoa(i))
			if err := os.WriteFile(more, []byte(randomBytes(t, 32<<20)), 0o644); err != nil {
				t.Fatal(err)
			}
			args := []string{"-q", "-f", prof, "backup"}
			cmd := cliChild(t, args...)
			if tt.ignore {
				nohup := []string{"-c", `trap "" HUP; exec "$0" "$@"`, os.Args[0]}
				cmd = exec.CommandContext(t.Context(), "sh", append(nohup, args...)...)
				cmd.Env = append(os.Environ(), envCLIChild+"=1")
			}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waitLock(t, repo)
			if err := cmd.Process.Signal(tt.sig); err != nil {
				t.Fatal(err)
			}
			for range 100 {
				if !tt.again {
					break
				}
				time.Sleep(time.Millisecond)
				_ = cmd.Process.Signal(tt.sig)
			}
			if got := exitCode(t, cmd); got != tt.want {
				t.Fatalf("exit %d, want %d: %s", got, tt.want, &stderr)
			}
			assertReleased(t, repo)
		})
	}
}

func TestClosedOutputPipe(t *testing.T) {
	repo, src, id := signalRepo(t)
	tests := []struct {
		name   string
		args   []string
		stderr bool // close stderr, not stdout
		read   int  // bytes read before the reader closes
	}{
		{"export | head -c 100", []string{"-r", repo, "export", id}, false, 100},
		{"ls | head -0", []string{"-r", repo, "ls", id}, false, 0},
		{"snapshots --json", []string{"--json", "-r", repo, "snapshots"}, false, 0},
		{"backup -v, stderr closed", []string{"-v", "-r", repo, "backup", src}, true, 0},
		{"--help", []string{"--help"}, false, 0},
		{"--version", []string{"--version"}, false, 0},
		{"backup --help", []string{"backup", "--help"}, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd := cliChild(t, tt.args...)
			var other strings.Builder
			if tt.stderr {
				cmd.Stdout, cmd.Stderr = io.Discard, w
			} else {
				cmd.Stdout, cmd.Stderr = w, &other
			}
			if tt.read == 0 {
				r.Close()
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			w.Close()
			if tt.read > 0 {
				if _, err := io.ReadFull(r, make([]byte, tt.read)); err != nil {
					t.Fatal(err)
				}
				r.Close()
			}
			if got := exitCode(t, cmd); got != 1 {
				t.Fatalf("exit %d, want 1: %s", got, &other)
			}
			if other.Len() > 0 {
				t.Fatalf("ark wrote to the open stream: %q", &other)
			}
			assertReleased(t, repo)
		})
	}
}

// A command that failed for a reason of its own keeps its exit code when the
// reader of its output is gone.
func TestClosedOutputPipeKeepsExitCode(t *testing.T) {
	repo, _, _ := signalRepo(t)
	packs, _ := filepath.Glob(filepath.Join(repo, "datapacks", "*", "*"))
	if len(packs) == 0 {
		t.Fatal("no data packs on disk")
	}
	for _, p := range packs {
		if err := os.WriteFile(p, []byte("garbage"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	// check lists the problems on stdout at its end, then returns exit 5
	cmd := cliChild(t, "-r", repo, "check")
	var stderr strings.Builder
	cmd.Stdout, cmd.Stderr = w, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if got := exitCode(t, cmd); got != 5 {
		t.Fatalf("exit %d, want 5: %s", got, &stderr)
	}
	if e, _ := os.ReadDir(filepath.Join(repo, "locks")); len(e) > 0 {
		t.Fatalf("%d locks left", len(e))
	}
}

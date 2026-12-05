package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openPty opens a pseudo terminal pair over /dev/ptmx, as a terminal emulator
// does. ioctls go through SyscallConn so the master stays in the poller and
// takes deadlines.
func openPty(t *testing.T) (master, tty *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo terminal: %v", err)
	}
	t.Cleanup(func() { master.Close() })
	var n uint32
	ctlErr := control(t, master, func(fd int) error {
		if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
			return err
		}
		n, err = unix.IoctlGetUint32(fd, unix.TIOCGPTN)
		return err
	})
	if ctlErr != nil {
		t.Fatalf("unlock pty: %v", ctlErr)
	}
	tty, err = os.OpenFile("/dev/pts/"+strconv.Itoa(int(n)), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tty.Close() })
	return master, tty
}

func control(t *testing.T, f *os.File, fn func(fd int) error) error {
	t.Helper()
	rc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var fnErr error
	if err := rc.Control(func(fd uintptr) { fnErr = fn(int(fd)) }); err != nil {
		t.Fatal(err)
	}
	return fnErr
}

// interruptAtPrompt runs the CLI on a terminal of its own, waits for want on
// it, types one Ctrl-C and returns the exit code. A CLI still running 5 s
// after the Ctrl-C fails the test.
func interruptAtPrompt(t *testing.T, want string, args ...string) (code int, tty *os.File) {
	t.Helper()
	master, tty := openPty(t)
	cmd := cliChild(t, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var seen strings.Builder
	buf := make([]byte, 256)
	_ = master.SetReadDeadline(time.Now().Add(10 * time.Second))
	for !strings.Contains(seen.String(), want) {
		n, err := master.Read(buf)
		seen.Write(buf[:n])
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("no %q on the terminal: %v\n%s", want, err, seen.String())
		}
	}
	if _, err := master.Write([]byte{0x03}); err != nil {
		t.Fatal(err)
	}
	// drain, so the CLI never blocks on a full terminal
	go func() {
		_ = master.SetReadDeadline(time.Time{})
		for {
			if _, err := master.Read(buf); err != nil {
				return
			}
		}
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return waitCode(t, err), tty
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("still running 5 s after one Ctrl-C at %q", want)
	}
	return 0, nil
}

func echoOn(t *testing.T, tty *os.File) bool {
	t.Helper()
	var tio *unix.Termios
	err := control(t, tty, func(fd int) (err error) {
		tio, err = unix.IoctlGetTermios(fd, unix.TCGETS)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tio.Lflag&unix.ECHO != 0
}

// A prompt that ends on a cancel leaves echo on and nothing reading the
// terminal: the next prompt gets the next line.
func TestPromptPasswordCancelled(t *testing.T) {
	master, tty := openPty(t)
	for name, ctx := range map[string]func() (context.Context, context.CancelFunc){
		"before the prompt": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, cancel
		},
		"at the prompt": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), 100*time.Millisecond)
		},
	} {
		ctx, cancel := ctx()
		_, err := promptPassword(ctx, tty, "")
		cancel()
		if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
			t.Fatalf("cancelled %s: err %v, want %v", name, err, ctx.Err())
		}
		if !echoOn(t, tty) {
			t.Fatalf("ECHO is off after a cancel %s", name)
		}
	}
	if _, err := master.WriteString("secret\n"); err != nil {
		t.Fatal(err)
	}
	pw, err := promptPassword(t.Context(), tty, "")
	if err != nil || pw != "secret" {
		t.Fatalf("prompt after the cancelled ones = %q, %v, want secret", pw, err)
	}
	if !echoOn(t, tty) {
		t.Error("ECHO is off after a password was read")
	}
}

func TestInterruptAtPasswordPrompt(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	t.Setenv("ARK_INSECURE_NO_PASSWORD", "")
	t.Setenv("ARK_PASSWORD", "")
	t.Setenv("ARK_PASSWORD_FILE", "")
	t.Setenv("ARK_PASSWORD_COMMAND", "")
	t.Setenv("ARK_REPOSITORY", "")
	code, tty := interruptAtPrompt(t, "password: ", "-r", repo, "init")
	if code != 1 {
		t.Errorf("exit %d after Ctrl-C, want 1", code)
	}
	if !echoOn(t, tty) {
		t.Error("ECHO is still off after Ctrl-C at the password prompt")
	}
	if _, err := os.Stat(filepath.Join(repo, "config")); err == nil {
		t.Error("init went on after Ctrl-C")
	}
}

func TestInterruptAtConfirm(t *testing.T) {
	repo, _, id := signalRepo(t)
	code, _ := interruptAtPrompt(t, "[y/N]: ", "-r", repo, "forget", id)
	if code != 1 {
		t.Errorf("exit %d after Ctrl-C, want 1", code)
	}
	_, out := runCapture(t, "--json", "-r", repo, "snapshots")
	var snaps []struct{ ID string }
	if err := json.Unmarshal([]byte(out), &snaps); err != nil {
		t.Fatalf("snapshots: %v: %s", err, out)
	}
	if len(snaps) != 1 || snaps[0].ID != id {
		t.Errorf("snapshots after Ctrl-C at the question = %+v, want only %s", snaps, id)
	}
	assertReleased(t, repo)
}

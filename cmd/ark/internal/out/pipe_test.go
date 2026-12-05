//go:build unix

package out

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
	"testing"
)

// closedPipe is the write end of a pipe whose reader is gone.
func closedPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	t.Cleanup(func() { w.Close() })
	return w
}

func TestPipeBrokenOnlyByStdStreams(t *testing.T) {
	// as run() does: the write returns EPIPE instead of the signal killing
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	calls := 0
	WatchPipe(func() { calls++ })

	// a backend connection or an export file is not the run's output
	if _, err := closedPipe(t).Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("other file: %v, want EPIPE", err)
	}
	if PipeBroken() || calls != 0 {
		t.Fatalf("other file marked the pipe broken (calls %d)", calls)
	}

	f := closedPipe(t)
	std := stdFile{&f}
	for range 2 {
		if _, err := std.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
			t.Fatalf("std stream: %v, want EPIPE", err)
		}
	}
	if !PipeBroken() || calls != 1 {
		t.Fatalf("broken %v, calls %d, want true and 1", PipeBroken(), calls)
	}

	WatchPipe(nil)
	if PipeBroken() {
		t.Fatal("WatchPipe kept the mark of the previous run")
	}
}

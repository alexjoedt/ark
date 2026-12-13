//go:build unix

package out

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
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
	std := stdFile{f: &f, sticky: true}
	for range 2 {
		if _, err := std.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
			t.Fatalf("std stream: %v, want EPIPE", err)
		}
	}
	if !PipeBroken() || calls != 1 {
		t.Fatalf("broken %v, calls %d, want true and 1", PipeBroken(), calls)
	}

	if err := StdoutError(); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("StdoutError = %v, want the EPIPE", err)
	}

	WatchPipe(nil)
	if PipeBroken() {
		t.Fatal("WatchPipe kept the mark of the previous run")
	}
	if err := StdoutError(); err != nil {
		t.Fatalf("WatchPipe kept the error of the previous run: %v", err)
	}
}

// A read that ends with ctx leaves nothing reading: the next one gets the line.
func TestReadLineEndsWithContext(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := ReadLine(ctx, r); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReadLine on a silent pipe: %v, want the deadline", err)
	}
	if _, err := w.WriteString("yes\nno\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := ReadLine(t.Context(), r); err != nil || line != "yes" {
		t.Fatalf("ReadLine after the cancelled one = %q, %v, want yes", line, err)
	}
}

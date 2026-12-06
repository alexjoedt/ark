package out

import (
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
)

// Stdout and Stderr write to [os.Stdout] and [os.Stderr] as they are at the
// time of the write. A write that fails with EPIPE, the reader of the pipe
// being gone, marks the run's pipe as broken; see WatchPipe.
var (
	Stdout io.Writer = stdFile{&os.Stdout}
	Stderr io.Writer = stdFile{&os.Stderr}
)

var pipe struct {
	mu      sync.Mutex
	broken  bool
	onBreak func()
}

// WatchPipe starts a run: it clears the broken mark and calls onBreak on
// the first EPIPE from Stdout or Stderr. An EPIPE from any other file is
// that file's error and marks nothing.
func WatchPipe(onBreak func()) {
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	pipe.broken, pipe.onBreak = false, onBreak
}

// PipeBroken reports whether Stdout or Stderr hit EPIPE since WatchPipe.
func PipeBroken() bool {
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	return pipe.broken
}

type stdFile struct{ f **os.File }

func (s stdFile) Write(b []byte) (int, error) {
	n, err := (*s.f).Write(b)
	if errors.Is(err, syscall.EPIPE) {
		pipe.mu.Lock()
		first := !pipe.broken
		pipe.broken = true
		fn := pipe.onBreak
		pipe.mu.Unlock()
		if first && fn != nil {
			fn()
		}
	}
	return n, err
}

package out

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
)

// ErrDeclined is returned by Confirm when the user answers no.
var ErrDeclined = errors.New("cancelled")

// Asks reports whether Confirm puts a question to the user: a terminal, no
// --yes and no --json.
func (p *Printer) Asks() bool { return !p.mode.Yes && !p.mode.JSON && p.tty }

// Confirm asks "<prompt> [y/N]" on a terminal and returns nil on yes. --yes
// skips the question. Without a terminal, or with --json, a missing --yes
// is a usage error: a script never hangs on a prompt. A cancelled ctx, as
// the first Ctrl-C, returns its error without waiting for the answer.
func (p *Printer) Confirm(ctx context.Context, prompt string) error {
	if p.mode.Yes {
		return nil
	}
	if !p.Asks() {
		return exitcode.Usagef("%s: confirmation needed, pass --yes", prompt)
	}
	fmt.Fprintf(p.stderr, "%s [y/N]: ", EscapeLines(prompt))
	answer, err := ReadLine(ctx, p.stdin)
	if ctxErr := ctx.Err(); ctxErr != nil {
		fmt.Fprintln(p.stderr)
		return fmt.Errorf("%s: %w", prompt, ctxErr)
	}
	if err != nil {
		return ErrDeclined
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	}
	return ErrDeclined
}

// ReadLine reads one line from r, without its line end. A terminal read does
// not return on SIGINT, so a file is read only once it has input: a done ctx
// ends the wait with its error and leaves nothing reading r. Input that ends
// without a line end is a line; no input at all is [io.EOF].
func ReadLine(ctx context.Context, r io.Reader) (string, error) {
	f, _ := r.(*os.File)
	var line []byte
	buf := make([]byte, 4096)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if f != nil {
			ready, err := hasInput(int(f.Fd()))
			if err != nil {
				return "", err
			}
			if !ready {
				continue
			}
		}
		n, err := r.Read(buf)
		if i := bytes.IndexByte(buf[:n], '\n'); i >= 0 {
			return string(append(line, buf[:i]...)), nil
		}
		line = append(line, buf[:n]...)
		if err != nil {
			if err == io.EOF && len(line) > 0 {
				return string(line), nil
			}
			return "", err
		}
	}
}

// hasInput waits up to 50 ms for fd to become readable. select, not poll,
// which macOS documents as not supporting devices. fd must be below
// FD_SETSIZE, as stdin is.
func hasInput(fd int) (bool, error) {
	var fds unix.FdSet
	fds.Set(fd)
	tv := unix.NsecToTimeval(int64(50 * time.Millisecond))
	n, err := unix.Select(fd+1, &fds, nil, nil, &tv)
	if err != nil && err != unix.EINTR {
		return false, fmt.Errorf("select: %w", err)
	}
	return n > 0, nil
}

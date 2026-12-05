package out

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"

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
	fmt.Fprintf(p.stderr, "%s [y/N]: ", prompt)
	answer, err := Await(ctx, func() (string, error) {
		return bufio.NewReader(p.stdin).ReadString('\n')
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		fmt.Fprintln(p.stderr)
		return ctxErr
	}
	if err != nil && answer == "" {
		return ErrDeclined
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	}
	return ErrDeclined
}

// Await runs read and returns its result, or ctx's error as soon as ctx is
// done. A terminal read does not return on SIGINT, so a prompt waits through
// Await; the abandoned read stays blocked until the process exits.
func Await[T any](ctx context.Context, read func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := read()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

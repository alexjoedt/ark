// Package out is the one place the CLI writes to. Machine output goes to
// stdout, everything a human reads while waiting goes to stderr, and the
// three modes --json, --verbose and --quiet decide what shows up at all.
package out

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"text/tabwriter"

	"golang.org/x/term"
)

// Mode holds the global output flags.
type Mode struct {
	JSON    bool
	Verbose bool
	Quiet   bool
	Yes     bool
}

// Printer renders for one command run.
type Printer struct {
	mode   Mode
	stdout io.Writer
	stderr io.Writer
	stdin  io.Reader
	tty    bool // stderr and stdin are terminals: prompts are allowed
	live   bool // stderr and stdout are terminals: the live display is allowed
	ttyOut bool // stdout is a terminal: results carry a label, cells are escaped
	ttyErr bool // stderr is a terminal: lines are escaped
	width  func() int
	block  atomic.Pointer[Progress] // the live block now drawn, if any
}

// New builds a Printer on the process streams.
func New(mode Mode) *Printer {
	p := NewWriter(mode, Stdout, Stderr, os.Stdin)
	p.tty = term.IsTerminal(int(os.Stderr.Fd())) && term.IsTerminal(int(os.Stdin.Fd()))
	p.ttyOut = term.IsTerminal(int(os.Stdout.Fd()))
	p.ttyErr = term.IsTerminal(int(os.Stderr.Fd()))
	p.live = p.ttyOut && p.ttyErr
	p.width = func() int {
		w, _, err := term.GetSize(int(os.Stderr.Fd()))
		if err != nil || w <= 0 {
			return 80
		}
		return w
	}
	return p
}

// NewWriter builds a Printer on explicit streams, with no terminal. Tests
// use it; SetTTY flips the terminal behaviour on.
func NewWriter(mode Mode, stdout, stderr io.Writer, stdin io.Reader) *Printer {
	return &Printer{mode: mode, stdout: stdout, stderr: stderr, stdin: stdin}
}

// SetTTY overrides terminal detection for prompts and the live display.
func (p *Printer) SetTTY(tty bool) { p.tty, p.live = tty, tty }

// Live reports whether operations render the live display: stderr and
// stdout are terminals and no --json, --verbose or --quiet is set.
func (p *Printer) Live() bool {
	return p.live && !p.mode.JSON && !p.mode.Verbose && !p.mode.Quiet
}

func (p *Printer) termWidth() int {
	if p.width == nil {
		return 80
	}
	return p.width()
}

// Mode returns the flags the Printer was built with.
func (p *Printer) Mode() Mode { return p.mode }

// JSON writes v indented to stdout.
func (p *Printer) JSON(v any) error {
	enc := json.NewEncoder(p.stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode json: %w", err)
	}
	return nil
}

// JSONLine writes v as one line to stdout, for streamed output.
func (p *Printer) JSONLine(v any) error {
	if err := json.NewEncoder(p.stdout).Encode(v); err != nil {
		return fmt.Errorf("encode json: %w", err)
	}
	return nil
}

// Infof writes a line to stderr unless --quiet or --json is set.
func (p *Printer) Infof(format string, args ...any) {
	if p.mode.Quiet || p.mode.JSON {
		return
	}
	p.errLinef(format, args...)
}

// Notef writes a line to stderr unless --quiet is set. Unlike Infof it
// also shows with --json: stdout stays untouched.
func (p *Printer) Notef(format string, args ...any) {
	if p.mode.Quiet {
		return
	}
	p.errLinef(format, args...)
}

// Warnf writes a line to stderr unless --quiet is set. Warnings are for
// humans and do not corrupt --json output on stdout.
func (p *Printer) Warnf(format string, args ...any) {
	p.Notef("warning: "+format, args...)
}

// WarnAlwaysf writes a warning line to stderr in every mode. It is for the
// warnings that explain a non-zero exit status, which --quiet must not hide.
func (p *Printer) WarnAlwaysf(format string, args ...any) {
	p.errLinef("warning: "+format, args...)
}

// errLinef writes a line to stderr, escaped per line on a terminal.
func (p *Printer) errLinef(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	if p.ttyErr {
		s = EscapeLines(s)
	}
	if pr := p.block.Load(); pr != nil {
		_, _ = pr.Write([]byte(s + "\n"))
		return
	}
	fmt.Fprintln(p.stderr, s)
}

// Linef writes a line of human output to stdout. Nothing is written with
// --json; the caller prints the JSON shape instead.
func (p *Printer) Linef(format string, args ...any) {
	if p.mode.JSON {
		return
	}
	fmt.Fprintf(p.stdout, format+"\n", args...)
}

// Result writes a command's result to stdout, "snapshot 01h..." on a
// terminal and the bare value otherwise, so $(ark backup .) captures the ID.
// Nothing is written with --json.
func (p *Printer) Result(label, value string) {
	if p.ttyOut {
		p.Linef("%s %s", label, value)
		return
	}
	p.Linef("%s", value)
}

// Table writes an aligned table to stdout, header first. An empty header
// renders a key-value block. On a terminal every cell goes through EscapeText.
func (p *Printer) Table(header []string, rows [][]string) {
	if p.mode.JSON {
		return
	}
	w := tabwriter.NewWriter(p.stdout, 0, 0, 2, ' ', 0)
	line := func(cells []string) {
		if p.ttyOut {
			cells = slices.Clone(cells)
			for i, c := range cells {
				cells[i] = EscapeText(c)
			}
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	if len(header) > 0 {
		line(header)
	}
	for _, r := range rows {
		line(r)
	}
	_ = w.Flush()
}

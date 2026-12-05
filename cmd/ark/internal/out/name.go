package out

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

// unsafeRune reports whether r can change how a terminal shows a name:
// a control or format character (bidi overrides, zero-width characters) or
// a line or paragraph separator.
func unsafeRune(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
}

// OddName reports whether a file name is not printable valid UTF-8: it holds
// bytes that are not UTF-8 or a character that unsafeRune rejects.
func OddName(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	return strings.ContainsFunc(s, unsafeRune)
}

// EscapeName returns s with every byte of an unsafe character or of invalid
// UTF-8 written as \xNN and every backslash doubled, so two different names
// never escape to the same text.
func EscapeName(s string) string {
	if !OddName(s) && !strings.Contains(s, `\`) {
		return s
	}
	return escape(s, true)
}

// EscapeText is EscapeName for text that is not a bare name, such as a table
// cell or a message that quotes names with %q: backslashes stay as they are,
// so text that is already quoted reads the same on a terminal and in a pipe.
func EscapeText(s string) string {
	if !OddName(s) {
		return s
	}
	return escape(s, false)
}

func escape(s string, doubleBackslash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\\' && doubleBackslash:
			b.WriteString(`\\`)
		case r == utf8.RuneError && n <= 1, unsafeRune(r):
			for _, c := range []byte(s[i : i+n]) {
				fmt.Fprintf(&b, `\x%02x`, c)
			}
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// EscapeLines is EscapeText on every line of s: a message of several lines
// keeps its line breaks.
func EscapeLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = EscapeText(l)
	}
	return strings.Join(lines, "\n")
}

// ErrText is s as stderr shows it: escaped per line when stderr is a
// terminal, the raw bytes otherwise.
func ErrText(s string) string {
	if term.IsTerminal(int(os.Stderr.Fd())) {
		return EscapeLines(s)
	}
	return s
}

// RawName is the base64 of a name that is not valid UTF-8, for the *_raw
// JSON fields, and empty for any other name: JSON carries a valid name
// without loss, control characters included.
func RawName(s string) string {
	if utf8.ValidString(s) {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// Name is s as the human output shows it: escaped on a terminal, the raw
// bytes in a pipe or file.
func (p *Printer) Name(s string) string {
	if p.ttyOut {
		return EscapeName(s)
	}
	return s
}

// Text is Name for a stdout line that is not a bare name, escaped with
// EscapeLines.
func (p *Printer) Text(s string) string {
	if p.ttyOut {
		return EscapeLines(s)
	}
	return s
}

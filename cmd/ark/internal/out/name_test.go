package out

import (
	"strings"
	"testing"

	"github.com/alexjoedt/ark"
)

func TestEscapeName(t *testing.T) {
	for in, want := range map[string]string{
		"plain.txt": "plain.txt",
		"dir/ü 日本":  "dir/ü 日本",
		`a\x41`:     `a\\x41`,
		"a\xffb":    `a\xffb`,
		// A source name is held as its bytes, never in the stored form, so a
		// terminal shows it escaped once.
		"/srv/d\xe9": `/srv/d\xe9`,
		"a\x1b[2Jb":  `a\x1b[2Jb`,
		"a\nb\\":     `a\x0ab\\`,
		"\u0085":     `\xc2\x85`,
		"x\x7f":      `x\x7f`,
		"\xe6\x97":   `\xe6\x97`,
		"a\u202Eb":   `a\xe2\x80\xaeb`,
		"a\u200Bb":   `a\xe2\x80\x8bb`,
		"a\u2028b":   `a\xe2\x80\xa8b`,
	} {
		if got := EscapeName(in); got != want {
			t.Errorf("EscapeName(%q) = %q, want %q", in, got, want)
		}
	}
	if RawName("plain") != "" || RawName("a\tb") != "" || RawName("a\xff") != "Yf8=" {
		t.Errorf("RawName: %q %q %q", RawName("plain"), RawName("a\tb"), RawName("a\xff"))
	}
	p := &Printer{ttyOut: true}
	if got := p.Name("a\xff"); got != `a\xff` {
		t.Errorf("terminal Name = %q", got)
	}
	p.ttyOut = false
	if got := p.Name("a\xff"); got != "a\xff" {
		t.Errorf("pipe Name = %q", got)
	}
}

// Repository text reaches a terminal escaped and a pipe or --json exact:
// table cells on stdout, every stderr line, each line of a multi-line one.
func TestTerminalEscapesRepositoryText(t *testing.T) {
	evil := "evil\x1b]0;pwned\a\x1b[2J"
	esc := `evil\x1b]0;pwned\x07\x1b[2J`
	for _, tty := range []bool{true, false} {
		p, so, se := newTest(Mode{}, "")
		p.ttyOut, p.ttyErr = tty, tty
		p.Table([]string{"SOURCE", "TAGS"}, [][]string{{evil, "a\tb"}})
		p.Notef("note %s", evil)
		p.Warnf("first %s\nsecond %s", evil, evil)
		p.Infof("info %s", evil)
		wantErr := "note " + evil + "\nwarning: first " + evil + "\nsecond " + evil + "\ninfo " + evil + "\n"
		if tty {
			wantOut := "SOURCE                       TAGS\n" + esc + "  a\\x09b\n"
			if so.String() != wantOut {
				t.Errorf("terminal stdout = %q, want %q", so.String(), wantOut)
			}
			wantErr = "note " + esc + "\nwarning: first " + esc + "\nsecond " + esc + "\ninfo " + esc + "\n"
		}
		if !tty && !strings.Contains(so.String(), evil) {
			t.Errorf("pipe stdout = %q, want the raw %q", so.String(), evil)
		}
		if se.String() != wantErr {
			t.Errorf("tty %v: stderr = %q, want %q", tty, se.String(), wantErr)
		}
	}

	p, so, _ := newTest(Mode{JSON: true}, "")
	p.ttyOut, p.ttyErr = true, true
	p.Table(nil, [][]string{{evil}})
	if err := p.JSON(map[string]string{"source": evil}); err != nil {
		t.Fatal(err)
	}
	if want := "{\n  \"source\": \"evil\\u001b]0;pwned\\u0007\\u001b[2J\"\n}\n"; so.String() != want {
		t.Errorf("json stdout = %q, want %q", so.String(), want)
	}
}

// Text that is not a bare name keeps its backslashes on a terminal: a message
// that quotes a name with %q and a table cell holding a configured pattern
// read the same as in a pipe. Bare names, verbose paths included, still double
// them, and every unsafe character is escaped in all three.
func TestTerminalKeepsBackslashesInText(t *testing.T) {
	rlo := string(rune(0x202e))
	p, so, se := newTest(Mode{Verbose: true}, "")
	p.ttyOut, p.ttyErr = true, true
	p.Table([]string{"KEY", "VALUE"}, [][]string{{"exclude", `*\.tmp`}, {"rlo", "a" + rlo + "b"}})
	p.Warnf("tree: entry %q: broken", "a\x1bb\"c")
	p.Linef("%s", p.Text(`entry "a\\b"`+"\x1b"))
	ev := ark.ProgressEvent{Phase: ark.PhaseStore, CurrentPath: "invoice" + rlo + "gpj.exe", FilesDone: 1}
	p.Progress("restore").Func()(ev)

	wantOut := "KEY      VALUE\nexclude  *\\.tmp\nrlo      a\\xe2\\x80\\xaeb\n" + `entry "a\\b"\x1b` + "\n"
	if so.String() != wantOut {
		t.Errorf("stdout = %q, want %q", so.String(), wantOut)
	}
	wantErr := `warning: tree: entry "a\x1bb\"c": broken` + "\n" + `store invoice\xe2\x80\xaegpj.exe` + "\n"
	if se.String() != wantErr {
		t.Errorf("stderr = %q, want %q", se.String(), wantErr)
	}
	if got := EscapeName(`a\b`); got != `a\\b` {
		t.Errorf("EscapeName = %q, want doubled backslash", got)
	}
}

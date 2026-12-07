package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/alexjoedt/ark/internal/v1fixture"
)

// The fixture repository holds entries with an extra field, as a later build
// stores them. Every command reads the snapshot as before, only debug node
// shows a pair, and ls, find and export show none.
func TestOnlyDebugNodeShowsTheExtraFieldOfTheFixture(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../../"+v1fixture.DirNoPassword)); err != nil {
		t.Fatal(err)
	}
	code, out, logs := runCaptureAll(t, "--json", "-r", dir, "snapshots", "--source", "/srv/fixture")
	var snaps []struct{ ID string }
	if err := json.Unmarshal([]byte(out), &snaps); code != 0 || err != nil || len(snaps) != 2 {
		t.Fatalf("snapshots: exit %d, %v, %s%s", code, err, out, logs)
	}
	id := snaps[0].ID
	// base64 of v1fixture.ExtraNote, as a JSON output would carry a value.
	const noteBase64 = "d2hhdCBhIGxhdGVyIGJ1aWxkIGtlZXBzIGZvciBpdHNlbGY="

	node := ""
	for _, args := range [][]string{
		{"ls", id}, {"ls", "-l", id}, {"--json", "ls", id}, {"--json", "ls", id, "docs"},
		{"find", "readme.txt"}, {"--json", "find", "readme.txt"}, {"-v", "ls", id},
		{"export", id}, {"debug", "node", id, "docs"},
	} {
		code, out, logs := runCaptureAll(t, append([]string{"-r", dir}, args...)...)
		if code != 0 || out == "" {
			t.Fatalf("ark %v: exit %d, stderr %s", args, code, logs)
		}
		if args[0] == "debug" {
			node = out
			continue
		}
		for _, mark := range []string{"fixture/note", v1fixture.ExtraNote, noteBase64} {
			if strings.Contains(out, mark) || strings.Contains(logs, mark) {
				t.Errorf("ark %v shows %q of an extra pair", args, mark)
			}
		}
		if strings.Contains(logs, "level=WARN") || strings.Contains(logs, "level=ERROR") {
			t.Errorf("ark %v warns: %s", args, logs)
		}
	}
	if !strings.Contains(node, `"key": "fixture/note"`) || !strings.Contains(node, `"value": "`+noteBase64+`"`) {
		t.Errorf("debug node shows no extra pair of docs/readme.txt:\n%s", node)
	}
}

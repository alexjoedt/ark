package ark_test

import (
	"testing"

	"github.com/alexjoedt/ark"
)

func TestParseStoredStringInvertsStoredString(t *testing.T) {
	for _, raw := range []string{"bad\xff.txt", "hex:foo", "hex:", "plain.txt", "héllo", ""} {
		got, err := ark.ParseStoredString(ark.StoredString(raw))
		if err != nil || got != raw {
			t.Errorf("ParseStoredString(StoredString(%q)) = %q, %v", raw, got, err)
		}
	}
	for _, bad := range []string{"hex:64E9", "hex:e", "hex:c3a9", "hex:zz", "hex:"} {
		if got, err := ark.ParseStoredString(bad); err == nil {
			t.Errorf("ParseStoredString(%q) = %q, want an error", bad, got)
		}
	}
}

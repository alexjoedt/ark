package ark

import (
	"math"
	"testing"
	"time"
)

func TestDebugEntryShowsTheStoredValueOfNoMtime(t *testing.T) {
	t.Parallel()
	if got := newDebugEntry(treeEntry{Name: "f", Type: FileTypeRegular}).MtimeNs; got != math.MinInt64 {
		t.Errorf("mtime_ns of an entry without an mtime = %d, want %d", got, int64(math.MinInt64))
	}
	early := treeEntry{Name: "f", Type: FileTypeRegular, ModTime: time.Date(1600, 1, 1, 0, 0, 0, 0, time.UTC)}
	if got := newDebugEntry(early).MtimeNs; got != math.MinInt64+1 {
		t.Errorf("mtime_ns of an entry of the year 1600 = %d, want %d", got, int64(math.MinInt64+1))
	}
}

package ark

import "testing"

// TestPruneLeavesAtMostFivePercentUnused: a data pack of 100 bytes whose
// unreferenced bytes are 5 is kept, one with 6 is repacked.
func TestPruneLeavesAtMostFivePercentUnused(t *testing.T) {
	for unreferenced, want := range map[int64]struct{ repacked, unused int64 }{
		5: {0, 5},
		6: {94, 0},
	} {
		plan := &prunePlan{
			store: &objectStore{space: &packSpace{blobs: BlobFile}},
			use:   []packUse{{bytes: 100, unreferenced: unreferenced, live: 100 - unreferenced, stored: true}},
		}
		repacked, unused := chooseRepacks([]*prunePlan{plan})
		if repacked != want.repacked || unused != want.unused {
			t.Errorf("%d of 100 bytes unreferenced: repacked %d, unused %d, want %d, %d",
				unreferenced, repacked, unused, want.repacked, want.unused)
		}
	}
}

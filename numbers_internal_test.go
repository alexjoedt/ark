package ark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// setNumber returns the JSON object data with the number of key replaced by
// the text value, which a round trip through a Go value could not carry.
func setNumber(t *testing.T, data []byte, key, value string) []byte {
	t.Helper()
	re := regexp.MustCompile(`"` + key + `":[^,}]+`)
	if len(re.FindAll(data, -1)) != 1 {
		t.Fatalf("%s holds %q %d times, want once", data, key, len(re.FindAll(data, -1)))
	}
	return re.ReplaceAll(data, []byte(`"`+key+`":`+value))
}

// TestFormatPageGivesEveryNumberARange fails when a stored JSON number has a
// type as wide as the machine word, so that a 32-bit build reads another
// range than a 64-bit one, or when its row of docs/format.md names no range
// or one the type cannot hold.
func TestFormatPageGivesEveryNumberARange(t *testing.T) {
	page, err := os.ReadFile("docs/format.md")
	if err != nil {
		t.Fatalf("read docs/format.md: %v", err)
	}
	for section, v := range documentedObjects {
		_, table, _ := strings.Cut(string(page), "\n### "+section+"\n")
		table, _, _ = strings.Cut(table, "\n#")
		typ := reflect.TypeOf(v)
		for f := range typ.Fields() {
			key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			who := fmt.Sprintf("%s.%s (%q)", typ.Name(), f.Name, key)
			signed := f.Type.Kind() >= reflect.Int && f.Type.Kind() <= reflect.Int64
			switch {
			case f.Type.Kind() == reflect.Int, f.Type.Kind() == reflect.Uint, f.Type.Kind() == reflect.Uintptr:
				t.Errorf("%s is a %s, whose width follows the build", who, f.Type.Kind())
				continue
			case !signed && (f.Type.Kind() < reflect.Uint || f.Type.Kind() > reflect.Uint64):
				continue // not a number
			}
			rowRE := regexp.MustCompile("(?m)^\\| `" + key + "` \\| number, (\\d+) to (\\d+) \\|")
			row := rowRE.FindStringSubmatch(table)
			if row == nil {
				t.Errorf("%s: its row under %q gives no range as \"number, A to B\"", who, section)
				continue
			}
			hi, err := strconv.ParseUint(row[2], 10, 64)
			zero := reflect.New(f.Type).Elem()
			over := zero.OverflowUint
			if signed {
				over = func(n uint64) bool { return n > 1<<63-1 || zero.OverflowInt(int64(n)) }
			}
			if err != nil || over(hi) {
				t.Errorf("%s: a %s does not hold the %s its row allows", who, f.Type.Kind(), row[2])
			}
		}
	}
}

// A lock a 64-bit build wrote for a holder with ids above 2^31 conflicts on
// every build: read into an int, a 32-bit build could not decode it and
// passed it over.
func TestLockWithIDsAbove31BitsConflicts(t *testing.T) {
	ctx := context.Background()
	repo, _, clock := lockRepo(t)

	body := fmt.Sprintf(`{"time":%q,"exclusive":true,"hostname":"elsewhere.example","username":"operator",`+
		`"pid":3000000000,"uid":3000000000,"gid":3000000000}`, clock.now.Format(time.RFC3339Nano))
	h := Handle{Type: LockFile, Name: "00000000000000000000000000"}
	if err := repo.putSealed(ctx, h, []byte(body)); err != nil {
		t.Fatalf("putSealed: %v", err)
	}

	for _, exclusive := range []bool{false, true} {
		if _, _, err := repo.acquire(ctx, exclusive, accessWrite); !errors.Is(err, ErrRepoLocked) {
			t.Errorf("acquire(exclusive=%v) = %v, want ErrRepoLocked", exclusive, err)
		}
	}
	l, err := repo.loadLock(ctx, h.Name)
	if err != nil {
		t.Fatalf("loadLock: %v", err)
	}
	if l.PID != 3000000000 || l.UID != 3000000000 || l.GID != 3000000000 {
		t.Errorf("lock read as pid %d uid %d gid %d, want 3000000000 each", l.PID, l.UID, l.GID)
	}
	locks, err := repo.Locks(ctx)
	if err != nil || len(locks) != 1 || locks[0].PID != 3000000000 {
		t.Errorf("Locks = %+v, %v, want the one lock with pid 3000000000", locks, err)
	}
}

func TestLockNumberOutsideItsRangeDoesNotDecode(t *testing.T) {
	ctx := context.Background()
	repo, _, clock := lockRepo(t)
	good, err := json.Marshal(lockObject{Time: clock.now, Exclusive: true, PID: 1, UID: 2, GID: 3})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"pid": "4294967296", "uid": "-1", "gid": "1.5", "pid ": "1e3", "uid ": "1000.0", "gid ": "-0",
	}
	for key, value := range cases {
		key = strings.TrimSpace(key)
		t.Run(key+" "+value, func(t *testing.T) {
			h := Handle{Type: LockFile, Name: "crafted"}
			if err := repo.putSealed(ctx, h, setNumber(t, good, key, value)); err != nil {
				t.Fatalf("putSealed: %v", err)
			}
			if _, err := repo.loadLock(ctx, h.Name); !errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("loadLock = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

// numbersRepo returns a repository with one snapshot and its manifest JSON.
func numbersRepo(t *testing.T) (*Repository, SnapshotID, []byte) {
	t.Helper()
	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	snap, err := repo.Backup(ctx, NewStreamSource("f", strings.NewReader("content")))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	m, err := repo.loadManifest(ctx, snap.ID)
	if err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return repo, snap.ID, data
}

// A manifest with a counter above 2^31 and a size above 2^53 lists with both
// values exact on every build.
func TestManifestWithLargeNumbersLists(t *testing.T) {
	ctx := context.Background()
	repo, id, data := numbersRepo(t)
	const chunks, size int64 = 3000000000, 1<<53 + 1
	data = setNumber(t, data, "chunks_total", "3000000000")
	data = setNumber(t, data, "total_size", "9007199254740993")
	if err := repo.putSealed(ctx, Handle{Type: SnapshotFile, Name: string(id)}, data); err != nil {
		t.Fatalf("putSealed: %v", err)
	}

	snaps, err := repo.Snapshots(ctx, SnapshotFilter{})
	if err != nil || len(snaps) != 1 {
		t.Fatalf("Snapshots = %d snapshots, %v, want the one", len(snaps), err)
	}
	st := snaps[0].Stats
	if st.ChunksTotal != chunks || st.TotalSize != size {
		t.Errorf("listed chunks_total %d and total_size %d, want %d and %d", st.ChunksTotal, st.TotalSize, chunks, size)
	}
	// The public JSON form keeps them too.
	out, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var back SnapshotStats
	if err := json.Unmarshal(out, &back); err != nil || back.ChunksTotal != chunks || back.TotalSize != size {
		t.Errorf("stats JSON %s read back as %d and %d, %v", out, back.ChunksTotal, back.TotalSize, err)
	}
}

func TestManifestNumberOutsideItsRangeDoesNotDecode(t *testing.T) {
	ctx := context.Background()
	repo, id, good := numbersRepo(t)
	h := Handle{Type: SnapshotFile, Name: string(id)}
	cases := map[string]string{
		"chunks_total": "-1", "total_files": "9223372036854775808", "total_size": "1.5", "chunks_new": "1e3",
		"stored_size": "-9223372036854775808", "version": "4294967297", "total_dirs": "1.0",
	}
	for key, value := range cases {
		t.Run(key+" "+value, func(t *testing.T) {
			if err := repo.putSealed(ctx, h, setNumber(t, good, key, value)); err != nil {
				t.Fatalf("putSealed: %v", err)
			}
			_, err := repo.loadManifest(ctx, id)
			if !errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrCorruptManifest) {
				t.Errorf("loadManifest = %v, want ErrUnsupportedFormat", err)
			}
			if _, err := parseArchiveMetadata(setNumber(t, good, key, value)); err == nil {
				t.Error("parseArchiveMetadata read the manifest")
			}
		})
	}
	// The one spelling ark reads beyond what a writer writes.
	if err := repo.putSealed(ctx, h, setNumber(t, good, "skipped", "-0")); err != nil {
		t.Fatalf("putSealed: %v", err)
	}
	if m, err := repo.loadManifest(ctx, id); err != nil || m.Stats.Skipped != 0 {
		t.Errorf("loadManifest of a -0 = %v, want it read as 0", err)
	}
}

// A later version may store another meaning in a number, so the version is
// what the reader names, not the number.
func TestManifestOfALaterVersionIsUnsupportedWhateverItsNumbers(t *testing.T) {
	ctx := context.Background()
	repo, id, good := numbersRepo(t)
	data := setNumber(t, setNumber(t, good, "version", "2"), "chunks_total", "-1")
	if err := repo.putSealed(ctx, Handle{Type: SnapshotFile, Name: string(id)}, data); err != nil {
		t.Fatalf("putSealed: %v", err)
	}
	_, err := repo.loadManifest(ctx, id)
	if !errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrCorruptManifest) {
		t.Errorf("loadManifest = %v, want ErrUnsupportedFormat", err)
	}
	if _, err := parseArchiveMetadata(data); !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf("parseArchiveMetadata = %v, want ErrUnsupportedFormat", err)
	}
}

func TestSnapshotStatsJSONRefusesANegativeCounter(t *testing.T) {
	good, err := json.Marshal(SnapshotStats{FileCount: 5})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	stats := SnapshotStats{FileCount: 7}
	err = json.Unmarshal(setNumber(t, good, "total_files", "-5"), &stats)
	if err == nil || !strings.Contains(err.Error(), "below 0") || stats.FileCount != 7 {
		t.Errorf("Unmarshal = %v with FileCount %d, want the counter refused and 7 kept", err, stats.FileCount)
	}
	if err := json.Unmarshal(good, &stats); err != nil || stats.FileCount != 5 {
		t.Errorf("Unmarshal = %v with FileCount %d, want 5", err, stats.FileCount)
	}
}

func TestSaveManifestRefusesANegativeNumber(t *testing.T) {
	ctx := context.Background()
	repo, id, _ := numbersRepo(t)
	m, err := repo.loadManifest(ctx, id)
	if err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	m.ID = "0123456789abcdef0123456789abcdef"
	m.Stats.ChunksNew = -1
	if err := repo.saveManifest(ctx, m); err == nil || !strings.Contains(err.Error(), "below 0") {
		t.Errorf("saveManifest = %v, want the negative number refused", err)
	}
	if ok, err := repo.backend.Exists(ctx, Handle{Type: SnapshotFile, Name: string(m.ID)}); err != nil || ok {
		t.Errorf("a refused manifest was stored (Exists = %v, %v)", ok, err)
	}
}

func TestConfigNumberOutsideItsRangeIsUnsupported(t *testing.T) {
	good := `{"version":1,"id":"` + strings.Repeat("0", 64) +
		`","created_at":"2026-01-01T00:00:00Z","chunker":{"min":262144,"avg":1048576,"max":4194304}}`
	if _, err := parseRepositoryConfig([]byte(good)); err != nil {
		t.Fatalf("parseRepositoryConfig of the control: %v", err)
	}
	cases := map[string]string{
		"version": "4294967297", "version ": "1.0", "version  ": "-1",
		"min": "0", "min ": "-262144", "avg": "1048576.0", "avg ": "1e6",
		// 2^32 + 4 MiB and 2^64 + 4 MiB: 4 MiB to a reader that keeps the low bits.
		"max": "4299161600", "max ": "18446744073713745920",
	}
	for key, value := range cases {
		key = strings.TrimSpace(key)
		t.Run(key+" "+value, func(t *testing.T) {
			_, err := parseRepositoryConfig(setNumber(t, []byte(good), key, value))
			if !errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("parseRepositoryConfig = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

// A restore reports the file and chunk totals of a manifest above 2^31 exactly
// on every build.
func TestRestoreProgressKeepsTotalsAbove31Bits(t *testing.T) {
	ctx := context.Background()
	repo, id, data := numbersRepo(t)
	const total int64 = 3000000000
	data = setNumber(t, data, "total_files", "3000000000")
	data = setNumber(t, data, "chunks_total", "3000000000")
	if err := repo.putSealed(ctx, Handle{Type: SnapshotFile, Name: string(id)}, data); err != nil {
		t.Fatalf("putSealed: %v", err)
	}

	var files, chunks int
	_, err := repo.Restore(ctx, id, nopSink{}, WithRestoreProgress(func(e ProgressEvent) {
		if e.FilesTotal != 0 {
			files++
			if e.FilesTotal != total {
				t.Errorf("%s event FilesTotal %d, want %d", e.Phase, e.FilesTotal, total)
			}
		}
		if e.ChunksTotal != 0 {
			chunks++
			if e.ChunksTotal != total {
				t.Errorf("%s event ChunksTotal %d, want %d", e.Phase, e.ChunksTotal, total)
			}
		}
	}))
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if files == 0 || chunks == 0 {
		t.Errorf("%d events with FilesTotal and %d with ChunksTotal, want some of each", files, chunks)
	}
}

// TestCheckStopsAtAManifestThatDoesNotDecode: a manifest that authenticates
// and does not decode is no damage, so Check returns it as an unsupported
// format and not as a corrupt manifest in its result. The CLI exits 1 for it,
// not 5. This is confirmed and frozen with the CLI contract.
func TestCheckStopsAtAManifestThatDoesNotDecode(t *testing.T) {
	ctx := context.Background()
	repo, id, _ := numbersRepo(t)
	if err := repo.putSealed(ctx, Handle{Type: SnapshotFile, Name: string(id)}, []byte("garbage")); err != nil {
		t.Fatalf("putSealed: %v", err)
	}
	res, err := repo.Check(ctx)
	if !errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrCorruptManifest) {
		t.Errorf("Check = %v, want ErrUnsupportedFormat and not ErrCorruptManifest", err)
	}
	if res != nil && len(res.Errors) != 0 {
		t.Errorf("Check reported %v, want the error alone", res.Errors)
	}
}

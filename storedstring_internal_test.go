package ark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStoredStringIsDistinctAndReadsBack(t *testing.T) {
	cases := map[string]string{
		"":            "",
		"plain":       "plain",
		"héllo":       "héllo",
		"\ufffd":      "\ufffd",
		"d\xe9":       "hex:64e9",
		"d\xe8":       "hex:64e8",
		"hex:":        "hex:6865783a",
		"hex:64e9":    "hex:6865783a36346539",
		"HEX:x":       "HEX:x",
		"a\x00b":      "a\x00b",
		"\xff":        "hex:ff",
		"hex:\xff":    "hex:6865783aff",
		"not hex: no": "not hex: no",
	}
	for raw, want := range cases {
		got := StoredString(raw)
		if got != want {
			t.Errorf("StoredString(%q) = %q, want %q", raw, got, want)
		}
		if back, err := loadedString(got); err != nil || back != raw {
			t.Errorf("loadedString(%q) = %q, %v, want %q", got, back, err, raw)
		}
	}
}

// nonCanonical are "hex:" strings no writer stores: no hex, odd length, upper
// case, and bytes that are stored as they are.
var nonCanonical = []string{"hex:", "hex:zz", "hex:e", "hex:64E9", "hex:64", "hex:c3a9", "hex: 64e9"}

func TestLoadedStringRefusesWhatNoWriterStores(t *testing.T) {
	for _, s := range nonCanonical {
		if got, err := loadedString(s); err == nil {
			t.Errorf("loadedString(%q) = %q, want an error", s, got)
		}
	}
}

// oddSource yields one file under metadata that is not valid UTF-8.
type oddSource struct{ meta SourceMeta }

func (s oddSource) Meta() SourceMeta { return s.meta }

func (oddSource) Walk(_ context.Context, fn WalkFunc) error {
	return fn(FileInfo{Path: "f", Size: 1, Mode: 0o644, Type: FileTypeRegular},
		func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("x")), nil })
}

func oddRepo(t *testing.T) *Repository {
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
	return repo
}

// storedJSON returns the keys of a sealed JSON object as the repository
// holds them.
func storedJSON(t *testing.T, repo *Repository, h Handle) map[string]json.RawMessage {
	t.Helper()
	data, err := repo.getSealed(context.Background(), h)
	if err != nil {
		t.Fatalf("getSealed: %v", err)
	}
	if bytes.Contains(data, []byte("\ufffd")) {
		t.Errorf("%s stores U+FFFD: %s", h.Name, data)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	return keys
}

// Every string of a manifest that a caller or a source sets is stored
// without loss, in a backup and in the snapshot an import makes of its
// archive, and reads back as the bytes that were passed.
func TestManifestStringsAreStoredWithoutLoss(t *testing.T) {
	ctx := context.Background()
	repo := oddRepo(t)
	src := oddSource{SourceMeta{
		Name:     "d\xe9",
		Type:     "odd\xfftype",
		Labels:   map[string]string{"ark/path": "/srv/d\xe9", "plain": "v"},
		Excludes: []string{"*.tmp", "caf\xe9/*"},
	}}
	snap, err := repo.Backup(ctx, src,
		WithHost("h\xf6st"), WithTags("t\xe4g", "hex:beef", "plain"), WithComment("c\xfc"))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}

	want := map[string]string{
		"source_name": `"hex:64e9"`,
		"source_type": `"hex:6f6464ff74797065"`,
		"host":        `"hex:68f67374"`,
		"comment":     `"hex:63fc"`,
		"tags":        `["hex:74e467","hex:6865783a62656566","plain"]`,
		"excludes":    `["*.tmp","hex:636166e92f2a"]`,
		"labels":      `{"ark/path":"hex:2f7372762f64e9","plain":"v"}`,
	}
	check := func(repo *Repository, id SnapshotID) {
		t.Helper()
		keys := storedJSON(t, repo, Handle{Type: SnapshotFile, Name: string(id)})
		for key, stored := range want {
			if string(keys[key]) != stored {
				t.Errorf("%s is stored as %s, want %s", key, keys[key], stored)
			}
		}
		got, err := repo.Snapshot(ctx, id)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		if got.SourceName != snap.SourceName || got.SourceType != snap.SourceType || got.Host != snap.Host ||
			got.Comment != snap.Comment || !reflect.DeepEqual(got.Tags, snap.Tags) ||
			!reflect.DeepEqual(got.Excludes, snap.Excludes) || !reflect.DeepEqual(got.Labels, snap.Labels) {
			t.Errorf("snapshot reads back as %+v, want the strings of %+v", got, snap)
		}
	}
	if snap.SourceName != "d\xe9" || snap.Host != "h\xf6st" || snap.Tags[0] != "t\xe4g" || snap.Tags[1] != "hex:beef" {
		t.Errorf("Backup returned %+v, want the bytes that were passed", snap)
	}
	check(repo, snap.ID)

	var archive bytes.Buffer
	if err := repo.Export(ctx, snap.ID, &archive); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if bytes.Contains(archive.Bytes(), []byte("\ufffd")) {
		t.Error("the archive holds U+FFFD")
	}
	other := oddRepo(t)
	imported, err := other.Import(ctx, bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	check(other, imported.ID)
}

func TestSourceLabelKeyThatIsNotUTF8IsRefused(t *testing.T) {
	repo := oddRepo(t)
	_, err := repo.Backup(context.Background(), oddSource{SourceMeta{
		Name: "s", Type: SourceTypeFile, Labels: map[string]string{"k\xff": "v"},
	}})
	if !errors.Is(err, ErrInvalidLabel) || !strings.Contains(err.Error(), `k\xff`) {
		t.Fatalf("Backup = %v, want ErrInvalidLabel naming the key", err)
	}
}

// Two sources whose names differ in one byte that is not UTF-8 are two
// series: a forget that keeps the last snapshot keeps one of each.
func TestNamesThatDifferInAnInvalidByteAreTwoSeries(t *testing.T) {
	ctx := context.Background()
	repo := oddRepo(t)
	for _, name := range []string{"d\xe9", "d\xe8"} {
		if _, err := repo.Backup(ctx, oddSource{SourceMeta{Name: name, Type: SourceTypeFile}}); err != nil {
			t.Fatalf("Backup: %v", err)
		}
	}
	res, err := repo.Forget(ctx, ForgetPolicy{KeepLast: 1}, SnapshotFilter{})
	if err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if len(res.Keep) != 2 || len(res.Remove) != 0 {
		t.Fatalf("Forget keeps %d and removes %d, want 2 and 0", len(res.Keep), len(res.Remove))
	}
	one, err := repo.Snapshots(ctx, SnapshotFilter{Source: "d\xe9"})
	if err != nil || len(one) != 1 {
		t.Errorf("the filter for one name lists %d snapshots, %v, want 1", len(one), err)
	}
}

// A manifest and a lock with a "hex:" string that no writer stores are
// ErrUnsupportedFormat, whichever key holds it. Archive metadata with one is
// refused too, as damage: the archive carries no tag, and a later build that
// stores another form states another version.
func TestNonCanonicalHexStringIsUnsupported(t *testing.T) {
	ctx := context.Background()
	repo := oddRepo(t)
	snap, err := repo.Backup(ctx, oddSource{SourceMeta{
		Name: "NAME", Type: "TYPE", Labels: map[string]string{"k": "LABEL"}, Excludes: []string{"EXCLUDE"},
	}}, WithHost("HOST"), WithTags("TAG"), WithComment("COMMENT"))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	h := Handle{Type: SnapshotFile, Name: string(snap.ID)}
	good, err := repo.getSealed(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := repo.Export(ctx, snap.ID, &archive); err != nil {
		t.Fatalf("Export: %v", err)
	}
	// The metadata is the first entry of the archive, padded with zeros.
	_, meta, _ := bytes.Cut(archive.Bytes(), []byte("{"))
	meta, _, _ = bytes.Cut(meta, []byte("\x00"))
	meta = append([]byte("{"), meta...)
	if _, err := parseArchiveMetadata(meta); err != nil {
		t.Fatalf("parseArchiveMetadata: %v", err)
	}

	for _, field := range []string{"NAME", "TYPE", "LABEL", "EXCLUDE", "HOST", "TAG", "COMMENT"} {
		for _, bad := range nonCanonical {
			swap := func(data []byte) []byte {
				if bytes.Count(data, []byte(`"`+field+`"`)) != 1 {
					t.Fatalf("%s is not there once: %s", field, data)
				}
				return bytes.Replace(data, []byte(`"`+field+`"`), []byte(`"`+bad+`"`), 1)
			}
			if err := repo.putSealed(ctx, h, swap(good)); err != nil {
				t.Fatalf("putSealed: %v", err)
			}
			_, err := repo.loadManifest(ctx, snap.ID)
			if !errors.Is(err, ErrUnsupportedFormat) || !errors.Is(err, errManifestUndecodable) {
				t.Errorf("%s %q: loadManifest = %v, want ErrUnsupportedFormat of a manifest that does not decode",
					field, bad, err)
			}
			if _, err := parseArchiveMetadata(swap(meta)); err == nil || errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("%s %q: parseArchiveMetadata = %v, want an error that is not ErrUnsupportedFormat",
					field, bad, err)
			}
		}
	}
}

func TestLockStringsAreStoredWithoutLoss(t *testing.T) {
	ctx := context.Background()
	repo, _, clock := lockRepo(t)
	lock := lockObject{Time: clock.now, Hostname: "h\xf6st", Username: "hex:root"}
	if err := repo.putLock(ctx, "odd", lock); err != nil {
		t.Fatalf("putLock: %v", err)
	}
	keys := storedJSON(t, repo, Handle{Type: LockFile, Name: "odd"})
	if string(keys["hostname"]) != `"hex:68f67374"` || string(keys["username"]) != `"hex:6865783a726f6f74"` {
		t.Errorf("stored hostname %s and username %s, want the hex of both", keys["hostname"], keys["username"])
	}
	got, err := repo.loadLock(ctx, "odd")
	if err != nil || got != lock {
		t.Errorf("loadLock = %+v, %v, want %+v", got, err, lock)
	}
	locks, err := repo.Locks(ctx)
	if err != nil || len(locks) != 1 || locks[0].Hostname != lock.Hostname || locks[0].Username != lock.Username {
		t.Errorf("Locks = %+v, %v, want the bytes that were stored", locks, err)
	}

	for _, key := range []string{"hostname", "username"} {
		for _, bad := range nonCanonical {
			l := map[string]any{"time": clock.now, "exclusive": false, "hostname": "h", "username": "u",
				"pid": 1, "uid": 1, "gid": 1}
			l[key] = bad
			data, err := json.Marshal(l)
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.putSealed(ctx, Handle{Type: LockFile, Name: "crafted"}, data); err != nil {
				t.Fatalf("putSealed: %v", err)
			}
			if _, err := repo.loadLock(ctx, "crafted"); !errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("%s %q: loadLock = %v, want ErrUnsupportedFormat", key, bad, err)
			}
		}
	}
}

// A keep reason is printed as JSON, so two tags that differ in a byte that is
// not valid UTF-8 give two reasons.
func TestKeepReasonNamesATagInItsStoredForm(t *testing.T) {
	snap := &Snapshot{ID: "s0", CreatedAt: afterAll.AddDate(-1, 0, 0), Tags: []string{"\xe9", "\xe8", "hex:a"}}
	policy := ForgetPolicy{KeepTags: [][]string{{"\xe9"}, {"\xe8", "hex:a"}}}
	want := []string{"has tags [hex:e9]", "has tags [hex:e8, hex:6865783a61]"}
	got := applyForgetPolicy([]*Snapshot{snap}, policy, time.UTC, afterAll).KeepReasons["s0"]
	if !slices.Equal(got, want) {
		t.Errorf("reasons %q, want %q", got, want)
	}
}

// The error of a refused label value names the label, and of two the first in
// key order.
func TestRefusedLabelValueIsNamedByItsKey(t *testing.T) {
	m := &manifest{Labels: map[string]string{"b": "hex:0", "a": "hex:zz", "c": "v"}}
	for range 20 {
		_, err := m.withStrings(loadedString)
		if err == nil || !strings.HasPrefix(err.Error(), `labels["a"]: `) {
			t.Fatalf("withStrings = %v, want an error that starts with labels[\"a\"]", err)
		}
	}
}

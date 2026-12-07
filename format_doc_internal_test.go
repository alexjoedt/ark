package ark

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// documentedObjects maps each JSON object section of docs/format.md to the
// type whose JSON the code writes for it.
var documentedObjects = map[string]any{
	"Config":     repositoryConfig{},
	"Chunker":    chunkerParams{},
	"Key file":   keyFile{},
	"Master key": masterKey{},
	"Manifest":   manifest{},
	"Statistics": manifestStats{},
	"Lock":       lockObject{},
	"Features":   repositoryFeatures{},
}

var docKeyRow = regexp.MustCompile("^\\| `([a-z_]+)` \\| [^|]+ \\| ([^|]+) \\|")

// docKeys returns, per "### " section of the format page, the keys its table
// names and whether each is marked optional.
func docKeys(t *testing.T) map[string]map[string]bool {
	t.Helper()
	data, err := os.ReadFile("docs/format.md")
	if err != nil {
		t.Fatalf("read docs/format.md: %v", err)
	}
	sections := map[string]map[string]bool{}
	var section string
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "#") {
			section = strings.TrimSpace(strings.TrimLeft(line, "#"))
			continue
		}
		if m := docKeyRow.FindStringSubmatch(line); m != nil {
			if sections[section] == nil {
				sections[section] = map[string]bool{}
			}
			sections[section][m[1]] = strings.HasPrefix(strings.TrimSpace(m[2]), "yes")
		}
	}
	return sections
}

// TestFormatPageNamesEveryJSONKey fails when a stored JSON object has a key
// docs/format.md does not name, names a key the code does not have, or marks
// a key optional that the code always writes, or the other way round. An
// object nested in a field, also behind a pointer, slice, array or map, needs
// a section of its own. The Type column of the page is not compared.
func TestFormatPageNamesEveryJSONKey(t *testing.T) {
	documented := docKeys(t)
	known := map[reflect.Type]bool{}
	for _, v := range documentedObjects {
		known[reflect.TypeOf(v)] = true
	}
	for section, v := range documentedObjects {
		typ := reflect.TypeOf(v)
		page := documented[section]
		if page == nil {
			t.Errorf("docs/format.md has no key table under %q for %s", section, typ.Name())
			continue
		}
		code := map[string]bool{}
		for f := range typ.Fields() {
			name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				t.Errorf("%s.%s has no JSON name", typ.Name(), f.Name)
				continue
			}
			code[name] = slices.Contains(strings.Split(opts, ","), "omitempty")
			ft := f.Type
			for slices.Contains([]reflect.Kind{reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map}, ft.Kind()) {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct && ft != reflect.TypeFor[time.Time]() && !known[ft] {
				t.Errorf("%s.%s is the object %s, which no section of docs/format.md describes",
					typ.Name(), f.Name, ft.Name())
			}
		}
		for name, optional := range code {
			pageOptional, ok := page[name]
			switch {
			case !ok:
				t.Errorf("%s: the code writes %q, docs/format.md does not name it", section, name)
			case pageOptional != optional:
				t.Errorf(
					"%s: %q is optional %v in the code, %v in docs/format.md",
					section,
					name,
					optional,
					pageOptional,
				)
			}
		}
		for name := range page {
			if _, ok := code[name]; !ok {
				t.Errorf("%s: docs/format.md names %q, the code has no such key", section, name)
			}
		}
	}
}

// TestJSONObjectsStoreTimesInUTC pins the writer rule of docs/format.md: every
// time in a stored JSON object is written in UTC, whatever the local zone. It
// runs in a child with TZ set, since writing time.Local races with any
// goroutine that reads it.
func TestJSONObjectsStoreTimesInUTC(t *testing.T) {
	const zone = "Asia/Kolkata"
	if os.Getenv("ARK_TEST_UTC_CHILD") == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestJSONObjectsStoreTimesInUTC$")
		cmd.Env = append(os.Environ(), "ARK_TEST_UTC_CHILD=1", "TZ="+zone)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("TZ=%s: %v\n%s", zone, err, out)
		}
		return
	}
	if _, offset := time.Now().Zone(); offset == 0 {
		t.Fatalf("TZ=%s left the local zone at UTC", zone)
	}

	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer repo.Close()

	snap, err := repo.Backup(ctx, NewStreamSource("f", strings.NewReader("content")))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	_, lock, err := repo.acquire(ctx, false, accessWrite)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer lock.release(ctx)

	config, err := readRepositoryConfig(ctx, b)
	if err != nil {
		t.Fatalf("readRepositoryConfig: %v", err)
	}
	kf, err := readKeyFile(ctx, b, repo.keyName)
	if err != nil {
		t.Fatalf("readKeyFile: %v", err)
	}
	sealedKey, err := hex.DecodeString(kf.Key)
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	var wrap [32]byte
	masterKey, err := repo.codec.open(&wrap, objectAAD(Handle{Type: KeyFile, Name: repo.keyName}), sealedKey)
	if err != nil {
		t.Fatalf("open the master key: %v", err)
	}
	manifest, err := repo.getSealed(ctx, Handle{Type: SnapshotFile, Name: string(snap.ID)})
	if err != nil {
		t.Fatalf("read the manifest: %v", err)
	}
	var lockData []byte
	err = b.List(ctx, LockFile, func(i BlobInfo) error {
		lockData, err = repo.getSealed(ctx, Handle{Type: LockFile, Name: i.Name})
		return err
	})
	if err != nil || lockData == nil {
		t.Fatalf("read the lock: %v", err)
	}

	for _, tc := range []struct {
		object, key string
		data        []byte
	}{
		{"config", "created_at", config},
		{"manifest", "created_at", manifest},
		{"master key", "created", masterKey},
		{"lock", "time", lockData},
	} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(tc.data, &fields); err != nil {
			t.Fatalf("%s: %v", tc.object, err)
		}
		var at string
		if err := json.Unmarshal(fields[tc.key], &at); err != nil {
			t.Fatalf("%s %s: %v", tc.object, tc.key, err)
		}
		if !strings.HasSuffix(at, "Z") {
			t.Errorf("%s %s is %s, want a time in UTC", tc.object, tc.key, at)
		}
	}
}

// TestReadersKeepNoZone pins the reader rule of docs/format.md: a time stored
// with an offset is the same instant, and the reader hands it on in UTC.
func TestReadersKeepNoZone(t *testing.T) {
	ctx := context.Background()
	zone := time.FixedZone("UTC+5", 5*60*60)
	at := time.Date(2026, 11, 21, 23, 35, 7, 0, zone)
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer repo.Close()
	snap, err := repo.Backup(ctx, NewStreamSource("f", strings.NewReader("content")))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	check := func(object string, got time.Time) {
		t.Helper()
		if !got.Equal(at) || got.Location() != time.UTC {
			t.Errorf("%s time = %v, want %v in UTC", object, got, at.UTC())
		}
	}

	m, err := repo.loadManifest(ctx, snap.ID)
	if err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	m.CreatedAt = at
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal the manifest: %v", err)
	}
	if !bytes.Contains(data, []byte("+05:00")) {
		t.Fatalf("the manifest %s carries no offset", data)
	}
	if err := repo.putSealed(ctx, Handle{Type: SnapshotFile, Name: string(snap.ID)}, data); err != nil {
		t.Fatalf("store the manifest: %v", err)
	}
	if m, err = repo.loadManifest(ctx, snap.ID); err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	check("manifest", m.CreatedAt)

	if err := repo.putLock(ctx, "lock", lockObject{Time: at}); err != nil {
		t.Fatalf("putLock: %v", err)
	}
	l, err := repo.loadLock(ctx, "lock")
	if err != nil {
		t.Fatalf("loadLock: %v", err)
	}
	check("lock", l.Time)

	if data, err = readRepositoryConfig(ctx, b); err != nil {
		t.Fatalf("readRepositoryConfig: %v", err)
	}
	cfg, err := parseRepositoryConfig(data)
	if err != nil {
		t.Fatalf("parseRepositoryConfig: %v", err)
	}
	cfg.CreatedAt = at
	if data, err = json.Marshal(cfg); err != nil {
		t.Fatalf("marshal the config: %v", err)
	}
	if cfg, err = parseRepositoryConfig(data); err != nil {
		t.Fatalf("parseRepositoryConfig: %v", err)
	}
	check("config", cfg.CreatedAt)

	key := *repo.key
	key.Created = at
	if data, err = json.Marshal(key); err != nil {
		t.Fatalf("marshal the master key: %v", err)
	}
	resealMasterKey(t, b, repo, data)
	again, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open with the resealed key: %v", err)
	}
	defer again.Close()
	check("master key", again.key.Created)
}

// formatSection returns the part of docs/format.md under heading, up to the
// next heading of the same or a higher level outside a fenced code block.
func formatSection(t *testing.T, heading string) string {
	t.Helper()
	return pageSection(t, "docs/format.md", heading)
}

// pageSection returns the part of the docs page under heading, as
// formatSection does for the format page.
func pageSection(t *testing.T, page, heading string) string {
	t.Helper()
	data, err := os.ReadFile(page)
	if err != nil {
		t.Fatalf("read %s: %v", page, err)
	}
	level := heading[:strings.IndexByte(heading, ' ')+1]
	_, rest, ok := strings.Cut(string(data), "\n"+heading+"\n")
	if !ok {
		t.Fatalf("%s has no heading %q", page, heading)
	}
	fenced := false
	for i := 0; i < len(rest); {
		j := strings.IndexByte(rest[i:], '\n')
		if j < 0 {
			break
		}
		line := rest[i : i+j]
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
		} else if !fenced && strings.HasPrefix(line, "#") && len(line)-len(strings.TrimLeft(line, "#")) <= len(level)-1 {
			return rest[:i]
		}
		i += j + 1
	}
	return rest
}

var docTimingRow = regexp.MustCompile("^\\| ([a-z -]+) \\| `([^`]+)` \\|")

// TestFormatPagePinsTheLockTimings compares every duration that the Lock
// protocol section of docs/format.md names with the one lock.go uses.
func TestFormatPagePinsTheLockTimings(t *testing.T) {
	want := map[string]time.Duration{
		"settle delay":       defaultLockSettleDelay,
		"refresh interval":   lockRefreshInterval,
		"self-timeout":       lockRefreshTimeout,
		"self-timeout check": lockCheckInterval,
		"stale age":          lockStaleAge,
		"first backoff":      lockBackoffFloor,
		"longest backoff":    lockBackoffMax,
		"release timeout":    lockDropTimeout,
	}
	// A timing is a promise to the hosts that share a repository: code and
	// page change together only on purpose, so the values stand here too.
	literal := map[string]time.Duration{
		"settle delay":       200 * time.Millisecond,
		"refresh interval":   5 * time.Minute,
		"self-timeout":       22*time.Minute + 30*time.Second,
		"self-timeout check": time.Second,
		"stale age":          30 * time.Minute,
		"first backoff":      500 * time.Millisecond,
		"longest backoff":    8 * time.Second,
		"release timeout":    time.Minute,
	}
	for name, d := range want {
		if literal[name] != d {
			t.Errorf("Lock protocol: %s is %s in lock.go, the format fixes %s", name, d, literal[name])
		}
	}
	section := formatSection(t, "## Lock protocol")
	got := map[string]string{}
	for line := range strings.SplitSeq(section, "\n") {
		if m := docTimingRow.FindStringSubmatch(line); m != nil {
			got[m[1]] = m[2]
		}
	}
	for name, d := range want {
		if got[name] != d.String() {
			t.Errorf("Lock protocol: %s is %q on the page, lock.go uses %s", name, got[name], d)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("Lock protocol names the timing %q, this test pins no such value", name)
		}
	}
	margin := lockStaleAge - lockRefreshTimeout
	if phrase := "lies " + margin.String() + " below the stale age"; !strings.Contains(section, phrase) {
		t.Errorf("Lock protocol does not say the self-timeout %q", phrase)
	}
}

// TestFormatPagePinsTheLockName checks the lock name rule of docs/format.md
// against generateID: the alphabet, both lengths, and that names sort by the
// millisecond they were taken in.
func TestFormatPagePinsTheLockName(t *testing.T) {
	section := formatSection(t, "### Lock")
	alphabet := regexp.MustCompile("alphabet `([0-9a-z]+)`").FindStringSubmatch(section)
	ts := regexp.MustCompile(`(?m)^- (\d+) characters: the Unix time in milliseconds`).FindStringSubmatch(section)
	rnd := regexp.MustCompile(`(?m)^- (\d+) characters: (\d+) random bytes, 5 bits per character`).
		FindStringSubmatch(section)
	if alphabet == nil || ts == nil || rnd == nil {
		t.Fatalf("Lock: name rule not found (alphabet %v, time %v, random %v)", alphabet, ts, rnd)
	}
	tsChars, _ := strconv.Atoi(ts[1])
	rndChars, _ := strconv.Atoi(rnd[1])
	rndBytes, _ := strconv.Atoi(rnd[2])
	if rndChars != (rndBytes*8+4)/5 {
		t.Errorf("Lock: %d random bytes take %d characters, the page says %d", rndBytes, (rndBytes*8+4)/5, rndChars)
	}

	at := time.UnixMilli(1_700_000_000_031) // the next millisecond carries into the second digit
	id := generateID(at)
	if len(id) != tsChars+rndChars {
		t.Errorf("generateID wrote %q, %d characters, the page says %d", id, len(id), tsChars+rndChars)
	}
	if strings.Trim(id, alphabet[1]) != "" {
		t.Errorf("generateID wrote %q, outside the alphabet %q", id, alphabet[1])
	}
	if got, ok := idTime(id); !ok || !got.Equal(at) || len(id) < tsChars ||
		id[:tsChars] != encodeTimestampBase32(uint64(at.UnixMilli()), tsChars) {
		t.Errorf("generateID(%v) = %q, its first %d characters do not hold the millisecond", at, id, tsChars)
	}
	if next := generateID(at.Add(time.Millisecond)); next <= id {
		t.Errorf("a lock taken a millisecond later is named %q, not after %q", next, id)
	}
}

// No object of the format has a place for keys a reader passes over: a key
// without a field refuses in every one. What an earlier build may ignore goes
// into a label, the extra field of a tree entry or a namespace of its own.
func TestEveryJSONObjectRefusesAKeyWithoutAField(t *testing.T) {
	for section, v := range documentedObjects {
		err := decodeStrict(section, []byte(`{"later":{}}`), reflect.New(reflect.TypeOf(v)).Interface())
		if !errors.Is(err, ErrUnsupportedFormat) || !strings.Contains(err.Error(), `"later"`) {
			t.Errorf("%s: decodeStrict = %v, want ErrUnsupportedFormat naming the key", section, err)
		}
	}
}

// editJSON returns the JSON object data after change ran on its keys.
func editJSON(t *testing.T, data []byte, change func(map[string]json.RawMessage)) []byte {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("parse %s: %v", data, err)
	}
	change(fields)
	out, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Rows of "What a reader refuses" that several cases of formatRefusals share.
const (
	rowKDF = "with `argon2id`, a `time`, `memory`, " +
		"or `threads` outside the range its row gives, or a `salt` that isn't 16 bytes in lowercase hex"
	rowNoneKDF  = "with `none`, a `time`, `memory`, `threads`, or `salt`"
	rowKeyLen   = "a `key` of more than 970 characters"
	rowConfigID = "an `id` that isn't 64 lowercase hex characters"
	rowChunker  = "a `chunker` size outside the range its row gives, a `min` above `avg`, " +
		"an `avg` above `max`, or an `avg` that isn't a power of two"
	rowMasterKey = "a master key whose `data_key`, `id_key`, " +
		"or `chunker_seed` is missing or 64 zeros, or whose `repository_id` is empty"
	rowVersion  = "a `version` from 0 to 4294967295 other than 1"
	rowKeyFile  = "a `version` from 0 to 4294967295 other than 2"
	rowPlainCap = "a config, key file, or `features` object above 65536 bytes as stored"
	rowMaximum  = "a lock above 65536 bytes, a manifest above 1048576 bytes, " +
		"or an index object above 67108864 bytes, stored or decompressed"
	rowLaterKey = "a key the reader has no field for"
	rowRoots    = "both `root` and `root_tree`, or neither"
)

// formatRefusals are inputs of the rows of "What a reader refuses" in
// docs/format.md. A case stores its input in r, a repository without a
// password whose one snapshot id has the manifest JSON m, and returns the
// error of the reader that meets it.
var formatRefusals = []struct {
	name, row string
	refuse    func(t *testing.T, r *Repository, id SnapshotID, m []byte) error
}{
	{
		"manifest under format byte 0x04",
		"a format byte other than `0x02` or `0x03`, on an object whose tag verifies",
		func(t *testing.T, r *Repository, id SnapshotID, _ []byte) error {
			h := Handle{Type: SnapshotFile, Name: string(id)}
			obj, err := readWhole(context.Background(), r.backend, h)
			if err == nil {
				obj, err = retag((*[32]byte)(&r.key.DataKey), objectAAD(h), obj, 0x04)
			}
			if err != nil {
				t.Fatal(err)
			}
			putObject(t, r.backend, h, obj)
			return loadRefused(r, id)
		},
	},
	{
		"manifest with a later key",
		rowLaterKey,
		func(t *testing.T, r *Repository, id SnapshotID, m []byte) error {
			m = editJSON(t, m, func(f map[string]json.RawMessage) { f["later"] = json.RawMessage(`true`) })
			return storeManifest(t, r, id, m)
		},
	},
	{
		"config with a later key",
		rowLaterKey,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			rebindConfigBytes(t, r.backend, func(data []byte) []byte {
				return editJSON(t, data, func(f map[string]json.RawMessage) { f["later"] = json.RawMessage(`true`) })
			})
			return openRefused(r)
		},
	},
	{
		"config of version 2",
		rowVersion,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			rebindConfig(t, r.backend, func(c *repositoryConfig) { c.Version = 2 })
			return openRefused(r)
		},
	},
	{
		"key file of version 3",
		rowKeyFile,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeKeyFile(t, r, func(kf *keyFile) { kf.Version = 3 })
		},
	},
	{
		"key file of version 1",
		rowKeyFile,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeKeyFile(t, r, func(kf *keyFile) { kf.Version = 1 })
		},
	},
	{
		"manifest of version 2",
		rowVersion,
		func(t *testing.T, r *Repository, id SnapshotID, m []byte) error {
			return storeManifest(t, r, id, setNumber(t, m, "version", "2"))
		},
	},
	{
		"key file with the kdf scrypt",
		"a `kdf` other than `argon2id` or `none`",
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeKeyFile(t, r, func(kf *keyFile) { kf.KDF = "scrypt" })
		},
	},
	{
		"key file with an argon2id time of 17",
		rowKDF,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeKeyFile(t, r, func(kf *keyFile) {
				*kf = keyFile{keyFileVersion, kdfArgon2id, 17, 65536, 4, strings.Repeat("00", saltBytes), kf.Key}
			})
		},
	},
	{
		"key file with a salt of 15 bytes",
		rowKDF,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeKeyFile(t, r, func(kf *keyFile) {
				*kf = keyFile{keyFileVersion, kdfArgon2id, 3, 65536, 4, strings.Repeat("00", saltBytes-1), kf.Key}
			})
		},
	},
	{
		"key file with kdf none and a time",
		rowNoneKDF,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeKeyFile(t, r, func(kf *keyFile) { kf.Time = 99 })
		},
	},
	{
		"key file with kdf none and a salt",
		rowNoneKDF,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeKeyFile(t, r, func(kf *keyFile) { kf.Salt = "zz" })
		},
	},
	{
		"key file with a key of 971 characters",
		rowKeyLen,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeKeyFile(t, r, func(kf *keyFile) { kf.Key = strings.Repeat("0", maxKeyHex+1) })
		},
	},
	{
		"config with an id in upper case",
		rowConfigID,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			rebindConfig(t, r.backend, func(c *repositoryConfig) { c.ID = strings.ToUpper(c.ID) })
			return openRefused(r)
		},
	},
	{
		"config with an id of 31 bytes",
		rowConfigID,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			rebindConfig(t, r.backend, func(c *repositoryConfig) { c.ID = c.ID[:repoIDBytes*2-2] })
			return openRefused(r)
		},
	},
	{
		"chunker max above its range",
		rowChunker,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			rebindConfig(t, r.backend, func(c *repositoryConfig) { c.Chunker.Max = MaxChunkerMax + 1 })
			return openRefused(r)
		},
	},
	{
		"chunker min above avg",
		rowChunker,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			rebindConfig(t, r.backend, func(c *repositoryConfig) { c.Chunker.Min = c.Chunker.Avg + 1 })
			return openRefused(r)
		},
	},
	{
		"chunker avg that is no power of two",
		rowChunker,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			rebindConfig(t, r.backend, func(c *repositoryConfig) { c.Chunker.Avg++ })
			return openRefused(r)
		},
	},
	{
		"config of 65537 bytes",
		rowPlainCap,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			rebindConfigBytes(t, r.backend, padPastPlainCap)
			return openRefused(r)
		},
	},
	{
		"key file of 65537 bytes",
		rowPlainCap,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			kf, err := readKeyFile(context.Background(), r.backend, r.keyName)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(kf)
			if err != nil {
				t.Fatal(err)
			}
			putObject(t, r.backend, Handle{Type: KeyFile, Name: r.keyName}, padPastPlainCap(data))
			return openRefused(r)
		},
	},
	{
		"features of 65537 bytes",
		rowPlainCap,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			// Raw, not zstd: the padding would compress below the cap.
			h := Handle{Type: ConfigFile, Name: featuresName}
			out := append(make([]byte, 1+chacha20poly1305.NonceSizeX), padPastPlainCap([]byte(`{"required":[]}`))...)
			out[0] = formatRaw
			putObject(t, r.backend, h, sealPayload((*[32]byte)(&r.key.DataKey), objectAAD(h), out))
			return openRefused(r)
		},
	},
	{
		"manifest of 1048577 bytes as stored",
		rowMaximum,
		func(t *testing.T, r *Repository, id SnapshotID, _ []byte) error {
			putObject(t, r.backend, Handle{Type: SnapshotFile, Name: string(id)}, make([]byte, maxManifestObject+1))
			return loadRefused(r, id)
		},
	},
	{
		"manifest of 1048577 bytes decompressed",
		rowMaximum,
		func(t *testing.T, r *Repository, id SnapshotID, m []byte) error {
			sealLarge(t, r, Handle{Type: SnapshotFile, Name: string(id)}, m, maxManifestObject)
			return loadRefused(r, id)
		},
	},
	{
		"lock of 65537 bytes decompressed",
		rowMaximum,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			name := strings.Repeat("0", 26)
			sealLarge(t, r, Handle{Type: LockFile, Name: name}, []byte(`{}`), maxLockObject)
			_, err := r.loadLock(context.Background(), name)
			return err
		},
	},
	{
		"index object of 67108865 bytes decompressed",
		rowMaximum,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			chunks, _ := r.stores()
			h := Handle{Type: DataIndexFile, Name: strings.Repeat("ab", 32)}
			sealLarge(t, r, h, nil, maxIndexObject)
			return chunks.index.read(context.Background(), h.Name, &indexTable{})
		},
	},
	{
		"1001 objects in keys",
		"more than 1000 objects in `keys/`",
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			for i := range maxKeyObjects {
				putObject(t, r.backend, Handle{Type: KeyFile, Name: "k" + strconv.Itoa(i)}, []byte(`{}`))
			}
			return openRefused(r)
		},
	},
	{
		"no key file",
		"no object in `keys/`",
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			if err := r.backend.Delete(context.Background(), Handle{Type: KeyFile, Name: r.keyName}); err != nil {
				t.Fatal(err)
			}
			return openRefused(r)
		},
	},
	{
		"master key without data_key",
		rowMasterKey,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeMasterKey(t, r, func(f map[string]json.RawMessage) { delete(f, "data_key") })
		},
	},
	{
		"master key with a chunker_seed of zeros",
		rowMasterKey,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeMasterKey(t, r, func(f map[string]json.RawMessage) {
				f["chunker_seed"] = json.RawMessage(`"` + strings.Repeat("0", 64) + `"`)
			})
		},
	},
	{
		"master key with an empty repository_id",
		rowMasterKey,
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			return storeMasterKey(t, r, func(f map[string]json.RawMessage) {
				f["repository_id"] = json.RawMessage(`""`)
			})
		},
	},
	{
		"required feature",
		"a name in `required`",
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			putFeatures(t, r.backend, `{"required":["later"]}`)
			return openRefused(r)
		},
	},
	{
		"feature required to write, at a backup",
		"a name in `required_to_write`, in an operation that writes",
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			putFeatures(t, r.backend, `{"required":[],"required_to_write":["later"]}`)
			again, err := Open(context.Background(), r.backend, NoPassword())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer again.Close()
			_, err = again.Backup(context.Background(), NewStreamSource("g", strings.NewReader("more")))
			return err
		},
	},
	{
		"feature required to remove, at a prune",
		"a name in `required_to_remove`, in an operation that removes",
		func(t *testing.T, r *Repository, _ SnapshotID, _ []byte) error {
			putFeatures(t, r.backend, `{"required":[],"required_to_remove":["later"]}`)
			again, err := Open(context.Background(), r.backend, NoPassword())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer again.Close()
			_, err = again.Prune(context.Background())
			return err
		},
	},
	{
		"manifest under a name that is no ID",
		"a name that isn't 32 lowercase hex characters",
		func(t *testing.T, r *Repository, id SnapshotID, m []byte) error {
			return storeManifest(t, r, SnapshotID(strings.ToUpper(string(id))), m)
		},
	},
	{
		"manifest with root and root_tree",
		rowRoots,
		func(t *testing.T, r *Repository, id SnapshotID, m []byte) error {
			return storeManifest(t, r, id, editJSON(t, m, func(f map[string]json.RawMessage) {
				f["root"] = f["root_tree"]
			}))
		},
	},
	{
		"manifest without root and root_tree",
		rowRoots,
		func(t *testing.T, r *Repository, id SnapshotID, m []byte) error {
			return storeManifest(t, r, id, editJSON(t, m, func(f map[string]json.RawMessage) {
				delete(f, "root_tree")
			}))
		},
	},
}

// padPastPlainCap pads a JSON object with whitespace past the 64 KiB the
// format page gives, as a literal so that a changed maxPlainObject is caught,
// so that only the size cap refuses it.
func padPastPlainCap(data []byte) []byte {
	return append(data, bytes.Repeat([]byte(" "), 64<<10+1)...)
}

// sealLarge stores under h, sealed as zstd, data padded with whitespace to one
// byte above limit: the stored object is far smaller.
func sealLarge(t *testing.T, r *Repository, h Handle, data []byte, limit int) {
	t.Helper()
	data = append(data, bytes.Repeat([]byte(" "), limit+1-len(data))...)
	obj := r.codec.seal((*[32]byte)(&r.key.DataKey), objectAAD(h), data)
	if obj[0] != formatZstd || len(obj) > limit {
		t.Fatalf("sealed %d bytes under 0x%02x, want a zstd object under %d", len(obj), obj[0], limit)
	}
	putObject(t, r.backend, h, obj)
}

func openRefused(r *Repository) error {
	again, err := Open(context.Background(), r.backend, NoPassword())
	if err == nil {
		_ = again.Close()
	}
	return err
}

func loadRefused(r *Repository, id SnapshotID) error {
	_, err := r.loadManifest(context.Background(), id)
	return err
}

func storeManifest(t *testing.T, r *Repository, id SnapshotID, m []byte) error {
	t.Helper()
	if err := r.putSealed(context.Background(), Handle{Type: SnapshotFile, Name: string(id)}, m); err != nil {
		t.Fatal(err)
	}
	return loadRefused(r, id)
}

func storeKeyFile(t *testing.T, r *Repository, change func(*keyFile)) error {
	t.Helper()
	kf, err := readKeyFile(context.Background(), r.backend, r.keyName)
	if err != nil {
		t.Fatal(err)
	}
	change(kf)
	data, err := json.Marshal(kf)
	if err != nil {
		t.Fatal(err)
	}
	putObject(t, r.backend, Handle{Type: KeyFile, Name: r.keyName}, data)
	return openRefused(r)
}

func storeMasterKey(t *testing.T, r *Repository, change func(map[string]json.RawMessage)) error {
	t.Helper()
	blob, err := json.Marshal(r.key)
	if err != nil {
		t.Fatal(err)
	}
	resealMasterKey(t, r.backend, r, editJSON(t, blob, change))
	return openRefused(r)
}

// TestFormatPageStatesEveryRefusal ties the table "What a reader refuses" of
// docs/format.md to formatRefusals, both ways: every row has an input that a
// reader refuses with ErrUnsupportedFormat, and every input names a row of
// the page.
func TestFormatPageStatesEveryRefusal(t *testing.T) {
	rows := map[string]bool{}
	for line := range strings.Lines(formatSection(t, "### What a reader refuses")) {
		cells := strings.Split(strings.TrimSpace(line), " | ")
		if len(cells) == 2 && strings.HasPrefix(cells[0], "| ") && cells[0] != "| Input" {
			rows[strings.TrimPrefix(cells[0], "| ")] = false
		}
	}
	for _, tc := range formatRefusals {
		if _, ok := rows[tc.row]; !ok {
			t.Errorf("refusal %q: docs/format.md has no row %q", tc.name, tc.row)
			continue
		}
		rows[tc.row] = true
		t.Run(tc.name, func(t *testing.T) {
			r, id, m := numbersRepo(t)
			if bytes.Contains(m, []byte(`"root":`)) || !bytes.Contains(m, []byte(`"root_tree":`)) {
				t.Fatalf("the manifest %s does not name its tree under root_tree alone", m)
			}
			if err := tc.refuse(t, r, id, m); !errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("%s: %v, want ErrUnsupportedFormat", tc.row, err)
			}
		})
	}
	for row, tested := range rows {
		if !tested {
			t.Errorf("docs/format.md states the refusal %q, which no case of formatRefusals tests", row)
		}
	}
	if len(rows) == 0 {
		t.Error("docs/format.md: the section has no table")
	}
}

// A key file whose key is no sealed object is tried like one sealed under
// another password, not passed over as one of a later build.
func TestKeyThatIsNoSealedObjectIsAWrongPassword(t *testing.T) {
	for name, key := range map[string]string{
		"not hex":  "zz",
		"empty":    "",
		"40 bytes": strings.Repeat("00", sealOverhead-1),
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := numbersRepo(t)
			err := storeKeyFile(t, r, func(kf *keyFile) { kf.Key = key })
			if !errors.Is(err, ErrWrongPassword) || errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("Open = %v, want ErrWrongPassword alone", err)
			}
		})
	}
}

// A key that is left out reads as its zero value, so a lock without a time
// is of the year 1 and stale: it holds nothing back.
func TestLockWithoutATimeIsStale(t *testing.T) {
	ctx := context.Background()
	r, _, _ := numbersRepo(t)
	h := Handle{Type: LockFile, Name: generateID(r.lockNow())}
	if err := r.putSealed(ctx, h, []byte(`{"exclusive":true}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Backup(ctx, NewStreamSource("g", strings.NewReader("more"))); err != nil {
		t.Errorf("Backup beside an exclusive lock without a time = %v, want it to pass as stale", err)
	}
	now := `{"exclusive":true,"time":"` + r.lockNow().Format(time.RFC3339) + `"}`
	if err := r.putSealed(ctx, h, []byte(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Backup(ctx, NewStreamSource("g", strings.NewReader("more"))); !errors.Is(err, ErrRepoLocked) {
		t.Errorf("Backup beside an exclusive lock taken now = %v, want ErrRepoLocked", err)
	}
}

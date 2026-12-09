package ark

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"testing"
	"time"
)

// TestWriterJSONIsPinned pins the bytes a writer of format version 1 emits for
// config, key file, master key, manifest and lock: the keys, their order, what
// an empty value leaves out, and how a time, a key and a string that is not
// UTF-8 are spelled. The default chunker sizes are those of the config. What
// Init and putKeyFile draw at random or read from the clock is pinned by its
// form, everything else byte for byte from fixed inputs.
//
// The stored fixture pins what a reader takes, this what a writer gives. Format 1
// is frozen since v0.5.0, so a change here is a change of the format: an
// earlier build of v0.5.0 or later reads what this build writes, and it
// refuses a key it does not know.
func TestWriterJSONIsPinned(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 11, 1, 9, 30, 15, 123456789, time.FixedZone("", 3600))
	same := func(what string, got []byte, want string) {
		t.Helper()
		if string(got) != want {
			t.Errorf("%s:\n%s\nwant\n%s", what, got, want)
		}
	}
	shaped := func(what string, got []byte, want string) {
		t.Helper()
		if !regexp.MustCompile("^" + want + "$").Match(got) {
			t.Errorf("%s:\n%s\nwant the form\n%s", what, got, want)
		}
	}

	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	shaped("config", readObject(t, b, Handle{Type: ConfigFile, Name: configName}),
		`\{"version":1,"id":"[0-9a-f]{64}","created_at":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{0,8}[1-9])?Z",`+
			`"chunker":\{"min":262144,"avg":1048576,"max":4194304\}\}`)

	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer repo.Close()

	mk := &masterKey{
		RepositoryID: "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",
		ConfigHash:   "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100",
		Created:      at.UTC(),
	}
	for i := range mk.DataKey {
		mk.DataKey[i], mk.IDKey[i], mk.ChunkerSeed[i] = 0x11, 0x22, 0x33
	}
	lowered := defaultKDF
	defaultKDF = productionKDF
	defer func() { defaultKDF = lowered }()
	keys := newStubBackend()
	for _, c := range []struct {
		pw   Password
		form string
	}{
		{NoPassword(), `\{"version":2,"kdf":"none","key":"([0-9a-f]+)"\}`},
		{
			NewPassword("golden"),
			`\{"version":2,"kdf":"argon2id","time":3,"memory":65536,"threads":4,"salt":"[0-9a-f]{32}",` +
				`"key":"([0-9a-f]+)"\}`,
		},
	} {
		name, err := putKeyFile(ctx, keys, repo.codec, mk, c.pw)
		if err != nil {
			t.Fatalf("putKeyFile: %v", err)
		}
		h := Handle{Type: KeyFile, Name: name}
		kf := readObject(t, keys, h)
		shaped("key file", kf, c.form)
		if !c.pw.none {
			continue
		}
		var stored keyFile
		if err := json.Unmarshal(kf, &stored); err != nil {
			t.Fatal(err)
		}
		sealed, _ := hex.DecodeString(stored.Key)
		plain, err := repo.codec.open(new([32]byte), objectAAD(h), sealed)
		if err != nil {
			t.Fatalf("open the master key: %v", err)
		}
		same("master key", plain, `{"data_key":"1111111111111111111111111111111111111111111111111111111111111111",`+
			`"id_key":"2222222222222222222222222222222222222222222222222222222222222222",`+
			`"chunker_seed":"3333333333333333333333333333333333333333333333333333333333333333",`+
			`"repository_id":"00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",`+
			`"config_hash":"ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100",`+
			`"created":"2026-11-01T08:30:15.123456789Z"}`)
	}

	built := writer
	writer = "ark v1.1.0"
	defer func() { writer = built }()
	const full, bare = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	node := "aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55"
	for _, m := range []*manifest{
		{
			Version: manifestVersion, ID: full, ParentID: bare, CreatedAt: at,
			SourceName: "/srv/caf\xe9", SourceType: SourceTypeFile,
			Labels:   map[string]string{"env": "golden", "note": "hex:"},
			Excludes: []string{"*.tmp"}, Tags: []string{"daily", "weekly"}, Host: "host", Comment: "a comment",
			Root: node,
			Stats: storedStats(SnapshotStats{
				FileCount: 1, DirCount: 2, Skipped: 3, FilesUnchanged: 4, Warnings: 5, TotalSize: 6, StoredSize: 7,
				NewChunksRawSize: 8, ChunksTotal: 9, ChunksNew: 10, ChunksReused: 11, Duration: 1500 * time.Millisecond,
			}),
		},
		{
			Version: manifestVersion, ID: bare, CreatedAt: at.Truncate(time.Second),
			SourceName: "db.sql", SourceType: SourceTypeStream, RootTree: node, Stats: storedStats(SnapshotStats{}),
		},
	} {
		if err := repo.saveManifest(ctx, m); err != nil {
			t.Fatalf("saveManifest: %v", err)
		}
	}
	read := func(typ HandleType, name string) []byte {
		t.Helper()
		data, err := repo.getSealed(ctx, Handle{Type: typ, Name: name})
		if err != nil {
			t.Fatalf("read %s/%s: %v", typ, name, err)
		}
		return data
	}
	same("manifest with every key", read(SnapshotFile, full), `{"version":1,`+
		`"id":"0123456789abcdef0123456789abcdef","parent_id":"fedcba9876543210fedcba9876543210",`+
		`"created_at":"2026-11-01T08:30:15.123456789Z","source_name":"hex:2f7372762f636166e9","source_type":"file",`+
		`"labels":{"env":"golden","note":"hex:6865783a"},"excludes":["*.tmp"],"tags":["daily","weekly"],`+
		`"host":"host","comment":"a comment",`+
		`"root":"aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55",`+
		`"stats":{"total_files":1,"total_dirs":2,"skipped":3,"files_unchanged":4,"warnings":5,"total_size":6,`+
		`"stored_size":7,"new_chunks_raw_size":8,"chunks_total":9,"chunks_new":10,"chunks_reused":11,`+
		`"duration":"1.5s"},"writer":"ark v1.1.0"}`)
	same("manifest with the required keys", read(SnapshotFile, bare), `{"version":1,`+
		`"id":"fedcba9876543210fedcba9876543210","created_at":"2026-11-01T08:30:15Z","source_name":"db.sql",`+
		`"source_type":"stream","host":"",`+
		`"root_tree":"aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55aa55",`+
		`"stats":{"total_files":0,"total_dirs":0,"skipped":0,"total_size":0,"stored_size":0,`+
		`"new_chunks_raw_size":0,"chunks_total":0,"chunks_new":0,"chunks_reused":0,"duration":"0s"},`+
		`"writer":"ark v1.1.0"}`)

	lockName := generateID(at)
	lock := lockObject{
		Time: at.UTC(), Exclusive: true, Hostname: "host\xff", Username: "user", PID: 4294967295, UID: 1000, GID: 100,
	}
	if err := repo.putLock(ctx, lockName, lock); err != nil {
		t.Fatalf("putLock: %v", err)
	}
	same("lock", read(LockFile, lockName), `{"time":"2026-11-01T08:30:15.123456789Z","exclusive":true,`+
		`"hostname":"hex:686f7374ff","username":"user","pid":4294967295,"uid":1000,"gid":100}`)
}

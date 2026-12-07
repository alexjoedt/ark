package ark

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alexjoedt/ark/chunker"
)

// stubBackend is a minimal in-package Backend. An internal test cannot import
// arkmem, that would be an import cycle. It is mutex guarded because the
// Backend contract requires it: the lock refresh goroutine writes while the
// test reads.
type stubBackend struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newStubBackend() *stubBackend { return &stubBackend{objects: make(map[string][]byte)} }

func stubKey(h Handle) string { return h.Type.String() + "/" + h.Name }

func (b *stubBackend) Put(_ context.Context, h Handle, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[stubKey(h)] = data
	return nil
}

func (b *stubBackend) Get(_ context.Context, h Handle) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.objects[stubKey(h)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, h.Name)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (b *stubBackend) GetRange(_ context.Context, h Handle, offset, length int64) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.objects[stubKey(h)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, h.Name)
	}
	if offset < 0 || length < 0 || offset > int64(len(data)) || length > int64(len(data))-offset {
		return nil, io.ErrUnexpectedEOF
	}
	return bytes.Clone(data[offset : offset+length]), nil
}

func (b *stubBackend) Exists(_ context.Context, h Handle) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.objects[stubKey(h)]
	return ok, nil
}

func (b *stubBackend) Delete(_ context.Context, h Handle) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, stubKey(h))
	return nil
}

func (b *stubBackend) List(_ context.Context, t HandleType, fn func(BlobInfo) error) error {
	b.mu.Lock()
	objects := make(map[string][]byte, len(b.objects))
	maps.Copy(objects, b.objects)
	b.mu.Unlock()

	prefix := t.String() + "/"
	for k, data := range objects {
		if len(k) <= len(prefix) || k[:len(prefix)] != prefix {
			continue
		}
		if err := fn(BlobInfo{Name: k[len(prefix):], Size: int64(len(data))}); err != nil {
			return err
		}
	}
	return nil
}

func (b *stubBackend) Stat(_ context.Context, h Handle) (BlobInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.objects[stubKey(h)]
	if !ok {
		return BlobInfo{}, fmt.Errorf("%w: %s", ErrNotFound, h.Name)
	}
	return BlobInfo{Name: h.Name, Size: int64(len(data))}, nil
}

func (b *stubBackend) Sync(context.Context) error { return nil }

func (b *stubBackend) Close() error { return nil }

// TestOpenTakesChunkerParametersFromTheConfig is the check that a repository
// chunks with the parameters it was created with, not with whatever the code
// defaults happen to be in this build.
func TestOpenTakesChunkerParametersFromTheConfig(t *testing.T) {
	ctx := context.Background()
	b := newStubBackend()

	want := chunker.Config{MinSize: 1 << 19, AvgSize: 1 << 21, MaxSize: 1 << 23}
	if want == chunker.DefaultConfig() {
		t.Fatal("the test parameters equal the code defaults, pick different ones")
	}
	if err := Init(ctx, b, NoPassword(), WithChunkerConfig(want)); err != nil {
		t.Fatalf("Init: %v", err)
	}

	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer repo.Close()

	want.Seed, want.IDKey = repo.key.ChunkerSeed, repo.key.IDKey
	if repo.chunker != want {
		t.Errorf("repo.chunker = %+v, want %+v", repo.chunker, want)
	}
}

// TestOpenDefaultRepositoryUsesTheWrittenDefaults pins that even the default
// path reads the numbers back from the config rather than calling
// chunker.DefaultConfig at backup time.
func TestOpenDefaultRepositoryUsesTheWrittenDefaults(t *testing.T) {
	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Rewrite the config with different, still valid parameters, as an older
	// build with other defaults would have written it, and rebind the key.
	stored := chunkerParams{Min: 1 << 16, Avg: 1 << 19, Max: 1 << 21}
	rebindConfig(t, b, func(cfg *repositoryConfig) { cfg.Chunker = stored })

	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer repo.Close()

	want := stored.toChunkerConfig()
	want.Seed, want.IDKey = repo.key.ChunkerSeed, repo.key.IDKey
	if repo.chunker != want {
		t.Errorf("repo.chunker = %+v, want the stored %+v", repo.chunker, want)
	}
}

// TestOpenRejectsTheFormatBeforePacks opens a repository as the build before
// packs wrote it: format version 3, its key bound to that config. Its chunks
// and tree nodes are one object each, which this build does not read, so
// Open refuses it and names both versions.
func TestOpenRejectsTheFormatBeforePacks(t *testing.T) {
	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	rebindConfig(t, b, func(cfg *repositoryConfig) { cfg.Version = 3 })

	_, err := Open(ctx, b, NoPassword())
	if !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("Open = %v, want ErrUnsupportedFormat", err)
	}
	for _, want := range []string{"format version 3", "reads version 1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Open = %q, want it to name %q", err, want)
		}
	}
}

// rebindConfig rewrites the config object of b with change applied and
// replaces its key file by one bound to the new bytes, as Init would have
// written them.
func rebindConfig(t *testing.T, b Backend, change func(*repositoryConfig)) {
	t.Helper()
	rebindConfigBytes(t, b, func(data []byte) []byte {
		cfg, err := parseRepositoryConfig(data)
		if err != nil {
			t.Fatalf("parseRepositoryConfig: %v", err)
		}
		change(&cfg)
		if data, err = json.Marshal(cfg); err != nil {
			t.Fatalf("marshal config: %v", err)
		}
		return data
	})
}

// rebindConfigBytes is rebindConfig for a change to the stored bytes.
func rebindConfigBytes(t *testing.T, b Backend, change func([]byte) []byte) {
	t.Helper()
	ctx := context.Background()
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer repo.Close()

	data, err := readRepositoryConfig(ctx, b)
	if err != nil {
		t.Fatalf("readRepositoryConfig: %v", err)
	}
	data = change(data)
	if err := b.Put(ctx, Handle{Type: ConfigFile, Name: configName}, bytes.NewReader(data)); err != nil {
		t.Fatalf("write config: %v", err)
	}
	repo.key.ConfigHash = configHash(data)
	if _, err := putKeyFile(ctx, b, repo.codec, repo.key, NoPassword()); err != nil {
		t.Fatalf("putKeyFile: %v", err)
	}
	if err := b.Delete(ctx, Handle{Type: KeyFile, Name: repo.keyName}); err != nil {
		t.Fatalf("delete old key file: %v", err)
	}
}

// TestOpenRejectsAMasterKeyWithoutConfigHash pins that there is no path
// around the config binding: a master key that carries no config_hash does
// not match the config, like one that carries another hash.
func TestOpenRejectsAMasterKeyWithoutConfigHash(t *testing.T) {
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

	blob, err := json.Marshal(repo.key)
	if err != nil {
		t.Fatalf("marshal master key: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(blob, &fields); err != nil {
		t.Fatalf("unmarshal master key: %v", err)
	}
	if _, ok := fields["config_hash"]; !ok {
		t.Fatal("master key has no config_hash field")
	}
	delete(fields, "config_hash")
	if blob, err = json.Marshal(fields); err != nil {
		t.Fatalf("marshal master key: %v", err)
	}
	resealMasterKey(t, b, repo, blob)

	_, err = Open(ctx, b, NoPassword())
	if !errors.Is(err, ErrCorruptConfig) || !strings.Contains(err.Error(), "no config binding") {
		t.Errorf("Open = %v, want ErrCorruptConfig naming the missing binding", err)
	}
}

// resealMasterKey replaces the key file of repo by one that seals blob.
func resealMasterKey(t *testing.T, b Backend, repo *Repository, blob []byte) {
	t.Helper()
	var wrap [32]byte
	h := Handle{Type: KeyFile, Name: repo.keyName}
	kf, err := json.Marshal(keyFile{
		Version: keyFileVersion,
		KDF:     kdfNone,
		Key:     hex.EncodeToString(repo.codec.seal(&wrap, objectAAD(h), blob)),
	})
	if err != nil {
		t.Fatalf("marshal key file: %v", err)
	}
	if err := b.Put(context.Background(), h, bytes.NewReader(kf)); err != nil {
		t.Fatalf("put key file: %v", err)
	}
}

// TestOpenRefusesUnknownKeys: the config and the master key are decoded
// strictly. A key this build does not know, in the object or in a nested one,
// is something a later build wrote for a reader to act on, so Open refuses
// the repository and names the key instead of dropping it. The key file
// header is a row of TestOpenRejectsUnknownKeyFiles. A master key sealed
// under a format byte this build does not know, or with a value of another
// type, is refused the same way, not taken for a wrong password.
func TestOpenRefusesUnknownKeys(t *testing.T) {
	ctx := context.Background()
	later := func(data []byte, before string) []byte {
		return bytes.Replace(data, []byte(before), []byte(`"later":true,`+before), 1)
	}
	const laterKey = `key "later"`
	for name, tc := range map[string]struct {
		change func(t *testing.T, b Backend)
		names  string
	}{
		"config": {func(t *testing.T, b Backend) {
			rebindConfigBytes(t, b, func(data []byte) []byte { return later(data, `"version"`) })
		}, laterKey},
		"config chunker": {func(t *testing.T, b Backend) {
			rebindConfigBytes(t, b, func(data []byte) []byte { return later(data, `"min"`) })
		}, laterKey},
		"master key format byte": {func(t *testing.T, b Backend) {
			repo, err := Open(ctx, b, NoPassword())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer repo.Close()
			kf, err := readKeyFile(ctx, b, repo.keyName)
			if err != nil {
				t.Fatalf("readKeyFile: %v", err)
			}
			sealed, _ := hex.DecodeString(kf.Key)
			var wrap [32]byte
			h := Handle{Type: KeyFile, Name: repo.keyName}
			if sealed, err = retag(&wrap, objectAAD(h), sealed, 0x04); err != nil {
				t.Fatalf("retag: %v", err)
			}
			kf.Key = hex.EncodeToString(sealed)
			data, _ := json.Marshal(kf)
			if err := b.Put(ctx, h, bytes.NewReader(data)); err != nil {
				t.Fatalf("put key file: %v", err)
			}
		}, "0x04"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStubBackend()
			if err := Init(ctx, b, NoPassword()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			tc.change(t, b)

			_, err := Open(ctx, b, NoPassword())
			if !errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrCorruptConfig) {
				t.Fatalf("Open = %v, want ErrUnsupportedFormat alone", err)
			}
			if !strings.Contains(err.Error(), tc.names) {
				t.Errorf("Open = %q, want it to name %s", err, tc.names)
			}
		})
	}
}

// TestDecodeStrict pins what the readers of config, key file, manifest and
// lock rely on: an unknown key is ErrUnsupportedFormat and named, at any
// depth and whatever else does not decode, and other input [json.Unmarshal]
// refuses stays refused, as a plain error.
func TestDecodeStrict(t *testing.T) {
	for in, unsupported := range map[string]bool{
		`{"version":1,"chunker":{"min":1}}`:           false,
		`{"version":1,"later":0}`:                     true,
		`{"version":1,"chunker":{"min":1,"later":0}}`: true,
		// A value that does not decode hides no key, before it or after it.
		`{"later":0,"version":"1"}`:                         true,
		`{"version":"1","chunker":[{"later":0}],"later":0}`: true,
		`{"later":0,"version":1}{}`:                         true,
	} {
		var cfg repositoryConfig
		err := decodeStrict("config", []byte(in), &cfg)
		if unsupported != errors.Is(err, ErrUnsupportedFormat) || (!unsupported && err != nil) {
			t.Errorf("%s: decodeStrict = %v, want ErrUnsupportedFormat: %v", in, err, unsupported)
		}
		if unsupported && !strings.Contains(err.Error(), `config has the key "later"`) {
			t.Errorf("%s: decodeStrict = %q, want it to name the object and the key", in, err)
		}
	}
	for _, in := range []string{
		`{"version":1}{}`, `{"version":1}}`, `{"version":"1"}`, `{"version":1`, ``,
		`{"version":"1","chunker":[{"later":0}]}`, `{"chunker":{"min":{"later":0}}}`,
	} {
		var cfg repositoryConfig
		if err := decodeStrict("config", []byte(in), &cfg); err == nil || errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("%q: decodeStrict = %v, want an error that is not ErrUnsupportedFormat", in, err)
		}
	}
}

// TestArchiveMetadataIsDecodedStrictly: an import stores the manifest of its
// archive, so a key it dropped there would be lost to every later reader. The
// metadata is refused like a stored manifest a later build wrote.
func TestArchiveMetadataIsDecodedStrictly(t *testing.T) {
	for in, names := range map[string]string{
		`{"version":1,"source_name":"app"}`:             "",
		`{"version":1,"source":{"volume":"pgdata"}}`:    `the archive metadata has the key "source"`,
		`{"id":"01ab","source":{"volume":"pgdata"}}`:    "manifest version 0",
		`{"version":2,"stats":{"total_files":"all"}}`:   "manifest version 2",
		`{"version":1,"later":true}`:                    `the archive metadata has the key "later"`,
		`{"version":1,"stats":{"later":1}}`:             `the archive metadata has the key "later"`,
		`{"version":1,"stats":{"compression_ratio":0}}`: `the archive metadata has the key "compression_ratio"`,
		`{"source_name":"app"}`:                         "manifest version 0",
		`{"version":2}`:                                 "manifest version 2",
	} {
		_, err := parseArchiveMetadata([]byte(in))
		switch {
		case names == "" && err != nil:
			t.Errorf("%s: parseArchiveMetadata = %v, want it read", in, err)
		case names != "" && (!errors.Is(err, ErrUnsupportedFormat) || !strings.Contains(err.Error(), names)):
			t.Errorf("%s: parseArchiveMetadata = %v, want ErrUnsupportedFormat naming %s", in, err, names)
		}
	}
}

func putFeatures(t *testing.T, b Backend, body string) {
	t.Helper()
	ctx := context.Background()
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer repo.Close()
	h := Handle{Type: ConfigFile, Name: featuresName}
	if err := repo.putSealed(ctx, h, []byte(body)); err != nil {
		t.Fatalf("write features: %v", err)
	}
}

func TestOpenReadsTheFeaturesObject(t *testing.T) {
	ctx := context.Background()
	open := func(t *testing.T, b Backend) error {
		t.Helper()
		repo, err := Open(ctx, b, NoPassword())
		if err == nil {
			repo.Close()
		}
		return err
	}
	newRepo := func(t *testing.T) Backend {
		t.Helper()
		b := newStubBackend()
		if err := Init(ctx, b, NoPassword()); err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("none", func(t *testing.T) {
		b := newRepo(t)
		if ok, _ := b.Exists(ctx, Handle{Type: ConfigFile, Name: featuresName}); ok {
			t.Fatal("Init wrote a features object")
		}
		if err := open(t, b); err != nil {
			t.Fatalf("Open: %v", err)
		}
	})
	t.Run("empty", func(t *testing.T) {
		b := newRepo(t)
		putFeatures(t, b, `{"required":[]}`)
		if err := open(t, b); err != nil {
			t.Fatalf("Open: %v", err)
		}
	})
	t.Run("unknown feature", func(t *testing.T) {
		b := newRepo(t)
		putFeatures(t, b, `{"required":["packv2"]}`)
		err := open(t, b)
		if !errors.Is(err, ErrUnsupportedFormat) || !strings.Contains(err.Error(), "packv2") ||
			!strings.Contains(err.Error(), "newer ark") {
			t.Fatalf("Open = %v, want ErrUnsupportedFormat naming the feature", err)
		}
	})
	t.Run("unknown key", func(t *testing.T) {
		b := newRepo(t)
		putFeatures(t, b, `{"required":[],"required_to_write":[],"optional":[]}`)
		if err := open(t, b); !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("Open = %v, want ErrUnsupportedFormat", err)
		}
	})
	for _, body := range []string{
		`{"required":"packv2"}`, `{"required":{"packv2":1}}`, `[]`, `{"required":[]} {}`,
		`{"required":[],"required_to_write":"packv2"}`,
	} {
		t.Run("undecodable "+body, func(t *testing.T) {
			b := newRepo(t)
			putFeatures(t, b, body)
			if err := open(t, b); !errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrCorruptConfig) {
				t.Fatalf("Open = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
	t.Run("init over a features object", func(t *testing.T) {
		b := newRepo(t)
		putFeatures(t, b, `{"required":[]}`)
		if err := b.Delete(ctx, Handle{Type: ConfigFile, Name: configName}); err != nil {
			t.Fatal(err)
		}
		if err := Init(ctx, b, NoPassword()); !errors.Is(err, ErrAlreadyInitialized) {
			t.Fatalf("Init = %v, want ErrAlreadyInitialized", err)
		}
	})
	t.Run("damaged", func(t *testing.T) {
		b := newRepo(t)
		putFeatures(t, b, `{"required":[]}`)
		h := Handle{Type: ConfigFile, Name: featuresName}
		obj, err := readWhole(ctx, b, h)
		if err != nil {
			t.Fatal(err)
		}
		obj[len(obj)-1] ^= 1
		if err := b.Put(ctx, h, bytes.NewReader(obj)); err != nil {
			t.Fatal(err)
		}
		if err := open(t, b); !errors.Is(err, ErrCorruptConfig) {
			t.Fatalf("Open = %v, want ErrCorruptConfig", err)
		}
	})
}

func TestOpenCostsOneGetForTheFeatures(t *testing.T) {
	ctx := context.Background()
	count := func(t *testing.T, b *InstrumentedBackend) (gets, lists int64) {
		t.Helper()
		before := b.Stats()
		repo, err := Open(ctx, b, NoPassword())
		if err != nil {
			t.Fatal(err)
		}
		repo.Close()
		after := b.Stats()
		return after.Get.Calls - before.Get.Calls, after.List.Calls - before.List.Calls
	}
	b := Instrument(newStubBackend())
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatal(err)
	}
	// config, key file and features: the features Get is issued whether or
	// not the object exists. The one List is the key file listing.
	for _, with := range []bool{false, true} {
		if with {
			putFeatures(t, b, `{"required":[]}`)
		}
		if gets, lists := count(t, b); gets != 3 || lists != 1 {
			t.Errorf("features object %v: Open issued %d Gets and %d Lists, want 3 and 1", with, gets, lists)
		}
	}
}

// A master key without a key field, or with an all-zero one, would seal and
// name every object under zero keys: only a wrap key holder can write it, and
// Open refuses it rather than run on it.
func TestOpenRefusesAMasterKeyWithoutAKey(t *testing.T) {
	ctx := context.Background()
	zero := `"` + strings.Repeat("0", 64) + `"`
	for _, tc := range []struct{ name, field, value string }{
		{"data_key missing", "data_key", ""},
		{"id_key missing", "id_key", ""},
		{"chunker_seed missing", "chunker_seed", ""},
		{"repository_id missing", "repository_id", ""},
		{"repository_id empty", "repository_id", `""`},
		{"data_key zero", "data_key", zero},
		{"id_key zero", "id_key", zero},
		{"chunker_seed zero", "chunker_seed", zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newStubBackend()
			if err := Init(ctx, b, NoPassword()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			repo, err := Open(ctx, b, NoPassword())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer repo.Close()
			blob, err := json.Marshal(repo.key)
			if err != nil {
				t.Fatalf("marshal master key: %v", err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(blob, &fields); err != nil {
				t.Fatalf("unmarshal master key: %v", err)
			}
			if tc.value == "" {
				delete(fields, tc.field)
			} else {
				fields[tc.field] = json.RawMessage(tc.value)
			}
			if blob, err = json.Marshal(fields); err != nil {
				t.Fatalf("marshal master key: %v", err)
			}
			resealMasterKey(t, b, repo, blob)

			_, err = Open(ctx, b, NoPassword())
			if !errors.Is(err, ErrUnsupportedFormat) || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("Open = %v, want ErrUnsupportedFormat naming %s", err, tc.field)
			}
		})
	}
}

// featuresGets counts the Gets of the features object.
type featuresGets struct {
	Backend

	n atomic.Int64
}

func (b *featuresGets) Get(ctx context.Context, h Handle) (io.ReadCloser, error) {
	if h == (Handle{Type: ConfigFile, Name: featuresName}) {
		b.n.Add(1)
	}
	return b.Backend.Get(ctx, h)
}

// A handle that stays open reads the features object again with every lock
// it takes: once it holds the lock, and never per blob.
func TestALockReadsTheFeaturesObject(t *testing.T) {
	ctx := context.Background()
	stub := newStubBackend()
	b := &featuresGets{Backend: stub}
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	content := make([]byte, 4<<20)
	rng := rand.NewChaCha8([32]byte{1})
	_, _ = rng.Read(content)
	var snap *Snapshot
	ops := []struct {
		name string
		run  func() error
	}{
		{"Backup", func() error {
			s, err := repo.Backup(ctx, NewStreamSource("f", bytes.NewReader(content)))
			if err == nil {
				snap = s
			}
			return err
		}},
		{"Verify", func() error { _, err := repo.Verify(ctx, snap.ID); return err }},
		{"OpenReader", func() error {
			rd, err := repo.OpenReader(ctx)
			if err == nil {
				err = rd.Close()
			}
			return err
		}},
		{"Forget", func() error {
			_, err := repo.Forget(ctx, ForgetPolicy{}, SnapshotFilter{IDs: []SnapshotID{snap.ID}})
			return err
		}},
		{"Prune", func() error { _, err := repo.Prune(ctx); return err }},
	}
	for _, op := range ops {
		before := b.n.Load()
		if err := op.run(); err != nil {
			t.Fatalf("%s: %v", op.name, err)
		}
		if got := b.n.Load() - before; got != 1 {
			t.Errorf("%s read the features object %d times, want once", op.name, got)
		}
	}
	if snap.Stats.ChunksTotal < 2 {
		t.Fatalf("the backup stored %d chunks, the test needs several", snap.Stats.ChunksTotal)
	}

	if err := ops[0].run(); err != nil {
		t.Fatal(err)
	}
	before := b.n.Load()
	if _, err := repo.Snapshots(ctx, SnapshotFilter{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Info(ctx); err != nil {
		t.Fatal(err)
	}
	if got := b.n.Load() - before; got != 0 {
		t.Errorf("Snapshots and Info take no lock and read the features object %d times", got)
	}

	// A later build turns a feature on while this handle is open.
	h := Handle{Type: ConfigFile, Name: featuresName}
	if err := repo.putSealed(ctx, h, []byte(`{"required":["packv2"]}`)); err != nil {
		t.Fatal(err)
	}
	stub.mu.Lock()
	want := maps.Clone(stub.objects)
	stub.mu.Unlock()
	refused := []struct {
		name string
		run  func() error
	}{
		{"Backup", ops[0].run},
		{"Restore", func() error { _, err := repo.Restore(ctx, snap.ID, nil); return err }},
		{"Verify", ops[1].run},
		{"OpenReader", ops[2].run},
		{"Forget", ops[3].run},
		{"Prune", ops[4].run},
	}
	for _, op := range refused {
		err := op.run()
		if !errors.Is(err, ErrUnsupportedFormat) || !strings.Contains(err.Error(), "packv2") {
			t.Errorf("%s = %v, want ErrUnsupportedFormat naming the feature", op.name, err)
		}
		stub.mu.Lock()
		same := maps.EqualFunc(want, stub.objects, bytes.Equal)
		stub.mu.Unlock()
		if !same {
			t.Fatalf("%s changed the repository, its lock included", op.name)
		}
	}
}

type nopSink struct{}

func (nopSink) Open(context.Context, SourceMeta) error { return nil }

func (nopSink) Receive(_ context.Context, _ FileInfo, r io.Reader) error {
	if r == nil {
		return nil
	}
	_, err := io.Copy(io.Discard, r)
	return err
}

func (nopSink) Close() error { return nil }

// A name in required_to_write leaves the repository open to every operation
// that stores nothing but its own lock and refuses every other. The table
// names every exported method of Repository.
func TestAFeatureRequiredToWrite(t *testing.T) {
	testAFeatureRequired(t, "required_to_write", accessWrite)
}

// A name in required_to_remove refuses every operation that removes a
// snapshot, a pack, an index object or the locks of others, and leaves the
// repository open to every other: backup, import and a password change store
// what they store, a reader stores the lost-pack marker. The handle was open
// before the name appeared, and refuses at its next lock.
func TestAFeatureRequiredToRemove(t *testing.T) {
	testAFeatureRequired(t, "required_to_remove", accessRemove)
}

// testAFeatureRequired runs every exported method of Repository in a
// repository whose features object names a feature in the list key, and wants
// every operation with an access of refused or more refused, naming the
// feature, without a change to the repository.
func testAFeatureRequired(t *testing.T, key string, refused access) {
	t.Helper()
	ctx := context.Background()
	stub := newStubBackend()
	if err := Init(ctx, stub, NoPassword()); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	repo, err := Open(ctx, stub, NoPassword(), WithLogger(slog.New(slog.NewTextHandler(&logged, nil))))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	content := make([]byte, 1<<20)
	rng := rand.NewChaCha8([32]byte{2})
	_, _ = rng.Read(content)
	snap, err := repo.Backup(ctx, NewStreamSource("f", bytes.NewReader(content)))
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := repo.Export(ctx, snap.ID, &archive); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Forget(ctx, ForgetPolicy{}, SnapshotFilter{IDs: []SnapshotID{snap.ID}}); err != nil {
		t.Fatal(err)
	}
	if snap, err = repo.Backup(ctx, NewStreamSource("g", bytes.NewReader(content[:1<<19]))); err != nil {
		t.Fatal(err)
	}
	// A lock of another process, old enough for Unlock to remove it.
	stale := newLockObject(repo.lockNow().Add(-2*lockStaleAge), false)
	if err := repo.putLock(ctx, generateID(stale.Time), stale); err != nil {
		t.Fatal(err)
	}

	h := Handle{Type: ConfigFile, Name: featuresName}
	if err := repo.putSealed(ctx, h, []byte(`{"required":[],"`+key+`":["packv2"]}`)); err != nil {
		t.Fatal(err)
	}
	if again, err := Open(ctx, stub, NoPassword()); err != nil {
		t.Fatalf("Open = %v, want the repository open to read", err)
	} else {
		again.Close()
	}

	one := SnapshotFilter{IDs: []SnapshotID{snap.ID}}
	ops := []struct {
		name   string
		access access
		run    func() error
	}{
		{"ID", accessRead, func() error { _ = repo.ID(); return nil }},
		{"Snapshots", accessRead, func() error { _, err := repo.Snapshots(ctx, SnapshotFilter{}); return err }},
		{"Snapshot", accessRead, func() error { _, err := repo.Snapshot(ctx, snap.ID); return err }},
		{"Locks", accessRead, func() error { _, err := repo.Locks(ctx); return err }},
		{"Info", accessRead, func() error { _, err := repo.Info(ctx); return err }},
		{"Info exact", accessRead, func() error { _, err := repo.Info(ctx, WithInfoExact()); return err }},
		{"Restore", accessRead, func() error { _, err := repo.Restore(ctx, snap.ID, nopSink{}); return err }},
		{"Export", accessRead, func() error { return repo.Export(ctx, snap.ID, io.Discard) }},
		{"Verify", accessRead, func() error { _, err := repo.Verify(ctx, snap.ID); return err }},
		{"Check", accessRead, func() error { _, err := repo.Check(ctx); return err }},
		{"Walk", accessRead, func() error { return repo.Walk(ctx, snap.ID, func(FileInfo) error { return nil }) }},
		{"OpenReader", accessRead, func() error {
			rd, err := repo.OpenReader(ctx)
			if err == nil {
				err = rd.Close()
			}
			return err
		}},
		{"Forget dry run", accessRead, func() error {
			_, err := repo.Forget(ctx, ForgetPolicy{}, one, WithForgetDryRun())
			return err
		}},
		{"Prune dry run", accessRead, func() error { _, err := repo.Prune(ctx, WithPruneDryRun()); return err }},
		{"Backup", accessWrite, func() error {
			_, err := repo.Backup(ctx, NewStreamSource("f", bytes.NewReader(content)))
			return err
		}},
		{"Import", accessWrite, func() error {
			_, err := repo.Import(ctx, bytes.NewReader(archive.Bytes()))
			return err
		}},
		{"Forget", accessRemove, func() error { _, err := repo.Forget(ctx, ForgetPolicy{}, one); return err }},
		{"Prune", accessRemove, func() error { _, err := repo.Prune(ctx); return err }},
		{"RebuildIndex", accessRemove, func() error { _, err := repo.RebuildIndex(ctx); return err }},
		{"ChangePassword", accessWrite, func() error { return repo.ChangePassword(ctx, NewPassword("pw")) }},
		{"Unlock", accessRemove, func() error { _, err := repo.Unlock(ctx); return err }},
		{"Unlock force", accessRemove, func() error { _, err := repo.Unlock(ctx, WithForce()); return err }},
	}

	listed := map[string]bool{"Close": true}
	for _, op := range ops {
		method, _, _ := strings.Cut(op.name, " ")
		listed[method] = true
	}
	for typ, i := reflect.TypeFor[*Repository](), 0; i < typ.NumMethod(); i++ {
		if name := typ.Method(i).Name; !listed[name] {
			t.Errorf("Repository.%s is not in the table: say whether it writes or removes", name)
		}
	}

	objects := func() map[string][]byte {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		return maps.Clone(stub.objects)
	}
	verb := "removing"
	if refused == accessWrite {
		verb = "writing"
	}
	for _, op := range ops {
		want := objects()
		err := op.run()
		switch {
		case op.access < refused && err != nil:
			t.Errorf("%s = %v, want it to run", op.name, err)
		case op.access >= refused && (!errors.Is(err, ErrUnsupportedFormat) || !strings.Contains(err.Error(), "packv2") ||
			!strings.Contains(err.Error(), verb)):
			t.Errorf("%s = %v, want ErrUnsupportedFormat naming the feature", op.name, err)
		}
		changed := !maps.EqualFunc(want, objects(), bytes.Equal)
		if (op.access == accessRead || op.access >= refused) && changed {
			t.Fatalf("%s changed the repository, or left its lock", op.name)
		}
		if op.access == accessWrite && op.access < refused && !changed {
			t.Errorf("%s stored nothing, want it to write as in any repository", op.name)
		}
	}

	// With a data pack gone, an operation that loads the data index would
	// store the lost-pack marker. It is none of the locks, so it stays out.
	stub.mu.Lock()
	lost := 0
	for name := range stub.objects {
		if strings.HasPrefix(name, DataPackFile.String()+"/") {
			delete(stub.objects, name)
			lost++
		}
	}
	stub.mu.Unlock()
	if lost == 0 {
		t.Fatal("the repository holds no data pack")
	}
	if refused == accessRemove {
		// It adds a marker and removes nothing, and only a prune drops it.
		if _, err := repo.Check(ctx); err != nil {
			t.Fatalf("Check = %v, want the loss in its result", err)
		}
		if !repo.lostPacksMarked(ctx) {
			t.Fatal("Check stored no lost-pack marker in a repository that requires a feature only to remove")
		}
		return
	}
	want := objects()
	for _, name := range []string{"Info exact", "Prune dry run", "Check", "Verify"} {
		for _, op := range ops {
			if op.name != name {
				continue
			}
			// What the operation reports about the loss is its own matter.
			_ = op.run()
			if !maps.EqualFunc(want, objects(), bytes.Equal) {
				t.Fatalf("%s stored something in a repository it may not write to", name)
			}
		}
	}
	if strings.Contains(logged.String(), "failed to store the lost-pack marker") ||
		!strings.Contains(logged.String(), "this build may not write") {
		t.Errorf("the unstored marker is logged as a failure, not as a repository this build may not write to:\n%s",
			logged.String())
	}

	// The same operations store the marker once the repository asks for nothing.
	if err := stub.Delete(ctx, h); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Check(ctx); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !repo.lostPacksMarked(ctx) {
		t.Fatal("Check stored no lost-pack marker, so the test above proves nothing")
	}
}

// A manifest names the build that stored it: a backup and an import set the
// build that runs, whatever the archive says, and a manifest without the key
// loads.
func TestManifestNamesItsWriter(t *testing.T) {
	if version, ok := strings.CutPrefix(writer, "ark "); !ok || version == "" {
		t.Fatalf("writer = %q, want ark and a version", writer)
	}
	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	this := writer
	t.Cleanup(func() { writer = this })
	writer = "ark v0.0.1"
	snap, err := repo.Backup(ctx, NewStreamSource("f", strings.NewReader("content")))
	writer = this
	if err != nil {
		t.Fatal(err)
	}
	if snap.Writer != "ark v0.0.1" {
		t.Fatalf("Backup: writer %q, want the build that ran", snap.Writer)
	}
	var archive bytes.Buffer
	if err := repo.Export(ctx, snap.ID, &archive); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(archive.Bytes(), []byte(`"writer": "ark v0.0.1"`)) {
		t.Fatal("the archive metadata does not name the writer of the snapshot")
	}
	if _, err := repo.Forget(ctx, ForgetPolicy{}, SnapshotFilter{IDs: []SnapshotID{snap.ID}}); err != nil {
		t.Fatal(err)
	}
	imported, err := repo.Import(ctx, &archive)
	if err != nil {
		t.Fatal(err)
	}
	if imported.Writer != this {
		t.Fatalf("Import: writer %q, want the importing build %q", imported.Writer, this)
	}

	m, err := repo.loadManifest(ctx, imported.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m.Writer != this {
		t.Fatalf("stored writer %q, want %q", m.Writer, this)
	}
	m.Writer = ""
	data, err := json.Marshal(m.stored())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("writer")) {
		t.Fatalf("a manifest without a writer stores the key: %s", data)
	}
	if err := repo.putSealed(ctx, Handle{Type: SnapshotFile, Name: string(m.ID)}, data); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.Snapshot(ctx, m.ID); err != nil || got.Writer != "" {
		t.Fatalf("Snapshot = %+v, %v, want one without a writer", got, err)
	}
}

// A master key with a key of a later build is refused by name. Open reaches
// this check only for a key file that stays inside the bound on its length,
// so the check is the backstop for one a later build kept short.
func TestMasterKeyRefusesWhatItHasNoFieldFor(t *testing.T) {
	blob, err := json.Marshal(newMasterKey("id"))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		blob  []byte
		names string
	}{
		"a later key":  {bytes.Replace(blob, []byte(`{`), []byte(`{"later":true,`), 1), `"later"`},
		"a label":      {bytes.Replace(blob, []byte(`{`), []byte(`{"label":"x",`), 1), `"label"`},
		"another type": {editJSON(t, blob, func(f map[string]json.RawMessage) { f["created"] = json.RawMessage(`1`) }), "cannot unmarshal"},
	} {
		t.Run(name, func(t *testing.T) {
			var mk masterKey
			err := decodeStrict("the master key of key file x", tc.blob, &mk)
			if err == nil || !strings.Contains(err.Error(), tc.names) {
				t.Errorf("decodeStrict = %v, want it to name %s", err, tc.names)
			}
		})
	}
}

// A config of another format version is refused for its version, whatever
// else in it a later build changed: the message names version 2 and version
// 1, not a key, a number or JSON that this build cannot read. The key file of
// the repository is one a build of version 1 reads, so Open reaches it only
// because the version is judged before the key files.
func TestConfigVersionIsJudgedBeforeAnythingElse(t *testing.T) {
	ctx := context.Background()
	for name, edit := range map[string]func(t *testing.T, data []byte) []byte{
		"the version alone": func(t *testing.T, data []byte) []byte {
			return editJSON(t, data, func(f map[string]json.RawMessage) { f["version"] = json.RawMessage(`2`) })
		},
		"an added key": func(t *testing.T, data []byte) []byte {
			return editJSON(t, data, func(f map[string]json.RawMessage) {
				f["version"], f["new"] = json.RawMessage(`2`), json.RawMessage(`true`)
			})
		},
		"a removed key": func(t *testing.T, data []byte) []byte {
			return editJSON(t, data, func(f map[string]json.RawMessage) {
				f["version"] = json.RawMessage(`2`)
				delete(f, "chunker")
			})
		},
		"a bad number": func(t *testing.T, data []byte) []byte {
			return bytes.Replace(data, []byte(`"version":1`), []byte(`"version":2,"x":1e999999999999`), 1)
		},
		"data after the value": func(t *testing.T, data []byte) []byte {
			return append(bytes.Replace(data, []byte(`"version":1`), []byte(`"version":2`), 1), "{}"...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStubBackend()
			if err := Init(ctx, b, NoPassword()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			rebindConfigBytes(t, b, func(data []byte) []byte { return edit(t, data) })

			_, err := Open(ctx, b, NoPassword())
			if !errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrCorruptConfig) {
				t.Fatalf("Open = %v, want ErrUnsupportedFormat alone", err)
			}
			for _, want := range []string{"format version 2", "reads version 1"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Open = %q, want it to name %q", err, want)
				}
			}
		})
	}
}

func TestConfigWithNoVersionNumberKeepsItsError(t *testing.T) {
	for in, want := range map[string]string{
		`{"id":"x"}`:                      "format version 0",
		`{"version":"2","id":"x"}`:        "not valid JSON",
		`{"version":2.5,"id":"x"}`:        "not valid JSON",
		`{"version":4294967296,"id":"x"}`: "not valid JSON",
		`{"version":-1,"id":"x"}`:         "not valid JSON",
	} {
		_, err := parseRepositoryConfig([]byte(in))
		if !errors.Is(err, ErrUnsupportedFormat) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: parseRepositoryConfig = %v, want ErrUnsupportedFormat with %q", in, err, want)
		}
	}
}

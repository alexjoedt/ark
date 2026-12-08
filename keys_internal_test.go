package ark

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// productionKDF is defaultKDF before TestMain lowers it.
var productionKDF = defaultKDF

func TestDefaultKDFIsRFC9106SecondOption(t *testing.T) {
	want := kdfParams{Time: 3, Memory: 64 * 1024, Threads: 4}
	if productionKDF != want {
		t.Errorf("defaultKDF = %+v, want %+v", productionKDF, want)
	}
}

// storedKDF returns the argon2id parameters of the one key file of b.
func storedKDF(t *testing.T, b Backend) kdfParams {
	t.Helper()
	var names []string
	err := b.List(context.Background(), KeyFile, func(info BlobInfo) error {
		names = append(names, info.Name)
		return nil
	})
	if err != nil || len(names) != 1 {
		t.Fatalf("key files = %v, %v, want one", names, err)
	}
	kf, err := readKeyFile(context.Background(), b, names[0])
	if err != nil {
		t.Fatal(err)
	}
	return kdfParams{Time: kf.Time, Memory: kf.Memory, Threads: kf.Threads}
}

// A password change writes, per parameter, the larger of the key file that
// opened and the default, so a raised cost survives it and a lowered one does
// not. A second change on the same Repository starts from the key file the
// first one wrote.
func TestChangePasswordKeepsRaisedKDFParameters(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct{ stored, defaults, want kdfParams }{
		"above the defaults": {
			kdfParams{Time: 5, Memory: 128 << 10, Threads: 4}, defaultKDF,
			kdfParams{Time: 5, Memory: 128 << 10, Threads: 4},
		},
		"one below the defaults": {
			kdfParams{Time: 5, Memory: 256, Threads: 1}, kdfParams{Time: 2, Memory: 128, Threads: 2},
			kdfParams{Time: 5, Memory: 256, Threads: 2},
		},
		"all below the defaults": {
			kdfParams{Time: 1, Memory: 64, Threads: 1}, kdfParams{Time: 2, Memory: 128, Threads: 2},
			kdfParams{Time: 2, Memory: 128, Threads: 2},
		},
		"the defaults": {defaultKDF, defaultKDF, defaultKDF},
	} {
		t.Run(name, func(t *testing.T) {
			lowered := defaultKDF
			defer func() { defaultKDF = lowered }()

			b := newStubBackend()
			defaultKDF = tc.stored
			if err := Init(ctx, b, NewPassword("old")); err != nil {
				t.Fatal(err)
			}
			defaultKDF = tc.defaults
			repo, err := Open(ctx, b, NewPassword("old"))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			for _, pw := range []string{"new", "newer"} {
				if err := repo.ChangePassword(ctx, NewPassword(pw)); err != nil {
					t.Fatal(err)
				}
				if got := storedKDF(t, b); got != tc.want {
					t.Errorf("key file after ChangePassword to %q = %+v, want %+v", pw, got, tc.want)
				}
			}
		})
	}
}

// wrongPassword is all Open says when a key file was tried and none opened.
const wrongPassword = "ark: wrong password or no key file matches, or a key file is damaged"

// TestKeyThatSealsNoMasterKeyIsAWrongPassword: a tag that verifies over
// something this build does not read as a master key fails Open exactly like
// a tag that does not verify, and so does a key that is no sealed object. An
// error of its own would tell whoever stored the key file that the password
// is one it was sealed under. The master key itself, sealed raw or as a zstd
// frame, opens; under any other format byte the same frame does not.
func TestKeyThatSealsNoMasterKeyIsAWrongPassword(t *testing.T) {
	ctx := context.Background()
	asJSON := func(edit func(*masterKey)) func(masterKey) []byte {
		return func(mk masterKey) []byte {
			edit(&mk)
			data, err := json.Marshal(mk)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
	}
	text := func(s string) func(masterKey) []byte { return func(masterKey) []byte { return []byte(s) } }
	same := asJSON(func(*masterKey) {})
	// The frame of one raw block, of a master key without a fraction of a
	// second, so the key stays within the 970 characters of the header.
	framed := func(mk masterKey) []byte {
		mk.Created = mk.Created.Truncate(time.Second)
		return zstdRawFrame(0x00, same(mk))
	}
	type sealed struct {
		format  byte
		payload func(masterKey) []byte
		key     func(string) string
	}
	store := func(t *testing.T, tc sealed) *stubBackend {
		t.Helper()
		b := newStubBackend()
		if err := Init(ctx, b, NoPassword()); err != nil {
			t.Fatalf("Init: %v", err)
		}
		repo, err := Open(ctx, b, NoPassword())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer repo.Close()
		h := Handle{Type: KeyFile, Name: repo.keyName}
		nonce := make([]byte, chacha20poly1305.NonceSizeX)
		rand.Read(nonce)
		var wrap [32]byte
		obj := slices.Concat([]byte{tc.format}, nonce, tc.payload(*repo.key))
		key := hex.EncodeToString(sealPayload(&wrap, objectAAD(h), obj))
		if tc.key != nil {
			key = tc.key(key)
		}
		data, err := json.Marshal(keyFile{Version: keyFileVersion, KDF: kdfNone, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		putObject(t, b, h, data)
		return b
	}

	t.Run("master key sealed raw", func(t *testing.T) {
		repo, err := Open(ctx, store(t, sealed{formatRaw, same, nil}), NoPassword())
		if err != nil {
			t.Fatalf("Open = %v, want the repository", err)
		}
		repo.Close()
	})
	t.Run("master key as a zstd frame", func(t *testing.T) {
		repo, err := Open(ctx, store(t, sealed{formatZstd, framed, nil}), NoPassword())
		if err != nil {
			t.Fatalf("Open = %v, want the repository", err)
		}
		repo.Close()
	})
	for name, tc := range map[string]sealed{
		"key of a later build":       {formatRaw, text(`{"later":true}`), nil},
		"value of another type":      {formatRaw, text(`{"created":1}`), nil},
		"no JSON":                    {formatRaw, text("no master key"), nil},
		"zero data_key":              {formatRaw, asJSON(func(mk *masterKey) { mk.DataKey = secretKey{} }), nil},
		"zero id_key":                {formatRaw, asJSON(func(mk *masterKey) { mk.IDKey = secretKey{} }), nil},
		"zero chunker_seed":          {formatRaw, asJSON(func(mk *masterKey) { mk.ChunkerSeed = secretKey{} }), nil},
		"empty repository_id":        {formatRaw, asJSON(func(mk *masterKey) { mk.RepositoryID = "" }), nil},
		"zstd byte over a non-frame": {formatZstd, same, nil},
		"format byte 0x00":           {0x00, framed, nil},
		"retired format byte 0x01":   {0x01, framed, nil},
		"unknown format byte":        {0x04, framed, nil},
		"key not hex":                {formatRaw, same, func(k string) string { return "zz" + k[2:] }},
		"key cut short":              {formatRaw, same, func(k string) string { return k[:2*sealOverhead-2] }},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Open(ctx, store(t, tc), NoPassword())
			if !errors.Is(err, ErrWrongPassword) || err.Error() != wrongPassword {
				t.Errorf("Open = %v, want %q", err, wrongPassword)
			}
		})
	}
}

// TestPlantedKeyFileFailsLikeAWrongPassword: testdata/planted-key holds a key
// file sealed under the password "planted" over something that is no master
// key, with the cheapest argon2id parameters a reader takes. With the genuine
// key file out of reach, Open under that password fails as under any other.
// cmd/ark pins the exit code on the same file.
func TestPlantedKeyFileFailsLikeAWrongPassword(t *testing.T) {
	ctx := context.Background()
	const dir = "testdata/planted-key"
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("%s: %v, %d files, want 1", dir, err, len(files))
	}
	planted := Handle{Type: KeyFile, Name: files[0].Name()}
	body, err := os.ReadFile(filepath.Join(dir, planted.Name))
	if err != nil {
		t.Fatal(err)
	}

	guess := NewPassword("planted")
	b := newStubBackend()
	if err := Init(ctx, b, guess); err != nil {
		t.Fatalf("Init: %v", err)
	}
	repo, err := Open(ctx, b, guess)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	genuine := Handle{Type: KeyFile, Name: repo.keyName}
	repo.Close()
	if err := b.Delete(ctx, genuine); err != nil {
		t.Fatal(err)
	}
	putObject(t, b, planted, body)

	// The file is what it claims to be: its tag verifies under the guess.
	kf, err := readKeyFile(ctx, b, planted.Name)
	if err != nil {
		t.Fatalf("readKeyFile: %v", err)
	}
	salt, _ := hex.DecodeString(kf.Salt)
	sealed, _ := hex.DecodeString(kf.Key)
	wrap := kdfParams{Time: kf.Time, Memory: kf.Memory, Threads: kf.Threads}.derive("planted", salt)
	codec := newObjectCodec()
	defer codec.Close()
	if _, err := codec.open(&wrap, objectAAD(planted), sealed); err != nil {
		t.Fatalf("the planted key does not open under its password: %v", err)
	}

	_, guessed := Open(ctx, b, guess)
	_, other := Open(ctx, b, NewPassword("other"))
	for _, err := range []error{guessed, other} {
		if !errors.Is(err, ErrWrongPassword) || errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("Open = %v, want ErrWrongPassword alone", err)
		}
	}
	if guessed == nil || other == nil || guessed.Error() != other.Error() {
		t.Errorf("Open under the guess = %v, under another password = %v, want one message", guessed, other)
	}
}

// TestOpenTriesOnlyKeyFilesNamedLikeAWriterNamesThem: a key file under a
// 200-byte name that is no 32 lowercase hex is passed over without a word,
// even when it is the genuine one, and counts for no run.
func TestOpenTriesOnlyKeyFilesNamedLikeAWriterNamesThem(t *testing.T) {
	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	genuine := Handle{Type: KeyFile, Name: repo.keyName}
	repo.Close()
	body := getObject(t, b, genuine)

	for _, name := range []string{strings.Repeat("g", 200), strings.ToUpper(genuine.Name), genuine.Name[1:]} {
		other := newStubBackend()
		if err := Init(ctx, other, NoPassword()); err != nil {
			t.Fatal(err)
		}
		putObject(t, other, Handle{Type: KeyFile, Name: name}, body)
		if err := other.List(ctx, KeyFile, func(info BlobInfo) error {
			if info.Name != name {
				return other.Delete(ctx, Handle{Type: KeyFile, Name: info.Name})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(
			ctx,
			other,
			NoPassword(),
		); !errors.Is(err, ErrUnsupportedFormat) ||
			strings.Contains(err.Error(), "passed over") {
			t.Errorf(
				"name of %d characters: Open = %v, want ErrUnsupportedFormat for no key file, nothing passed over",
				len(name),
				err,
			)
		}
	}
}

// TestKeyOfALargeFrameFailsLikeAWrongPassword: a key whose frame declares more
// than maxKeyContent is refused by the key cap before any decoding, and Open
// answers it as a wrong password.
func TestKeyOfALargeFrameFailsLikeAWrongPassword(t *testing.T) {
	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	h := Handle{Type: KeyFile, Name: repo.keyName}
	repo.Close()
	kf, err := readKeyFile(ctx, b, h.Name)
	if err != nil {
		t.Fatal(err)
	}
	codec := newObjectCodec()
	defer codec.Close()
	var wrap [32]byte
	sealed := codec.seal(&wrap, objectAAD(h), make([]byte, 1<<20))
	if len(sealed)*2 > maxKeyHex {
		t.Fatalf("the sealed frame has %d hex characters, over maxKeyHex", len(sealed)*2)
	}
	if _, err := codec.openCapped(&wrap, objectAAD(h), sealed, maxKeyContent); !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf("openCapped = %v, want ErrUnsupportedFormat", err)
	}
	kf.Key = hex.EncodeToString(sealed)
	data, err := json.Marshal(kf)
	if err != nil {
		t.Fatal(err)
	}
	putObject(t, b, h, data)
	if _, err := Open(ctx, b, NoPassword()); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("Open = %v, want ErrWrongPassword", err)
	}
}

// TestKeyContentCapIs1024Bytes: a master key padded with whitespace to exactly
// 1024 bytes opens, one of 1025 bytes is refused by the cap, not by the parse,
// and Open answers it as a wrong password.
func TestKeyContentCapIs1024Bytes(t *testing.T) {
	ctx := context.Background()
	b := newStubBackend()
	if err := Init(ctx, b, NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := Open(ctx, b, NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	h := Handle{Type: KeyFile, Name: repo.keyName}
	blob, err := json.Marshal(repo.key)
	repo.Close()
	if err != nil {
		t.Fatal(err)
	}
	kf, err := readKeyFile(ctx, b, h.Name)
	if err != nil {
		t.Fatal(err)
	}
	codec := newObjectCodec()
	defer codec.Close()
	var wrap [32]byte
	for n, want := range map[int]error{1024: nil, 1025: ErrWrongPassword} {
		content := append(slices.Clone(blob), strings.Repeat(" ", n-len(blob))...)
		sealed := codec.seal(&wrap, objectAAD(h), content)
		if sealed[0] != formatZstd || len(sealed)*2 > maxKeyHex {
			t.Fatalf(
				"content of %d bytes sealed under 0x%02x to %d bytes, want a zstd frame within maxKeyHex",
				n,
				sealed[0],
				len(sealed),
			)
		}
		kf.Key = hex.EncodeToString(sealed)
		data, err := json.Marshal(kf)
		if err != nil {
			t.Fatal(err)
		}
		putObject(t, b, h, data)
		r, err := Open(ctx, b, NoPassword())
		if err == nil {
			r.Close()
		}
		if !errors.Is(err, want) {
			t.Errorf("Open with a key of %d bytes = %v, want %v", n, err, want)
		}
	}
}

// TestWidestKeyOfAWriterIs970Characters pins the key cap of the header to the
// widest key a writer stores: the master key with a nine-digit fraction in
// created, sealed raw. readKeyFile takes a key of 970 characters and refuses
// one of 971 before any password is tried.
func TestWidestKeyOfAWriterIs970Characters(t *testing.T) {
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
	mk := *repo.key
	mk.Created = time.Date(2026, 12, 8, 1, 2, 3, 123_456_789, time.UTC)
	blob, err := json.Marshal(mk)
	if err != nil {
		t.Fatal(err)
	}
	if n := 2 * (sealOverhead + len(blob)); n != 970 {
		t.Errorf("the widest key a writer stores has %d hex characters, want 970", n)
	}
	h := Handle{Type: KeyFile, Name: repo.keyName}
	for n, want := range map[int]error{970: nil, 971: ErrUnsupportedFormat} {
		data, err := json.Marshal(keyFile{Version: keyFileVersion, KDF: kdfNone, Key: strings.Repeat("0", n)})
		if err != nil {
			t.Fatal(err)
		}
		putObject(t, b, h, data)
		if _, err := readKeyFile(ctx, b, h.Name); !errors.Is(err, want) || (want == nil) != (err == nil) {
			t.Errorf("readKeyFile of a key of %d characters = %v, want %v", n, err, want)
		}
	}
}

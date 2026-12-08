package ark

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
// a tag that does not verify. An error of its own would tell whoever stored
// the key file that the password is one it was sealed under.
func TestKeyThatSealsNoMasterKeyIsAWrongPassword(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		blob   func([]byte) []byte
		format byte
	}{
		"key of a later build":  {func([]byte) []byte { return []byte(`{"later":true}`) }, 0},
		"value of another type": {func([]byte) []byte { return []byte(`{"created":1}`) }, 0},
		"no JSON":               {func([]byte) []byte { return []byte("no master key") }, 0},
		"unknown format byte":   {func(b []byte) []byte { return b }, 0x04},
	} {
		t.Run(name, func(t *testing.T) {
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
				t.Fatal(err)
			}
			resealMasterKey(t, b, repo, tc.blob(blob))
			if tc.format != 0 {
				h := Handle{Type: KeyFile, Name: repo.keyName}
				kf, err := readKeyFile(ctx, b, h.Name)
				if err != nil {
					t.Fatalf("readKeyFile: %v", err)
				}
				sealed, _ := hex.DecodeString(kf.Key)
				var wrap [32]byte
				if sealed, err = retag(&wrap, objectAAD(h), sealed, tc.format); err != nil {
					t.Fatalf("retag: %v", err)
				}
				kf.Key = hex.EncodeToString(sealed)
				data, _ := json.Marshal(kf)
				putObject(t, b, h, data)
			}

			_, err = Open(ctx, b, NoPassword())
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
		if _, err := Open(ctx, other, NoPassword()); !errors.Is(err, ErrUnsupportedFormat) || strings.Contains(err.Error(), "passed over") {
			t.Errorf("name of %d characters: Open = %v, want ErrUnsupportedFormat for no key file, nothing passed over", len(name), err)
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

package ark_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
)

// readBackend records every object read through Get or GetRange.
type readBackend struct {
	ark.Backend
	mu    sync.Mutex
	reads []ark.Handle
}

func (b *readBackend) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	b.mu.Lock()
	b.reads = append(b.reads, h)
	b.mu.Unlock()
	return b.Backend.Get(ctx, h)
}

func (b *readBackend) GetRange(ctx context.Context, h ark.Handle, offset, length int64) ([]byte, error) {
	b.mu.Lock()
	b.reads = append(b.reads, h)
	b.mu.Unlock()
	return b.Backend.GetRange(ctx, h, offset, length)
}

// keyFiles returns the name and body of every key file in b.
func keyFiles(t *testing.T, b ark.Backend) map[string][]byte {
	t.Helper()
	ctx := context.Background()
	files := make(map[string][]byte)
	err := b.List(ctx, ark.KeyFile, func(info ark.BlobInfo) error {
		rc, err := b.Get(ctx, ark.Handle{Type: ark.KeyFile, Name: info.Name})
		if err != nil {
			return err
		}
		defer rc.Close()
		files[info.Name], err = io.ReadAll(rc)
		return err
	})
	if err != nil {
		t.Fatalf("list key files: %v", err)
	}
	return files
}

// onlyKeyFile returns the single key file of b.
func onlyKeyFile(t *testing.T, b ark.Backend) (string, []byte) {
	t.Helper()
	files := keyFiles(t, b)
	if len(files) != 1 {
		t.Fatalf("repository has %d key files, want 1", len(files))
	}
	for name, body := range files {
		return name, body
	}
	panic("unreachable")
}

func deleteKeyFiles(t *testing.T, b ark.Backend) {
	t.Helper()
	for name := range keyFiles(t, b) {
		if err := b.Delete(context.Background(), ark.Handle{Type: ark.KeyFile, Name: name}); err != nil {
			t.Fatalf("delete key file: %v", err)
		}
	}
}

func initRepo(t *testing.T, pw ark.Password) *arkmem.Backend {
	t.Helper()
	b := arkmem.New()
	if err := ark.Init(context.Background(), b, pw); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return b
}

func TestInitWritesOneKeyFile(t *testing.T) {
	cases := map[string]struct {
		pw         ark.Password
		kdf        string
		wantFields []string
	}{
		"password": {
			ark.NewPassword("secret"),
			"argon2id",
			[]string{"version", "kdf", "time", "memory", "threads", "salt", "key"},
		},
		"no password": {ark.NoPassword(), "none", []string{"version", "kdf", "key"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b := initRepo(t, tc.pw)
			keyName, body := onlyKeyFile(t, b)
			if raw, err := hex.DecodeString(keyName); err != nil || len(raw) != 16 {
				t.Errorf("key file name %q, want 16 random bytes in hex", keyName)
			}

			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatalf("key file is not JSON: %v", err)
			}
			if len(fields) != len(tc.wantFields) {
				t.Errorf("key file fields %s, want exactly %v", body, tc.wantFields)
			}
			for _, f := range tc.wantFields {
				if _, ok := fields[f]; !ok {
					t.Errorf("key file has no %q field: %s", f, body)
				}
			}

			var kf struct {
				Version int    `json:"version"`
				KDF     string `json:"kdf"`
				Salt    string `json:"salt"`
				Key     string `json:"key"`
			}
			if err := json.Unmarshal(body, &kf); err != nil {
				t.Fatalf("key file: %v", err)
			}
			if kf.Version != 2 || kf.KDF != tc.kdf {
				t.Errorf("version %d kdf %q, want 2 and %q", kf.Version, kf.KDF, tc.kdf)
			}
			if salt, _ := hex.DecodeString(kf.Salt); tc.kdf == "argon2id" && len(salt) != 16 {
				t.Errorf("salt %q, want 16 bytes in hex", kf.Salt)
			}
			sealed, err := hex.DecodeString(kf.Key)
			if err != nil || len(sealed) < 41 || !sealedFormat(sealed[0]) {
				t.Errorf("key %q, want a sealed object in hex starting with a sealed format byte", kf.Key)
			}
			for _, leak := range []string{"data_key", "id_key", "chunker_seed", "repository_id", "secret"} {
				if strings.Contains(string(body), leak) {
					t.Errorf("key file shows %q in plaintext: %s", leak, body)
				}
			}
		})
	}
}

func TestOpenChecksThePassword(t *testing.T) {
	protected := initRepo(t, ark.NewPassword("secret"))
	unprotected := initRepo(t, ark.NoPassword())
	anyErr := errors.New("any error")

	// Repositories stay open: Close would drop the shared arkmem objects.
	cases := map[string]struct {
		b    ark.Backend
		pw   ark.Password
		want error
	}{
		"right password":                 {protected, ark.NewPassword("secret"), nil},
		"wrong password":                 {protected, ark.NewPassword("Secret"), ark.ErrWrongPassword},
		"no password on protected":       {protected, ark.NoPassword(), ark.ErrPasswordRequired},
		"no password on unprotected":     {unprotected, ark.NoPassword(), nil},
		"password on unprotected":        {unprotected, ark.NewPassword("secret"), ark.ErrNotPasswordProtected},
		"empty password on protected":    {protected, ark.NewPassword(""), anyErr},
		"zero passphrase on unprotected": {unprotected, ark.Password{}, anyErr},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ark.Open(context.Background(), tc.b, tc.pw)
			switch {
			case tc.want == nil && err != nil:
				t.Errorf("Open: %v", err)
			case errors.Is(tc.want, anyErr) && err == nil:
				t.Error("Open succeeded, want an error for an empty passphrase")
			case tc.want != nil && !errors.Is(tc.want, anyErr) && !errors.Is(err, tc.want):
				t.Errorf("Open = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestInitRejectsAnEmptyPassword(t *testing.T) {
	for name, pw := range map[string]ark.Password{"empty": ark.NewPassword(""), "zero": {}} {
		t.Run(name, func(t *testing.T) {
			b := arkmem.New()
			if err := ark.Init(context.Background(), b, pw); err == nil {
				t.Fatal("Init succeeded")
			}
			if ok, _ := b.Exists(context.Background(), ark.Handle{Type: ark.ConfigFile, Name: "config"}); ok {
				t.Error("a rejected Init wrote a config")
			}
			if n := len(keyFiles(t, b)); n != 0 {
				t.Errorf("a rejected Init wrote %d key files", n)
			}
		})
	}
}

func TestNotPasswordProtectedErrorWarnsAboutPlantedKeyFiles(t *testing.T) {
	const want = "ark: repository is not password protected: " +
		"open it without a password only if you created it that way or removed its password"
	if got := ark.ErrNotPasswordProtected.Error(); got != want {
		t.Errorf("ErrNotPasswordProtected = %q, want %q", got, want)
	}
	b := initRepo(t, ark.NoPassword())
	if _, err := ark.Open(context.Background(), b, ark.NewPassword("secret")); err == nil || err.Error() != want {
		t.Errorf("Open with a password on an unprotected repository = %v, want %q", err, want)
	}
}

func TestWrongPasswordReadsOnlyConfigAndKeys(t *testing.T) {
	b := &readBackend{Backend: initRepo(t, ark.NewPassword("secret"))}
	if _, err := ark.Open(context.Background(), b, ark.NewPassword("wrong")); !errors.Is(err, ark.ErrWrongPassword) {
		t.Fatalf("Open = %v, want ark.ErrWrongPassword", err)
	}
	for _, h := range b.reads {
		if h.Type != ark.ConfigFile && h.Type != ark.KeyFile {
			t.Errorf("Open read %s/%s before failing on the password", h.Type, h.Name)
		}
	}
}

func TestKeyFileDoesNotOpenElsewhere(t *testing.T) {
	ctx := context.Background()
	pw := ark.NewPassword("secret")

	t.Run("other repository", func(t *testing.T) {
		donor := initRepo(t, pw)
		name, body := onlyKeyFile(t, donor)
		b := initRepo(t, pw)
		deleteKeyFiles(t, b)
		putObject(t, b, ark.KeyFile, name, body)
		// Same password, so the key opens; its master key is bound to the
		// donor's config, which is what Open reports.
		if _, err := ark.Open(ctx, b, pw); !errors.Is(err, ark.ErrCorruptConfig) {
			t.Errorf("Open with a transplanted key file = %v, want ark.ErrCorruptConfig", err)
		}
	})
	t.Run("other repository next to the own key", func(t *testing.T) {
		other := ark.NewPassword("other secret")
		donor := initRepo(t, other)
		name, body := onlyKeyFile(t, donor)
		b := initRepo(t, pw)
		putObject(t, b, ark.KeyFile, name, body)
		// The foreign key opens under the other password, but the own key file
		// failed it: the password is wrong for this repository.
		if _, err := ark.Open(ctx, b, other); !errors.Is(err, ark.ErrWrongPassword) {
			t.Errorf("Open with the foreign key's password = %v, want ark.ErrWrongPassword", err)
		}
	})
	t.Run("renamed", func(t *testing.T) {
		b := initRepo(t, pw)
		_, body := onlyKeyFile(t, b)
		deleteKeyFiles(t, b)
		putObject(t, b, ark.KeyFile, strings.Repeat("ab", 16), body)
		if _, err := ark.Open(ctx, b, pw); !errors.Is(err, ark.ErrWrongPassword) {
			t.Errorf("Open with a renamed key file = %v, want ark.ErrWrongPassword", err)
		}
	})
	t.Run("named in uppercase", func(t *testing.T) {
		b := initRepo(t, pw)
		name, body := onlyKeyFile(t, b)
		deleteKeyFiles(t, b)
		putObject(t, b, ark.KeyFile, strings.ToUpper(name), body)
		_, err := ark.Open(ctx, b, pw)
		if !errors.Is(err, ark.ErrUnsupportedFormat) || !strings.Contains(err.Error(), "ignored: 1") {
			t.Errorf("Open with an uppercase key file = %v, want ark.ErrUnsupportedFormat naming the 1 ignored", err)
		}
	})
	t.Run("tampered", func(t *testing.T) {
		for _, pw := range []ark.Password{pw, ark.NoPassword()} {
			b := initRepo(t, pw)
			name, body := onlyKeyFile(t, b)
			var kf map[string]any
			if err := json.Unmarshal(body, &kf); err != nil {
				t.Fatal(err)
			}
			key, err := hex.DecodeString(kf["key"].(string))
			if err != nil {
				t.Fatal(err)
			}
			key[len(key)-1] ^= 0x01
			kf["key"] = hex.EncodeToString(key)
			body, _ = json.Marshal(kf)
			putObject(t, b, ark.KeyFile, name, body)
			if _, err := ark.Open(ctx, b, pw); !errors.Is(err, ark.ErrWrongPassword) {
				t.Errorf("%v: Open with a tampered key = %v, want ark.ErrWrongPassword", pw, err)
			}
		}
	})
}

// TestOpenNamesDamage pins that a damaged key file or config is named as
// possible damage, in the error class it had before.
func TestOpenNamesDamage(t *testing.T) {
	pw := ark.NewPassword("secret")
	flip := func(body []byte) []byte {
		var kf map[string]any
		_ = json.Unmarshal(body, &kf) // a body that does not decode panics below
		key, _ := hex.DecodeString(kf["key"].(string))
		key[len(key)/2] ^= 0x01
		kf["key"] = hex.EncodeToString(key)
		body, _ = json.Marshal(kf)
		return body
	}
	cut := func(b []byte) []byte { return b[:len(b)/2] }
	grow := func(b []byte) []byte { return append(b, b...) }
	empty := func([]byte) []byte { return nil }
	version := func(b []byte) []byte {
		return []byte(strings.Replace(string(b), `"version":1`, `"version":0`, 1))
	}
	cases := map[string]struct {
		typ    ark.HandleType
		damage func([]byte) []byte
		want   error
		says   string
	}{
		"key file cut":       {ark.KeyFile, cut, ark.ErrUnsupportedFormat, "may be damaged"},
		"key file grown":     {ark.KeyFile, grow, ark.ErrUnsupportedFormat, "may be damaged"},
		"key file emptied":   {ark.KeyFile, empty, ark.ErrUnsupportedFormat, "may be damaged"},
		"key file byte flip": {ark.KeyFile, flip, ark.ErrWrongPassword, "or a key file is damaged"},
		"config cut":         {ark.ConfigFile, cut, ark.ErrCorruptConfig, "config does not decode, it may be damaged"},
		"config byte flip":   {ark.ConfigFile, version, ark.ErrCorruptConfig, "or it is damaged"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b := initRepo(t, pw)
			object := "config"
			if tc.typ == ark.KeyFile {
				object, _ = onlyKeyFile(t, b)
			}
			putObject(t, b, tc.typ, object, tc.damage(readObject(t, b, tc.typ, object)))
			_, err := ark.Open(context.Background(), b, pw)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Open = %v, want %v saying %q", err, tc.want, tc.says)
			}
			if errors.Is(tc.want, ark.ErrUnsupportedFormat) && !strings.Contains(err.Error(), object) {
				t.Errorf("Open = %v, want the key file %s named", err, object)
			}
		})
	}
}

// TestOpenNamesACutConfigBesideAnotherKeyFile: the password opened one key
// file, so a config that does not decode is the cause, whatever the second
// key file does with that password.
func TestOpenNamesACutConfigBesideAnotherKeyFile(t *testing.T) {
	ctx := context.Background()
	b := &keyFaults{Backend: initRepo(t, ark.NewPassword("old"))}
	repo, err := ark.Open(ctx, b, ark.NewPassword("old"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	b.failDelete = true
	if err := repo.ChangePassword(ctx, ark.NewPassword("new")); err == nil {
		t.Fatal("ChangePassword with a failing delete returned no error")
	}
	if n := len(keyFiles(t, b)); n != 2 {
		t.Fatalf("repository has %d key files, want 2", n)
	}
	config := readObject(t, b, ark.ConfigFile, "config")
	putObject(t, b, ark.ConfigFile, "config", config[:len(config)/2])
	for _, pw := range []string{"old", "new"} {
		_, err := ark.Open(ctx, b, ark.NewPassword(pw))
		if !errors.Is(err, ark.ErrCorruptConfig) || !strings.Contains(err.Error(), "config does not decode") {
			t.Errorf("Open with %q = %v, want %v naming a config that does not decode", pw, err, ark.ErrCorruptConfig)
		}
	}
}

// argonKey is a version 2 key file with a valid 16-byte salt and the given
// JSON numbers, so that only the numbers can refuse it.
func argonKey(time, memory, threads string) string {
	return `{"version":2,"kdf":"argon2id","time":` + time + `,"memory":` + memory + `,"threads":` + threads +
		`,"salt":"00000000000000000000000000000000","key":"00"}`
}

func TestOpenRejectsUnknownKeyFiles(t *testing.T) {
	cases := map[string]string{
		"future version":        `{"version":3,"kdf":"none","key":"00"}`,
		"earlier version":       `{"version":1,"kdf":"none","key":"00"}`,
		"unknown kdf":           `{"version":2,"kdf":"scrypt","key":"00"}`,
		"zero time":             argonKey("0", "64", "1"),
		"huge memory":           argonKey("1", "4294967295", "1"),
		"too much time":         argonKey("17", "64", "1"),
		"too much memory":       argonKey("1", "1048577", "1"),
		"below 8 KiB a thread":  argonKey("1", "31", "4"),
		"below 8 KiB 8 threads": argonKey("1", "63", "8"),
		"not json":              `not a key file`,
		// 2^32 + 2: version 2 to a reader that keeps the low 32 bits.
		"version beyond 32 bits":  `{"version":4294967298,"kdf":"none","key":"00"}`,
		"version with a fraction": `{"version":2.0,"kdf":"none","key":"00"}`,
		"time with an exponent":   argonKey("1e0", "64", "1"),
		"negative memory":         argonKey("1", "-64", "1"),
		"threads beyond 8 bits":   argonKey("1", "4096", "257"),
		"unknown key":             `{"version":2,"kdf":"none","key":"00","later":true}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			b := initRepo(t, ark.NoPassword())
			deleteKeyFiles(t, b)
			putObject(t, b, ark.KeyFile, "k", []byte(body))
			if _, err := ark.Open(
				context.Background(),
				b,
				ark.NoPassword(),
			); !errors.Is(
				err,
				ark.ErrUnsupportedFormat,
			) {
				t.Errorf("Open = %v, want ark.ErrUnsupportedFormat", err)
			}
		})
	}

	t.Run("no key file", func(t *testing.T) {
		b := initRepo(t, ark.NoPassword())
		deleteKeyFiles(t, b)
		if _, err := ark.Open(
			context.Background(),
			b,
			ark.NoPassword(),
		); !errors.Is(
			err,
			ark.ErrUnsupportedFormat,
		) {
			t.Errorf("Open = %v, want ark.ErrUnsupportedFormat", err)
		}
	})
}

// testdata/repo-v0.4.1 is the config and the key file that `ark init` of
// v0.4.1 wrote under the password "v0.4.1". The key file has the keys of a
// current one and is sealed another way, so its version is all that tells
// it apart from a key file the password does not open. Another key file
// that is refused, listed before or after it, does not take its place in
// the message.
func TestOpenNamesARepositoryOfAnEarlierBuild(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata/repo-v0.4.1")); err != nil {
		t.Fatal(err)
	}
	b, err := arklocal.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	open := func(t *testing.T) {
		_, err := ark.Open(context.Background(), b, ark.NewPassword("v0.4.1"))
		if !errors.Is(err, ark.ErrUnsupportedFormat) ||
			!strings.Contains(err.Error(), "written by v0.4.1 or earlier or by the retracted v1.0.x") {
			t.Errorf(
				"Open = %v, want ark.ErrUnsupportedFormat naming v0.4.1, an earlier build and the retracted v1.0.x",
				err,
			)
		}
	}
	t.Run("alone", open)
	for _, c := range "0f" {
		name := filepath.Join(dir, "keys", strings.Repeat(string(c), 32))
		if err := os.WriteFile(name, []byte("not JSON"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("beside other refused key files", open)
}

// A salt of 16 bytes passes the length check and is fed to argon2id, so a
// changed one fails as a wrong password; any other length is refused first.
func TestOpenTakesOnlyA16ByteSalt(t *testing.T) {
	pw := ark.NewPassword("secret")
	cases := map[int]error{15: ark.ErrUnsupportedFormat, 16: ark.ErrWrongPassword, 17: ark.ErrUnsupportedFormat}
	for n, want := range cases {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			b := initRepo(t, pw)
			name, body := onlyKeyFile(t, b)
			var kf map[string]any
			if err := json.Unmarshal(body, &kf); err != nil {
				t.Fatal(err)
			}
			kf["salt"] = strings.Repeat("ab", n)
			body, _ = json.Marshal(kf)
			putObject(t, b, ark.KeyFile, name, body)
			if _, err := ark.Open(context.Background(), b, pw); !errors.Is(err, want) {
				t.Errorf("Open with a %d-byte salt = %v, want %v", n, err, want)
			}
		})
	}
	t.Run("uppercase", func(t *testing.T) {
		b := initRepo(t, pw)
		name, body := onlyKeyFile(t, b)
		var kf map[string]any
		if err := json.Unmarshal(body, &kf); err != nil {
			t.Fatal(err)
		}
		kf["salt"] = strings.ToUpper(kf["salt"].(string))
		body, _ = json.Marshal(kf)
		putObject(t, b, ark.KeyFile, name, body)
		if _, err := ark.Open(context.Background(), b, pw); !errors.Is(err, ark.ErrUnsupportedFormat) {
			t.Errorf("Open with an uppercase salt = %v, want ark.ErrUnsupportedFormat", err)
		}
	})
}

// orderedKeys lists the key files in a fixed order, which arkmem does not.
type orderedKeys struct {
	ark.Backend

	order []string
}

func (b *orderedKeys) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	if t != ark.KeyFile {
		return b.Backend.List(ctx, t, fn)
	}
	for _, name := range b.order {
		if err := fn(ark.BlobInfo{Name: name}); err != nil {
			return err
		}
	}
	return nil
}

// put stores body as the next key file in listing order.
func (b *orderedKeys) put(t *testing.T, body []byte) {
	t.Helper()
	name := fmt.Sprintf("%032x", len(b.order))
	putObject(t, b.Backend, ark.KeyFile, name, body)
	b.order = append(b.order, name)
}

// unreadKeyFiles are key files a later build could write: this build reads
// none of them and runs no KDF for them.
var unreadKeyFiles = []string{
	`{"version":2,"kdf":"scrypt","key":"00"}`,
	`{"version":3,"kdf":"argon2id","time":1,"memory":64,"threads":1,"salt":"00","key":"00"}`,
	`{"version":2,"kdf":"none","key":"00","later":true}`,
	`{"version":2,"kdf":"none","time":99,"threads":0,"salt":"zz","key":"00"}`,
	`{"version":2,"kdf":"argon2id","time":1,"memory":64,"threads":1,"salt":"00000000000000000000000000000000","key":"` +
		strings.Repeat("00", 486) + `"}`,
}

// keyRepo returns a repository whose own key file is not listed yet, with
// that key file's name and the key file of another repository under the same
// password, which costs a KDF run and opens nothing here.
func keyRepo(t *testing.T, pw ark.Password) (b *orderedKeys, own string, foreign []byte) {
	t.Helper()
	_, foreign = onlyKeyFile(t, initRepo(t, pw))
	mem := initRepo(t, pw)
	own, _ = onlyKeyFile(t, mem)
	return &orderedKeys{Backend: mem}, own, foreign
}

func TestOpenPassesOverKeyFilesItDoesNotRead(t *testing.T) {
	ctx := context.Background()
	pw := ark.NewPassword("secret")
	b, own, _ := keyRepo(t, pw)
	for i := range 26 {
		b.put(t, []byte(unreadKeyFiles[i%len(unreadKeyFiles)]))
	}
	b.order = append(b.order, own)

	_, err := ark.Open(ctx, b, ark.NewPassword("wrong"))
	if !errors.Is(err, ark.ErrWrongPassword) || !strings.Contains(err.Error(), "passed over: 26") {
		t.Errorf("Open with a wrong password = %v, want ErrWrongPassword naming the 26 passed over", err)
	}
	repo, err := ark.Open(ctx, b, pw)
	if err != nil {
		t.Fatalf("Open behind 26 key files this build does not read: %v", err)
	}
	repo.Close()
}

func TestOpenRunsTheKDFForAtMostTwentyKeyFiles(t *testing.T) {
	ctx := context.Background()
	pw := ark.NewPassword("secret")

	// place lists n key files that cost a run and open nothing, with one
	// this build does not read between each two, and then the own key file.
	place := func(t *testing.T, n int) *orderedKeys {
		t.Helper()
		b, own, foreign := keyRepo(t, pw)
		for range n {
			b.put(t, foreign)
			b.put(t, []byte(unreadKeyFiles[0]))
		}
		b.order = append(b.order, own)
		return b
	}

	t.Run("the twentieth opens", func(t *testing.T) {
		repo, err := ark.Open(ctx, place(t, 19), pw)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		repo.Close()
	})
	t.Run("the twenty-first is not tried", func(t *testing.T) {
		keys := place(t, 20)
		// Nothing behind the cap is read, so the error counts what is left
		// there and does not call it passed over.
		for _, body := range unreadKeyFiles {
			keys.put(t, []byte(body))
		}
		b := &readBackend{Backend: keys}
		_, err := ark.Open(ctx, b, pw)
		leftOut := fmt.Sprintf("left out: %d", len(unreadKeyFiles)+1)
		if !errors.Is(err, ark.ErrWrongPassword) || !strings.Contains(err.Error(), "first 20 key files") ||
			!strings.Contains(err.Error(), leftOut) || !strings.Contains(err.Error(), "passed over: 20") {
			t.Fatalf("Open = %v, want ErrWrongPassword naming the cap, the rest left out and 20 passed over", err)
		}
		var keyReads int
		for _, h := range b.reads {
			if h.Type == ark.KeyFile {
				keyReads++
			}
		}
		// 20 tried, the 20 between them, and the one that met the cap.
		if keyReads != 41 {
			t.Errorf("Open read %d key files, want 41", keyReads)
		}
	})
	t.Run("a changed config is the whole error", func(t *testing.T) {
		b, own, foreign := keyRepo(t, pw)
		b.order = append(b.order, own)
		for range 20 {
			b.put(t, foreign)
		}
		putObject(t, b, ark.ConfigFile, "config", append(readObject(t, b, ark.ConfigFile, "config"), '\n'))
		_, err := ark.Open(ctx, b, pw)
		if !errors.Is(err, ark.ErrCorruptConfig) || strings.Contains(err.Error(), "key files") {
			t.Errorf("Open = %v, want ErrCorruptConfig without a note on the key files", err)
		}
	})
	t.Run("no password runs no KDF", func(t *testing.T) {
		b, own, foreign := keyRepo(t, ark.NoPassword())
		_, protected := onlyKeyFile(t, initRepo(t, pw))
		for range 30 {
			b.put(t, protected)
			b.put(t, foreign)
		}
		b.order = append(b.order, own)
		repo, err := ark.Open(ctx, b, ark.NoPassword())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		repo.Close()
	})
}

func TestOpenReadsAtMostAThousandKeyFiles(t *testing.T) {
	ctx := context.Background()
	pw := ark.NewPassword("secret")
	b, own, _ := keyRepo(t, pw)
	for range 999 {
		b.put(t, []byte(unreadKeyFiles[0]))
	}
	b.order = append(b.order, own)

	more := &orderedKeys{Backend: b.Backend, order: append([]string{b.order[0]}, b.order...)}
	if _, err := ark.Open(ctx, more, pw); !errors.Is(err, ark.ErrUnsupportedFormat) ||
		!strings.Contains(err.Error(), "more than 1000 key files") {
		t.Errorf("Open with 1001 key files = %v, want ErrUnsupportedFormat naming the bound", err)
	}
	repo, err := ark.Open(ctx, b, pw)
	if err != nil {
		t.Fatalf("Open with 1000 key files: %v", err)
	}
	defer repo.Close()

	// One more would lock every reader out until the old one is deleted.
	if err := repo.ChangePassword(ctx, ark.NewPassword("next")); err == nil ||
		!strings.Contains(err.Error(), "1000 key files") {
		t.Errorf("ChangePassword with 1000 key files = %v, want a refusal", err)
	}
	if n := len(keyFiles(t, b.Backend)); n != 1000 {
		t.Errorf("the repository holds %d key files after the refusal, want 1000", n)
	}
}

// TestChangePasswordStoresNoKeyFileOpenMightNotTry: the new key file gets a
// random name, so with 20 that ask for a run it could be the 21st in the
// listing, and the new password would open nothing once the old one is gone.
func TestChangePasswordStoresNoKeyFileOpenMightNotTry(t *testing.T) {
	ctx := context.Background()
	pw := ark.NewPassword("secret")
	b, own, foreign := keyRepo(t, pw)
	for range 19 {
		b.put(t, foreign)
	}
	b.order = append(b.order, own)
	repo, err := ark.Open(ctx, b, pw)
	if err != nil {
		t.Fatalf("Open with 20 key files: %v", err)
	}
	defer repo.Close()

	if err := repo.ChangePassword(ctx, ark.NewPassword("next")); err == nil ||
		!strings.Contains(err.Error(), "20 key files sealed under a password") {
		t.Errorf("ChangePassword with 20 key files that ask for a run = %v, want a refusal", err)
	}
	if n := len(keyFiles(t, b.Backend)); n != 20 {
		t.Errorf("the repository holds %d key files after the refusal, want 20", n)
	}
	if _, ok := keyFiles(t, b.Backend)[own]; !ok {
		t.Error("the refusal deleted the key file the repository was opened with")
	}
	// A key file without a password costs no run and is always reached.
	if err := repo.ChangePassword(ctx, ark.NoPassword()); err != nil {
		t.Errorf("ChangePassword to no password with 20 key files: %v", err)
	}
	if again, err := ark.Open(ctx, b.Backend, ark.NoPassword()); err != nil {
		t.Errorf("Open with no password after the change: %v", err)
	} else {
		again.Close()
	}
}

func TestPasswordHidesThePassword(t *testing.T) {
	pw := ark.NewPassword("hunter2")
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if got := fmt.Sprintf(format, pw); strings.Contains(got, "hunter2") {
			t.Errorf("Sprintf(%q) = %q, shows the password", format, got)
		}
	}
}

// keyFaults fails key file writes or deletes once armed.
type keyFaults struct {
	ark.Backend
	failPut, failDelete bool
}

func (b *keyFaults) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	if b.failPut && h.Type == ark.KeyFile {
		return errors.New("backend is down")
	}
	return b.Backend.Put(ctx, h, r)
}

func (b *keyFaults) Delete(ctx context.Context, h ark.Handle) error {
	if b.failDelete && h.Type == ark.KeyFile {
		return errors.New("backend is down")
	}
	return b.Backend.Delete(ctx, h)
}

func TestChangePassword(t *testing.T) {
	cases := map[string]struct{ from, to, wrong ark.Password }{
		"new password":      {ark.NewPassword("old"), ark.NewPassword("new"), ark.NewPassword("old")},
		"drop the password": {ark.NewPassword("old"), ark.NoPassword(), ark.NewPassword("old")},
		"add a password":    {ark.NoPassword(), ark.NewPassword("new"), ark.NoPassword()},
	}
	wantWrong := map[string]error{
		"new password":      ark.ErrWrongPassword,
		"drop the password": ark.ErrNotPasswordProtected,
		"add a password":    ark.ErrPasswordRequired,
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			b := initRepo(t, tc.from)
			oldName, _ := onlyKeyFile(t, b)

			repo, err := ark.Open(ctx, b, tc.from)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			snap, err := repo.Backup(ctx, stubSource{name: "app", content: "one"})
			if err != nil {
				t.Fatalf("Backup: %v", err)
			}
			if err := repo.ChangePassword(ctx, tc.to); err != nil {
				t.Fatalf("ChangePassword: %v", err)
			}
			if newName, _ := onlyKeyFile(t, b); newName == oldName {
				t.Error("ChangePassword kept the old key file")
			}
			// The open repository keeps working on the same master key.
			if _, err := repo.Snapshot(ctx, snap.ID); err != nil {
				t.Errorf("Snapshot after the change: %v", err)
			}

			if _, err := ark.Open(ctx, b, tc.wrong); !errors.Is(err, wantWrong[name]) {
				t.Errorf("Open with the old passphrase returned %v, want %v", err, wantWrong[name])
			}
			reopened, err := ark.Open(ctx, b, tc.to)
			if err != nil {
				t.Fatalf("Open with the new passphrase: %v", err)
			}
			if _, err := reopened.Snapshot(ctx, snap.ID); err != nil {
				t.Errorf("Snapshot through the new passphrase: %v", err)
			}
		})
	}
}

func TestChangePasswordRejectsAnEmptyPassword(t *testing.T) {
	ctx := context.Background()
	b := initRepo(t, ark.NewPassword("old"))
	before, _ := onlyKeyFile(t, b)
	repo, err := ark.Open(ctx, b, ark.NewPassword("old"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := repo.ChangePassword(ctx, ark.NewPassword("")); err == nil {
		t.Fatal("ChangePassword accepted an empty password")
	}
	if after, _ := onlyKeyFile(t, b); after != before {
		t.Error("a rejected change replaced the key file")
	}
}

func TestChangePasswordKeepsTheOldKeyFileOnFailure(t *testing.T) {
	ctx := context.Background()
	b := &keyFaults{Backend: initRepo(t, ark.NewPassword("old"))}
	repo, err := ark.Open(ctx, b, ark.NewPassword("old"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	b.failPut = true
	if err := repo.ChangePassword(ctx, ark.NewPassword("new")); err == nil {
		t.Fatal("ChangePassword with a failing write returned no error")
	}
	onlyKeyFile(t, b)
	if _, err := ark.Open(ctx, b, ark.NewPassword("old")); err != nil {
		t.Errorf("Open with the old password after a failed write: %v", err)
	}

	// A failed delete leaves both key files, and Open tries each of them.
	b.failPut, b.failDelete = false, true
	if err := repo.ChangePassword(ctx, ark.NewPassword("new")); err == nil {
		t.Fatal("ChangePassword with a failing delete returned no error")
	}
	if n := len(keyFiles(t, b)); n != 2 {
		t.Fatalf("repository has %d key files after a failed delete, want 2", n)
	}
	for _, pw := range []ark.Password{ark.NewPassword("old"), ark.NewPassword("new")} {
		if _, err := ark.Open(ctx, b, pw); err != nil {
			t.Errorf("Open %v with two key files: %v", pw, err)
		}
	}
}

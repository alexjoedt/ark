package ark

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"golang.org/x/crypto/argon2"
)

// Password is the password of a repository, or the explicit statement that
// it has none. NewPassword and NoPassword are its only constructors; the
// zero value is rejected by Init and Open. The package documentation, section
// Passwords, describes what the password protects and what it does not.
type Password struct {
	password string
	none     bool
}

// NewPassword returns the Password for a password protected repository.
// An empty password is rejected by Init and Open; use NoPassword.
func NewPassword(password string) Password {
	return Password{password: password}
}

// NoPassword returns the Password for a repository without a password.
// Its master key is stored unprotected: anyone with access to the backend can
// read and forge its contents, only corruption is still detected.
func NoPassword() Password {
	return Password{none: true}
}

// String never reveals the password.
func (p Password) String() string {
	if p.none {
		return "ark.NoPassword()"
	}
	return "ark.NewPassword(redacted)"
}

// GoString keeps %#v from printing the password.
func (p Password) GoString() string { return p.String() }

func (p Password) validate() error {
	if !p.none && p.password == "" {
		return errors.New("ark: empty password, use ark.NoPassword() for a repository without one")
	}
	return nil
}

// kdfParams are the argon2id work parameters of a key file.
type kdfParams struct {
	Time    uint32
	Memory  uint32 // KiB
	Threads uint8
}

// defaultKDF is what Init writes, RFC 9106 option 2. Root package tests lower
// it; Open always uses the parameters stored in the key file.
var defaultKDF = kdfParams{Time: 3, Memory: 64 * 1024, Threads: 4}

// newKDF returns the parameters a password change writes: each of time,
// memory and threads is the larger of the key file that opened the repository,
// as Open read them, and the default. A raised cost survives, a lowered one or
// none is raised to today's defaults, and nothing goes below either.
func (r *Repository) newKDF() kdfParams {
	return kdfParams{
		Time:    max(r.kdf.Time, defaultKDF.Time),
		Memory:  max(r.kdf.Memory, defaultKDF.Memory),
		Threads: max(r.kdf.Threads, defaultKDF.Threads),
	}
}

// maxKDFMemory and maxKDFTime cap the work a key file may ask for, so a
// forged one cannot make Open allocate or spin without bound. Memory in KiB.
const (
	maxKDFMemory = 1 << 20
	maxKDFTime   = 16
)

func (p kdfParams) derive(password string, salt []byte) [32]byte {
	var k [32]byte
	copy(k[:], argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, uint32(len(k))))
	return k
}

const (
	// keyFileVersion is 2: v0.4.1, the builds before it and the retracted
	// v1.0.x wrote version 1 with the same JSON, and such a key file can fail like a wrong password.
	keyFileVersion   = 2
	kdfArgon2id      = "argon2id"
	kdfNone          = "none"
	keyFileNameBytes = 16
	saltBytes        = 16
	// maxKeyHex is the longest key a writer of version 1 stores: the sealed
	// master key with a nine-digit fraction of a second in created, in hex.
	// A shorter one is a compressed or shorter-fraction key.
	maxKeyHex = 970
	// maxKeyContent is the most a reader decompresses a key to, a little
	// over twice the 444 bytes of the master key a writer stores.
	maxKeyContent = 1 << 10
	// maxKeyObjects is how many objects the keys namespace may hold. Open
	// reads the header of each and refuses a repository with more.
	maxKeyObjects = 1000
	// maxKDFRuns is how many key files Open runs argon2id for before giving
	// up. A key file this build does not read costs no run.
	maxKDFRuns = 20
)

// keyFile is the JSON body of an object in the keys namespace. Only the kdf
// parameters are plaintext; Key is the sealed masterKey in hex.
type keyFile struct {
	Version uint32 `json:"version"`
	KDF     string `json:"kdf"`
	Time    uint32 `json:"time,omitempty"`
	Memory  uint32 `json:"memory,omitempty"`
	Threads uint8  `json:"threads,omitempty"`
	Salt    string `json:"salt,omitempty"`
	Key     string `json:"key"`
}

// masterKey is the key material of a repository. Every key file of a
// repository seals the same masterKey.
type masterKey struct {
	DataKey      secretKey `json:"data_key"`
	IDKey        secretKey `json:"id_key"`
	ChunkerSeed  secretKey `json:"chunker_seed"`
	RepositoryID string    `json:"repository_id"`
	// ConfigHash is configHash of the config object Init stored.
	ConfigHash string    `json:"config_hash"`
	Created    time.Time `json:"created"`
}

// secretKey is 32 bytes of key material, hex in JSON.
type secretKey [32]byte

func (k secretKey) MarshalText() ([]byte, error) {
	return hex.AppendEncode(nil, k[:]), nil
}

func (k *secretKey) UnmarshalText(b []byte) error {
	if hex.DecodedLen(len(b)) != len(k) {
		return fmt.Errorf("ark: key is %d hex characters, want %d", len(b), hex.EncodedLen(len(k)))
	}
	_, err := hex.Decode(k[:], b)
	return err
}

// newMasterKey returns fresh random keys for the repository repoID.
func newMasterKey(repoID string) *masterKey {
	mk := &masterKey{RepositoryID: repoID, Created: time.Now().UTC()}
	rand.Read(mk.DataKey[:])
	rand.Read(mk.IDKey[:])
	rand.Read(mk.ChunkerSeed[:])
	return mk
}

// putKeyFile seals mk under pw into a new key file with a random name and
// returns that name, with the parameters Init writes.
func putKeyFile(ctx context.Context, b Backend, codec *objectCodec, mk *masterKey, pw Password) (string, error) {
	return putKeyFileWith(ctx, b, codec, mk, pw, defaultKDF)
}

// putKeyFileWith is putKeyFile with the argon2id parameters p, which a key
// file under no password ignores.
func putKeyFileWith(
	ctx context.Context, b Backend, codec *objectCodec, mk *masterKey, pw Password, p kdfParams,
) (string, error) {
	h := Handle{Type: KeyFile, Name: randomHex(keyFileNameBytes)}

	kf := keyFile{Version: keyFileVersion, KDF: kdfNone}
	var wrap [32]byte
	if !pw.none {
		salt := make([]byte, saltBytes)
		rand.Read(salt)
		kf.KDF, kf.Time, kf.Memory, kf.Threads = kdfArgon2id, p.Time, p.Memory, p.Threads
		kf.Salt = hex.EncodeToString(salt)
		wrap = p.derive(pw.password, salt)
	}

	blob, err := json.Marshal(mk)
	if err != nil {
		return "", fmt.Errorf("ark: failed to encode the master key: %w", err)
	}
	kf.Key = hex.EncodeToString(codec.seal(&wrap, objectAAD(h), blob))
	data, err := json.Marshal(kf)
	if err != nil {
		return "", fmt.Errorf("ark: failed to encode the key file: %w", err)
	}
	if err := b.Put(ctx, h, bytes.NewReader(data)); err != nil {
		return "", fmt.Errorf("ark: failed to write key file %s: %w", h.Name, err)
	}
	return h.Name, nil
}

func randomHex(n int) string {
	buf := make([]byte, n)
	rand.Read(buf)
	return hex.EncodeToString(buf)
}

// errStopList ends a List walk early.
var errStopList = errors.New("stop listing")

// loadMasterKey tries the key files in listing order and returns the master
// key of the first that opens under pw and is bound to the config bytes data,
// with the name and the argon2id parameters of that key file, zero for one
// without a password. Nothing but the key files is read.
//
// It reads the header of up to maxKeyObjects key files and refuses a
// repository that holds more. A key file this build does not read is passed
// over, so a later kind of key file beside one of this build locks nobody
// out. argon2id runs for at most maxKDFRuns key files; the ones after that
// are not tried, and nothing behind the first of them is read. When nothing
// opens for a reason another key file could change, the error says how many
// were passed over and how many were left out.
//
// A key that opens but is bound to other bytes is ErrCorruptConfig: the config
// was changed, or the key file belongs to another repository. The config's
// unauthenticated id only tells the two apart, so a foreign key yields to a
// key file that failed to open (ErrWrongPassword), a changed config does not.
// A key that opens without a binding is ErrCorruptConfig too.
func loadMasterKey(
	ctx context.Context,
	b Backend,
	codec *objectCodec,
	data []byte,
	pw Password,
) (*masterKey, string, kdfParams, error) {
	var names []string
	err := b.List(ctx, KeyFile, func(info BlobInfo) error {
		names = append(names, info.Name)
		if len(names) > maxKeyObjects {
			return errStopList
		}
		return nil
	})
	if err != nil && !errors.Is(err, errStopList) {
		return nil, "", kdfParams{}, fmt.Errorf("ark: failed to list key files: %w", err)
	}
	if len(names) > maxKeyObjects {
		return nil, "", kdfParams{}, fmt.Errorf("%w: the repository holds more than %d key files",
			ErrUnsupportedFormat, maxKeyObjects)
	}

	listed := len(names)
	names = slices.DeleteFunc(names, func(name string) bool { return !isKeyFileName(name) })
	ignored := listed - len(names)

	hash := configHash(data)
	var stored struct {
		ID string `json:"id"`
	}
	// A config that does not decode matches no id, and is named as damage.
	decodes := json.Unmarshal(data, &stored) == nil

	// Precedence when nothing opens bound: a config that was changed or does
	// not decode, a key without a binding, a file that was tried with a
	// matching kind of passphrase, a foreign key, then a password or
	// no-password mismatch, then an unreadable header.
	var failed, untried bool
	var runs, skipped, left int
	var changed, unbound, foreign, mismatch, unsupported error
	for i, name := range names {
		kf, err := readKeyFile(ctx, b, name)
		if errors.Is(err, ErrObjectNotFound) {
			continue // replaced by ChangePassword since the listing
		}
		if errors.Is(err, ErrUnsupportedFormat) {
			// The refusal that names an earlier build stays: it says more
			// than that of any other key file this build does not read.
			if !errors.As(unsupported, new(earlierKeyFileError)) {
				unsupported = err
			}
			skipped++
			continue
		}
		if err != nil {
			return nil, "", kdfParams{}, err
		}
		switch {
		case kf.KDF == kdfNone && !pw.none:
			mismatch = ErrNotPasswordProtected
			continue
		case kf.KDF != kdfNone && pw.none:
			mismatch = ErrPasswordRequired
			continue
		}
		if kf.KDF != kdfNone {
			// Past the cap nothing more can open: pw is a password here,
			// and every key file left either needs a run or is not for it.
			if runs == maxKDFRuns {
				untried, left = true, len(names)-i
				break
			}
			runs++
		}
		mk, err := kf.open(codec, name, pw)
		switch {
		case err != nil:
			failed = true // whatever the reason, see keyFile.open
		case mk.ConfigHash == hash:
			return mk, name, kdfParams{Time: kf.Time, Memory: kf.Memory, Threads: kf.Threads}, nil
		case mk.ConfigHash == "":
			unbound = fmt.Errorf("%w: key file %s has no config binding", ErrCorruptConfig, name)
		case mk.RepositoryID == stored.ID:
			changed = fmt.Errorf("%w: the config was changed after Init, or it is damaged", ErrCorruptConfig)
		case !decodes:
			changed = fmt.Errorf("%w: the config does not decode, it may be damaged or cut short", ErrCorruptConfig)
		default:
			foreign = fmt.Errorf("%w: key file %s belongs to repository %s, or the config was replaced or is damaged",
				ErrCorruptConfig, name, mk.RepositoryID)
		}
	}

	switch {
	case changed != nil:
		err = changed
	case unbound != nil:
		err = unbound
	case failed:
		// A sealed key with a changed byte fails its tag like a wrong
		// password, so the message names both and guesses neither. A key
		// that opened on something else than a master key ends here too.
		err = fmt.Errorf("%w, or a key file is damaged", ErrWrongPassword)
	case foreign != nil:
		err = foreign
	case mismatch != nil:
		err = mismatch
	case unsupported != nil:
		return nil, "", kdfParams{}, unsupported
	default:
		err = fmt.Errorf("%w: repository has no key file", ErrUnsupportedFormat)
	}
	// A config that was changed or does not decode, or a key without a
	// binding, is the whole cause: the password opened that key file, and no
	// other key file changes it.
	if changed != nil || unbound != nil {
		return nil, "", kdfParams{}, err
	}
	if untried {
		err = fmt.Errorf("%w; only the first %d key files were tried, key files left out: %d",
			err, maxKDFRuns, left)
	}
	if skipped > 0 {
		err = fmt.Errorf("%w; key files that this build does not read were passed over: %d", err, skipped)
	}
	if ignored > 0 {
		err = fmt.Errorf("%w; key files not named 32 lowercase hex characters were ignored: %d", err, ignored)
	}
	return nil, "", kdfParams{}, err
}

// kdfKeyFiles returns how many of the key files names Open runs argon2id
// for when it is given a password: the ones this build reads that are sealed
// under one.
func kdfKeyFiles(ctx context.Context, b Backend, names []string) (int, error) {
	var n int
	for _, name := range names {
		if !isKeyFileName(name) {
			continue
		}
		kf, err := readKeyFile(ctx, b, name)
		switch {
		case errors.Is(err, ErrObjectNotFound), errors.Is(err, ErrUnsupportedFormat):
		case err != nil:
			return 0, err
		case kf.KDF != kdfNone:
			n++
		}
	}
	return n, nil
}

// isKeyFileName reports whether name has the shape of the name a writer gives
// a key file, 32 lowercase hex characters. A reader tries no other.
func isKeyFileName(name string) bool { return isHexSnapshotID(name) }

// earlierKeyFileError is the refusal of a key file of version 1.
type earlierKeyFileError struct{ error }

func (e earlierKeyFileError) Unwrap() error { return e.error }

// readKeyFile reads and validates the header of the key file name. A header
// this build cannot use is ErrUnsupportedFormat.
func readKeyFile(ctx context.Context, b Backend, name string) (*keyFile, error) {
	rc, err := b.Get(ctx, Handle{Type: KeyFile, Name: name})
	if err != nil {
		return nil, fmt.Errorf("ark: failed to read key file %s: %w", name, err)
	}
	defer rc.Close()
	data, err := readPlain(rc, "key file "+name)
	if err != nil {
		return nil, err
	}

	var kf keyFile
	if err := decodeStrict("key file "+name, data, &kf); err != nil {
		if errors.Is(err, ErrUnsupportedFormat) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: key file %s does not decode, it may be damaged: %w",
			ErrUnsupportedFormat, name, err)
	}
	if kf.Version == 1 {
		return nil, earlierKeyFileError{
			fmt.Errorf(
				"%w: key file %s has version 1, written by v0.4.1 or earlier or by the retracted v1.0.x; this build reads version %d",
				ErrUnsupportedFormat,
				name,
				keyFileVersion,
			),
		}
	}
	if kf.Version != keyFileVersion {
		return nil, fmt.Errorf("%w: key file %s has version %d, this build reads version %d",
			ErrUnsupportedFormat, name, kf.Version, keyFileVersion)
	}
	if len(kf.Key) > maxKeyHex {
		return nil, fmt.Errorf("%w: key file %s has a key of %d characters, a writer stores at most %d",
			ErrUnsupportedFormat, name, len(kf.Key), maxKeyHex)
	}
	switch kf.KDF {
	case kdfNone:
		if kf.Time != 0 || kf.Memory != 0 || kf.Threads != 0 || kf.Salt != "" {
			return nil, fmt.Errorf("%w: key file %s has kdf none with the key time, memory, threads or salt",
				ErrUnsupportedFormat, name)
		}
	case kdfArgon2id:
		if kf.Time < 1 || kf.Time > maxKDFTime || kf.Threads < 1 ||
			kf.Memory < 8*uint32(kf.Threads) || kf.Memory > maxKDFMemory {
			return nil, fmt.Errorf("%w: key file %s has invalid argon2id parameters time %d memory %d threads %d",
				ErrUnsupportedFormat, name, kf.Time, kf.Memory, kf.Threads)
		}
		if salt, err := hex.DecodeString(kf.Salt); err != nil || len(salt) != saltBytes ||
			hex.EncodeToString(salt) != kf.Salt {
			return nil, fmt.Errorf(
				"%w: key file %s has a salt that is not %d bytes of lowercase hex",
				ErrUnsupportedFormat,
				name,
				saltBytes,
			)
		}
	default:
		return nil, fmt.Errorf("%w: key file %s uses unknown kdf %q", ErrUnsupportedFormat, name, kf.KDF)
	}
	return &kf, nil
}

// open unseals the master key of kf, the key file name, under pw. Every
// failure is one error, which the caller reports as a wrong password: a tag
// that does not verify, and a tag that verifies over an unknown format byte
// or over something that is no master key of this build. The wrap key comes
// from a password, so whoever stores a key file can seal one under a guess,
// or under several at once since the tag does not commit to its key. An error
// of its own for what lies behind a verified tag would tell them whether the
// password is among the guesses (ADR 0055). A later build that changes the
// master key says so in the header, which readKeyFile judges without a key.
func (kf *keyFile) open(codec *objectCodec, name string, pw Password) (*masterKey, error) {
	sealed, err := hex.DecodeString(kf.Key)
	if err != nil {
		return nil, fmt.Errorf("key file %s: %w", name, err)
	}
	var wrap [32]byte
	if kf.KDF == kdfArgon2id {
		salt, _ := hex.DecodeString(kf.Salt) // validated by readKeyFile
		p := kdfParams{Time: kf.Time, Memory: kf.Memory, Threads: kf.Threads}
		wrap = p.derive(pw.password, salt)
	}
	blob, err := codec.openCapped(&wrap, objectAAD(Handle{Type: KeyFile, Name: name}), sealed, maxKeyContent)
	if err != nil {
		return nil, fmt.Errorf("key file %s: %w", name, err)
	}
	var mk masterKey
	if err := decodeStrict("the master key of key file "+name, blob, &mk); err != nil {
		return nil, fmt.Errorf("the master key of key file %s does not decode: %w", name, err)
	}
	for _, f := range []struct {
		name    string
		missing bool
	}{
		{"data_key", mk.DataKey == secretKey{}},
		{"id_key", mk.IDKey == secretKey{}},
		{"chunker_seed", mk.ChunkerSeed == secretKey{}},
		{"repository_id", mk.RepositoryID == ""},
	} {
		if f.missing {
			return nil, fmt.Errorf("the master key of key file %s has no %s", name, f.name)
		}
	}
	mk.Created = mk.Created.UTC()
	return &mk, nil
}

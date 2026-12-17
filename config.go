package ark

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/alexjoedt/ark/internal/chunker"
	"github.com/alexjoedt/ark/internal/repoformat"
)

// repoFormatVersion is the on-disk format version this build writes and is the
// only one it reads. Open rejects anything else with ErrUnsupportedFormat.
// Format 1 is frozen since v0.5.0; docs/format.md, How version 1 grows, says
// what a later build may change.
const repoFormatVersion = 1

//nolint:gochecknoinits // the seam keeps the format version out of the exported API
func init() { repoformat.Version = repoFormatVersion }

// configName is the name of the repository config object in the config
// namespace. The namespace holds one other object, the optional features.
const configName = "config"

// featuresName is the optional sealed object in the config namespace that
// names the features a repository requires. No build of version 1 writes it.
const featuresName = "features"

// knownFeatures are the feature names this build supports. Version 1 has none.
var knownFeatures = map[string]struct{}{}

// repositoryFeatures is the features object. Required names what a build must
// know to open the repository, RequiredToWrite what it must know to store,
// replace or remove anything but its own lock, RequiredToRemove what it must
// know to remove a snapshot, a pack or an index object, or the locks of
// others. The second and third keys are optional.
type repositoryFeatures struct {
	Required         []string `json:"required"`
	RequiredToWrite  []string `json:"required_to_write,omitempty"`
	RequiredToRemove []string `json:"required_to_remove,omitempty"`
}

// access is what an operation does to a repository beside its own lock.
type access int

const (
	// accessRead stores nothing but, where it finds data lost, the lost-pack
	// marker.
	accessRead access = iota
	// accessWrite stores or replaces objects and removes none a snapshot
	// needs: backup, import, a password change.
	accessWrite
	// accessRemove removes snapshots, packs, index objects or the locks of
	// others: forget, prune, an index rebuild, unlock.
	accessRemove
)

// removeUnless is the access of a forget or a prune: accessRemove, or
// accessRead for a dry run.
func removeUnless(dryRun bool) access {
	if dryRun {
		return accessRead
	}
	return accessRemove
}

// featureGate holds what a repository that opens refuses. write is the error
// of every operation that stores, replaces or removes anything but its own
// lock, remove that of every operation that removes.
type featureGate struct{ write, remove error }

// refuse returns the error of an operation with access a, nil if it may run.
func (g featureGate) refuse(a access) error {
	switch a {
	case accessRemove:
		return cmp.Or(g.write, g.remove)
	case accessWrite:
		return g.write
	case accessRead:
		return nil
	}
	panic(fmt.Sprintf("ark: access %d has no feature gate", a))
}

// checkFeatures reads the features object, when there is one, and refuses a
// repository that requires a feature this build does not know. A tag that
// does not verify is ErrCorruptConfig. An object that authenticates but does
// not decode was written by a holder of the data key, so a later build, and
// is ErrUnsupportedFormat like the config.
//
// The gate holds what a repository that opens refuses: the operations that
// write when it names a feature this build would have to know to write, the
// operations that remove when it names one this build would have to know to
// remove.
func checkFeatures(ctx context.Context, b Backend, codec *objectCodec, key *masterKey) (featureGate, error) {
	h := Handle{Type: ConfigFile, Name: featuresName}
	rc, err := b.Get(ctx, h)
	if errors.Is(err, ErrObjectNotFound) {
		return featureGate{}, nil
	}
	if err != nil {
		return featureGate{}, fmt.Errorf("ark: failed to read %s object %s: %w", h.Type, h.Name, err)
	}
	defer rc.Close()
	obj, err := readPlain(rc, "the features object")
	if err != nil {
		return featureGate{}, err
	}
	data, err := codec.openCapped((*[32]byte)(&key.DataKey), objectAAD(h), obj, maxPlainObject)
	if errors.Is(err, errSealBroken) {
		return featureGate{}, fmt.Errorf("%w: features: %w", ErrCorruptConfig, err)
	}
	if err != nil {
		return featureGate{}, fmt.Errorf("ark: failed to open %s object %s: %w", h.Type, h.Name, err)
	}
	var f repositoryFeatures
	if err := decodeStrict("features", data, &f); err != nil {
		if errors.Is(err, ErrUnsupportedFormat) {
			return featureGate{}, err
		}
		return featureGate{}, fmt.Errorf("%w: features: %w", ErrUnsupportedFormat, err)
	}
	for _, name := range f.Required {
		if _, ok := knownFeatures[name]; !ok {
			return featureGate{}, fmt.Errorf("%w: the repository requires the feature %q, a newer ark is needed",
				ErrUnsupportedFormat, name)
		}
	}
	var gate featureGate
	for _, name := range f.RequiredToWrite {
		if _, ok := knownFeatures[name]; !ok {
			gate.write = fmt.Errorf("%w: writing to the repository requires the feature %q, a newer ark is needed",
				ErrUnsupportedFormat, name)
			break
		}
	}
	for _, name := range f.RequiredToRemove {
		if _, ok := knownFeatures[name]; !ok {
			gate.remove = fmt.Errorf("%w: removing from the repository requires the feature %q, a newer ark is needed",
				ErrUnsupportedFormat, name)
			break
		}
	}
	return gate, nil
}

// repoIDBytes is the length of the random repository id before hex encoding.
const repoIDBytes = 32

// repositoryConfig is the JSON object Init writes into the config namespace.
// It is plain JSON with no header byte, so it always starts with '{'. The
// master key carries the SHA-256 of the stored bytes (configHash), so Open
// rejects any change to them with ErrCorruptConfig.
//
// Field order is part of the format: the JSON is marshalled with Go's
// encoding/json in the order declared here.
type repositoryConfig struct {
	Version   uint32        `json:"version"`
	ID        string        `json:"id"`
	CreatedAt time.Time     `json:"created_at"`
	Chunker   chunkerParams `json:"chunker"`
}

// chunkerParams are the FastCDC boundaries a repository was created with.
// They are read back on Open and used for every backup into it, so a later
// change to the code defaults does not break deduplication. validate holds
// each to 1 through MaxChunkerMax; the fields are wider so that a size
// outside that range reaches validate on every build instead of wrapping.
type chunkerParams struct {
	Min int64 `json:"min"`
	Avg int64 `json:"avg"`
	Max int64 `json:"max"`
}

// MaxChunkerMax is the largest chunker max a version 1 config may hold, so
// every reader can allocate a buffer of max bytes.
const MaxChunkerMax = 64 << 20

// toChunkerConfig converts the stored parameters into a chunker.Config.
func (p chunkerParams) toChunkerConfig() chunker.Config {
	return chunker.Config{MinSize: int(p.Min), AvgSize: int(p.Avg), MaxSize: int(p.Max)}
}

// validate rejects parameters a version 1 config may not hold.
func (p chunkerParams) validate() error {
	switch {
	case p.Min <= 0 || p.Avg <= 0 || p.Max <= 0:
		return fmt.Errorf("ark: chunker sizes must be positive, got min %d avg %d max %d", p.Min, p.Avg, p.Max)
	case p.Min > p.Avg:
		return fmt.Errorf("ark: chunker min %d is larger than avg %d", p.Min, p.Avg)
	case p.Avg > p.Max:
		return fmt.Errorf("ark: chunker avg %d is larger than max %d", p.Avg, p.Max)
	case p.Avg&(p.Avg-1) != 0:
		return fmt.Errorf("ark: chunker avg %d is not a power of two", p.Avg)
	case p.Max > MaxChunkerMax:
		return fmt.Errorf("ark: chunker max %d is larger than %d", p.Max, MaxChunkerMax)
	}
	return nil
}

// initConfig holds the options of an Init call.
type initConfig struct {
	chunker ChunkerConfig
}

// ChunkerConfig sets the content-defined chunk boundaries of a repository, in
// bytes. A zero field means the default: 256 KiB min, 1 MiB avg, 4 MiB max.
type ChunkerConfig struct {
	Min int64 // smallest chunk, except the last chunk of a file
	Avg int64 // target average chunk size, a power of two
	Max int64 // largest chunk, at most MaxChunkerMax
}

// InitOption configures the repository Init writes. Options are frozen into
// the config object, so they apply to every later Open of that repository.
type InitOption func(*initConfig)

// WithChunkerConfig stores custom FastCDC boundaries in the repository config.
// Zero fields fall back to the defaults. The parameters cannot be changed
// afterwards without breaking deduplication against existing chunks.
func WithChunkerConfig(c ChunkerConfig) InitOption {
	return func(cfg *initConfig) { cfg.chunker = c }
}

// Init creates a repository in b: a fresh master key sealed under pw in a key
// file, then the config object. pw is NewPassword or, explicitly,
// NoPassword. The password only unlocks the master key; without it the
// repository cannot be read, and nothing recovers it.
//
// It returns ErrAlreadyInitialized if b already holds a config or a features
// object, so a typo in a repository path cannot silently create a second
// repository next to the first, and a features object an earlier repository
// left behind cannot make the new one fail every Open.
// The config is written last, so a failed Init leaves no repository behind.
func Init(ctx context.Context, b Backend, pw Password, opts ...InitOption) error {
	if err := pw.validate(); err != nil {
		return err
	}
	var cfg initConfig
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(&cfg)
	}

	defaults := chunker.DefaultConfig()
	params := chunkerParams{
		Min: cmp.Or(cfg.chunker.Min, int64(defaults.MinSize)),
		Avg: cmp.Or(cfg.chunker.Avg, int64(defaults.AvgSize)),
		Max: cmp.Or(cfg.chunker.Max, int64(defaults.MaxSize)),
	}
	if err := params.validate(); err != nil {
		return err
	}

	h := Handle{Type: ConfigFile, Name: configName}
	exists, err := b.Exists(ctx, h)
	if err != nil {
		return fmt.Errorf("ark: failed to check for an existing repository: %w", err)
	}
	if exists {
		return ErrAlreadyInitialized
	}
	exists, err = b.Exists(ctx, Handle{Type: ConfigFile, Name: featuresName})
	if err != nil {
		return fmt.Errorf("ark: failed to check for an existing repository: %w", err)
	}
	if exists {
		return fmt.Errorf("%w: the config namespace holds a features object of an earlier repository",
			ErrAlreadyInitialized)
	}

	id := randomHex(repoIDBytes)
	data, err := json.Marshal(repositoryConfig{
		Version:   repoFormatVersion,
		ID:        id,
		CreatedAt: time.Now().UTC(),
		Chunker:   params,
	})
	if err != nil {
		return fmt.Errorf("ark: failed to encode the repository config: %w", err)
	}

	mk := newMasterKey(id)
	mk.ConfigHash = configHash(data)
	codec := newObjectCodec()
	defer codec.Close()
	keyName, err := putKeyFile(ctx, b, codec, mk, pw)
	if err != nil {
		return err
	}

	if putErr := b.Put(ctx, h, bytes.NewReader(data)); putErr != nil {
		// Best effort: an orphaned key file costs every later Open a KDF run.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockDropTimeout)
		defer cancel()
		_ = b.Delete(cleanup, Handle{Type: KeyFile, Name: keyName})
		return fmt.Errorf("ark: failed to write the repository config: %w", putErr)
	}
	if err := b.Sync(ctx); err != nil {
		return fmt.Errorf("ark: failed to sync the new repository: %w", err)
	}
	return nil
}

// configHash is the hex SHA-256 of the config bytes as stored. It covers the
// raw bytes, not a canonical form: only Init writes the config, so any
// difference is a tamper.
func configHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readRepositoryConfig returns the stored config bytes of b, unauthenticated.
// It returns ErrNotInitialized when b holds no config.
func readRepositoryConfig(ctx context.Context, b Backend) ([]byte, error) {
	rc, err := b.Get(ctx, Handle{Type: ConfigFile, Name: configName})
	if err != nil {
		if errors.Is(err, ErrObjectNotFound) {
			return nil, ErrNotInitialized
		}
		return nil, fmt.Errorf("ark: failed to read the repository config: %w", err)
	}
	defer rc.Close()

	return readPlain(rc, "the repository config")
}

// maxPlainObject caps the bytes read of a key file, the config or the features
// object, which are
// read before anything authenticates them. ark writes under 1 KiB of either.
const maxPlainObject = 64 << 10

// readPlain reads what, an unauthenticated object, and refuses one above
// maxPlainObject as ErrUnsupportedFormat without holding more than the cap.
func readPlain(r io.Reader, what string) ([]byte, error) {
	return readAtMost(r, what, maxPlainObject)
}

// errTooLarge marks, beside ErrUnsupportedFormat, an object readAtMost
// refused by its size.
var errTooLarge = errors.New("larger than its maximum")

// readAtMost reads what and refuses one above limit bytes as
// ErrUnsupportedFormat and errTooLarge, holding no more than limit+1 bytes of
// it.
func readAtMost(r io.Reader, what string, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("ark: failed to read %s: %w", what, err)
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%w: %s is %w, %d bytes", ErrUnsupportedFormat, what, errTooLarge, limit)
	}
	return data, nil
}

// errFormatVersion reports a repository of format version v.
func errFormatVersion(v uint32) error {
	return fmt.Errorf("%w: repository format version %d, this build reads version %d",
		ErrUnsupportedFormat, v, repoFormatVersion)
}

// checkConfigVersion refuses a config that states a format version above this
// build's, whatever else it holds: an unknown key, a number out of range or
// data after the value. A config that states no version, a version below it,
// or one that is no number or lies outside 32 bits passes: parseRepositoryConfig
// judges it, and Open does so only once the key file bound it, so a flipped
// byte stays a changed config. The config is not authenticated when Open calls
// this, before any key file: the number only picks the error.
func checkConfigVersion(data []byte) error {
	var stated struct {
		Version json.RawMessage `json:"version"`
	}
	if json.NewDecoder(bytes.NewReader(data)).Decode(&stated) == nil {
		if v, err := strconv.ParseUint(string(stated.Version), 10, 32); err == nil && v > repoFormatVersion {
			return errFormatVersion(uint32(v))
		}
	}
	return nil
}

// parseRepositoryConfig decodes and validates config bytes. A config this
// build cannot use is ErrUnsupportedFormat.
func parseRepositoryConfig(data []byte) (repositoryConfig, error) {
	if err := checkConfigVersion(data); err != nil {
		return repositoryConfig{}, err
	}
	var cfg repositoryConfig
	if jsonErr := decodeStrict("config", data, &cfg); jsonErr != nil {
		if errors.Is(jsonErr, ErrUnsupportedFormat) {
			return repositoryConfig{}, jsonErr
		}
		return repositoryConfig{}, fmt.Errorf("%w: config is not valid JSON: %w", ErrUnsupportedFormat, jsonErr)
	}
	if cfg.Version != repoFormatVersion {
		return repositoryConfig{}, errFormatVersion(cfg.Version)
	}
	if invalid := cfg.Chunker.validate(); invalid != nil {
		return repositoryConfig{}, fmt.Errorf("%w: %w", ErrUnsupportedFormat, invalid)
	}
	if id, err := hex.DecodeString(cfg.ID); err != nil || len(id) != repoIDBytes || hex.EncodeToString(id) != cfg.ID {
		return repositoryConfig{}, fmt.Errorf("%w: config has an id that is not %d bytes of lowercase hex",
			ErrUnsupportedFormat, repoIDBytes)
	}
	cfg.CreatedAt = cfg.CreatedAt.UTC()
	return cfg, nil
}

// decodeStrict decodes the JSON object data, which the message calls what,
// into v. A key v has no field for is ErrUnsupportedFormat and named in the
// message, whatever else fails to decode: a later build wrote it, and this
// one cannot know what the key asks of a reader. Config, key file, manifest
// and lock are read with it. After an error v holds nothing to use.
func decodeStrict(what string, data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if _, more := dec.Token(); !errors.Is(more, io.EOF) {
			return errors.New("data follows the JSON value")
		}
		return nil
	}
	var value json.RawMessage
	if json.NewDecoder(bytes.NewReader(data)).Decode(&value) != nil {
		return err //nolint:wrapcheck // the caller names the object
	}
	if key, ok := unknownKey(value, "", "", v); ok {
		return fmt.Errorf("%w: %s has the key %q, which this build does not know", ErrUnsupportedFormat, what, key)
	}
	return err //nolint:wrapcheck // the caller names the object
}

// unknownKey returns a key of the JSON value that v has no field for. Each
// key is asked for alone, as lead + {"key":null} + tail with the keys that
// lead to it around it, so a value of another type hides no key.
// encoding/json has no type for an unknown key, only a text that may change.
// So the text decides nothing: what a strict decode refuses and one without
// the option accepts has such a key. Where both refuse, v has no object at
// that place, and the keys below it are not judged.
func unknownKey(value json.RawMessage, lead, tail string, v any) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(value))
	open, _ := dec.Token()
	if open != json.Delim('{') && open != json.Delim('[') {
		return "", false
	}
	for dec.More() {
		in, out, judged := lead+"[", "]"+tail, true
		if open == json.Delim('{') {
			tok, _ := dec.Token()
			key, _ := tok.(string)
			name, _ := json.Marshal(key)
			in, out = lead+"{"+string(name)+":", "}"+tail
			alone := []byte(in + "null" + out)
			strict := json.NewDecoder(bytes.NewReader(alone))
			strict.DisallowUnknownFields()
			if strict.Decode(v) != nil {
				if json.Unmarshal(alone, v) == nil {
					return key, true
				}
				judged = false
			}
		}
		var elem json.RawMessage
		if dec.Decode(&elem) != nil {
			return "", false
		}
		if !judged {
			continue
		}
		if key, ok := unknownKey(elem, in, out, v); ok {
			return key, true
		}
	}
	return "", false
}

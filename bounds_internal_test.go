package ark

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"
)

// The tests here hold the bounds of the format as literals. A test that takes
// the number from the constant it checks passes whatever that constant says.

func putKeyBody(t *testing.T, b Backend, body string) {
	t.Helper()
	putObject(t, b, Handle{Type: KeyFile, Name: "k"}, []byte(body))
}

// The header of an argon2id key file is accepted from 8 KiB a thread to
// 1 GiB, at 1 to 16 passes, and refused outside, before argon2id runs.
func TestKeyFileArgon2idRange(t *testing.T) {
	const salt = `"salt":"00000000000000000000000000000000"`
	file := func(time, memory, threads string) string {
		return `{"version":2,"kdf":"argon2id","time":` + time + `,"memory":` + memory + `,"threads":` +
			threads + `,` + salt + `,"key":"00"}`
	}
	cases := []struct {
		name                  string
		time, memory, threads string
		ok                    bool
	}{
		{"one thread at 8 KiB", "1", "8", "1", true},
		{"one thread below 8 KiB", "1", "7", "1", false},
		{"four threads at 32 KiB", "1", "32", "4", true},
		{"four threads below 32 KiB", "1", "31", "4", false},
		{"255 threads at 2040 KiB", "1", "2040", "255", true},
		{"255 threads below 2040 KiB", "1", "2039", "255", false},
		{"no thread", "1", "64", "0", false},
		{"1 GiB", "1", "1048576", "1", true},
		{"1 GiB and 1 KiB", "1", "1048577", "1", false},
		{"2 GiB", "1", "2097152", "1", false},
		{"16 passes", "16", "64", "1", true},
		{"17 passes", "17", "64", "1", false},
		{"no pass", "0", "64", "1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newStubBackend()
			putKeyBody(t, b, file(tc.time, tc.memory, tc.threads))
			_, err := readKeyFile(context.Background(), b, "k")
			if tc.ok && err != nil {
				t.Errorf("readKeyFile = %v, want it accepted", err)
			}
			if !tc.ok && !errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("readKeyFile = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

// What is read before anything authenticates it is held to 64 KiB.
func TestPlainObjectCapIs64KiB(t *testing.T) {
	if _, err := readPlain(bytes.NewReader(make([]byte, 64<<10)), "x"); err != nil {
		t.Errorf("readPlain of 64 KiB = %v, want it read", err)
	}
	if _, err := readPlain(bytes.NewReader(make([]byte, 64<<10+1)), "x"); !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf("readPlain of 64 KiB and a byte = %v, want ErrUnsupportedFormat", err)
	}
	b := newStubBackend()
	putKeyBody(t, b, `{"version":2,"kdf":"none","key":"00"}`+strings.Repeat(" ", 64<<10))
	if _, err := readKeyFile(context.Background(), b, "k"); !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf("readKeyFile of a key file above 64 KiB = %v, want ErrUnsupportedFormat", err)
	}
}

// A checkpoint is due after 10 minutes and not before.
func TestCheckpointIntervalIs10Minutes(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	session := testSession(newStubBackend(), codec, newMasterKey("repo"))
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	session.last = start
	for _, tc := range []struct {
		after time.Duration
		due   bool
	}{{10*time.Minute - time.Nanosecond, false}, {10 * time.Minute, true}} {
		session.now = func() time.Time { return start.Add(tc.after) }
		if got := session.due(); got != tc.due {
			t.Errorf("due after %v = %v, want %v", tc.after, got, tc.due)
		}
	}
}

// A sealed blob is recorded with a 4-byte length: 2^32 bytes are one too
// many, with no memory to hold them.
func TestSealedBlobFitsAFourByteLength(t *testing.T) {
	for _, tc := range []struct {
		n  int64
		ok bool
	}{
		{sealOverhead - 1, false}, {sealOverhead, true}, {1<<32 - 1, true}, {1 << 32, false}, {1<<32 + sealOverhead, false},
	} {
		if got := sealedBlobFits(tc.n); got != tc.ok {
			t.Errorf("sealedBlobFits(%d) = %v, want %v", tc.n, got, tc.ok)
		}
	}
}

// sealTable seals a table of the given sum and entries the way a writer does.
func sealTable(s *packSpace, entries ...packEntry) []byte {
	var sum [sha256.Size]byte
	table := sum[:]
	for _, e := range entries {
		table = append(table, e.name[:]...)
		table = binary.LittleEndian.AppendUint32(table, e.length)
	}
	return s.codec.seal(s.dataKey, s.tableAAD(), table)
}

// A table whose lengths sum to 2^32 describes no pack: offsets are 4 bytes.
func TestTableSummingTo4GiBIsRefused(t *testing.T) {
	for _, s := range testPackSpaces(t) {
		t.Run(s.packs.String(), func(t *testing.T) {
			a, b := packEntry{name: [32]byte{1}, length: 1 << 31}, packEntry{name: [32]byte{2}, length: 1<<31 - 1}
			if _, _, err := s.openTable(sealTable(s, a, b)); err != nil {
				t.Errorf("a table of 2^32-1 bytes: %v, want it opened", err)
			}
			b.length++
			if _, _, err := s.openTable(sealTable(s, a, b)); !errors.Is(err, s.corruptErr) {
				t.Errorf("a table of 2^32 bytes: %v, want %v", err, s.corruptErr)
			}
		})
	}
}

// A trailer that names a table larger than the pack is refused, also at 4 GiB.
func TestTrailerNamingATableLargerThanItsPackIsRefused(t *testing.T) {
	for _, s := range testPackSpaces(t) {
		t.Run(s.packs.String(), func(t *testing.T) {
			body := make([]byte, 100)
			for _, n := range []uint32{101, 1 << 31, math.MaxUint32} {
				pack := binary.LittleEndian.AppendUint32(bytes.Clone(body), n)
				if _, err := s.parse(pack); !errors.Is(err, s.corruptErr) {
					t.Errorf("a trailer of %d on a pack of %d bytes: %v, want %v", n, len(pack), err, s.corruptErr)
				}
			}
		})
	}
}

// A record that reaches past the end of its pack, also past 4 GiB where a
// 4-byte sum would wrap, fails as a corrupt pack and reads nothing else.
func TestIndexRecordOverrunningItsPackIsCorrupt(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	b := newStubBackend()
	store := testSession(b, codec, newMasterKey("repo")).chunks
	s := store.space
	pack, whole, entries := writeOnePack(t, s, b, testBlobs(s, 5, 100))
	for _, over := range []packEntry{
		{offset: uint32(len(whole)), length: 1},
		{offset: 1, length: math.MaxUint32},
		{offset: math.MaxUint32, length: math.MaxUint32},
	} {
		if _, err := s.readBlob(ctx, b, pack, over); !errors.Is(err, s.corruptErr) ||
			!errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("readBlob of %+v: %v, want %v ending before the blob", over, err, s.corruptErr)
		}
		if _, err := store.blobIn(pack, over, whole); !errors.Is(err, s.corruptErr) {
			t.Errorf("a read of %+v from the whole pack: %v, want %v", over, err, s.corruptErr)
		}
		err := store.getMany(ctx, pack, []packEntry{entries[0], over}, func(e packEntry, _ []byte, err error) error {
			if e == over && !errors.Is(err, s.corruptErr) {
				t.Errorf("getMany of %+v: %v, want %v", over, err, s.corruptErr)
			}
			if e == entries[0] && err != nil {
				t.Errorf("getMany of the blob in place: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Errorf("getMany: %v", err)
		}
	}
}

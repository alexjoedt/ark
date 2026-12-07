package ark

import (
	"context"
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

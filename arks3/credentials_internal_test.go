package arks3

import (
	"errors"
	"testing"

	"github.com/minio/minio-go/v7/pkg/credentials"
)

// flakyProvider yields a key pair except on the calls fails names, like an
// IAM role whose metadata endpoint stops answering.
type flakyProvider struct {
	calls int
	fails func(call int) bool
}

func (p *flakyProvider) RetrieveWithCredContext(*credentials.CredContext) (credentials.Value, error) {
	p.calls++
	if p.fails(p.calls) {
		return credentials.Value{}, errors.New("metadata endpoint timed out")
	}
	return credentials.Value{AccessKeyID: "id", SecretAccessKey: "secret", SignerType: credentials.SignatureV4}, nil
}

func (p *flakyProvider) Retrieve() (credentials.Value, error) {
	return p.RetrieveWithCredContext(nil)
}

func (p *flakyProvider) IsExpired() bool { return true }

func TestSignedChainRefusesAnAnonymousRefresh(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		fails     func(call int) bool
		wantErr   error
		wantCalls int
	}{
		{"keeps failing, refused", func(call int) bool { return call > 1 }, errRefresh, 1 + refreshAttempts},
		{"fails once, tried again", func(call int) bool { return call == 2 }, nil, 3},
		{"answers, asked once", func(int) bool { return false }, nil, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &flakyProvider{fails: tc.fails}
			creds := credentials.New(&signedChain{Chain: &credentials.Chain{Providers: []credentials.Provider{p}}})
			if v, err := creds.GetWithContext(nil); err != nil || v.AccessKeyID != "id" {
				t.Fatalf("first retrieval: %+v, %v", v, err)
			}
			v, err := creds.GetWithContext(nil)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && (err != nil || v.AccessKeyID != "id")) {
				t.Fatalf("refresh: got %+v, %v, want error %v", v, err, tc.wantErr)
			}
			if p.calls != tc.wantCalls {
				t.Errorf("provider asked %d times, want %d", p.calls, tc.wantCalls)
			}
		})
	}
}

func TestSignedChainAsksOnceAtOpen(t *testing.T) {
	t.Parallel()
	p := &flakyProvider{fails: func(int) bool { return true }}
	creds := credentials.New(&signedChain{Chain: &credentials.Chain{Providers: []credentials.Provider{p}}})
	if _, err := creds.GetWithContext(nil); !errors.Is(err, errNoCredentials) {
		t.Fatalf("got %v, want errNoCredentials", err)
	}
	if p.calls != 1 {
		t.Errorf("provider asked %d times, want 1", p.calls)
	}
}

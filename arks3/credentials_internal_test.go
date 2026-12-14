package arks3

import (
	"errors"
	"testing"

	"github.com/minio/minio-go/v7/pkg/credentials"
)

// expiringProvider yields a key pair once and fails every later retrieval,
// like an IAM role whose metadata endpoint stops answering.
type expiringProvider struct{ calls int }

func (p *expiringProvider) RetrieveWithCredContext(*credentials.CredContext) (credentials.Value, error) {
	p.calls++
	if p.calls > 1 {
		return credentials.Value{}, errors.New("metadata endpoint timed out")
	}
	return credentials.Value{AccessKeyID: "id", SecretAccessKey: "secret", SignerType: credentials.SignatureV4}, nil
}

func (p *expiringProvider) Retrieve() (credentials.Value, error) {
	return p.RetrieveWithCredContext(nil)
}

func (p *expiringProvider) IsExpired() bool { return true }

func TestSignedChainRefusesAnAnonymousRefresh(t *testing.T) {
	t.Parallel()
	creds := credentials.New(signedChain{&credentials.Chain{Providers: []credentials.Provider{&expiringProvider{}}}})
	if v, err := creds.GetWithContext(nil); err != nil || v.AccessKeyID != "id" {
		t.Fatalf("first retrieval: %+v, %v", v, err)
	}
	v, err := creds.GetWithContext(nil)
	if !errors.Is(err, errNoCredentials) {
		t.Fatalf("refresh: got %+v, %v, want errNoCredentials", v, err)
	}
}

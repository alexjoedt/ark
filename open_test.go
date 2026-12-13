package ark_test

import (
	"context"
	"errors"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

// TestNilLoggerMeansNoLogging: WithLogger(nil) is the default, not a panic in
// the first operation that logs.
func TestNilLoggerMeansNoLogging(t *testing.T) {
	ctx := context.Background()
	repo := chunkyRepo(t, arkmem.New(), ark.WithLogger(nil))
	if _, err := repo.Backup(ctx, bigFiles(t)); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	_ = repo.Close()
}

type closeCountingBackend struct {
	ark.Backend
	closed int
}

func (b *closeCountingBackend) Close() error {
	b.closed++
	return b.Backend.Close()
}

// TestAFailedOpenLeavesTheBackendToTheCaller: Open documents that the caller
// still owns the backend after an error, on every failure path.
func TestAFailedOpenLeavesTheBackendToTheCaller(t *testing.T) {
	ctx := context.Background()
	protected := arkmem.New()
	if err := ark.Init(ctx, protected, ark.NewPassword("secret")); err != nil {
		t.Fatalf("Init: %v", err)
	}
	for _, c := range []struct {
		name string
		b    ark.Backend
		pw   ark.Password
		want error
	}{
		{"not initialized", arkmem.New(), ark.NoPassword(), ark.ErrNotInitialized},
		{"wrong password", protected, ark.NewPassword("wrong"), ark.ErrWrongPassword},
		{"password required", protected, ark.NoPassword(), ark.ErrPasswordRequired},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := &closeCountingBackend{Backend: c.b}
			if _, err := ark.Open(ctx, b, c.pw); !errors.Is(err, c.want) {
				t.Fatalf("Open = %v, want %v", err, c.want)
			}
			if b.closed != 0 {
				t.Errorf("a failed Open closed the backend %d times", b.closed)
			}
		})
	}
}

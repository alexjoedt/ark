package arksftp

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// silentListener accepts connections and never writes, the stall of a server
// that holds the handshake. accepted counts the connections.
func silentListener(t *testing.T) (cfg Config, accepted *atomic.Int32) {
	t.Helper()
	isolate(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted = new(atomic.Int32)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	host, port := splitAddr(t, ln.Addr().String())
	return Config{
		Host: host, Port: port, User: "ark", Path: t.TempDir(),
		IdentityFile: writeIdentity(t), InsecureIgnoreHostKey: true,
	}, accepted
}

func TestNewReturnsWhenTheContextEndsDuringTheHandshake(t *testing.T) {
	cfg, accepted := silentListener(t)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)

	start := time.Now()
	_, err := New(ctx, cfg)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("New = %v, want an error matching context.Canceled", err)
	}
	if d := time.Since(start); d > cancelWait {
		t.Fatalf("New returned after %v, want within %v", d, cancelWait)
	}
	if accepted.Load() == 0 {
		t.Fatal("the listener saw no connection: the test never reached the handshake")
	}
}

func TestNewWithACancelledContextDoesNotConnect(t *testing.T) {
	cfg, accepted := silentListener(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := New(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("New = %v, want an error matching context.Canceled", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := accepted.Load(); n != 0 {
		t.Fatalf("the listener saw %d connections, want none", n)
	}
}

func TestNewTimeoutBoundsAHandshakeWhoseContextNeverEnds(t *testing.T) {
	cfg, _ := silentListener(t)
	cfg.Timeout = 200 * time.Millisecond

	start := time.Now()
	if _, err := New(context.Background(), cfg); err == nil {
		t.Fatal("New connected to a server that never answers")
	}
	if d := time.Since(start); d > cancelWait {
		t.Fatalf("New returned after %v, want within %v", d, cancelWait)
	}
}

func TestABackendOutlivesTheContextOfNew(t *testing.T) {
	isolate(t)
	s := serveSFTP(t)
	host, port := splitAddr(t, s.addr)
	ctx, cancel := context.WithCancel(t.Context())
	b, err := connect(ctx, Config{
		Host: host, Port: port, User: "ark", Path: t.TempDir(),
		IdentityFile: writeIdentity(t), InsecureIgnoreHostKey: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })

	cancel()
	time.Sleep(50 * time.Millisecond)
	if empty, err := b.Empty(t.Context()); err != nil || !empty {
		t.Fatalf("Empty after the context of New ended = %v, %v, want true, nil", empty, err)
	}
}

// TestNewReturnsWhenTheContextEndsDuringTheSubsystemRequest has a server that
// finishes the handshake and then never answers the session channel.
func TestNewReturnsWhenTheContextEndsDuringTheSubsystemRequest(t *testing.T) {
	isolate(t)
	scfg := acceptAnyKey()
	scfg.AddHostKey(newSigner(t))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		sc, chans, reqs, err := ssh.NewServerConn(c, scfg)
		if err != nil {
			return
		}
		defer sc.Close()
		go ssh.DiscardRequests(reqs)
		for range chans {
		}
	}()
	host, port := splitAddr(t, ln.Addr().String())
	cfg := Config{
		Host: host, Port: port, User: "ark", Path: t.TempDir(),
		IdentityFile: writeIdentity(t), InsecureIgnoreHostKey: true,
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, cancel)

	start := time.Now()
	_, err = New(ctx, cfg)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("New = %v, want an error matching context.Canceled", err)
	}
	if d := time.Since(start); d > cancelWait {
		t.Fatalf("New returned after %v, want within %v", d, cancelWait)
	}
}

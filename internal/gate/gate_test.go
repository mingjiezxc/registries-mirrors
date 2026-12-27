package gate

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGateReadAndWrite(t *testing.T) {
	g := New()
	g.RLock()
	g.RUnlock()
	if err := g.LockContext(context.Background()); err != nil {
		t.Fatalf("LockContext: %v", err)
	}
	g.Unlock()
}

func TestLockContextHonoursCancelledContext(t *testing.T) {
	g := New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.LockContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockContext with cancelled ctx = %v, want context.Canceled", err)
	}
	// The failed acquisition must not have left the exclusive lock held.
	g.RLock()
	g.RUnlock()
}

func TestLockContextWaitsForReaders(t *testing.T) {
	g := New()
	g.RLock()

	done := make(chan error, 1)
	go func() { done <- g.LockContext(context.Background()) }()

	select {
	case err := <-done:
		t.Fatalf("writer acquired gate while reader held it: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	g.RUnlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("LockContext after reader release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not acquire gate after reader released it")
	}
	g.Unlock()
}

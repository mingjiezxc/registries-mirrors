// Package gate coordinates registry traffic with destructive management
// operations.
//
// Content requests hold the read side while they touch storage. A management
// delete or garbage collection takes the write side, so it waits for in-flight
// content requests to finish and blocks new ones until it is done. Without
// this, a distribution mark-and-sweep GC could race a concurrent push and
// delete blobs that the push just referenced.
package gate

import (
	"context"
	"sync"
)

// Gate is a writer-preferring read/write gate.
type Gate struct {
	mu sync.RWMutex
}

// New returns a ready-to-use Gate.
func New() *Gate { return &Gate{} }

// RLock is held by registry requests while they touch storage.
func (g *Gate) RLock() { g.mu.RLock() }

// RUnlock releases a read lock.
func (g *Gate) RUnlock() { g.mu.RUnlock() }

// LockContext acquires the exclusive side, aborting if ctx is already done.
// It checks ctx again once the lock would be acquired; a context cancelled
// while waiting returns the context error without holding the lock, so a
// disconnected admin request does not run a deletion after the client is gone.
// (The wait itself cannot be interrupted, because sync.RWMutex cannot be
// selected on; the lock is released immediately once an in-flight request
// finishes.)
func (g *Gate) LockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return err
	}
	return nil
}

// Unlock releases the exclusive lock.
func (g *Gate) Unlock() { g.mu.Unlock() }

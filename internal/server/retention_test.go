package server

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/watsons/rms/internal/config"
)

type retentionTestHandler struct {
	started chan struct{}
	stopped chan struct{}
	once    sync.Once
}

type stuckRetentionHandler struct {
	released chan struct{}
}

func (h *stuckRetentionHandler) ServeHTTP(http.ResponseWriter, *http.Request) {}

func (h *stuckRetentionHandler) StartRetention(context.Context) {
	<-h.released
}

func (h *retentionTestHandler) ServeHTTP(http.ResponseWriter, *http.Request) {}

func (h *retentionTestHandler) StartRetention(ctx context.Context) {
	h.once.Do(func() { close(h.started) })
	<-ctx.Done()
	close(h.stopped)
}

func TestServeStartsAndStopsRetentionScheduler(t *testing.T) {
	cfg := listenerTestConfig(t, "127.0.0.1:0")
	enabled := true
	cfg.Cleanup = config.Cleanup{
		Enabled:  &enabled,
		Interval: config.Duration(time.Hour),
	}
	handler := &retentionTestHandler{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	srv := newListenerTestServer(t, cfg, handler)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	select {
	case <-handler.started:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("retention scheduler did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
	select {
	case <-handler.stopped:
	default:
		t.Fatal("retention scheduler was not stopped before Serve returned")
	}
}

func TestServeSkipsRetentionWhenDisabled(t *testing.T) {
	cfg := listenerTestConfig(t, "127.0.0.1:0")
	disabled := false
	cfg.Cleanup = config.Cleanup{
		Enabled:  &disabled,
		Interval: config.Duration(time.Hour),
	}
	handler := &retentionTestHandler{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	srv := newListenerTestServer(t, cfg, handler)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	select {
	case <-handler.started:
		cancel()
		t.Fatal("retention scheduler started while cleanup was disabled")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
}

func TestServeShutdownDoesNotHangOnStuckScheduler(t *testing.T) {
	cfg := listenerTestConfig(t, "127.0.0.1:0")
	enabled := true
	cfg.Cleanup = config.Cleanup{
		Enabled:  &enabled,
		Interval: config.Duration(time.Hour),
	}
	cfg.Server.GracefulShutdown = config.Duration(50 * time.Millisecond)
	handler := &stuckRetentionHandler{released: make(chan struct{})}
	srv := newListenerTestServer(t, cfg, handler)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		close(handler.released)
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(handler.released)
		t.Fatal("Serve hung waiting for a stuck scheduler")
	}
}

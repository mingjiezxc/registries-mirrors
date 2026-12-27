package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/watsons/rms/internal/auth"
	"github.com/watsons/rms/internal/config"
	"github.com/watsons/rms/internal/gate"
	"github.com/watsons/rms/internal/namespace"
)

func TestDispatcherWaitsForExclusiveGate(t *testing.T) {
	cfg := &config.Config{
		Server:  config.Server{Listen: "0.0.0.0:5000"},
		Storage: config.Storage{Root: t.TempDir()},
		Auth:    config.Auth{Type: "none"},
		Namespaces: config.Namespaces{
			Proxy: map[string]config.ProxyNamespace{
				"docker.io": {Upstreams: []string{"https://registry-1.docker.io"}},
			},
		},
	}
	table := namespace.NewTable(cfg, nil)
	a, err := auth.New(auth.Options{})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	g := gate.New()
	d := &dispatcher{
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		table:      table,
		auth:       a,
		gate:       g,
		storageFor: cfg.NamespaceRoot,
		engineFor: func(_, _ string) (http.Handler, bool) {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "served")
			}), true
		},
	}

	if err := g.LockContext(context.Background()); err != nil {
		t.Fatalf("gate lock: %v", err)
	}
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/v2/docker.io/library/alpine/manifests/latest", nil))
		done <- rec.Code
	}()

	select {
	case code := <-done:
		g.Unlock()
		t.Fatalf("content request completed while exclusive gate was held: %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	g.Unlock()

	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("content request after gate release = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("content request did not resume after gate release")
	}
}

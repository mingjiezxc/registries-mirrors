package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/watsons/rms/internal/auth"
	"github.com/watsons/rms/internal/config"
	"github.com/watsons/rms/internal/namespace"
	"github.com/watsons/rms/internal/registry"
)

func newListenerTestServer(t *testing.T, cfg *config.Config, adminHandler http.Handler) *Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	table := namespace.NewTable(cfg, nil)
	a, err := auth.New(auth.Options{})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	mgr := registry.New(cfg, table, log, nil, "test-secret", nil, nil)
	return New(cfg, log, table, a, mgr, nil, Observability{}, adminHandler, nil, nil)
}

func listenerTestConfig(t *testing.T, adminListen string) *config.Config {
	t.Helper()
	return &config.Config{
		Server:  config.Server{Listen: "127.0.0.1:0"},
		Storage: config.Storage{Root: t.TempDir()},
		Admin:   config.Admin{Listen: adminListen},
	}
}

func boundLabels(srv *Server) map[string]string {
	out := map[string]string{}
	for _, b := range srv.bound {
		out[b.label] = b.ln.Addr().String()
	}
	return out
}

func TestAdminListenerIsSeparateAndServes(t *testing.T) {
	cfg := listenerTestConfig(t, "127.0.0.1:0")
	adminHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "admin ok")
	})
	srv := newListenerTestServer(t, cfg, adminHandler)

	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	labels := boundLabels(srv)
	adminAddr, ok := labels[adminLabel]
	if !ok {
		t.Fatalf("admin listener was not bound; labels = %v", labels)
	}
	registryAddr := ""
	for label, addr := range labels {
		if label != adminLabel {
			registryAddr = addr
		}
	}
	if registryAddr == "" || registryAddr == adminAddr {
		t.Fatalf("registry and admin addresses = %q / %q", registryAddr, adminAddr)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return after cancel")
		}
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + adminAddr + "/")
	if err != nil {
		t.Fatalf("GET admin: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "admin ok" {
		t.Errorf("admin response = %d %q, want 200 admin ok", resp.StatusCode, body)
	}

	resp, err = client.Get("http://" + registryAddr + "/healthz")
	if err != nil {
		t.Fatalf("GET registry healthz: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("registry healthz = %d, want 200", resp.StatusCode)
	}

	// The management handler must not be reachable on the registry listener.
	resp, err = client.Get("http://" + registryAddr + "/")
	if err != nil {
		t.Fatalf("GET registry root: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(body), "admin ok") {
		t.Error("admin handler is served on the registry listener")
	}
}

func TestAdminBindFailureDoesNotBlockRegistry(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	defer func() { _ = occupied.Close() }()

	cfg := listenerTestConfig(t, occupied.Addr().String())
	srv := newListenerTestServer(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen must not fail when the admin port is occupied: %v", err)
	}
	defer func() {
		for _, b := range srv.bound {
			_ = b.ln.Close()
		}
	}()

	labels := boundLabels(srv)
	if _, ok := labels[adminLabel]; ok {
		t.Fatalf("admin listener unexpectedly bound: %v", labels)
	}
	if len(labels) != 1 {
		t.Fatalf("bound listeners = %v, want only the registry listener", labels)
	}
}

func TestAdminDisabledIsNotBound(t *testing.T) {
	disabled := false
	cfg := listenerTestConfig(t, "127.0.0.1:0")
	cfg.Admin.Enabled = &disabled
	srv := newListenerTestServer(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() {
		for _, b := range srv.bound {
			_ = b.ln.Close()
		}
	}()
	if _, ok := boundLabels(srv)[adminLabel]; ok {
		t.Fatal("disabled admin listener was bound")
	}
}

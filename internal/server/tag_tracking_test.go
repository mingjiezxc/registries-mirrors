package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/watsons/rms/internal/auth"
	"github.com/watsons/rms/internal/config"
	"github.com/watsons/rms/internal/gate"
	"github.com/watsons/rms/internal/namespace"
	"github.com/watsons/rms/internal/storage"
	"github.com/watsons/rms/internal/tagmeta"
)

func newTagTrackingDispatcher(t *testing.T) (*dispatcher, *tagmeta.Store, string) {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		Storage: config.Storage{Root: root},
		Auth:    config.Auth{Type: "none"},
		Namespaces: config.Namespaces{
			Local: []string{"me"},
			Proxy: map[string]config.ProxyNamespace{
				"docker.io": {Upstreams: []string{"https://registry.invalid"}},
			},
		},
	}
	table := namespace.NewTable(cfg, nil)
	a, err := auth.New(auth.Options{Realm: "rms", AnonymousPullProxy: true})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	store := tagmeta.New(root)
	d := &dispatcher{
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		table:      table,
		auth:       a,
		storageFor: cfg.NamespaceRoot,
		tagMeta:    store,
		gate:       gate.New(),
	}
	return d, store, root
}

func writeTrackingTagLink(t *testing.T, root, ns, repo, tag string) string {
	t.Helper()
	dgst := digest.FromString("manifest-" + tag)
	path := storage.TagLinkPath(filepath.Join(root, ns), repo, tag)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir link: %v", err)
	}
	if err := os.WriteFile(path, []byte(dgst.String()), 0o644); err != nil {
		t.Fatalf("write link: %v", err)
	}
	return dgst.String()
}

func TestDispatcherRecordsTagPushAndPull(t *testing.T) {
	d, store, root := newTagTrackingDispatcher(t)

	d.engineFor = func(ns, _ string) (http.Handler, bool) {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case ns == "me" && r.Method == http.MethodPut && r.URL.Path == "/v2/me/app/manifests/v1":
				writeTrackingTagLink(t, root, "me", "me/app", "v1")
				w.WriteHeader(http.StatusCreated)
			case ns == "me" && r.Method == http.MethodGet && r.URL.Path == "/v2/me/app/manifests/v1":
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "{}")
			case ns == "me" && r.Method == http.MethodDelete && r.URL.Path == "/v2/me/app/manifests/v1":
				_ = os.Remove(storage.TagLinkPath(filepath.Join(root, "me"), "me/app", "v1"))
				w.WriteHeader(http.StatusAccepted)
			case ns == "docker.io" && r.Method == http.MethodGet && r.URL.Path == "/v2/library/alpine/manifests/latest":
				writeTrackingTagLink(t, root, "docker.io", "library/alpine", "latest")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "{}")
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}), true
	}

	before := time.Now().UTC().Add(-time.Second)
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v2/me/app/manifests/v1", nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("local push = %d: %s", rec.Code, rec.Body.String())
	}
	afterPush := time.Now().UTC().Add(time.Second)

	info, err := store.Lookup("me", "me/app", "v1")
	if err != nil {
		t.Fatalf("Lookup pushed tag: %v", err)
	}
	if info.PushedAt.Before(before) || info.PushedAt.After(afterPush) {
		t.Errorf("pushed_at = %s, want within [%s, %s]", info.PushedAt, before, afterPush)
	}
	if !info.LastPulledAt.IsZero() {
		t.Errorf("last_pulled_at after push = %s, want zero", info.LastPulledAt)
	}
	if info.Digest != digest.FromString("manifest-v1").String() {
		t.Errorf("digest = %q, want link digest", info.Digest)
	}
	pushedAt := info.PushedAt

	rec = httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/me/app/manifests/v1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("local pull = %d: %s", rec.Code, rec.Body.String())
	}
	info, err = store.Lookup("me", "me/app", "v1")
	if err != nil {
		t.Fatalf("Lookup pulled tag: %v", err)
	}
	if !info.PushedAt.Equal(pushedAt) {
		t.Errorf("push time changed by a same-digest pull: %+v", info)
	}
	if info.LastPulledAt.IsZero() {
		t.Errorf("last_pulled_at was not recorded: %+v", info)
	}

	// A direct registry DELETE of a tag removes its sidecar too.
	rec = httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v2/me/app/manifests/v1", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("local delete = %d: %s", rec.Code, rec.Body.String())
	}
	info, err = store.Lookup("me", "me/app", "v1")
	if err != nil {
		t.Fatalf("Lookup deleted tag: %v", err)
	}
	if !info.PushedAt.IsZero() {
		t.Errorf("delete left tag metadata behind: %+v", info)
	}

	// A proxy tag fetched from upstream is recorded when the engine serves it.
	rec = httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/docker.io/library/alpine/manifests/latest", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy pull = %d: %s", rec.Code, rec.Body.String())
	}
	info, err = store.Lookup("docker.io", "library/alpine", "latest")
	if err != nil {
		t.Fatalf("Lookup proxy tag: %v", err)
	}
	if info.PushedAt.IsZero() || info.LastPulledAt.IsZero() {
		t.Errorf("proxy pull did not record both timestamps: %+v", info)
	}
}

func TestDispatcherIgnoresNonTagAndFailedRequests(t *testing.T) {
	d, store, root := newTagTrackingDispatcher(t)

	d.engineFor = func(ns, _ string) (http.Handler, bool) {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/manifests/missing"):
				w.WriteHeader(http.StatusNotFound)
			case strings.Contains(r.URL.Path, "/manifests/sha256:"):
				w.WriteHeader(http.StatusOK)
			case strings.HasSuffix(r.URL.Path, "/manifests/headtag"):
				w.WriteHeader(http.StatusOK)
			case strings.HasSuffix(r.URL.Path, "/manifests/notmodified"):
				w.WriteHeader(http.StatusNotModified)
			case strings.HasSuffix(r.URL.Path, "/tags/list"):
				w.WriteHeader(http.StatusOK)
			case strings.HasSuffix(r.URL.Path, "/blobs/sha256:"):
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}), true
	}
	writeTrackingTagLink(t, root, "docker.io", "library/alpine", "notmodified")
	writeTrackingTagLink(t, root, "docker.io", "library/alpine", "headtag")

	// Failed pulls are not recorded.
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/docker.io/library/alpine/manifests/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing tag = %d, want 404", rec.Code)
	}
	if info, _ := store.Lookup("docker.io", "library/alpine", "missing"); !info.LastPulledAt.IsZero() {
		t.Errorf("failed pull recorded: %+v", info)
	}

	// A pull by digest is not a tag pull.
	rec = httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/v2/docker.io/library/alpine/manifests/sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("digest pull = %d, want 200", rec.Code)
	}

	// A tags list is not a tag pull.
	rec = httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/docker.io/library/alpine/tags/list", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("tags list = %d, want 200", rec.Code)
	}

	// A 304 still means the client consulted the tag.
	rec = httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/docker.io/library/alpine/manifests/notmodified", nil))
	if rec.Code != http.StatusNotModified {
		t.Fatalf("not modified = %d, want 304", rec.Code)
	}
	if info, _ := store.Lookup("docker.io", "library/alpine", "notmodified"); info.LastPulledAt.IsZero() {
		t.Errorf("304 pull was not recorded: %+v", info)
	}

	// A HEAD request (the first half of a docker pull) is also a tag pull.
	rec = httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/v2/docker.io/library/alpine/manifests/headtag", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD tag = %d, want 200", rec.Code)
	}
	if info, _ := store.Lookup("docker.io", "library/alpine", "headtag"); info.LastPulledAt.IsZero() {
		t.Errorf("HEAD pull was not recorded: %+v", info)
	}
}

func TestDispatcherRecordsTagPullOnTheServingNamespace(t *testing.T) {
	d, _, engines, ups := newSelectionDispatcher(t, "none")
	store := tagmeta.New(t.TempDir())
	d.tagMeta = store
	ups["a.registry"].holds.Store(true)

	// A's cached probe is stale: its engine answers 404, and B is the namespace
	// that actually serves the request.
	engines["a.registry"].status = http.StatusNotFound
	engines["b.registry"].status = http.StatusOK
	engines["b.registry"].body = "from b"
	ups["a.registry"].holds.Store(false)
	ups["b.registry"].holds.Store(true)

	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/library/alpine/manifests/latest", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "from b" {
		t.Fatalf("retry response = %d %q, want 200 from b", rec.Code, rec.Body.String())
	}

	if info, _ := store.Lookup("a.registry", "library/alpine", "latest"); !info.LastPulledAt.IsZero() {
		t.Errorf("failed first attempt was recorded: %+v", info)
	}
	info, err := store.Lookup("b.registry", "library/alpine", "latest")
	if err != nil {
		t.Fatalf("Lookup retry namespace: %v", err)
	}
	if info.LastPulledAt.IsZero() {
		t.Errorf("successful retry was not recorded on b.registry: %+v", info)
	}
}

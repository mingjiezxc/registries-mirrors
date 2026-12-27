package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/watsons/rms/internal/config"
	"github.com/watsons/rms/internal/gate"
	"github.com/watsons/rms/internal/namespace"
	"github.com/watsons/rms/internal/storage"
)

func newTestService(t *testing.T, adminBlock string) (*Service, *config.Config) {
	t.Helper()
	root := t.TempDir()
	body := fmt.Sprintf(`
server:
  listen: "127.0.0.1:5000"
auth:
  type: none
storage:
  root: %q
namespaces:
  local: [me]
  proxy:
    docker.io:
      upstreams: ["https://registry-1.docker.io"]
%s`, root, adminBlock)
	cfg, err := config.Parse([]byte(body))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	table := namespace.NewTable(cfg, nil)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(cfg, table, log, gate.New(), nil), cfg
}

func withCredentials() string {
	return `
admin:
  listen: "127.0.0.1:9101"
  username: "admin"
  password: "secret"
`
}

func doRequest(svc *Service, method, path, body, contentType string, authenticate bool) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if _, port, err := net.SplitHostPort(svc.cfg.Admin.Listen); err == nil {
		req.Host = net.JoinHostPort("127.0.0.1", port)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if authenticate {
		req.SetBasicAuth("admin", "secret")
	}
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeBlob(t *testing.T, nsRoot string, data []byte) digest.Digest {
	t.Helper()
	dgst := digest.FromBytes(data)
	path := filepath.Join(storage.V2Root(nsRoot), "blobs", dgst.Algorithm().String(),
		dgst.Encoded()[:2], dgst.Encoded(), "data")
	writeFile(t, path, data)
	return dgst
}

func writeLink(t *testing.T, nsRoot, repo, kind, algo, encoded string, dgst digest.Digest) {
	t.Helper()
	base := filepath.Join(storage.V2Root(nsRoot), "repositories", filepath.FromSlash(repo))
	var path string
	switch kind {
	case "revision":
		path = filepath.Join(base, "_manifests", "revisions", algo, encoded, "link")
	case "tag":
		path = filepath.Join(base, "_manifests", "tags", encoded, "current", "link")
	case "layer":
		path = filepath.Join(base, "_layers", algo, encoded, "link")
	default:
		t.Fatalf("unknown link kind %q", kind)
	}
	writeFile(t, path, []byte(dgst.String()))
}

type descriptor struct {
	MediaType string        `json:"mediaType"`
	Size      int           `json:"size"`
	Digest    digest.Digest `json:"digest"`
}

// seedImage writes a valid distribution layout image (config blob, layer
// blobs, manifest revision, optional tags and layer links). It returns the
// manifest digest.
func seedImage(t *testing.T, nsRoot, repo string, layers []string, tags ...string) digest.Digest {
	t.Helper()

	layerDesc := make([]descriptor, 0, len(layers))
	for _, content := range layers {
		data := []byte(content)
		dgst := writeBlob(t, nsRoot, data)
		writeLink(t, nsRoot, repo, "layer", dgst.Algorithm().String(), dgst.Encoded(), dgst)
		layerDesc = append(layerDesc, descriptor{
			MediaType: "application/vnd.docker.image.rootfs.diff.tar.gzip",
			Size:      len(data),
			Digest:    dgst,
		})
	}

	configData := []byte(fmt.Sprintf(`{"architecture":"amd64","os":"linux","tags":%q}`, strings.Join(tags, ",")))
	configDigest := writeBlob(t, nsRoot, configData)
	writeLink(t, nsRoot, repo, "layer", configDigest.Algorithm().String(), configDigest.Encoded(), configDigest)

	doc := struct {
		SchemaVersion int          `json:"schemaVersion"`
		MediaType     string       `json:"mediaType"`
		Config        descriptor   `json:"config"`
		Layers        []descriptor `json:"layers"`
	}{
		SchemaVersion: 2,
		MediaType:     "application/vnd.docker.distribution.manifest.v2+json",
		Config: descriptor{
			MediaType: "application/vnd.docker.container.image.v1+json",
			Size:      len(configData),
			Digest:    configDigest,
		},
		Layers: layerDesc,
	}
	manifest, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	manifestDigest := writeBlob(t, nsRoot, manifest)
	writeLink(t, nsRoot, repo, "revision", manifestDigest.Algorithm().String(), manifestDigest.Encoded(), manifestDigest)
	for _, tag := range tags {
		writeLink(t, nsRoot, repo, "tag", "", tag, manifestDigest)
	}
	return manifestDigest
}

func hasTag(root, repo, tag string) bool {
	return storage.HasTag(root, repo, tag)
}

func TestAdminAuthAndAssets(t *testing.T) {
	svc, _ := newTestService(t, withCredentials())

	rec := doRequest(svc, http.MethodGet, "/", "", "", false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET / = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "Basic") {
		t.Errorf("WWW-Authenticate = %q, want Basic challenge", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetBasicAuth("admin", "wrong")
	bad := httptest.NewRecorder()
	svc.ServeHTTP(bad, req)
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-password GET / = %d, want 401", bad.Code)
	}

	rec = doRequest(svc, http.MethodGet, "/", "", "", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated GET / = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "rms 管理面板") {
		t.Errorf("index body does not look like the admin page: %q", body[:min(len(body), 80)])
	}
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") {
		t.Errorf("Content-Security-Policy = %q", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}

	for _, path := range []string{"/assets/app.js", "/assets/style.css"} {
		rec = doRequest(svc, http.MethodGet, path, "", "", true)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
	if rec := doRequest(svc, http.MethodGet, "/favicon.ico", "", "", true); rec.Code != http.StatusNoContent {
		t.Errorf("GET /favicon.ico = %d, want 204", rec.Code)
	}
	if rec := doRequest(svc, http.MethodPost, "/", "", "", true); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST / = %d, want 405", rec.Code)
	}

	// Without configured credentials the loopback default allows access.
	openSvc, _ := newTestService(t, "")
	if rec := doRequest(openSvc, http.MethodGet, "/", "", "", false); rec.Code != http.StatusOK {
		t.Fatalf("credential-less GET / = %d, want 200", rec.Code)
	}
}

func TestOverviewRepositoriesAndTags(t *testing.T) {
	svc, cfg := newTestService(t, "")
	proxyRoot := cfg.NamespaceRoot("docker.io")
	localRoot := cfg.NamespaceRoot("me")

	seedImage(t, proxyRoot, "library/alpine", []string{"alpine-layer"}, "v1", "latest")
	seedImage(t, localRoot, "me/app", []string{"app-layer"}, "v1")

	rec := doRequest(svc, http.MethodGet, "/api/overview", "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/overview = %d: %s", rec.Code, rec.Body.String())
	}
	var overview OverviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(overview.Namespaces) != 2 {
		t.Fatalf("overview namespaces = %+v, want 2", overview.Namespaces)
	}
	if overview.Namespaces[0].Name != "docker.io" || overview.Namespaces[0].Mode != "proxy" {
		t.Errorf("first namespace = %+v, want docker.io/proxy", overview.Namespaces[0])
	}
	if overview.Namespaces[1].Name != "me" || overview.Namespaces[1].Mode != "local" {
		t.Errorf("second namespace = %+v, want me/local", overview.Namespaces[1])
	}
	var sum int64
	for _, ns := range overview.Namespaces {
		if ns.Repositories != 1 {
			t.Errorf("%s repositories = %d, want 1", ns.Name, ns.Repositories)
		}
		if ns.Bytes <= 0 {
			t.Errorf("%s bytes = %d, want > 0", ns.Name, ns.Bytes)
		}
		sum += ns.Bytes
	}
	if overview.TotalBytes != sum {
		t.Errorf("total_bytes = %d, want %d", overview.TotalBytes, sum)
	}

	rec = doRequest(svc, http.MethodGet, "/api/repositories?namespace=docker.io", "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET repositories = %d: %s", rec.Code, rec.Body.String())
	}
	var repos repositoriesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &repos); err != nil {
		t.Fatalf("decode repositories: %v", err)
	}
	if len(repos.Repositories) != 1 || repos.Repositories[0] != "library/alpine" {
		t.Errorf("repositories = %v, want [library/alpine]", repos.Repositories)
	}

	rec = doRequest(svc, http.MethodGet, "/api/tags?namespace=docker.io&repo=library%2Falpine", "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET tags = %d: %s", rec.Code, rec.Body.String())
	}
	var tags tagsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &tags); err != nil {
		t.Fatalf("decode tags: %v", err)
	}
	if got := strings.Join(tags.Tags, ","); got != "latest,v1" {
		t.Errorf("tags = %q, want latest,v1", got)
	}

	rec = doRequest(svc, http.MethodGet, "/api/tags?namespace=me&repo=me%2Fapp", "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET local tags = %d: %s", rec.Code, rec.Body.String())
	}
	var localTags tagsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &localTags); err != nil {
		t.Fatalf("decode local tags: %v", err)
	}
	if got := strings.Join(localTags.Tags, ","); got != "v1" {
		t.Errorf("local tags = %q, want v1", got)
	}

	// Unknown and malformed inputs.
	if rec := doRequest(svc, http.MethodGet, "/api/repositories?namespace=ghcr.io", "", "", false); rec.Code != http.StatusNotFound {
		t.Errorf("unknown namespace = %d, want 404", rec.Code)
	}
	if rec := doRequest(svc, http.MethodGet, "/api/repositories", "", "", false); rec.Code != http.StatusBadRequest {
		t.Errorf("missing namespace = %d, want 400", rec.Code)
	}
	if rec := doRequest(svc, http.MethodGet, "/api/tags?namespace=docker.io&repo=../escape", "", "", false); rec.Code != http.StatusBadRequest {
		t.Errorf("traversal repo = %d, want 400", rec.Code)
	}
	if rec := doRequest(svc, http.MethodGet, "/api/tags?namespace=docker.io&repo=library%2Fnope", "", "", false); rec.Code != http.StatusNotFound {
		t.Errorf("unknown repo = %d, want 404", rec.Code)
	}
}

func TestDeleteTagAndGC(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	seedImage(t, nsRoot, "library/alpine", []string{"shared", "only-v1"}, "v1")
	seedImage(t, nsRoot, "library/alpine", []string{"shared", "only-v2"}, "v2")

	shared := digest.FromBytes([]byte("shared"))
	onlyV1 := digest.FromBytes([]byte("only-v1"))
	onlyV2 := digest.FromBytes([]byte("only-v2"))

	for _, dgst := range []digest.Digest{shared, onlyV1, onlyV2} {
		if !storage.HasBlob(nsRoot, dgst) {
			t.Fatalf("fixture blob %s missing", dgst)
		}
	}

	body := `{"scope":"tag","namespace":"docker.io","repository":"library/alpine","tag":"v1","confirm":true}`
	rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete tag = %d: %s", rec.Code, rec.Body.String())
	}
	var resp DeleteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode delete response: %v", err)
	}
	if resp.Scope != "tag" || resp.Tag != "v1" {
		t.Errorf("delete response = %+v", resp)
	}
	if resp.GC == nil || resp.GC.Error != "" {
		t.Errorf("gc = %+v, want success", resp.GC)
	}
	if resp.FreedBytes <= 0 {
		t.Errorf("freed_bytes = %d, want > 0", resp.FreedBytes)
	}

	if hasTag(nsRoot, "library/alpine", "v1") {
		t.Error("tag v1 still present after delete")
	}
	if !hasTag(nsRoot, "library/alpine", "v2") {
		t.Error("tag v2 disappeared after deleting v1")
	}
	if storage.HasBlob(nsRoot, onlyV1) {
		t.Error("blob only referenced by v1 was not collected")
	}
	if !storage.HasBlob(nsRoot, shared) {
		t.Error("blob shared with v2 was collected")
	}
	if !storage.HasBlob(nsRoot, onlyV2) {
		t.Error("blob of v2 was collected")
	}

	rec = doRequest(svc, http.MethodGet, "/api/tags?namespace=docker.io&repo=library%2Falpine", "", "", false)
	var tags tagsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &tags); err != nil {
		t.Fatalf("decode tags: %v", err)
	}
	if got := strings.Join(tags.Tags, ","); got != "v2" {
		t.Errorf("remaining tags = %q, want v2", got)
	}

	body = `{"scope":"tag","namespace":"docker.io","repository":"library/alpine","tag":"v2","confirm":true}`
	if rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false); rec.Code != http.StatusOK {
		t.Fatalf("delete tag v2 = %d: %s", rec.Code, rec.Body.String())
	}
	if storage.HasBlob(nsRoot, shared) || storage.HasBlob(nsRoot, onlyV2) {
		t.Error("blobs of the last tag were not collected")
	}
}

func TestDeleteRepository(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	seedImage(t, nsRoot, "library/alpine", []string{"alpine-only"}, "latest")
	seedImage(t, nsRoot, "library/nginx", []string{"nginx-only"}, "latest")

	body := `{"scope":"repository","namespace":"docker.io","repository":"library/alpine","confirm":true}`
	rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete repository = %d: %s", rec.Code, rec.Body.String())
	}

	repos, err := storage.Repositories(nsRoot)
	if err != nil {
		t.Fatalf("list repositories: %v", err)
	}
	if got := strings.Join(repos, ","); got != "library/nginx" {
		t.Errorf("remaining repositories = %q, want library/nginx", got)
	}
	if storage.HasBlob(nsRoot, digest.FromBytes([]byte("alpine-only"))) {
		t.Error("alpine-only blob was not collected")
	}
	if !storage.HasBlob(nsRoot, digest.FromBytes([]byte("nginx-only"))) {
		t.Error("nginx blob was collected")
	}
	if hasTag(nsRoot, "library/alpine", "latest") {
		t.Error("alpine tag still present after repository delete")
	}
}

func TestClearNamespaceRequiresNameConfirmation(t *testing.T) {
	svc, cfg := newTestService(t, "")
	localRoot := cfg.NamespaceRoot("me")
	seedImage(t, localRoot, "me/app", []string{"app-layer"}, "v1")

	body := `{"scope":"namespace","namespace":"me","confirm":true}`
	if rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing confirm_namespace = %d, want 400", rec.Code)
	}
	if !hasTag(localRoot, "me/app", "v1") {
		t.Fatal("namespace content was deleted without matching confirmation name")
	}

	body = `{"scope":"namespace","namespace":"me","confirm":true,"confirm_namespace":"me"}`
	rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear namespace = %d: %s", rec.Code, rec.Body.String())
	}
	var resp DeleteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.FreedBytes <= 0 {
		t.Errorf("freed_bytes = %d, want > 0", resp.FreedBytes)
	}
	repos, err := storage.Repositories(localRoot)
	if err != nil {
		t.Fatalf("list repositories: %v", err)
	}
	if len(repos) != 0 {
		t.Errorf("repositories after clear = %v, want none", repos)
	}
	if storage.HasBlob(localRoot, digest.FromBytes([]byte("app-layer"))) {
		t.Error("blob remains after clearing namespace")
	}
}

func TestGCDryRunAndSweep(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	seedImage(t, nsRoot, "library/untagged", []string{"orphan-layer"})
	orphan := digest.FromBytes([]byte("orphan-layer"))
	if !storage.HasBlob(nsRoot, orphan) {
		t.Fatal("fixture orphan blob missing")
	}

	body := `{"namespace":"docker.io","dry_run":true}`
	rec := doRequest(svc, http.MethodPost, "/api/gc", body, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("dry-run gc = %d: %s", rec.Code, rec.Body.String())
	}
	var dry gcResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &dry); err != nil {
		t.Fatalf("decode dry-run: %v", err)
	}
	if len(dry.Results) != 1 || !dry.Results[0].DryRun {
		t.Fatalf("dry-run response = %+v", dry)
	}
	if dry.Results[0].Error != "" {
		t.Fatalf("dry-run error = %s", dry.Results[0].Error)
	}
	if dry.Results[0].BeforeBytes != dry.Results[0].AfterBytes || dry.Results[0].FreedBytes != 0 {
		t.Errorf("dry-run reported deletion: %+v", dry.Results[0])
	}
	if !storage.HasBlob(nsRoot, orphan) {
		t.Fatal("dry-run removed a blob")
	}

	body = `{"namespace":"docker.io","dry_run":false}`
	rec = doRequest(svc, http.MethodPost, "/api/gc", body, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("gc = %d: %s", rec.Code, rec.Body.String())
	}
	var swept gcResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &swept); err != nil {
		t.Fatalf("decode gc: %v", err)
	}
	if len(swept.Results) != 1 || swept.Results[0].Error != "" {
		t.Fatalf("gc response = %+v", swept)
	}
	if swept.Results[0].FreedBytes <= 0 {
		t.Errorf("freed_bytes = %d, want > 0", swept.Results[0].FreedBytes)
	}
	if storage.HasBlob(nsRoot, orphan) {
		t.Error("orphan blob survived GC")
	}

	// A second sweep is idempotent.
	rec = doRequest(svc, http.MethodPost, "/api/gc", body, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("second gc = %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &swept); err != nil {
		t.Fatalf("decode second gc: %v", err)
	}
	if swept.Results[0].FreedBytes != 0 || swept.Results[0].Error != "" {
		t.Errorf("second gc = %+v, want 0 freed and no error", swept.Results[0])
	}
}

func TestValidationAndMethods(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	seedImage(t, nsRoot, "library/alpine", []string{"layer"}, "latest")

	cases := []struct {
		name        string
		method      string
		path        string
		body        string
		contentType string
		want        int
	}{
		{"confirm false", http.MethodPost, "/api/delete", `{"scope":"tag","namespace":"docker.io","repository":"library/alpine","tag":"latest","confirm":false}`, "application/json", http.StatusBadRequest},
		{"invalid scope", http.MethodPost, "/api/delete", `{"scope":"everything","namespace":"docker.io","confirm":true}`, "application/json", http.StatusBadRequest},
		{"wrong content type", http.MethodPost, "/api/delete", `{"scope":"repository","namespace":"docker.io","repository":"library/alpine","confirm":true}`, "text/plain", http.StatusUnsupportedMediaType},
		{"invalid tag", http.MethodPost, "/api/delete", `{"scope":"tag","namespace":"docker.io","repository":"library/alpine","tag":"bad/tag","confirm":true}`, "application/json", http.StatusBadRequest},
		{"unknown namespace", http.MethodPost, "/api/delete", `{"scope":"repository","namespace":"ghcr.io","repository":"x/y","confirm":true}`, "application/json", http.StatusNotFound},
		{"unknown tag", http.MethodPost, "/api/delete", `{"scope":"tag","namespace":"docker.io","repository":"library/alpine","tag":"nope","confirm":true}`, "application/json", http.StatusNotFound},
		{"GET delete", http.MethodGet, "/api/delete", "", "", http.StatusMethodNotAllowed},
		{"DELETE overview", http.MethodDelete, "/api/overview", "", "", http.StatusMethodNotAllowed},
		{"unknown path", http.MethodGet, "/api/nope", "", "", http.StatusNotFound},
		{"gc unknown namespace", http.MethodPost, "/api/gc", `{"namespace":"ghcr.io"}`, "application/json", http.StatusNotFound},
		{"gc wrong content type", http.MethodPost, "/api/gc", `{"namespace":"docker.io"}`, "text/plain", http.StatusUnsupportedMediaType},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(svc, tc.method, tc.path, tc.body, tc.contentType, false)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d; body = %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
	if !hasTag(nsRoot, "library/alpine", "latest") {
		t.Error("a rejected request modified storage")
	}
}

func TestConcurrentMutationReturnsConflict(t *testing.T) {
	svc, cfg := newTestService(t, "")
	seedImage(t, cfg.NamespaceRoot("docker.io"), "library/alpine", []string{"layer"}, "latest")

	svc.mu.Lock()
	defer svc.mu.Unlock()

	body := `{"scope":"tag","namespace":"docker.io","repository":"library/alpine","tag":"latest","confirm":true}`
	if rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false); rec.Code != http.StatusConflict {
		t.Errorf("concurrent delete = %d, want 409", rec.Code)
	}
	if rec := doRequest(svc, http.MethodPost, "/api/gc", `{}`, "application/json", false); rec.Code != http.StatusConflict {
		t.Errorf("concurrent gc = %d, want 409", rec.Code)
	}
}

func TestMutationWaitsForContentGate(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	seedImage(t, nsRoot, "library/alpine", []string{"layer"}, "latest")

	svc.gate.RLock()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		body := `{"scope":"tag","namespace":"docker.io","repository":"library/alpine","tag":"latest","confirm":true}`
		done <- doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false)
	}()

	select {
	case rec := <-done:
		t.Fatalf("delete completed while content gate was held: %d %s", rec.Code, rec.Body.String())
	case <-time.After(100 * time.Millisecond):
	}
	if !hasTag(nsRoot, "library/alpine", "latest") {
		t.Fatal("tag was deleted while content gate was held")
	}

	svc.gate.RUnlock()
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("delete after gate release = %d: %s", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delete did not complete after content gate was released")
	}
	if hasTag(nsRoot, "library/alpine", "latest") {
		t.Fatal("tag still present after delete completed")
	}
}

func TestNestedRepositoryDeletePreservesChild(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	seedImage(t, nsRoot, "foo/bar", []string{"parent-layer"}, "latest")
	seedImage(t, nsRoot, "foo/bar/sub", []string{"child-layer"}, "latest")

	body := `{"scope":"repository","namespace":"docker.io","repository":"foo/bar","confirm":true}`
	rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete parent repository = %d: %s", rec.Code, rec.Body.String())
	}
	if hasTag(nsRoot, "foo/bar", "latest") {
		t.Fatal("parent repository tag still present")
	}
	if !hasTag(nsRoot, "foo/bar/sub", "latest") {
		t.Fatal("nested child repository was deleted with its parent")
	}
	if !storage.HasBlob(nsRoot, digest.FromBytes([]byte("child-layer"))) {
		t.Fatal("child repository blob was collected")
	}
}

func TestGCOnEmptyNamespaces(t *testing.T) {
	svc, _ := newTestService(t, "")

	rec := doRequest(svc, http.MethodPost, "/api/gc", `{"namespace":"docker.io"}`, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("gc empty namespace = %d: %s", rec.Code, rec.Body.String())
	}
	var one gcResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(one.Results) != 1 || one.Results[0].Error != "" || one.Results[0].FreedBytes != 0 {
		t.Fatalf("empty namespace gc = %+v, want success with nothing freed", one.Results)
	}

	rec = doRequest(svc, http.MethodPost, "/api/gc", `{"dry_run":true}`, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("gc all empty namespaces = %d: %s", rec.Code, rec.Body.String())
	}
	var all gcResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(all.Results) != 2 {
		t.Fatalf("gc all results = %d, want 2", len(all.Results))
	}
	for _, result := range all.Results {
		if result.Error != "" {
			t.Errorf("%s gc error = %q, want none", result.Namespace, result.Error)
		}
	}
}

func TestHostAndOriginValidation(t *testing.T) {
	openSvc, _ := newTestService(t, "")
	host := "127.0.0.1:9101"
	origin := "http://" + host

	badHost := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	badHost.Host = "evil.example:9101"
	rec := httptest.NewRecorder()
	openSvc.ServeHTTP(rec, badHost)
	if rec.Code != http.StatusForbidden {
		t.Errorf("rebound Host = %d, want 403", rec.Code)
	}

	wrongPort := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	wrongPort.Host = "127.0.0.1:9999"
	rec = httptest.NewRecorder()
	openSvc.ServeHTTP(rec, wrongPort)
	if rec.Code != http.StatusForbidden {
		t.Errorf("wrong-port Host = %d, want 403", rec.Code)
	}

	goodHost := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	goodHost.Host = host
	rec = httptest.NewRecorder()
	openSvc.ServeHTTP(rec, goodHost)
	if rec.Code != http.StatusOK {
		t.Errorf("loopback Host = %d, want 200", rec.Code)
	}

	crossOrigin := httptest.NewRequest(http.MethodPost, "/api/gc", strings.NewReader(`{"dry_run":true}`))
	crossOrigin.Host = host
	crossOrigin.Header.Set("Content-Type", "application/json")
	crossOrigin.Header.Set("Origin", "http://evil.example")
	rec = httptest.NewRecorder()
	openSvc.ServeHTTP(rec, crossOrigin)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin Origin = %d, want 403", rec.Code)
	}

	sameOrigin := httptest.NewRequest(http.MethodPost, "/api/gc", strings.NewReader(`{"dry_run":true}`))
	sameOrigin.Host = host
	sameOrigin.Header.Set("Content-Type", "application/json")
	sameOrigin.Header.Set("Origin", origin)
	rec = httptest.NewRecorder()
	openSvc.ServeHTTP(rec, sameOrigin)
	if rec.Code != http.StatusOK {
		t.Errorf("same-origin Origin = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	authSvc, _ := newTestService(t, withCredentials())
	authCross := httptest.NewRequest(http.MethodPost, "/api/gc", strings.NewReader(`{"dry_run":true}`))
	authCross.Host = host
	authCross.Header.Set("Content-Type", "application/json")
	authCross.Header.Set("Origin", "http://evil.example")
	authCross.SetBasicAuth("admin", "secret")
	rec = httptest.NewRecorder()
	authSvc.ServeHTTP(rec, authCross)
	if rec.Code != http.StatusForbidden {
		t.Errorf("authenticated cross-origin = %d, want 403", rec.Code)
	}
}

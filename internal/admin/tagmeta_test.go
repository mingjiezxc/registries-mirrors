package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/watsons/rms/internal/storage"
)

func dayBefore(now time.Time, days int) time.Time {
	return now.Add(-time.Duration(days) * 24 * time.Hour)
}

func recordTagTimes(t *testing.T, svc *Service, ns, repo, tag string, pushed time.Time, pulled time.Time) {
	t.Helper()
	if err := svc.tags.RecordPush(ns, repo, tag, "", pushed); err != nil {
		t.Fatalf("RecordPush %s: %v", tag, err)
	}
	if !pulled.IsZero() {
		if err := svc.tags.RecordPull(ns, repo, tag, "", pulled); err != nil {
			t.Fatalf("RecordPull %s: %v", tag, err)
		}
	}
}

func TestTagsResponseIncludesTimestamps(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("me")
	seedImage(t, nsRoot, "me/app", []string{"layer"}, "v1", "v2", "legacy")

	now := time.Now().UTC().Truncate(time.Second)
	pushV1 := dayBefore(now, 10)
	pullV1 := dayBefore(now, 2)
	pushV2 := dayBefore(now, 5)
	recordTagTimes(t, svc, "me", "me/app", "v1", pushV1, pullV1)
	recordTagTimes(t, svc, "me", "me/app", "v2", pushV2, time.Time{})

	legacyAt := dayBefore(now, 20)
	link := storage.TagLinkPath(nsRoot, "me/app", "legacy")
	if err := os.Chtimes(link, legacyAt, legacyAt); err != nil {
		t.Fatalf("chtimes legacy tag: %v", err)
	}

	rec := doRequest(svc, http.MethodGet, "/api/tags?namespace=me&repo=me%2Fapp", "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET tags = %d: %s", rec.Code, rec.Body.String())
	}
	var resp tagsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode tags: %v", err)
	}
	if got := strings.Join(resp.Tags, ","); got != "legacy,v1,v2" {
		t.Fatalf("compat tags = %q, want legacy,v1,v2", got)
	}
	if len(resp.TagDetails) != 3 {
		t.Fatalf("tag_details = %+v, want 3 entries", resp.TagDetails)
	}
	byTag := map[string]tagTiming{}
	for _, d := range resp.TagDetails {
		byTag[d.Tag] = d
	}
	if got := byTag["v1"]; got.PushedAt == nil || !got.PushedAt.Equal(pushV1) ||
		got.LastPulledAt == nil || !got.LastPulledAt.Equal(pullV1) {
		t.Errorf("v1 details = %+v, want pushed %s pulled %s", got, pushV1, pullV1)
	}
	if got := byTag["v2"]; got.PushedAt == nil || !got.PushedAt.Equal(pushV2) || got.LastPulledAt != nil {
		t.Errorf("v2 details = %+v, want pushed %s and null pull", got, pushV2)
	}
	if got := byTag["legacy"]; got.PushedAt == nil || !got.PushedAt.Equal(legacyAt) || got.LastPulledAt != nil {
		t.Errorf("legacy fallback = %+v, want mtime %s and null pull", got, legacyAt)
	}
}

func TestCleanupTagsDryRunAndDelete(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	repo := "library/alpine"
	for _, spec := range []struct {
		tag, layer string
	}{
		{"v1", "v1-only"},
		{"v2", "v2-only"},
		{"v3", "v3-only"},
		{"v4", "v4-only"},
		{"v5", "v5-only"},
		{"v6", "v6-only"},
	} {
		seedImage(t, nsRoot, repo, []string{"shared", spec.layer}, spec.tag)
	}

	now := time.Now().UTC().Truncate(time.Second)
	recordTagTimes(t, svc, "docker.io", repo, "v1", dayBefore(now, 40), time.Time{})
	recordTagTimes(t, svc, "docker.io", repo, "v2", dayBefore(now, 50), dayBefore(now, 2))
	recordTagTimes(t, svc, "docker.io", repo, "v3", dayBefore(now, 20), time.Time{})
	recordTagTimes(t, svc, "docker.io", repo, "v4", dayBefore(now, 5), dayBefore(now, 1))
	recordTagTimes(t, svc, "docker.io", repo, "v5", dayBefore(now, 60), time.Time{})
	recordTagTimes(t, svc, "docker.io", repo, "v6", dayBefore(now, 40), dayBefore(now, 35))

	dryBody := `{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":2,"dry_run":true}`
	rec := doRequest(svc, http.MethodPost, "/api/tags/cleanup", dryBody, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("dry-run cleanup = %d: %s", rec.Code, rec.Body.String())
	}
	var dry cleanupResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &dry); err != nil {
		t.Fatalf("decode dry-run: %v", err)
	}
	if !dry.DryRun || dry.Days != 30 || dry.Keep != 2 {
		t.Errorf("dry-run header = %+v", dry)
	}
	gotCandidates := make([]string, 0, len(dry.Candidates))
	for _, c := range dry.Candidates {
		gotCandidates = append(gotCandidates, c.Tag)
	}
	if got := strings.Join(gotCandidates, ","); got != "v1,v5,v6" {
		t.Fatalf("candidates = %q, want v1,v5,v6", got)
	}
	for _, c := range dry.Candidates {
		if c.ReferenceAt == nil {
			t.Errorf("candidate %s has no reference_at", c.Tag)
		}
	}
	for _, tag := range []string{"v1", "v5", "v6"} {
		if !hasTag(nsRoot, repo, tag) {
			t.Fatalf("dry-run removed tag %s", tag)
		}
	}

	actualBody := `{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":2,"dry_run":false,"confirm":true}`
	rec = doRequest(svc, http.MethodPost, "/api/tags/cleanup", actualBody, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("cleanup = %d: %s", rec.Code, rec.Body.String())
	}
	var done cleanupResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &done); err != nil {
		t.Fatalf("decode cleanup: %v", err)
	}
	gotDeleted := make([]string, 0, len(done.Deleted))
	for _, c := range done.Deleted {
		gotDeleted = append(gotDeleted, c.Tag)
	}
	if got := strings.Join(gotDeleted, ","); got != "v1,v5,v6" {
		t.Fatalf("deleted = %q, want v1,v5,v6", got)
	}
	if len(done.Failed) != 0 {
		t.Errorf("failed = %+v, want none", done.Failed)
	}
	if done.GC == nil || done.GC.Error != "" {
		t.Fatalf("gc = %+v, want success", done.GC)
	}
	if done.FreedBytes <= 0 {
		t.Errorf("freed_bytes = %d, want > 0", done.FreedBytes)
	}
	for _, tag := range []string{"v1", "v5", "v6"} {
		if hasTag(nsRoot, repo, tag) {
			t.Errorf("tag %s was not removed", tag)
		}
		info, err := svc.tags.Lookup("docker.io", repo, tag)
		if err != nil {
			t.Fatalf("Lookup removed tag %s: %v", tag, err)
		}
		if !info.PushedAt.IsZero() {
			t.Errorf("metadata of removed tag %s remains: %+v", tag, info)
		}
	}
	for _, tag := range []string{"v2", "v3", "v4"} {
		if !hasTag(nsRoot, repo, tag) {
			t.Errorf("tag %s should have been kept", tag)
		}
	}
	if storage.HasBlob(nsRoot, digest.FromBytes([]byte("v5-only"))) {
		t.Error("blob only referenced by a removed tag was not collected")
	}
	if !storage.HasBlob(nsRoot, digest.FromBytes([]byte("shared"))) {
		t.Error("shared blob was collected")
	}

	// A second run has nothing left to do and does not GC again.
	rec = doRequest(svc, http.MethodPost, "/api/tags/cleanup", actualBody, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("second cleanup = %d: %s", rec.Code, rec.Body.String())
	}
	var again cleanupResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &again); err != nil {
		t.Fatalf("decode second cleanup: %v", err)
	}
	if len(again.Deleted) != 0 || len(again.Failed) != 0 || again.GC != nil || again.FreedBytes != 0 {
		t.Errorf("second cleanup = %+v, want no-op", again)
	}
	if again.Candidates == nil || again.Deleted == nil || again.Failed == nil {
		t.Errorf("empty cleanup response omitted a list field: %+v", again)
	}

	// A dry-run with no candidates still carries an explicit empty array.
	rec = doRequest(svc, http.MethodPost, "/api/tags/cleanup", dryBody, "application/json", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty dry-run cleanup = %d: %s", rec.Code, rec.Body.String())
	}
	var emptyDry cleanupResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyDry); err != nil {
		t.Fatalf("decode empty dry-run: %v", err)
	}
	if emptyDry.Candidates == nil || len(emptyDry.Candidates) != 0 {
		t.Errorf("empty dry-run candidates = %#v, want non-nil empty slice", emptyDry.Candidates)
	}
	if emptyDry.Deleted == nil || emptyDry.Failed == nil {
		t.Errorf("empty dry-run omitted a list field: %+v", emptyDry)
	}
}

func TestSelectCleanupCandidatesRules(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	protectRepo := "library/protect"
	for _, tag := range []string{"old-just", "recent-pull", "newest-a", "newest-b", "corrupt", "no-time"} {
		seedImage(t, nsRoot, protectRepo, []string{"layer"}, tag)
	}

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	recordTagTimes(t, svc, "docker.io", protectRepo, "newest-a", now.Add(-50*24*time.Hour), time.Time{})
	recordTagTimes(t, svc, "docker.io", protectRepo, "newest-b", now.Add(-50*24*time.Hour), time.Time{})
	recordTagTimes(t, svc, "docker.io", protectRepo, "old-just", now.Add(-55*24*time.Hour), time.Time{})
	recordTagTimes(t, svc, "docker.io", protectRepo, "recent-pull", now.Add(-60*24*time.Hour), now.Add(-9*24*time.Hour))
	// Corrupt sidecar with an old link mtime must be skipped rather than guessed.
	corruptMeta := filepath.Join(nsRoot, ".rms", "tagmeta", "library", "protect", "corrupt.json")
	if err := os.MkdirAll(filepath.Dir(corruptMeta), 0o755); err != nil {
		t.Fatalf("mkdir corrupt meta: %v", err)
	}
	if err := os.WriteFile(corruptMeta, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt meta: %v", err)
	}
	old := now.Add(-100 * 24 * time.Hour)
	// A corrupt tag with a very recent link mtime must neither be deleted nor
	// consume one of the keep slots.
	corruptAt := now.Add(time.Hour)
	if err := os.Chtimes(storage.TagLinkPath(nsRoot, protectRepo, "corrupt"), corruptAt, corruptAt); err != nil {
		t.Fatalf("chtimes corrupt tag: %v", err)
	}
	// no-time has neither metadata nor a tag link mtime in the future -> it
	// still falls back to a real mtime, so point its link at a very old date.
	if err := os.Chtimes(storage.TagLinkPath(nsRoot, protectRepo, "no-time"), old, old); err != nil {
		t.Fatalf("chtimes no-time tag: %v", err)
	}

	// keep=2 protects newest-a and newest-b; old-just and no-time remain
	// eligible, while recent-pull is kept by its pull time and corrupt is
	// skipped.
	candidates, err := svc.selectCleanupCandidates(context.Background(), "docker.io", protectRepo, 10, 2, now)
	if err != nil {
		t.Fatalf("selectCleanupCandidates: %v", err)
	}
	got := make([]string, 0, len(candidates))
	for _, c := range candidates {
		got = append(got, c.Tag)
	}
	if strings.Join(got, ",") != "no-time,old-just" {
		t.Fatalf("candidates = %q, want no-time,old-just", got)
	}

	// With keep=1, newest-a is protected by the tie-break (tag name order) and
	// newest-b becomes eligible.
	candidates, err = svc.selectCleanupCandidates(context.Background(), "docker.io", protectRepo, 10, 1, now)
	if err != nil {
		t.Fatalf("selectCleanupCandidates keep=1: %v", err)
	}
	got = got[:0]
	for _, c := range candidates {
		got = append(got, c.Tag)
	}
	if strings.Join(got, ",") != "newest-b,no-time,old-just" {
		t.Fatalf("candidates keep=1 = %q, want newest-b,no-time,old-just", got)
	}

	// keep=0 removes every eligible stale tag, including both newest ones.
	candidates, err = svc.selectCleanupCandidates(context.Background(), "docker.io", protectRepo, 10, 0, now)
	if err != nil {
		t.Fatalf("selectCleanupCandidates keep=0: %v", err)
	}
	got = got[:0]
	for _, c := range candidates {
		got = append(got, c.Tag)
	}
	if strings.Join(got, ",") != "newest-a,newest-b,no-time,old-just" {
		t.Fatalf("candidates keep=0 = %q", got)
	}

	// The cutoff is exclusive: a tag active exactly `days` ago is kept.
	boundaryRepo := "library/boundary"
	for _, tag := range []string{"equal", "older"} {
		seedImage(t, nsRoot, boundaryRepo, []string{"layer"}, tag)
	}
	recordTagTimes(t, svc, "docker.io", boundaryRepo, "equal", now.Add(-10*24*time.Hour), time.Time{})
	recordTagTimes(t, svc, "docker.io", boundaryRepo, "older", now.Add(-10*24*time.Hour-time.Second), time.Time{})
	candidates, err = svc.selectCleanupCandidates(context.Background(), "docker.io", boundaryRepo, 10, 0, now)
	if err != nil {
		t.Fatalf("selectCleanupCandidates boundary: %v", err)
	}
	if len(candidates) != 1 || candidates[0].Tag != "older" {
		t.Errorf("boundary candidates = %+v, want only older", candidates)
	}
}

func TestCleanupValidationConcurrencyAndGate(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	repo := "library/alpine"
	seedImage(t, nsRoot, repo, []string{"layer"}, "v1")
	recordTagTimes(t, svc, "docker.io", repo, "v1", time.Now().UTC().Add(-100*24*time.Hour), time.Time{})

	cases := []struct {
		name        string
		method      string
		path        string
		body        string
		contentType string
		want        int
	}{
		{"days zero", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/alpine","days":0,"keep":0,"dry_run":true}`, "application/json", http.StatusBadRequest},
		{"days negative", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/alpine","days":-1,"keep":0,"dry_run":true}`, "application/json", http.StatusBadRequest},
		{"days too large", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/alpine","days":36501,"keep":0,"dry_run":true}`, "application/json", http.StatusBadRequest},
		{"keep negative", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":-1,"dry_run":true}`, "application/json", http.StatusBadRequest},
		{"keep too large", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":100001,"dry_run":true}`, "application/json", http.StatusBadRequest},
		{"actual without confirm", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":0,"dry_run":false}`, "application/json", http.StatusBadRequest},
		{"wrong content type", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":0,"dry_run":true}`, "text/plain", http.StatusUnsupportedMediaType},
		{"unknown field", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":0,"dry_run":true,"extra":1}`, "application/json", http.StatusBadRequest},
		{"unknown namespace", http.MethodPost, "/api/tags/cleanup", `{"namespace":"ghcr.io","repository":"library/alpine","days":30,"keep":0,"dry_run":true}`, "application/json", http.StatusNotFound},
		{"unknown repository", http.MethodPost, "/api/tags/cleanup", `{"namespace":"docker.io","repository":"library/nope","days":30,"keep":0,"dry_run":true}`, "application/json", http.StatusNotFound},
		{"GET method", http.MethodGet, "/api/tags/cleanup", "", "", http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(svc, tc.method, tc.path, tc.body, tc.contentType, false)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d; body = %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
	if !hasTag(nsRoot, repo, "v1") {
		t.Fatal("a rejected cleanup request modified storage")
	}

	svc.mu.Lock()
	rec := doRequest(svc, http.MethodPost, "/api/tags/cleanup",
		`{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":0,"dry_run":true}`,
		"application/json", false)
	svc.mu.Unlock()
	if rec.Code != http.StatusConflict {
		t.Errorf("concurrent cleanup = %d, want 409", rec.Code)
	}

	svc.gate.RLock()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- doRequest(svc, http.MethodPost, "/api/tags/cleanup",
			`{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":0,"dry_run":true}`,
			"application/json", false)
	}()
	select {
	case rec := <-done:
		svc.gate.RUnlock()
		t.Fatalf("cleanup completed while the content gate was held: %d %s", rec.Code, rec.Body.String())
	case <-time.After(100 * time.Millisecond):
	}
	svc.gate.RUnlock()
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("cleanup after gate release = %d: %s", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not complete after the gate was released")
	}

	// A request whose context is already canceled must not start cleanup.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/tags/cleanup", strings.NewReader(
		`{"namespace":"docker.io","repository":"library/alpine","days":30,"keep":0,"dry_run":true}`)).WithContext(ctx)
	req.Host = "127.0.0.1:9101"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("canceled cleanup = %d, want 503", rec.Code)
	}
}

func TestDeleteOperationsCleanTagMetadata(t *testing.T) {
	svc, cfg := newTestService(t, "")
	nsRoot := cfg.NamespaceRoot("docker.io")
	now := time.Now().UTC()

	for _, spec := range []struct{ repo, tag string }{
		{"foo/bar", "v1"},
		{"foo/bar", "v2"},
		{"foo/bar/sub", "child"},
	} {
		seedImage(t, nsRoot, spec.repo, []string{spec.repo + "-" + spec.tag + "-layer"}, spec.tag)
		recordTagTimes(t, svc, "docker.io", spec.repo, spec.tag, now, time.Time{})
	}

	body := `{"scope":"tag","namespace":"docker.io","repository":"foo/bar","tag":"v1","confirm":true}`
	if rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false); rec.Code != http.StatusOK {
		t.Fatalf("delete tag = %d: %s", rec.Code, rec.Body.String())
	}
	if info, _ := svc.tags.Lookup("docker.io", "foo/bar", "v1"); !info.PushedAt.IsZero() {
		t.Errorf("deleted tag metadata remains: %+v", info)
	}
	if info, _ := svc.tags.Lookup("docker.io", "foo/bar", "v2"); info.PushedAt.IsZero() {
		t.Error("sibling tag metadata was removed with the deleted tag")
	}

	body = `{"scope":"repository","namespace":"docker.io","repository":"foo/bar","confirm":true}`
	if rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false); rec.Code != http.StatusOK {
		t.Fatalf("delete repository = %d: %s", rec.Code, rec.Body.String())
	}
	if info, _ := svc.tags.Lookup("docker.io", "foo/bar", "v2"); !info.PushedAt.IsZero() {
		t.Errorf("deleted repository metadata remains: %+v", info)
	}
	if info, _ := svc.tags.Lookup("docker.io", "foo/bar/sub", "child"); info.PushedAt.IsZero() {
		t.Error("nested repository metadata was removed with its parent")
	}

	body = `{"scope":"namespace","namespace":"docker.io","confirm":true,"confirm_namespace":"docker.io"}`
	if rec := doRequest(svc, http.MethodPost, "/api/delete", body, "application/json", false); rec.Code != http.StatusOK {
		t.Fatalf("clear namespace = %d: %s", rec.Code, rec.Body.String())
	}
	if info, _ := svc.tags.Lookup("docker.io", "foo/bar/sub", "child"); !info.PushedAt.IsZero() {
		t.Errorf("namespace clear left tag metadata: %+v", info)
	}
}

package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/watsons/rms/internal/config"
	"github.com/watsons/rms/internal/gate"
	"github.com/watsons/rms/internal/namespace"
	"github.com/watsons/rms/internal/storage"
)

func newRetentionTestService(t *testing.T, cleanupBlock string) (*Service, *config.Config) {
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
%s`, root, cleanupBlock)
	cfg, err := config.Parse([]byte(body))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	table := namespace.NewTable(cfg, nil)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(cfg, table, log, gate.New(), nil), cfg
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRetentionSweepProxyAndLocalPolicies(t *testing.T) {
	svc, cfg := newRetentionTestService(t, `
cleanup:
  interval: 6h
  local:
    days: 180
    keep: 10
  proxy:
    days: 180
    keep: 0
`)
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	proxyRoot := cfg.NamespaceRoot("docker.io")
	proxyRepo := "library/alpine"
	for _, tag := range []string{"p-old", "p-pulled", "p-recent", "p-boundary", "legacy", "corrupt"} {
		seedImage(t, proxyRoot, proxyRepo, []string{"proxy-layer-" + tag}, tag)
	}
	recordTagTimes(t, svc, "docker.io", proxyRepo, "p-old", now.Add(-200*24*time.Hour), time.Time{})
	recordTagTimes(t, svc, "docker.io", proxyRepo, "p-pulled", now.Add(-200*24*time.Hour), now.Add(-10*24*time.Hour))
	recordTagTimes(t, svc, "docker.io", proxyRepo, "p-recent", now.Add(-10*24*time.Hour), time.Time{})
	recordTagTimes(t, svc, "docker.io", proxyRepo, "p-boundary", now.Add(-180*24*time.Hour), time.Time{})
	// legacy has no sidecar; its tag link mtime falls back to the push time.
	legacyAt := now.Add(-200 * 24 * time.Hour)
	if err := os.Chtimes(storage.TagLinkPath(proxyRoot, proxyRepo, "legacy"), legacyAt, legacyAt); err != nil {
		t.Fatalf("chtimes legacy tag: %v", err)
	}
	corruptMeta := filepath.Join(proxyRoot, ".rms", "tagmeta", "library", "alpine", "corrupt.json")
	if err := os.MkdirAll(filepath.Dir(corruptMeta), 0o755); err != nil {
		t.Fatalf("mkdir corrupt metadata: %v", err)
	}
	if err := os.WriteFile(corruptMeta, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt metadata: %v", err)
	}
	old := now.Add(-300 * 24 * time.Hour)
	if err := os.Chtimes(storage.TagLinkPath(proxyRoot, proxyRepo, "corrupt"), old, old); err != nil {
		t.Fatalf("chtimes corrupt tag: %v", err)
	}

	localRoot := cfg.NamespaceRoot("me")
	localRepo := "me/app"
	for i := 1; i <= 12; i++ {
		tag := fmt.Sprintf("v%02d", i)
		seedImage(t, localRoot, localRepo, []string{"local-layer-" + tag}, tag)
		// v01 is the oldest (211 days ago), v12 the newest (200 days ago), so
		// keep=10 protects v03..v12 and leaves v01/v02 eligible.
		recordTagTimes(t, svc, "me", localRepo, tag, now.Add(-time.Duration(211-i)*24*time.Hour), time.Time{})
	}
	for _, tag := range []string{"only-a", "only-b", "only-c"} {
		seedImage(t, localRoot, "me/other", []string{"other-layer-" + tag}, tag)
		recordTagTimes(t, svc, "me", "me/other", tag, now.Add(-300*24*time.Hour), time.Time{})
	}

	before, err := storage.RepositorySize(cfg.Storage.Root)
	if err != nil {
		t.Fatalf("size before: %v", err)
	}
	summary := svc.runRetention(context.Background(), now)
	if summary.SkippedReason != "" || summary.Canceled {
		t.Fatalf("summary = %+v, want completed run", summary)
	}
	if summary.Deleted != 4 || summary.Failed != 0 {
		t.Fatalf("summary deleted/failed = %d/%d, want 4/0; summary = %+v",
			summary.Deleted, summary.Failed, summary)
	}
	if summary.Errors != 0 {
		t.Errorf("summary errors = %d, want 0", summary.Errors)
	}
	if summary.FreedBytes <= 0 {
		t.Errorf("summary freed_bytes = %d, want > 0", summary.FreedBytes)
	}
	after, err := storage.RepositorySize(cfg.Storage.Root)
	if err != nil {
		t.Fatalf("size after: %v", err)
	}
	if after >= before {
		t.Errorf("storage size did not shrink: before=%d after=%d", before, after)
	}
	if len(summary.Namespaces) != 2 {
		t.Fatalf("namespace results = %+v, want 2", summary.Namespaces)
	}
	byNS := map[string]NamespaceCleanupResult{}
	for _, result := range summary.Namespaces {
		byNS[result.Namespace] = result
	}
	if got := byNS["docker.io"]; got.Mode != "proxy" || got.Repositories != 1 || got.Deleted != 2 {
		t.Errorf("proxy result = %+v, want mode=proxy repos=1 deleted=2", got)
	}
	if got := byNS["me"]; got.Mode != "local" || got.Repositories != 2 || got.Deleted != 2 {
		t.Errorf("local result = %+v, want mode=local repos=2 deleted=2", got)
	}

	for _, tag := range []string{"p-old", "legacy"} {
		if hasTag(proxyRoot, proxyRepo, tag) {
			t.Errorf("proxy tag %s was not deleted", tag)
		}
	}
	for _, tag := range []string{"p-pulled", "p-recent", "p-boundary", "corrupt"} {
		if !hasTag(proxyRoot, proxyRepo, tag) {
			t.Errorf("proxy tag %s should have been kept", tag)
		}
	}
	if hasTag(localRoot, localRepo, "v01") || hasTag(localRoot, localRepo, "v02") {
		t.Error("oldest local tags v01/v02 should have been deleted")
	}
	for i := 3; i <= 12; i++ {
		tag := fmt.Sprintf("v%02d", i)
		if !hasTag(localRoot, localRepo, tag) {
			t.Errorf("local tag %s should have been protected by keep=10", tag)
		}
	}
	for _, tag := range []string{"only-a", "only-b", "only-c"} {
		if !hasTag(localRoot, "me/other", tag) {
			t.Errorf("small repository tag %s should have been kept", tag)
		}
	}
	if info, err := svc.tags.Lookup("docker.io", proxyRepo, "p-old"); err != nil {
		t.Fatalf("Lookup p-old: %v", err)
	} else if !info.PushedAt.IsZero() {
		t.Errorf("metadata of deleted proxy tag remains: %+v", info)
	}
	if info, err := svc.tags.Lookup("me", localRepo, "v01"); err != nil {
		t.Fatalf("Lookup v01: %v", err)
	} else if !info.PushedAt.IsZero() {
		t.Errorf("metadata of deleted local tag remains: %+v", info)
	}

	rec := doRequest(svc, http.MethodGet, "/api/cleanup/status", "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET cleanup status = %d: %s", rec.Code, rec.Body.String())
	}
	var status CleanupStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode cleanup status: %v", err)
	}
	if !status.Enabled || status.Local.Days != 180 || status.Local.Keep != 10 ||
		status.Proxy.Days != 180 || status.Proxy.Keep != 0 {
		t.Errorf("cleanup status policy = %+v", status)
	}
	if status.Interval == "" {
		t.Error("cleanup status interval is empty")
	}
	if status.LastRun == nil || status.LastRun.Deleted != 4 {
		t.Errorf("cleanup status last_run = %+v, want deleted=4", status.LastRun)
	}

	// A second sweep has nothing eligible and must be a no-op.
	again := svc.runRetention(context.Background(), now)
	if again.Deleted != 0 || again.Failed != 0 || again.FreedBytes != 0 {
		t.Errorf("second sweep = %+v, want no-op", again)
	}
}

func TestRetentionPendingGCRecoversOrphans(t *testing.T) {
	svc, cfg := newRetentionTestService(t, "")
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := cfg.NamespaceRoot("docker.io")
	orphan := writeBlob(t, root, []byte("orphan-blob"))
	marker := filepath.Join(root, ".rms", "pending-gc")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatalf("mkdir marker: %v", err)
	}
	if err := os.WriteFile(marker, []byte("pending\n"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	summary := svc.runRetention(context.Background(), now)
	if summary.Deleted != 0 || summary.FreedBytes <= 0 {
		t.Fatalf("summary = %+v, want no deletions but orphan GC", summary)
	}
	if len(summary.Namespaces) != 2 {
		t.Fatalf("namespace results = %+v, want 2", summary.Namespaces)
	}
	if got := summary.Namespaces[0]; got.Namespace != "docker.io" || got.FreedBytes <= 0 || got.GCError != "" {
		t.Errorf("proxy result = %+v, want orphan GC success", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("pending-gc marker still exists after successful GC: %v", err)
	}
	if storage.HasBlob(root, orphan) {
		t.Error("orphan blob was not removed by pending GC")
	}
}

func TestRetentionGCWithMissingLayerDirectory(t *testing.T) {
	svc, cfg := newRetentionTestService(t, "")
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := cfg.NamespaceRoot("docker.io")
	repo := "library/no-layers"
	seedImage(t, root, repo, []string{"layer-only-for-missing-dir"}, "old")
	recordTagTimes(t, svc, "docker.io", repo, "old", now.Add(-200*24*time.Hour), time.Time{})
	layersDir := filepath.Join(root, "docker", "registry", "v2", "repositories", "library", "no-layers", "_layers")
	if err := os.RemoveAll(layersDir); err != nil {
		t.Fatalf("remove _layers: %v", err)
	}

	summary := svc.runRetention(context.Background(), now)
	if summary.Deleted != 1 || summary.Errors != 0 {
		t.Fatalf("summary = %+v, want one deletion and no errors", summary)
	}
	for _, result := range summary.Namespaces {
		if result.Namespace == "docker.io" && (result.GCError != "" || result.Error != "") {
			t.Fatalf("docker.io result = %+v, want clean GC", result)
		}
	}
	if _, err := os.Stat(layersDir); err != nil {
		t.Errorf("_layers directory was not restored: %v", err)
	}
}

func TestRetentionSweepSkipsWhenManagementBusy(t *testing.T) {
	svc, cfg := newRetentionTestService(t, "")
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := cfg.NamespaceRoot("docker.io")
	repo := "library/alpine"
	seedImage(t, root, repo, []string{"old-layer"}, "old")
	recordTagTimes(t, svc, "docker.io", repo, "old", now.Add(-200*24*time.Hour), time.Time{})

	svc.mu.Lock()
	summary := svc.runRetention(context.Background(), now)
	svc.mu.Unlock()
	if summary.SkippedReason == "" || summary.Deleted != 0 || summary.Canceled {
		t.Fatalf("busy summary = %+v, want skipped", summary)
	}
	if !hasTag(root, repo, "old") {
		t.Fatal("busy sweep deleted a tag")
	}
	rec := doRequest(svc, http.MethodGet, "/api/cleanup/status", "", "", false)
	var status CleanupStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.LastRun == nil || status.LastRun.SkippedReason == "" {
		t.Errorf("status after skipped run = %+v", status.LastRun)
	}

	// The content gate blocks the sweep just like a manual cleanup, and the
	// sweep completes once the gate is released.
	svc.gate.RLock()
	done := make(chan CleanupRunSummary, 1)
	go func() { done <- svc.runRetention(context.Background(), now) }()
	select {
	case got := <-done:
		svc.gate.RUnlock()
		t.Fatalf("sweep completed while content gate was held: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	if !hasTag(root, repo, "old") {
		svc.gate.RUnlock()
		t.Fatal("sweep deleted a tag while gate was held")
	}
	svc.gate.RUnlock()
	select {
	case got := <-done:
		if got.Deleted != 1 || got.SkippedReason != "" {
			t.Fatalf("sweep after gate release = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sweep did not finish after gate release")
	}
	if hasTag(root, repo, "old") {
		t.Fatal("sweep did not delete the old tag after gate release")
	}

	// A canceled context never starts a sweep.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	summary = svc.runRetention(ctx, now)
	if !summary.Canceled || summary.Deleted != 0 {
		t.Errorf("canceled summary = %+v, want canceled without deletions", summary)
	}
}

func TestRetentionDisabledDoesNotSchedule(t *testing.T) {
	svc, cfg := newRetentionTestService(t, `
cleanup:
  enabled: false
`)
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := cfg.NamespaceRoot("docker.io")
	seedImage(t, root, "library/alpine", []string{"layer"}, "old")
	recordTagTimes(t, svc, "docker.io", "library/alpine", "old", now.Add(-200*24*time.Hour), time.Time{})

	// StartRetention must return immediately when disabled.
	done := make(chan struct{})
	go func() {
		svc.StartRetention(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StartRetention did not return for disabled cleanup")
	}
	if !hasTag(root, "library/alpine", "old") {
		t.Fatal("disabled cleanup removed a tag")
	}
	rec := doRequest(svc, http.MethodGet, "/api/cleanup/status", "", "", false)
	var status CleanupStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.Enabled {
		t.Error("cleanup status reports enabled for disabled cleanup")
	}
}

func TestRetentionLoopRunsImmediatelyAndOnTicks(t *testing.T) {
	svc, cfg := newRetentionTestService(t, `
cleanup:
  interval: 24h
`)
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := cfg.NamespaceRoot("docker.io")
	repo := "library/alpine"
	seedImage(t, root, repo, []string{"first-layer"}, "first")
	recordTagTimes(t, svc, "docker.io", repo, "first", now.Add(-200*24*time.Hour), time.Time{})

	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.startRetentionLoop(ctx, ticks, func() time.Time { return now })
		close(done)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("retention loop did not exit after cancellation")
		}
	}()

	waitFor(t, "initial retention sweep", 3*time.Second, func() bool {
		status := svc.cleanupStatus()
		return status.LastRun != nil && !hasTag(root, repo, "first")
	})
	firstRun := svc.cleanupStatus().LastRun
	if firstRun == nil || firstRun.Deleted != 1 {
		t.Fatalf("first run = %+v, want deleted=1", firstRun)
	}

	seedImage(t, root, repo, []string{"second-layer"}, "second")
	recordTagTimes(t, svc, "docker.io", repo, "second", now.Add(-200*24*time.Hour), time.Time{})
	ticks <- now
	waitFor(t, "tick-triggered retention sweep", 3*time.Second, func() bool {
		status := svc.cleanupStatus()
		return status.LastRun != nil &&
			!status.LastRun.StartedAt.Equal(firstRun.StartedAt) &&
			status.LastRun.Deleted == 1 &&
			!hasTag(root, repo, "second")
	})
}

func TestCleanupStatusDefaultsForExistingService(t *testing.T) {
	svc, _ := newTestService(t, "")
	rec := doRequest(svc, http.MethodGet, "/api/cleanup/status", "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET cleanup status = %d: %s", rec.Code, rec.Body.String())
	}
	var status CleanupStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !status.Enabled || status.Local.Days != 180 || status.Local.Keep != 10 ||
		status.Proxy.Days != 180 || status.Proxy.Keep != 0 || status.LastRun != nil {
		t.Errorf("default cleanup status = %+v", status)
	}
	if !strings.Contains(status.Interval, "24h") {
		t.Errorf("default cleanup interval = %q, want 24h", status.Interval)
	}
	if rec := doRequest(svc, http.MethodPost, "/api/cleanup/status", "{}", "application/json", false); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST cleanup status = %d, want 405", rec.Code)
	}
}

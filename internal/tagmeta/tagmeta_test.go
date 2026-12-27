package tagmeta

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/watsons/rms/internal/storage"
)

const (
	testNamespace = "docker.io"
	testRepo      = "library/alpine"
)

func writeTagLink(t *testing.T, root, namespace, repo, tag string, dgst digest.Digest, modTime time.Time) string {
	t.Helper()
	path := storage.TagLinkPath(filepath.Join(root, namespace), repo, tag)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir link: %v", err)
	}
	if err := os.WriteFile(path, []byte(dgst.String()), 0o644); err != nil {
		t.Fatalf("write link: %v", err)
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatalf("chtimes link: %v", err)
		}
	}
	return path
}

func TestLookupFallsBackToTagLink(t *testing.T) {
	root := t.TempDir()
	pushed := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	dgst := digest.FromString("manifest-v1")
	writeTagLink(t, root, testNamespace, testRepo, "v1", dgst, pushed)

	store := New(root)
	info, err := store.Lookup(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if info.Tag != "v1" {
		t.Errorf("tag = %q, want v1", info.Tag)
	}
	if info.Corrupt {
		t.Errorf("info unexpectedly corrupt: %+v", info)
	}
	if !info.PushedAt.Equal(pushed) {
		t.Errorf("pushed_at = %s, want %s", info.PushedAt, pushed)
	}
	if !info.LastPulledAt.IsZero() {
		t.Errorf("last_pulled_at = %s, want zero", info.LastPulledAt)
	}
	if info.Digest != dgst.String() {
		t.Errorf("digest = %q, want %q", info.Digest, dgst)
	}
}

func TestRecordPushAndPull(t *testing.T) {
	root := t.TempDir()
	dgstA := digest.FromString("manifest-a")
	dgstB := digest.FromString("manifest-b")
	pushA := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	pullA := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	pullB := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	pushB := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	store := New(root)
	if err := store.RecordPush(testNamespace, testRepo, "latest", dgstA.String(), pushA); err != nil {
		t.Fatalf("RecordPush: %v", err)
	}
	info, err := store.Lookup(testNamespace, testRepo, "latest")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if !info.PushedAt.Equal(pushA) || !info.LastPulledAt.IsZero() || info.Digest != dgstA.String() {
		t.Errorf("after push = %+v", info)
	}

	// A pull of the same digest refreshes last_pulled_at and keeps pushed_at.
	if err := store.RecordPull(testNamespace, testRepo, "latest", dgstA.String(), pullA); err != nil {
		t.Fatalf("RecordPull same digest: %v", err)
	}
	info, _ = store.Lookup(testNamespace, testRepo, "latest")
	if !info.PushedAt.Equal(pushA) {
		t.Errorf("pushed_at after same-digest pull = %s, want %s", info.PushedAt, pushA)
	}
	if !info.LastPulledAt.Equal(pullA) {
		t.Errorf("last_pulled_at = %s, want %s", info.LastPulledAt, pullA)
	}
	// An older observation must not move last_pulled_at backwards.
	if err := store.RecordPull(testNamespace, testRepo, "latest", dgstA.String(), pullA.Add(-time.Hour)); err != nil {
		t.Fatalf("RecordPull older: %v", err)
	}
	info, _ = store.Lookup(testNamespace, testRepo, "latest")
	if !info.LastPulledAt.Equal(pullA) {
		t.Errorf("last_pulled_at after older pull = %s, want %s", info.LastPulledAt, pullA)
	}

	// A pull that observes a changed digest is also a cache update.
	if err := store.RecordPull(testNamespace, testRepo, "latest", dgstB.String(), pullB); err != nil {
		t.Fatalf("RecordPull changed digest: %v", err)
	}
	info, _ = store.Lookup(testNamespace, testRepo, "latest")
	if !info.PushedAt.Equal(pullB) {
		t.Errorf("pushed_at after digest change = %s, want %s", info.PushedAt, pullB)
	}
	if !info.LastPulledAt.Equal(pullB) || info.Digest != dgstB.String() {
		t.Errorf("after digest change = %+v", info)
	}

	// A new push clears the old pull time.
	if err := store.RecordPush(testNamespace, testRepo, "latest", dgstA.String(), pushB); err != nil {
		t.Fatalf("RecordPush again: %v", err)
	}
	info, _ = store.Lookup(testNamespace, testRepo, "latest")
	if !info.PushedAt.Equal(pushB) || !info.LastPulledAt.IsZero() {
		t.Errorf("after repush = %+v, want pushed %s and no pull", info, pushB)
	}

	// A same-digest push keeps the pull time: the content did not change.
	pulledAfter := pushB.Add(30 * time.Minute)
	if err := store.RecordPull(testNamespace, testRepo, "latest", dgstA.String(), pulledAfter); err != nil {
		t.Fatalf("RecordPull after repush: %v", err)
	}
	pushC := pushB.Add(time.Hour)
	if err := store.RecordPush(testNamespace, testRepo, "latest", dgstA.String(), pushC); err != nil {
		t.Fatalf("RecordPush same digest: %v", err)
	}
	info, _ = store.Lookup(testNamespace, testRepo, "latest")
	if !info.PushedAt.Equal(pushC) || !info.LastPulledAt.Equal(pulledAfter) {
		t.Errorf("after same-digest repush = %+v, want pushed %s and pull %s", info, pushC, pulledAfter)
	}
}

func TestRecordPullSeedsLegacyPushTime(t *testing.T) {
	root := t.TempDir()
	pushed := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	pulled := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	dgst := digest.FromString("legacy")
	writeTagLink(t, root, testNamespace, testRepo, "legacy", dgst, pushed)

	store := New(root)
	if err := store.RecordPull(testNamespace, testRepo, "legacy", dgst.String(), pulled); err != nil {
		t.Fatalf("RecordPull: %v", err)
	}
	info, err := store.Lookup(testNamespace, testRepo, "legacy")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if !info.PushedAt.Equal(pushed) {
		t.Errorf("pushed_at = %s, want legacy mtime %s", info.PushedAt, pushed)
	}
	if !info.LastPulledAt.Equal(pulled) {
		t.Errorf("last_pulled_at = %s, want %s", info.LastPulledAt, pulled)
	}
}

func TestRecordWithEmptyDigestReadsTagLink(t *testing.T) {
	root := t.TempDir()
	pushed := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	pulled := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	dgst := digest.FromString("link-digest")
	writeTagLink(t, root, testNamespace, testRepo, "v1", dgst, pushed)

	store := New(root)
	if err := store.RecordPush(testNamespace, testRepo, "v1", "", pushed); err != nil {
		t.Fatalf("RecordPush: %v", err)
	}
	info, err := store.Lookup(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if info.Digest != dgst.String() {
		t.Errorf("digest = %q, want %q from tag link", info.Digest, dgst)
	}
	if err := store.RecordPull(testNamespace, testRepo, "v1", "", pulled); err != nil {
		t.Fatalf("RecordPull: %v", err)
	}
	info, err = store.Lookup(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("Lookup after pull: %v", err)
	}
	if !info.PushedAt.Equal(pushed) || !info.LastPulledAt.Equal(pulled) {
		t.Errorf("timestamps = pushed %s pulled %s, want %s / %s",
			info.PushedAt, info.LastPulledAt, pushed, pulled)
	}
}

func TestCorruptRecordIsReportedAndRepairedOnPull(t *testing.T) {
	root := t.TempDir()
	pushed := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	dgst := digest.FromString("manifest")
	writeTagLink(t, root, testNamespace, testRepo, "v1", dgst, pushed)

	store := New(root)
	path, err := store.path(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}

	info, err := store.Lookup(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("Lookup corrupt: %v", err)
	}
	if !info.Corrupt {
		t.Errorf("Corrupt = false, want true")
	}
	if !info.PushedAt.Equal(pushed) || info.Digest != dgst.String() {
		t.Errorf("fallback fields = %+v, want mtime %s and digest %s", info, pushed, dgst)
	}

	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	if err := store.RecordPull(testNamespace, testRepo, "v1", dgst.String(), at); err != nil {
		t.Fatalf("RecordPull repair: %v", err)
	}
	info, err = store.Lookup(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("Lookup repaired: %v", err)
	}
	if info.Corrupt {
		t.Errorf("still corrupt after pull: %+v", info)
	}
	if !info.LastPulledAt.Equal(at) {
		t.Errorf("last_pulled_at = %s, want %s", info.LastPulledAt, at)
	}
}

func TestDeleteScopes(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	for _, repo := range []string{"foo/bar", "foo/bar/sub"} {
		for _, tag := range []string{"v1", "v2"} {
			if err := store.RecordPush(testNamespace, repo, tag, "sha256:"+tag, now); err != nil {
				t.Fatalf("RecordPush %s %s: %v", repo, tag, err)
			}
		}
	}

	if err := store.DeleteTag(testNamespace, "foo/bar", "v1"); err != nil {
		t.Fatalf("DeleteTag: %v", err)
	}
	info, err := store.Lookup(testNamespace, "foo/bar", "v1")
	if err != nil {
		t.Fatalf("Lookup deleted tag: %v", err)
	}
	if !info.Corrupt && !info.PushedAt.IsZero() {
		t.Errorf("deleted tag still has metadata: %+v", info)
	}

	if err := store.DeleteRepository(testNamespace, "foo/bar"); err != nil {
		t.Fatalf("DeleteRepository: %v", err)
	}
	for _, tag := range []string{"v1", "v2"} {
		info, _ := store.Lookup(testNamespace, "foo/bar/sub", tag)
		if info.PushedAt.IsZero() {
			t.Errorf("nested repository %s tag %s metadata removed", "foo/bar/sub", tag)
		}
	}
	info, _ = store.Lookup(testNamespace, "foo/bar", "v2")
	if !info.PushedAt.IsZero() {
		t.Errorf("deleted repository metadata remains: %+v", info)
	}

	if err := store.ClearNamespace(testNamespace); err != nil {
		t.Fatalf("ClearNamespace: %v", err)
	}
	info, _ = store.Lookup(testNamespace, "foo/bar/sub", "v1")
	if !info.PushedAt.IsZero() {
		t.Errorf("clear namespace left metadata: %+v", info)
	}
}

func TestRejectsUnsafePaths(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	now := time.Now().UTC()

	cases := []struct {
		namespace, repo, tag string
	}{
		{"../escape", testRepo, "v1"},
		{testNamespace, "../escape", "v1"},
		{testNamespace, "foo/../../escape", "v1"},
		{testNamespace, testRepo, "../escape"},
		{testNamespace, testRepo, "bad/tag"},
		{"", testRepo, "v1"},
	}
	for _, tc := range cases {
		if _, err := store.path(tc.namespace, tc.repo, tc.tag); err == nil {
			t.Errorf("path(%q, %q, %q) accepted an unsafe path", tc.namespace, tc.repo, tc.tag)
		}
		if err := store.RecordPush(tc.namespace, tc.repo, tc.tag, "sha256:x", now); err == nil {
			t.Errorf("RecordPush(%q, %q, %q) accepted an unsafe path", tc.namespace, tc.repo, tc.tag)
		}
	}
}

func TestConcurrentRecordPull(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	dgst := digest.FromString("concurrent")
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			at := base.Add(time.Duration(i) * time.Second)
			if err := store.RecordPull(testNamespace, testRepo, "v1", dgst.String(), at); err != nil {
				t.Errorf("RecordPull %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	info, err := store.Lookup(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if info.Corrupt {
		t.Fatalf("metadata corrupted by concurrent writes")
	}
	if info.Digest != dgst.String() {
		t.Errorf("digest = %q, want %q", info.Digest, dgst)
	}
	if info.LastPulledAt.Before(base) {
		t.Errorf("last_pulled_at = %s, want >= %s", info.LastPulledAt, base)
	}
	// The sidecar must still be valid JSON readable by a fresh store.
	if _, err := New(root).Lookup(testNamespace, testRepo, "v1"); err != nil {
		t.Errorf("fresh store Lookup: %v", err)
	}
}

func TestReferenceAt(t *testing.T) {
	pushed := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	pulled := pushed.Add(48 * time.Hour)
	cases := []struct {
		name string
		info Info
		want time.Time
	}{
		{"never pulled", Info{PushedAt: pushed}, pushed},
		{"pulled after push", Info{PushedAt: pushed, LastPulledAt: pulled}, pulled},
		{"pushed after pull", Info{PushedAt: pulled, LastPulledAt: pushed}, pulled},
		{"both zero", Info{}, time.Time{}},
	}
	for _, tc := range cases {
		if got := tc.info.ReferenceAt(); !got.Equal(tc.want) {
			t.Errorf("%s: ReferenceAt = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestInvalidVersionIsCorrupt(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	path, err := store.path(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"version":99,"pushed_at":%q}`, time.Now().UTC().Format(time.RFC3339Nano))), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	info, err := store.Lookup(testNamespace, testRepo, "v1")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if !info.Corrupt {
		t.Errorf("unknown version was not reported corrupt: %+v", info)
	}
}

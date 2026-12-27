// Package tagmeta stores per-tag push and last-pull timestamps.
//
// Distribution's tag store only records which manifest a tag points at; it has
// no timestamp of its own, and a proxy pull rewrites the tag link every time,
// so the link's mtime cannot be treated as the push time either. rms therefore
// keeps a small sidecar JSON file per tag outside distribution's v2 layout:
//
//	<storage.root>/<namespace>/.rms/tagmeta/<repo>/<tag>.json
//
// The sidecar is best-effort metadata: existing tags without one fall back to
// the tag link's mtime for their push time and report no pull time.
package tagmeta

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"

	"github.com/watsons/rms/internal/storage"
)

const (
	recordVersion = 1
	metaDirName   = ".rms"
	tagsDirName   = "tagmeta"
	lockShards    = 64
)

// Info is the resolved metadata of one tag. A zero PushedAt or LastPulledAt
// means the timestamp is unknown. Corrupt marks a sidecar that exists but
// could not be decoded; the fields then carry the tag-link fallback so the tag
// can still be listed, but destructive cleanup must skip it.
type Info struct {
	Tag          string
	Digest       string
	PushedAt     time.Time
	LastPulledAt time.Time
	Corrupt      bool
}

// ReferenceAt is the most recent activity on the tag: a pull and a push both
// keep it alive, and a never-pulled tag falls back to its push time.
func (i Info) ReferenceAt() time.Time {
	if i.LastPulledAt.After(i.PushedAt) {
		return i.LastPulledAt
	}
	return i.PushedAt
}

// Store reads and writes tag metadata under one storage root.
type Store struct {
	root  string
	locks [lockShards]sync.Mutex
}

// New returns a Store rooted at storageRoot (<storage.root>).
func New(storageRoot string) *Store {
	return &Store{root: storageRoot}
}

// diskRecord is the on-disk JSON shape. Timestamps are RFC3339Nano strings in
// UTC so an empty value is unambiguous.
type diskRecord struct {
	Version      int    `json:"version"`
	Digest       string `json:"digest,omitempty"`
	PushedAt     string `json:"pushed_at,omitempty"`
	LastPulledAt string `json:"last_pulled_at,omitempty"`
}

// RecordPush records a successful push to a local tag. When the tag points at
// new content the old pull time is cleared; a same-digest push keeps it,
// because that pull time still describes the content the tag resolves to.
func (s *Store) RecordPush(namespace, repo, tag, dgst string, at time.Time) error {
	path, err := s.path(namespace, repo, tag)
	if err != nil {
		return err
	}
	at = normalizeTime(at)
	unlock := s.lockKey(namespace, repo, tag)
	defer unlock()
	if dgst == "" {
		dgst, _ = s.fallback(namespace, repo, tag)
	}
	lastPulled := ""
	if raw, err := os.ReadFile(path); err == nil {
		if rec, decErr := decodeRecord(raw); decErr == nil && rec.Digest == dgst {
			lastPulled = rec.LastPulledAt
		}
	}

	return writeRecord(path, diskRecord{
		Version:      recordVersion,
		Digest:       dgst,
		PushedAt:     formatTime(at),
		LastPulledAt: lastPulled,
	})
}

// RecordPull records a successful pull of a tag. When the tag's digest changed
// since the last recorded observation (a first cache fill or an upstream tag
// move), the pull is also the new push/cache time; a pull of the same digest
// only refreshes LastPulledAt.
func (s *Store) RecordPull(namespace, repo, tag, dgst string, at time.Time) error {
	path, err := s.path(namespace, repo, tag)
	if err != nil {
		return err
	}
	at = normalizeTime(at)
	unlock := s.lockKey(namespace, repo, tag)
	defer unlock()

	fallbackDigest, fallbackPushed := s.fallback(namespace, repo, tag)
	if dgst == "" {
		dgst = fallbackDigest
	}
	var (
		digest       string
		pushed       time.Time
		existingLast time.Time
	)
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			// An unreadable sidecar is treated like a corrupt one: we cannot
			// trust its digest, so treat this pull as a cache update.
			pushed = at
		} else {
			// Existing tag from before metadata existed. The link's mtime is
			// the best available push time; for a proxy tag it is also the
			// last cache write, which is conservative (keeps the tag longer).
			pushed = fallbackPushed
			digest = fallbackDigest
		}
	} else {
		rec, decErr := decodeRecord(raw)
		if decErr != nil {
			pushed = at
		} else {
			pushed, existingLast = decodeTimes(rec)
			digest = rec.Digest
			if digest != dgst {
				pushed = at
				existingLast = time.Time{}
			} else if pushed.IsZero() {
				pushed = at
			}
		}
	}
	if pushed.IsZero() {
		pushed = at
	}
	lastPulled := at
	if existingLast.After(lastPulled) {
		lastPulled = existingLast
	}

	return writeRecord(path, diskRecord{
		Version:      recordVersion,
		Digest:       dgst,
		PushedAt:     formatTime(pushed),
		LastPulledAt: formatTime(lastPulled),
	})
}

// Lookup returns the metadata for one tag, falling back to the tag link when no
// sidecar exists. A malformed or unreadable sidecar is reported as Corrupt with
// the fallback values filled in; it is not an error.
func (s *Store) Lookup(namespace, repo, tag string) (Info, error) {
	path, err := s.path(namespace, repo, tag)
	if err != nil {
		return Info{}, err
	}
	unlock := s.lockKey(namespace, repo, tag)
	defer unlock()

	info := Info{Tag: tag}
	raw, err := os.ReadFile(path)
	if err == nil {
		rec, decErr := decodeRecord(raw)
		if decErr == nil {
			info.Digest = rec.Digest
			info.PushedAt, info.LastPulledAt = decodeTimes(rec)
			if info.PushedAt.IsZero() {
				info.PushedAt = s.fallbackPushed(namespace, repo, tag)
			}
			return info, nil
		}
		info.Corrupt = true
	} else if !errors.Is(err, os.ErrNotExist) {
		info.Corrupt = true
	}

	// Missing or corrupt sidecar: list what distribution's tag link can tell us.
	digest, pushed := s.fallback(namespace, repo, tag)
	info.Digest = digest
	info.PushedAt = pushed
	return info, nil
}

// DeleteTag removes one tag's sidecar. A missing sidecar is not an error.
func (s *Store) DeleteTag(namespace, repo, tag string) error {
	path, err := s.path(namespace, repo, tag)
	if err != nil {
		return err
	}
	unlock := s.lockKey(namespace, repo, tag)
	defer unlock()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete tag metadata %s %s:%s: %w", namespace, repo, tag, err)
	}
	return nil
}

// DeleteRepository removes the sidecars of one repository without touching
// nested repositories whose path has this repository as a prefix.
func (s *Store) DeleteRepository(namespace, repo string) error {
	dir, err := s.repoPath(namespace, repo)
	if err != nil {
		return err
	}
	unlock := s.lockAll()
	defer unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("list repository metadata %s/%s: %w", namespace, repo, err)
	}
	// The repository path can be a prefix of nested repositories (foo/bar and
	// foo/bar/sub), so remove only this repository's own tag files: nested
	// subdirectories belong to other repositories.
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete repository metadata %s/%s: %w", namespace, repo, err)
		}
	}
	// Remove the now-empty directory if it has no nested repositories left.
	_ = os.Remove(dir)
	return nil
}

// ClearNamespace removes all tag metadata of one namespace.
func (s *Store) ClearNamespace(namespace string) error {
	if !validPathComponent(namespace) {
		return fmt.Errorf("invalid namespace %q", namespace)
	}
	target := filepath.Join(s.root, namespace, metaDirName, tagsDirName)
	if err := ensureUnder(filepath.Join(s.root, namespace), target); err != nil {
		return err
	}
	unlock := s.lockAll()
	defer unlock()
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("clear tag metadata of %s: %w", namespace, err)
	}
	return nil
}

func (s *Store) repoPath(namespace, repo string) (string, error) {
	if !validPathComponent(namespace) {
		return "", fmt.Errorf("invalid namespace %q", namespace)
	}
	if repo == "" {
		return "", errors.New("repository is required")
	}
	if strings.ContainsRune(repo, '\\') {
		return "", fmt.Errorf("invalid repository %q", repo)
	}
	if _, err := reference.WithName(repo); err != nil {
		return "", fmt.Errorf("invalid repository %q: %w", repo, err)
	}
	base := filepath.Join(s.root, namespace, metaDirName, tagsDirName)
	dir := filepath.Join(base, filepath.FromSlash(repo))
	if err := ensureUnder(base, dir); err != nil {
		return "", err
	}
	return dir, nil
}

func (s *Store) path(namespace, repo, tag string) (string, error) {
	dir, err := s.repoPath(namespace, repo)
	if err != nil {
		return "", err
	}
	if tag == "" {
		return "", errors.New("tag is required")
	}
	named, err := reference.WithName(repo)
	if err != nil {
		return "", fmt.Errorf("invalid repository %q: %w", repo, err)
	}
	if _, err := reference.WithTag(named, tag); err != nil {
		return "", fmt.Errorf("invalid tag %q: %w", tag, err)
	}
	path := filepath.Join(dir, tag+".json")
	base := filepath.Join(s.root, namespace, metaDirName, tagsDirName)
	if err := ensureUnder(base, path); err != nil {
		return "", err
	}
	return path, nil
}

// fallback reads distribution's tag link to recover the push time and digest
// of a tag without a sidecar.
func (s *Store) fallback(namespace, repo, tag string) (digest string, pushed time.Time) {
	link := storage.TagLinkPath(filepath.Join(s.root, namespace), repo, tag)
	info, err := os.Stat(link)
	if err != nil {
		return "", time.Time{}
	}
	if raw, err := os.ReadFile(link); err == nil {
		digest = strings.TrimSpace(string(raw))
	}
	return digest, info.ModTime().UTC()
}

func (s *Store) fallbackPushed(namespace, repo, tag string) time.Time {
	_, pushed := s.fallback(namespace, repo, tag)
	return pushed
}

// lockKey locks one hash shard. Shards make independent tags writable
// concurrently while serialising updates to the same sidecar.
func (s *Store) lockKey(namespace, repo, tag string) func() {
	h := fnv.New64a()
	_, _ = h.Write([]byte(namespace))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(repo))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(tag))
	mu := &s.locks[h.Sum64()%lockShards]
	mu.Lock()
	return mu.Unlock
}

// lockAll serialises namespace/repository-wide mutations against every update.
// Shards are always taken in index order, so two calls cannot deadlock.
func (s *Store) lockAll() func() {
	for i := range s.locks {
		s.locks[i].Lock()
	}
	return func() {
		for i := len(s.locks) - 1; i >= 0; i-- {
			s.locks[i].Unlock()
		}
	}
}

func decodeRecord(raw []byte) (diskRecord, error) {
	var rec diskRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return diskRecord{}, fmt.Errorf("decode tag metadata: %w", err)
	}
	if rec.Version != recordVersion {
		return diskRecord{}, fmt.Errorf("unsupported tag metadata version %d", rec.Version)
	}
	if rec.PushedAt != "" {
		t, err := time.Parse(time.RFC3339Nano, rec.PushedAt)
		if err != nil {
			return diskRecord{}, fmt.Errorf("decode pushed_at: %w", err)
		}
		rec.PushedAt = formatTime(t)
	}
	if rec.LastPulledAt != "" {
		t, err := time.Parse(time.RFC3339Nano, rec.LastPulledAt)
		if err != nil {
			return diskRecord{}, fmt.Errorf("decode last_pulled_at: %w", err)
		}
		rec.LastPulledAt = formatTime(t)
	}
	return rec, nil
}

// diskTimes converts a stored record's timestamps. decodeRecord has already
// validated the strings, so parse errors can only mean an empty field.
func (r diskRecord) pushedAt() time.Time {
	if r.PushedAt == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, r.PushedAt)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func (r diskRecord) lastPulledAt() time.Time {
	if r.LastPulledAt == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, r.LastPulledAt)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// decodeTimes converts the validated timestamp strings of a diskRecord.
func decodeTimes(rec diskRecord) (pushed, pulled time.Time) {
	return rec.pushedAt(), rec.lastPulledAt()
}

func writeRecord(path string, rec diskRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode tag metadata: %w", err)
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create tag metadata directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create tag metadata file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod tag metadata file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write tag metadata file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close tag metadata file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace tag metadata file: %w", err)
	}
	return nil
}

func normalizeTime(at time.Time) time.Time {
	if at.IsZero() {
		at = time.Now()
	}
	return at.UTC()
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func validPathComponent(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`) && !strings.ContainsRune(s, '\x00')
}

func ensureUnder(base, target string) error {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return fmt.Errorf("resolve metadata path: %w", err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("metadata path %q escapes its base", target)
	}
	return nil
}

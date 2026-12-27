package admin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	dist "github.com/distribution/distribution/v3"
	diststorage "github.com/distribution/distribution/v3/registry/storage"
	filesystem "github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/distribution/reference"

	"github.com/watsons/rms/internal/config"
	"github.com/watsons/rms/internal/storage"
	"github.com/watsons/rms/internal/tagmeta"
)

// NamespaceOverview is one row of the management overview.
type NamespaceOverview struct {
	Name         string `json:"name"`
	Mode         string `json:"mode"`
	Bytes        int64  `json:"bytes"`
	Repositories int    `json:"repositories"`
}

// OverviewResponse is the payload of GET /api/overview.
type OverviewResponse struct {
	Namespaces []NamespaceOverview `json:"namespaces"`
	TotalBytes int64               `json:"total_bytes"`
}

// GCStats reports one namespace's garbage-collection result.
type GCStats struct {
	Namespace   string `json:"namespace"`
	BeforeBytes int64  `json:"before_bytes"`
	AfterBytes  int64  `json:"after_bytes"`
	FreedBytes  int64  `json:"freed_bytes"`
	DryRun      bool   `json:"dry_run"`
	Error       string `json:"error,omitempty"`
}

// DeleteResponse reports the outcome of a delete operation.
type DeleteResponse struct {
	Scope      string   `json:"scope"`
	Namespace  string   `json:"namespace"`
	Repository string   `json:"repository,omitempty"`
	Tag        string   `json:"tag,omitempty"`
	FreedBytes int64    `json:"freed_bytes"`
	GC         *GCStats `json:"gc,omitempty"`
}

// overview builds the namespace summary.
func (s *Service) overview() (OverviewResponse, error) {
	out := OverviewResponse{Namespaces: make([]NamespaceOverview, 0, len(s.namespaceNames()))}

	for _, name := range s.namespaceNames() {
		mode, ok := s.table.Mode(name)
		if !ok {
			continue
		}
		root := s.cfg.NamespaceRoot(name)

		repos, err := storage.Repositories(root)
		if err != nil {
			return OverviewResponse{}, fmt.Errorf("list repositories of %s: %w", name, err)
		}
		size, err := storage.RepositorySize(root)
		if err != nil {
			return OverviewResponse{}, fmt.Errorf("size of %s: %w", name, err)
		}

		out.Namespaces = append(out.Namespaces, NamespaceOverview{
			Name:         name,
			Mode:         string(mode),
			Bytes:        size,
			Repositories: len(repos),
		})
		out.TotalBytes += size
	}
	return out, nil
}

// namespaceNames returns every configured local and proxy namespace, sorted.
func (s *Service) namespaceNames() []string {
	names := append(append([]string{}, s.table.LocalNames()...), s.table.ProxyNames()...)
	sort.Strings(names)
	return names
}

// requireNamespace rejects an empty or unconfigured namespace.
func (s *Service) requireNamespace(name string) (config.Mode, error) {
	if name == "" {
		return "", badRequest("namespace is required")
	}
	mode, ok := s.table.Mode(name)
	if !ok {
		return "", notFound(fmt.Sprintf("namespace %q is not configured", name))
	}
	root := s.cfg.NamespaceRoot(name)
	rel, err := filepath.Rel(s.cfg.Storage.Root, root)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", badRequest(fmt.Sprintf("namespace %q resolves outside storage.root", name))
	}
	return mode, nil
}

// listRepositories returns the stored repositories of a namespace.
func (s *Service) listRepositories(name string) ([]string, error) {
	if _, err := s.requireNamespace(name); err != nil {
		return nil, err
	}
	repos, err := storage.Repositories(s.cfg.NamespaceRoot(name))
	if err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	if repos == nil {
		repos = []string{}
	}
	return repos, nil
}

// requireStoredRepository reports whether repo is one of the repositories the
// namespace currently stores. Membership is checked against the same listing
// the UI shows, so a crafted repo can never name a path outside the storage
// tree.
func (s *Service) requireStoredRepository(name, repo string) ([]string, error) {
	if _, err := s.requireNamespace(name); err != nil {
		return nil, err
	}
	if repo == "" {
		return nil, badRequest("repository is required")
	}
	if _, err := reference.WithName(repo); err != nil {
		return nil, badRequest(fmt.Sprintf("invalid repository %q: %v", repo, err))
	}

	repos, err := storage.Repositories(s.cfg.NamespaceRoot(name))
	if err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	for _, r := range repos {
		if r == repo {
			return repos, nil
		}
	}
	return nil, notFound(fmt.Sprintf("repository %q is not stored in namespace %q", repo, name))
}

// listTags returns the tags of one stored repository.
func (s *Service) listTags(ctx context.Context, name, repo string) ([]string, error) {
	if _, err := s.requireStoredRepository(name, repo); err != nil {
		return nil, err
	}
	return s.listTagsForRepository(ctx, name, repo)
}

// listTagsForRepository returns the tags of a repository that the caller has
// already validated or enumerated from storage. It still validates the
// repository name through openRepository, so crafted names cannot escape the
// namespace root.
func (s *Service) listTagsForRepository(ctx context.Context, name, repo string) ([]string, error) {
	repository, err := s.openRepository(ctx, name, repo)
	if err != nil {
		return nil, err
	}

	tags, err := repository.Tags(ctx).All(ctx)
	if err != nil {
		var unknown dist.ErrRepositoryUnknown
		if errors.As(err, &unknown) {
			return []string{}, nil
		}
		return nil, fmt.Errorf("list tags: %w", err)
	}
	if tags == nil {
		tags = []string{}
	}
	sort.Strings(tags)
	return tags, nil
}

// openRepository validates the repository name and opens it through a
// namespace-scoped registry over that namespace's storage root.
func (s *Service) openRepository(ctx context.Context, name, repo string) (dist.Repository, error) {
	named, err := reference.WithName(repo)
	if err != nil {
		return nil, badRequest(fmt.Sprintf("invalid repository %q: %v", repo, err))
	}
	reg, err := s.namespaceRegistry(ctx, name)
	if err != nil {
		return nil, err
	}
	repository, err := reg.Repository(ctx, named)
	if err != nil {
		return nil, fmt.Errorf("open repository: %w", err)
	}
	return repository, nil
}

// namespaceRegistry builds a distribution storage registry scoped to one
// namespace's root. It only reads/writes that root, through the filesystem
// driver, so management operations cannot reach another namespace.
func (s *Service) namespaceRegistry(ctx context.Context, name string) (dist.Namespace, error) {
	root := s.cfg.NamespaceRoot(name)
	driver := namespaceDriver(root)
	reg, err := diststorage.NewRegistry(ctx, driver, diststorage.EnableDelete)
	if err != nil {
		return nil, fmt.Errorf("open storage for %s: %w", name, err)
	}
	return reg, nil
}

// filesystemMaxThreads matches distribution's filesystem driver default. A
// zero MaxThreads makes the driver's regulator start with no permits and
// deadlock on its first call.
const filesystemMaxThreads = 100

func namespaceDriver(root string) *filesystem.Driver {
	return filesystem.New(filesystem.DriverParameters{
		RootDirectory: root,
		MaxThreads:    filesystemMaxThreads,
	})
}

// deleteTag removes one tag and then sweeps unreferenced blobs. A GC failure is
// reported in the response rather than failing the already-completed delete.
func (s *Service) deleteTag(ctx context.Context, name, repo, tag string) (DeleteResponse, error) {
	if _, err := s.requireStoredRepository(name, repo); err != nil {
		return DeleteResponse{}, err
	}
	if tag == "" {
		return DeleteResponse{}, badRequest("tag is required")
	}

	named, err := reference.WithName(repo)
	if err != nil {
		return DeleteResponse{}, badRequest(fmt.Sprintf("invalid repository %q: %v", repo, err))
	}
	if _, err := reference.WithTag(named, tag); err != nil {
		return DeleteResponse{}, badRequest(fmt.Sprintf("invalid tag %q: %v", tag, err))
	}

	tags, err := s.listTags(ctx, name, repo)
	if err != nil {
		return DeleteResponse{}, err
	}
	found := false
	for _, t := range tags {
		if t == tag {
			found = true
			break
		}
	}
	if !found {
		return DeleteResponse{}, notFound(fmt.Sprintf("tag %q is not stored in repository %q of namespace %q", tag, repo, name))
	}

	reg, err := s.namespaceRegistry(ctx, name)
	if err != nil {
		return DeleteResponse{}, err
	}
	repository, err := reg.Repository(ctx, named)
	if err != nil {
		return DeleteResponse{}, fmt.Errorf("open repository: %w", err)
	}
	if err := repository.Tags(ctx).Untag(ctx, tag); err != nil {
		return DeleteResponse{}, fmt.Errorf("delete tag %s:%s: %w", repo, tag, err)
	}
	if err := s.tags.DeleteTag(name, repo, tag); err != nil {
		s.log.Warn("delete tag metadata failed after untag",
			"namespace", name, "repository", repo, "tag", tag, "error", err)
	}

	stats := s.gcNamespace(ctx, name, false)
	resp := DeleteResponse{
		Scope:      "tag",
		Namespace:  name,
		Repository: repo,
		Tag:        tag,
		FreedBytes: stats.FreedBytes,
		GC:         &stats,
	}
	return resp, nil
}

// deleteRepository removes one repository's directory and then sweeps
// unreferenced blobs.
func (s *Service) deleteRepository(ctx context.Context, name, repo string) (DeleteResponse, error) {
	if _, err := s.requireStoredRepository(name, repo); err != nil {
		return DeleteResponse{}, err
	}

	reposDir := filepath.Join(storage.V2Root(s.cfg.NamespaceRoot(name)), "repositories")
	target, err := safeChild(reposDir, repo)
	if err != nil {
		return DeleteResponse{}, badRequest(err.Error())
	}
	// Remove only this repository's own subdirectories. A repository may be
	// the parent path of another repository (foo/bar and foo/bar/sub both
	// exist as directories), so removing target itself would silently delete
	// nested repositories too.
	for _, sub := range []string{"_manifests", "_layers", "_uploads"} {
		if err := os.RemoveAll(filepath.Join(target, sub)); err != nil {
			return DeleteResponse{}, fmt.Errorf("delete repository %s: %w", repo, err)
		}
	}
	// Remove target only when it is now empty; nested repositories keep it.
	_ = os.Remove(target)
	if err := s.tags.DeleteRepository(name, repo); err != nil {
		s.log.Warn("delete repository metadata failed after delete",
			"namespace", name, "repository", repo, "error", err)
	}

	stats := s.gcNamespace(ctx, name, false)
	resp := DeleteResponse{
		Scope:      "repository",
		Namespace:  name,
		Repository: repo,
		FreedBytes: stats.FreedBytes,
		GC:         &stats,
	}
	return resp, nil
}

// clearNamespace removes all stored repositories and blobs of a namespace. The
// namespace stays configured; proxy namespaces re-fetch on the next pull and
// local namespaces can be pushed to again.
func (s *Service) clearNamespace(ctx context.Context, name string) (DeleteResponse, error) {
	if _, err := s.requireNamespace(name); err != nil {
		return DeleteResponse{}, err
	}
	_ = ctx

	root := s.cfg.NamespaceRoot(name)
	before, err := storage.RepositorySize(root)
	if err != nil {
		return DeleteResponse{}, fmt.Errorf("size of %s: %w", name, err)
	}

	v2 := storage.V2Root(root)
	for _, sub := range []string{"repositories", "blobs"} {
		dir := filepath.Join(v2, sub)
		if err := os.RemoveAll(dir); err != nil {
			return DeleteResponse{}, fmt.Errorf("clear %s/%s: %w", name, sub, err)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return DeleteResponse{}, fmt.Errorf("recreate %s/%s: %w", name, sub, err)
		}
	}
	if err := s.tags.ClearNamespace(name); err != nil {
		s.log.Warn("clear tag metadata failed after clearing namespace",
			"namespace", name, "error", err)
	}

	after, err := storage.RepositorySize(root)
	if err != nil {
		return DeleteResponse{}, fmt.Errorf("size of %s: %w", name, err)
	}
	freed := before - after
	if freed < 0 {
		freed = 0
	}
	return DeleteResponse{
		Scope:      "namespace",
		Namespace:  name,
		FreedBytes: freed,
	}, nil
}

// cleanupTags previews or deletes tags that have not been pushed or pulled for
// req.Days days, always keeping the newest req.Keep tags by push time.
func (s *Service) cleanupTags(ctx context.Context, req cleanupRequest) (cleanupResponse, error) {
	if _, err := s.requireStoredRepository(req.Namespace, req.Repository); err != nil {
		return cleanupResponse{}, err
	}
	now := time.Now().UTC()
	selected, err := s.selectCandidates(ctx, req.Namespace, req.Repository, req.Days, req.Keep, now)
	if err != nil {
		return cleanupResponse{}, err
	}

	resp := cleanupResponse{
		Namespace:  req.Namespace,
		Repository: req.Repository,
		Days:       req.Days,
		Keep:       req.Keep,
		DryRun:     req.DryRun,
		Candidates: []cleanupCandidate{},
		Deleted:    []cleanupCandidate{},
		Failed:     []cleanupFailure{},
	}
	if req.DryRun {
		resp.Candidates = make([]cleanupCandidate, 0, len(selected))
		for _, info := range selected {
			resp.Candidates = append(resp.Candidates, candidateOf(info))
		}
		return resp, nil
	}
	if len(selected) == 0 {
		return resp, nil
	}

	deleted, failed, err := s.deleteSelectedTags(ctx, req.Namespace, req.Repository, selected, false)
	if err != nil {
		return cleanupResponse{}, err
	}
	resp.Deleted = deleted
	resp.Failed = failed
	if len(deleted) > 0 {
		stats := s.gcNamespace(ctx, req.Namespace, false)
		resp.FreedBytes = stats.FreedBytes
		resp.GC = &stats
	}
	return resp, nil
}

// deleteSelectedTags removes the selected tags from one repository and returns
// the tags actually deleted and any per-tag failures. Opening the repository
// fails the whole call; individual Untag failures are recorded and the
// remaining tags are still processed.
func (s *Service) deleteSelectedTags(ctx context.Context, name, repo string, selected []tagmeta.Info, stopOnCancel bool) ([]cleanupCandidate, []cleanupFailure, error) {
	repository, err := s.openRepository(ctx, name, repo)
	if err != nil {
		return nil, nil, err
	}
	deleted := make([]cleanupCandidate, 0, len(selected))
	failed := make([]cleanupFailure, 0)
	for _, info := range selected {
		if stopOnCancel {
			if err := ctx.Err(); err != nil {
				return deleted, failed, err
			}
		}
		if err := repository.Tags(ctx).Untag(ctx, info.Tag); err != nil {
			failed = append(failed, cleanupFailure{Tag: info.Tag, Error: err.Error()})
			continue
		}
		if err := s.tags.DeleteTag(name, repo, info.Tag); err != nil {
			s.log.Warn("delete tag metadata failed after cleanup untag",
				"namespace", name, "repository", repo, "tag", info.Tag, "error", err)
		}
		deleted = append(deleted, candidateOf(info))
	}
	return deleted, failed, nil
}

func candidateOf(info tagmeta.Info) cleanupCandidate {
	return cleanupCandidate{
		tagTiming:   timingOf(info),
		ReferenceAt: timePtr(info.ReferenceAt()),
	}
}

// selectCleanupCandidates returns the tags eligible for deletion, sorted by
// tag name. Tags whose metadata is corrupt or has no usable timestamp are
// skipped: destructive cleanup must not guess.
func (s *Service) selectCleanupCandidates(ctx context.Context, name, repo string, days, keep int, now time.Time) ([]tagmeta.Info, error) {
	if _, err := s.requireStoredRepository(name, repo); err != nil {
		return nil, err
	}
	return s.selectCandidates(ctx, name, repo, days, keep, now)
}

// selectCandidates is the validation-free variant used after the caller has
// already confirmed the repository belongs to the namespace, for example while
// sweeping a namespace's stored repositories.
func (s *Service) selectCandidates(ctx context.Context, name, repo string, days, keep int, now time.Time) ([]tagmeta.Info, error) {
	tags, err := s.listTagsForRepository(ctx, name, repo)
	if err != nil {
		return nil, err
	}
	infos := make([]tagmeta.Info, 0, len(tags))
	for _, tag := range tags {
		info, err := s.tags.Lookup(name, repo, tag)
		if err != nil {
			return nil, fmt.Errorf("read metadata of %s:%s: %w", repo, tag, err)
		}
		if info.Corrupt {
			s.log.Warn("skipping tag with corrupt metadata during cleanup",
				"namespace", name, "repository", repo, "tag", tag)
		}
		infos = append(infos, info)
	}

	// The newest N tags by push time are always kept, regardless of pulls.
	// Corrupt or undated entries cannot be trusted for ranking and are never
	// deleted, so they must not consume a keep slot either.
	newest := make([]tagmeta.Info, 0, len(infos))
	for _, info := range infos {
		if info.Corrupt || info.PushedAt.IsZero() {
			continue
		}
		newest = append(newest, info)
	}
	sort.SliceStable(newest, func(i, j int) bool {
		if !newest[i].PushedAt.Equal(newest[j].PushedAt) {
			return newest[i].PushedAt.After(newest[j].PushedAt)
		}
		return newest[i].Tag < newest[j].Tag
	})
	protected := make(map[string]bool, keep)
	for i := 0; i < len(newest) && i < keep; i++ {
		protected[newest[i].Tag] = true
	}

	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	out := make([]tagmeta.Info, 0)
	for _, info := range infos {
		if protected[info.Tag] || info.Corrupt {
			continue
		}
		ref := info.ReferenceAt()
		if ref.IsZero() || !ref.Before(cutoff) {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tag < out[j].Tag })
	return out, nil
}

// gcNamespace runs garbage collection for one namespace. Errors are captured
// in the returned stats instead of propagated, so a delete that already
// succeeded can still report the partial failure.
func (s *Service) gcNamespace(ctx context.Context, name string, dryRun bool) GCStats {
	stats := GCStats{Namespace: name, DryRun: dryRun}
	root := s.cfg.NamespaceRoot(name)

	before, err := storage.RepositorySize(root)
	if err != nil {
		stats.Error = fmt.Sprintf("size before GC: %v", err)
		return stats
	}
	stats.BeforeBytes = before
	stats.AfterBytes = before

	// MarkAndSweep walks the distribution layout and fails if repositories/ or
	// blobs/ is missing. An untouched namespace has neither; report it as empty
	// rather than an error. If only one exists, create the other empty so the
	// sweep can still enumerate what is there (e.g. orphan blobs).
	v2 := storage.V2Root(root)
	reposDir := filepath.Join(v2, "repositories")
	blobsDir := filepath.Join(v2, "blobs")
	reposExist, err := dirExists(reposDir)
	if err != nil {
		stats.Error = fmt.Sprintf("inspect %s: %v", reposDir, err)
		return stats
	}
	blobsExist, err := dirExists(blobsDir)
	if err != nil {
		stats.Error = fmt.Sprintf("inspect %s: %v", blobsDir, err)
		return stats
	}
	if !reposExist && !blobsExist {
		return stats
	}
	for _, dir := range []string{reposDir, blobsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			stats.Error = fmt.Sprintf("prepare %s: %v", dir, err)
			return stats
		}
	}
	if err := s.ensureRepositoryLayerDirs(name); err != nil {
		stats.Error = fmt.Sprintf("prepare repository layer directories: %v", err)
		return stats
	}

	reg, err := s.namespaceRegistry(ctx, name)
	if err != nil {
		stats.Error = err.Error()
		return stats
	}
	driver := namespaceDriver(root)
	if err := diststorage.MarkAndSweep(ctx, driver, reg, diststorage.GCOpts{
		Quiet:          true,
		DryRun:         dryRun,
		RemoveUntagged: true,
	}); err != nil {
		stats.Error = fmt.Sprintf("garbage collection: %v", err)
		return stats
	}

	after, err := storage.RepositorySize(root)
	if err != nil {
		stats.Error = fmt.Sprintf("size after GC: %v", err)
		return stats
	}
	stats.AfterBytes = after
	if !dryRun && before > after {
		stats.FreedBytes = before - after
	}
	return stats
}

// MarkAndSweep tolerates a missing repository _manifests directory but fails
// hard when a repository has no _layers directory, which happens for older
// cached repositories whose blobs were never linked under the repository. An
// empty _layers directory is harmless and lets the sweep continue.
func (s *Service) ensureRepositoryLayerDirs(name string) error {
	root := s.cfg.NamespaceRoot(name)
	repos, err := storage.Repositories(root)
	if err != nil {
		return err
	}
	reposDir := filepath.Join(storage.V2Root(root), "repositories")
	for _, repo := range repos {
		target, err := safeChild(reposDir, repo)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(target, "_layers"), 0o755); err != nil {
			return fmt.Errorf("create _layers for %s: %w", repo, err)
		}
	}
	return nil
}

// gcTargets validates the optional namespace filter and returns the
// namespaces to collect.
func (s *Service) gcTargets(name string) ([]string, error) {
	if name == "" {
		return s.namespaceNames(), nil
	}
	if _, err := s.requireNamespace(name); err != nil {
		return nil, err
	}
	return []string{name}, nil
}

// safeChild joins base and a slash-separated relative path, refusing anything
// that would escape base.
func safeChild(base, rel string) (string, error) {
	if rel == "" || strings.Contains(rel, "\\") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	target := filepath.Join(base, clean)
	check, err := filepath.Rel(base, target)
	if err != nil || check == ".." || strings.HasPrefix(check, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	return target, nil
}

func dirExists(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, err
	}
}

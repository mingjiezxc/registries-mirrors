package admin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/watsons/rms/internal/config"
	"github.com/watsons/rms/internal/storage"
)

// CleanupPolicyStatus is the effective retention policy for one namespace
// category, as reported by GET /api/cleanup/status.
type CleanupPolicyStatus struct {
	Days int `json:"days"`
	Keep int `json:"keep"`
}

// CleanupStatusResponse is the payload of GET /api/cleanup/status.
type CleanupStatusResponse struct {
	Enabled  bool                `json:"enabled"`
	Interval string              `json:"interval"`
	Local    CleanupPolicyStatus `json:"local"`
	Proxy    CleanupPolicyStatus `json:"proxy"`
	LastRun  *CleanupRunSummary  `json:"last_run"`
}

// CleanupRunSummary reports one scheduled cleanup attempt. A skipped run has
// an empty Namespaces list and SkippedReason set; a canceled run has Canceled
// set and contains the namespaces completed before cancellation.
type CleanupRunSummary struct {
	StartedAt     time.Time                `json:"started_at"`
	FinishedAt    time.Time                `json:"finished_at"`
	SkippedReason string                   `json:"skipped_reason,omitempty"`
	Canceled      bool                     `json:"canceled,omitempty"`
	Deleted       int                      `json:"deleted"`
	Failed        int                      `json:"failed"`
	Errors        int                      `json:"errors"`
	FreedBytes    int64                    `json:"freed_bytes"`
	Namespaces    []NamespaceCleanupResult `json:"namespaces"`
}

// NamespaceCleanupResult reports the scheduled sweep result for one namespace.
type NamespaceCleanupResult struct {
	Namespace    string `json:"namespace"`
	Mode         string `json:"mode"`
	Repositories int    `json:"repositories"`
	Deleted      int    `json:"deleted"`
	Failed       int    `json:"failed"`
	FreedBytes   int64  `json:"freed_bytes"`
	GCError      string `json:"gc_error,omitempty"`
	Error        string `json:"error,omitempty"`
	Canceled     bool   `json:"canceled,omitempty"`
}

// StartRetention runs the periodic whole-repository cleanup until ctx is
// canceled. It performs one sweep immediately and then one per interval.
func (s *Service) StartRetention(ctx context.Context) {
	if !s.cfg.Cleanup.IsEnabled() {
		return
	}
	interval := s.cfg.Cleanup.EffectiveInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.startRetentionLoop(ctx, ticker.C, time.Now)
}

// startRetentionLoop is the testable scheduler loop: callers supply the tick
// channel and clock so tests do not depend on wall-clock timing.
func (s *Service) startRetentionLoop(ctx context.Context, ticks <-chan time.Time, now func() time.Time) {
	s.runRetention(ctx, now().UTC())
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
			s.runRetention(ctx, now().UTC())
		}
	}
}

// runRetention executes one sweep over every configured local and proxy
// namespace. Manual destructive operations and the scheduled sweep share
// Service.mu; when a manual operation is in progress the sweep is skipped and
// recorded instead of queueing behind it.
func (s *Service) runRetention(ctx context.Context, now time.Time) CleanupRunSummary {
	summary := CleanupRunSummary{
		StartedAt:  time.Now().UTC(),
		Namespaces: []NamespaceCleanupResult{},
	}
	if !s.cfg.Cleanup.IsEnabled() {
		summary.FinishedAt = time.Now().UTC()
		summary.SkippedReason = "cleanup is disabled"
		s.recordCleanupRun(summary)
		return summary
	}
	if err := ctx.Err(); err != nil {
		summary.FinishedAt = time.Now().UTC()
		summary.SkippedReason = err.Error()
		summary.Canceled = true
		s.recordCleanupRun(summary)
		return summary
	}
	if !s.mu.TryLock() {
		summary.FinishedAt = time.Now().UTC()
		summary.SkippedReason = "another management operation is in progress"
		s.recordCleanupRun(summary)
		s.log.Warn("scheduled cleanup skipped", "reason", summary.SkippedReason)
		return summary
	}
	defer s.mu.Unlock()

	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	for _, name := range s.namespaceNames() {
		if ctx.Err() != nil {
			summary.Canceled = true
			break
		}
		mode, ok := s.table.Mode(name)
		if !ok {
			continue
		}
		policy := s.cfg.Cleanup.Proxy
		if mode == config.ModeLocal {
			policy = s.cfg.Cleanup.Local
		}
		result := s.cleanupNamespaceForRetention(ctx, name, mode, policy, now)
		summary.Namespaces = append(summary.Namespaces, result)
		summary.Deleted += result.Deleted
		summary.Failed += result.Failed
		if result.Error != "" || result.GCError != "" {
			summary.Errors++
		}
		summary.FreedBytes += result.FreedBytes
		if result.Canceled || ctx.Err() != nil {
			summary.Canceled = true
			break
		}
	}
	summary.FinishedAt = time.Now().UTC()
	s.recordCleanupRun(summary)
	s.log.Info("scheduled cleanup finished",
		"namespaces", len(summary.Namespaces),
		"deleted", summary.Deleted,
		"failed", summary.Failed,
		"freed_bytes", summary.FreedBytes,
		"canceled", summary.Canceled,
	)
	return summary
}

// cleanupNamespaceForRetention sweeps one namespace. It holds the content gate
// only for that namespace (not the whole multi-namespace sweep) so other
// namespaces resume serving between namespaces.
func (s *Service) cleanupNamespaceForRetention(ctx context.Context, name string, mode config.Mode, policy config.CleanupPolicy, now time.Time) NamespaceCleanupResult {
	result := NamespaceCleanupResult{
		Namespace: name,
		Mode:      string(mode),
	}
	if err := s.gate.LockContext(ctx); err != nil {
		result.Error = err.Error()
		result.Canceled = true
		return result
	}
	defer s.gate.Unlock()

	repos, err := storage.Repositories(s.cfg.NamespaceRoot(name))
	if err != nil {
		result.Error = fmt.Sprintf("list repositories: %v", err)
		s.log.Warn("scheduled cleanup namespace failed",
			"namespace", name, "error", err)
		return result
	}
	result.Repositories = len(repos)
	days := policy.EffectiveDays()
	keep := policy.EffectiveKeep(config.DefaultCleanupKeepProxy)
	if mode == config.ModeLocal {
		keep = policy.EffectiveKeep(config.DefaultCleanupKeepLocal)
	}

	markedPending := false
	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			result.Error = appendResultError(result.Error, err.Error())
			result.Canceled = true
			break
		}
		selected, err := s.selectCandidates(ctx, name, repo, days, keep, now)
		if err != nil {
			result.Error = appendResultError(result.Error, fmt.Sprintf("%s: %v", repo, err))
			s.log.Warn("scheduled cleanup select failed",
				"namespace", name, "repository", repo, "error", err)
			if ctx.Err() != nil {
				result.Canceled = true
				break
			}
			continue
		}
		if len(selected) == 0 {
			continue
		}
		if !markedPending {
			s.markPendingGC(name)
			markedPending = true
		}
		deleted, failed, err := s.deleteSelectedTags(ctx, name, repo, selected, true)
		result.Deleted += len(deleted)
		result.Failed += len(failed)
		for _, f := range failed {
			s.log.Warn("scheduled cleanup tag delete failed",
				"namespace", name, "repository", repo, "tag", f.Tag, "error", f.Error)
		}
		if err != nil {
			result.Error = appendResultError(result.Error, fmt.Sprintf("%s: %v", repo, err))
			s.log.Warn("scheduled cleanup delete failed",
				"namespace", name, "repository", repo, "error", err)
			if ctx.Err() != nil {
				result.Canceled = true
				break
			}
		}
	}

	pending := markedPending || s.hasPendingGC(name)
	if result.Deleted > 0 || pending {
		gcCtx := ctx
		var cancel context.CancelFunc
		if ctx.Err() != nil {
			// Tags already untagged before shutdown/cancellation should still
			// have their unreferenced blobs collected if possible.
			gcCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
		}
		stats := s.gcNamespace(gcCtx, name, false)
		result.FreedBytes = stats.FreedBytes
		result.GCError = stats.Error
		if stats.Error != "" {
			s.markPendingGC(name)
			s.log.Warn("scheduled cleanup gc failed",
				"namespace", name, "error", stats.Error)
		} else {
			s.clearPendingGC(name)
		}
	}
	s.log.Info("scheduled cleanup namespace finished",
		"namespace", name,
		"mode", string(mode),
		"repositories", result.Repositories,
		"deleted", result.Deleted,
		"failed", result.Failed,
		"freed_bytes", result.FreedBytes,
		"canceled", result.Canceled,
	)
	return result
}

const pendingGCMarkerName = "pending-gc"

func (s *Service) pendingGCMarkerPath(name string) string {
	return filepath.Join(s.cfg.NamespaceRoot(name), ".rms", pendingGCMarkerName)
}

// markPendingGC records that a namespace has untagged tags waiting for a GC, so
// a failed or interrupted sweep is retried by the next scheduled sweep even if
// it finds no newly eligible tags.
func (s *Service) markPendingGC(name string) {
	path := s.pendingGCMarkerPath(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.log.Warn("create pending-gc marker directory failed", "namespace", name, "error", err)
		return
	}
	if err := os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o644); err != nil {
		s.log.Warn("write pending-gc marker failed", "namespace", name, "error", err)
	}
}

func (s *Service) clearPendingGC(name string) {
	if err := os.Remove(s.pendingGCMarkerPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Warn("remove pending-gc marker failed", "namespace", name, "error", err)
	}
}

func (s *Service) hasPendingGC(name string) bool {
	_, err := os.Stat(s.pendingGCMarkerPath(name))
	if err == nil {
		return true
	}
	if !errors.Is(err, os.ErrNotExist) {
		s.log.Warn("inspect pending-gc marker failed", "namespace", name, "error", err)
	}
	return false
}

func appendResultError(current, add string) string {
	if add == "" {
		return current
	}
	if current == "" {
		return add
	}
	return current + "; " + add
}

func (s *Service) recordCleanupRun(summary CleanupRunSummary) {
	copied := summary
	copied.Namespaces = append([]NamespaceCleanupResult{}, summary.Namespaces...)
	s.statusMu.Lock()
	s.lastCleanupRun = &copied
	s.statusMu.Unlock()
}

func (s *Service) cleanupStatus() CleanupStatusResponse {
	s.statusMu.RLock()
	var last *CleanupRunSummary
	if s.lastCleanupRun != nil {
		copied := *s.lastCleanupRun
		copied.Namespaces = append([]NamespaceCleanupResult{}, s.lastCleanupRun.Namespaces...)
		last = &copied
	}
	s.statusMu.RUnlock()

	return CleanupStatusResponse{
		Enabled:  s.cfg.Cleanup.IsEnabled(),
		Interval: s.cfg.Cleanup.EffectiveInterval().String(),
		Local: CleanupPolicyStatus{
			Days: s.cfg.Cleanup.Local.EffectiveDays(),
			Keep: s.cfg.Cleanup.Local.EffectiveKeep(config.DefaultCleanupKeepLocal),
		},
		Proxy: CleanupPolicyStatus{
			Days: s.cfg.Cleanup.Proxy.EffectiveDays(),
			Keep: s.cfg.Cleanup.Proxy.EffectiveKeep(config.DefaultCleanupKeepProxy),
		},
		LastRun: last,
	}
}

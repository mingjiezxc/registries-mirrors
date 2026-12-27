// Package admin implements rms's management listener: a small JSON API and an
// embedded single-page UI for inspecting cached content and manually deleting
// or garbage-collecting it.
//
// It is deliberately separate from the registry dispatcher: management routes
// are only reachable on the dedicated admin listener, never on the port that
// serves images. The listener defaults to loopback and any non-loopback bind
// requires credentials (enforced by config validation).
package admin

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/watsons/rms/internal/config"
	"github.com/watsons/rms/internal/gate"
	"github.com/watsons/rms/internal/namespace"
	"github.com/watsons/rms/internal/tagmeta"
)

//go:embed static/*
var staticFiles embed.FS

// contentSecurityPolicy locks the embedded UI to its own assets: no inline
// scripts or styles, no external requests.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// Service is the http.Handler of the management listener.
type Service struct {
	cfg   *config.Config
	table *namespace.Table
	log   *slog.Logger
	gate  *gate.Gate
	tags  *tagmeta.Store

	// mu serialises destructive operations and GC. TryLock makes a concurrent
	// mutation fail fast with 409 instead of queueing behind a long GC.
	mu sync.Mutex
	// statusMu guards the last scheduled cleanup result; it is separate from mu
	// so status reads never wait behind a long sweep or GC.
	statusMu       sync.RWMutex
	lastCleanupRun *CleanupRunSummary

	username    string
	password    string
	authEnabled bool
}

// New builds the management service.
func New(cfg *config.Config, table *namespace.Table, log *slog.Logger, contentGate *gate.Gate, tags *tagmeta.Store) *Service {
	if log == nil {
		log = slog.Default()
	}
	if contentGate == nil {
		contentGate = gate.New()
	}
	if tags == nil {
		tags = tagmeta.New(cfg.Storage.Root)
	}
	user := strings.TrimSpace(cfg.Admin.Username)
	pass := cfg.Admin.Password
	return &Service{
		cfg:         cfg,
		table:       table,
		log:         log,
		gate:        contentGate,
		tags:        tags,
		username:    user,
		password:    pass,
		authEnabled: user != "" && pass != "",
	}
}

// ServeHTTP implements http.Handler.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")

	// Without credentials the admin listener is loopback-only. Requiring a
	// loopback Host header stops a DNS-rebinding page from reaching it under
	// its own hostname (which would look same-origin to the browser).
	if !s.authEnabled && !s.loopbackHostAllowed(r.Host) {
		writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "host is not allowed on the unauthenticated management listener")
		return
	}
	// A browser sends Origin on state-changing requests. Requiring it to match
	// the Host rejects cross-origin requests that would otherwise look
	// same-origin after DNS rebinding or through a misconfigured proxy.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "cross-origin request refused")
			return
		}
	}

	operator := "anonymous"
	if s.authEnabled {
		user, pass, ok := r.BasicAuth()
		// Compare both fields without short-circuiting so a wrong username and
		// a wrong password cost the same.
		userOK := subtle.ConstantTimeCompare([]byte(user), []byte(s.username)) == 1
		passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(s.password)) == 1
		if !ok || !userOK || !passOK {
			w.Header().Set("WWW-Authenticate", `Basic realm="rms-admin"`)
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
			return
		}
		operator = user
	}

	switch r.URL.Path {
	case "/", "/index.html":
		s.serveAsset(w, r, "static/index.html", "text/html; charset=utf-8")
	case "/assets/app.js":
		s.serveAsset(w, r, "static/app.js", "text/javascript; charset=utf-8")
	case "/assets/style.css":
		s.serveAsset(w, r, "static/style.css", "text/css; charset=utf-8")
	case "/favicon.ico":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "/api/overview":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		s.handleOverview(w, r)
	case "/api/repositories":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		s.handleRepositories(w, r)
	case "/api/tags":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		s.handleTags(w, r)
	case "/api/tags/cleanup":
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		s.handleCleanup(w, r, operator)
	case "/api/cleanup/status":
		if !requireMethod(w, r, http.MethodGet) {
			return
		}
		s.handleCleanupStatus(w, r)
	case "/api/delete":
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		s.handleDelete(w, r, operator)
	case "/api/gc":
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		s.handleGC(w, r, operator)
	default:
		writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "unknown management path")
	}
}

func (s *Service) handleCleanupStatus(w http.ResponseWriter, r *http.Request) {
	_ = r
	writeJSON(w, http.StatusOK, s.cleanupStatus())
}

func (s *Service) serveAsset(w http.ResponseWriter, r *http.Request, name, contentType string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	body, err := staticFiles.ReadFile(name)
	if err != nil {
		s.log.Error("admin asset missing", "asset", name, "error", err)
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "management page unavailable")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
	if name == "static/index.html" {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Service) handleOverview(w http.ResponseWriter, r *http.Request) {
	_ = r
	s.gate.RLock()
	defer s.gate.RUnlock()
	out, err := s.overview()
	if err != nil {
		s.handleOperationError(w, err, "overview")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type repositoriesResponse struct {
	Namespace    string   `json:"namespace"`
	Repositories []string `json:"repositories"`
}

func (s *Service) handleRepositories(w http.ResponseWriter, r *http.Request) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	ns := r.URL.Query().Get("namespace")
	repos, err := s.listRepositories(ns)
	if err != nil {
		s.handleOperationError(w, err, "list repositories")
		return
	}
	writeJSON(w, http.StatusOK, repositoriesResponse{Namespace: ns, Repositories: repos})
}

type tagsResponse struct {
	Namespace  string      `json:"namespace"`
	Repository string      `json:"repository"`
	Tags       []string    `json:"tags"`
	TagDetails []tagTiming `json:"tag_details"`
}

// tagTiming is the timestamp view of one tag. Missing timestamps are null so
// the UI can distinguish "never pulled" from a real date.
type tagTiming struct {
	Tag          string     `json:"tag"`
	PushedAt     *time.Time `json:"pushed_at"`
	LastPulledAt *time.Time `json:"last_pulled_at"`
}

func (s *Service) handleTags(w http.ResponseWriter, r *http.Request) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	ns := r.URL.Query().Get("namespace")
	repo := r.URL.Query().Get("repo")
	tags, err := s.listTags(r.Context(), ns, repo)
	if err != nil {
		s.handleOperationError(w, err, "list tags")
		return
	}
	details := make([]tagTiming, 0, len(tags))
	for _, tag := range tags {
		info, err := s.tags.Lookup(ns, repo, tag)
		if err != nil {
			s.handleOperationError(w, err, "list tag metadata")
			return
		}
		if info.Corrupt {
			s.log.Warn("corrupt tag metadata; falling back to tag link",
				"namespace", ns, "repository", repo, "tag", tag)
		}
		details = append(details, timingOf(info))
	}
	writeJSON(w, http.StatusOK, tagsResponse{
		Namespace:  ns,
		Repository: repo,
		Tags:       tags,
		TagDetails: details,
	})
}

func timingOf(info tagmeta.Info) tagTiming {
	return tagTiming{
		Tag:          info.Tag,
		PushedAt:     timePtr(info.PushedAt),
		LastPulledAt: timePtr(info.LastPulledAt),
	}
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

const (
	maxCleanupDays = 36500
	maxCleanupKeep = 100000
)

type cleanupRequest struct {
	Namespace  string `json:"namespace"`
	Repository string `json:"repository"`
	Days       int    `json:"days"`
	Keep       int    `json:"keep"`
	DryRun     bool   `json:"dry_run"`
	Confirm    bool   `json:"confirm"`
}

type cleanupCandidate struct {
	tagTiming
	ReferenceAt *time.Time `json:"reference_at"`
}

type cleanupFailure struct {
	Tag   string `json:"tag"`
	Error string `json:"error"`
}

type cleanupResponse struct {
	Namespace  string             `json:"namespace"`
	Repository string             `json:"repository"`
	Days       int                `json:"days"`
	Keep       int                `json:"keep"`
	DryRun     bool               `json:"dry_run"`
	Candidates []cleanupCandidate `json:"candidates"`
	Deleted    []cleanupCandidate `json:"deleted"`
	Failed     []cleanupFailure   `json:"failed"`
	FreedBytes int64              `json:"freed_bytes"`
	GC         *GCStats           `json:"gc,omitempty"`
}

func (s *Service) handleCleanup(w http.ResponseWriter, r *http.Request, operator string) {
	var req cleanupRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	if !req.DryRun && !req.Confirm {
		writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST", "confirm must be true unless dry_run is true")
		return
	}
	if req.Days < 1 || req.Days > maxCleanupDays {
		writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST",
			fmt.Sprintf("days must be between 1 and %d", maxCleanupDays))
		return
	}
	if req.Keep < 0 || req.Keep > maxCleanupKeep {
		writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST",
			fmt.Sprintf("keep must be between 0 and %d", maxCleanupKeep))
		return
	}
	if !s.mu.TryLock() {
		writeAPIError(w, http.StatusConflict, "BUSY", "another management operation is in progress")
		return
	}
	defer s.mu.Unlock()
	if err := s.gate.LockContext(r.Context()); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "operation canceled before it started")
		return
	}
	defer s.gate.Unlock()

	out, err := s.cleanupTags(r.Context(), req)
	if err != nil {
		s.log.Warn("admin tag cleanup failed",
			"operator", operator, "namespace", req.Namespace, "repository", req.Repository, "error", err)
		s.handleOperationError(w, err, "clean up tags")
		return
	}
	s.log.Info("admin tag cleanup",
		"operator", operator,
		"namespace", req.Namespace,
		"repository", req.Repository,
		"days", req.Days,
		"keep", req.Keep,
		"dry_run", req.DryRun,
		"candidates", len(out.Candidates),
		"deleted", len(out.Deleted),
		"failed", len(out.Failed),
		"freed_bytes", out.FreedBytes,
	)
	writeJSON(w, http.StatusOK, out)
}

type deleteRequest struct {
	Scope            string `json:"scope"`
	Namespace        string `json:"namespace"`
	Repository       string `json:"repository"`
	Tag              string `json:"tag"`
	Confirm          bool   `json:"confirm"`
	ConfirmNamespace string `json:"confirm_namespace"`
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request, operator string) {
	var req deleteRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	if !req.Confirm {
		writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST", "confirm must be true")
		return
	}
	if !s.mu.TryLock() {
		writeAPIError(w, http.StatusConflict, "BUSY", "another management operation is in progress")
		return
	}
	defer s.mu.Unlock()
	if err := s.gate.LockContext(r.Context()); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "operation canceled before it started")
		return
	}
	defer s.gate.Unlock()

	var (
		resp DeleteResponse
		err  error
	)
	switch req.Scope {
	case "tag":
		resp, err = s.deleteTag(r.Context(), req.Namespace, req.Repository, req.Tag)
	case "repository":
		resp, err = s.deleteRepository(r.Context(), req.Namespace, req.Repository)
	case "namespace":
		if req.ConfirmNamespace != req.Namespace {
			writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST", "confirm_namespace must equal the namespace name")
			return
		}
		resp, err = s.clearNamespace(r.Context(), req.Namespace)
	default:
		writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST", `scope must be "tag", "repository" or "namespace"`)
		return
	}
	if err != nil {
		s.log.Warn("admin delete failed",
			"operator", operator,
			"scope", req.Scope,
			"namespace", req.Namespace,
			"repository", req.Repository,
			"tag", req.Tag,
			"error", err,
		)
		s.handleOperationError(w, err, "delete "+req.Scope)
		return
	}

	gcErr := ""
	if resp.GC != nil {
		gcErr = resp.GC.Error
	}
	s.log.Info("admin delete",
		"operator", operator,
		"scope", resp.Scope,
		"namespace", resp.Namespace,
		"repository", resp.Repository,
		"tag", resp.Tag,
		"freed_bytes", resp.FreedBytes,
		"gc_error", gcErr,
	)
	writeJSON(w, http.StatusOK, resp)
}

type gcRequest struct {
	Namespace string `json:"namespace"`
	DryRun    bool   `json:"dry_run"`
}

type gcResponse struct {
	DryRun  bool      `json:"dry_run"`
	Results []GCStats `json:"results"`
}

func (s *Service) handleGC(w http.ResponseWriter, r *http.Request, operator string) {
	var req gcRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeDecodeError(w, err)
		return
	}
	if !s.mu.TryLock() {
		writeAPIError(w, http.StatusConflict, "BUSY", "another management operation is in progress")
		return
	}
	defer s.mu.Unlock()
	if err := s.gate.LockContext(r.Context()); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "operation canceled before it started")
		return
	}
	defer s.gate.Unlock()

	targets, err := s.gcTargets(req.Namespace)
	if err != nil {
		s.handleOperationError(w, err, "gc")
		return
	}

	results := make([]GCStats, 0, len(targets))
	freed := int64(0)
	for _, name := range targets {
		stats := s.gcNamespace(r.Context(), name, req.DryRun)
		results = append(results, stats)
		freed += stats.FreedBytes
		if stats.Error != "" {
			s.log.Warn("admin gc failed",
				"operator", operator, "namespace", name, "dry_run", req.DryRun, "error", stats.Error)
		}
	}
	s.log.Info("admin gc",
		"operator", operator,
		"namespaces", strings.Join(targets, ","),
		"dry_run", req.DryRun,
		"freed_bytes", freed,
	)
	writeJSON(w, http.StatusOK, gcResponse{DryRun: req.DryRun, Results: results})
}

func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeAPIError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
	return false
}

// loopbackHostAllowed reports whether hostHeader is a loopback host with the
// configured management port. The port is required when the listener is not on
// port 80, because browsers include it in Host.
func (s *Service) loopbackHostAllowed(hostHeader string) bool {
	host, port, err := net.SplitHostPort(hostHeader)
	if err != nil {
		host = hostHeader
		port = ""
	}
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	_, listenPort, err := net.SplitHostPort(s.cfg.Admin.Listen)
	if err != nil {
		return false
	}
	if port == "" {
		return listenPort == "80"
	}
	return port == listenPort
}

// errUnsupportedMediaType marks a mutation whose body is not JSON.
var errUnsupportedMediaType = errors.New("Content-Type must be application/json")

// decodeJSON reads a single bounded JSON object. Requiring application/json
// means a cross-site HTML form cannot trigger a destructive action: forms can
// only send urlencoded/multipart/text bodies, and the admin listener sends no
// CORS headers.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return errUnsupportedMediaType
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	if errors.Is(err, errUnsupportedMediaType) {
		writeAPIError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", err.Error())
		return
	}
	writeAPIError(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
}

// apiError is an error that carries the HTTP status and machine code to
// return; any other error is reported as a 500.
type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string { return e.message }

func badRequest(message string) error {
	return &apiError{status: http.StatusBadRequest, code: "BAD_REQUEST", message: message}
}

func notFound(message string) error {
	return &apiError{status: http.StatusNotFound, code: "NOT_FOUND", message: message}
}

func (s *Service) handleOperationError(w http.ResponseWriter, err error, action string) {
	var ae *apiError
	if errors.As(err, &ae) {
		writeAPIError(w, ae.status, ae.code, ae.message)
		return
	}
	s.log.Error("admin operation failed", "action", action, "error", err)
	writeAPIError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
}

type apiErrorEnvelope struct {
	Error apiErrorBody `json:"error"`
}

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiErrorEnvelope{Error: apiErrorBody{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

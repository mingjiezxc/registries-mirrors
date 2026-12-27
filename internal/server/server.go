package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/watsons/rms/internal/auth"
	"github.com/watsons/rms/internal/namespace"
	"github.com/watsons/rms/internal/registry"
)

// ErrNoListeners is returned when no listener could be bound.
var ErrNoListeners = errors.New("no listener could be bound")

// bound pairs a listening socket with the HTTP server serving it.
type bound struct {
	ln  net.Listener
	srv *http.Server
	// label names the socket in logs, errors and startup output: the registry
	// address for the primary listener, "<metrics>" for the metrics socket.
	label string
}

// Listen binds the registry listener and, when configured, the metrics
// listener, without serving: a port conflict or an unusable bind address is
// reported before the process starts serving.
//
// The metrics listener is separate from the registry listener on purpose:
// scraping endpoints and pprof must not be exposed on the port that serves
// images.
//
// There is exactly one registry listener. Namespaces are carried by the request
// path, and unqualified requests are decided by the selector, so the extra
// per-namespace sockets are gone.
func (s *Server) Listen() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var errs []error

	addr := s.cfg.Server.Listen
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		errs = append(errs, fmt.Errorf("listen %s: %w", addr, err))
	} else {
		s.bound = append(s.bound, bound{
			ln:    ln,
			label: addr,
			srv: &http.Server{
				Handler:           s.Handler(""),
				ReadHeaderTimeout: 30 * time.Second,
				// ReadTimeout and WriteTimeout default to zero because a layer
				// push can outlive any sane fixed timeout.
				ReadTimeout:  s.cfg.Server.ReadTimeout.Std(),
				WriteTimeout: s.cfg.Server.WriteTimeout.Std(),
				IdleTimeout:  2 * time.Minute,
			},
		})

		s.log.Info("listening", "addr", ln.Addr().String(), "purpose", "registry")
	}

	if s.metricsHandler() != nil && s.cfg.Observability.Metrics.Listen != "" {
		maddr := s.cfg.Observability.Metrics.Listen
		mln, err := net.Listen("tcp", maddr)
		if err != nil {
			errs = append(errs, fmt.Errorf("listen %s (metrics): %w", maddr, err))
		} else {
			s.bound = append(s.bound, bound{
				ln:    mln,
				label: metricsLabel,
				srv: &http.Server{
					Handler:           s.metricsHandler(),
					ReadHeaderTimeout: 10 * time.Second,
					IdleTimeout:       time.Minute,
				},
			})
			s.log.Info("listening", "addr", mln.Addr().String(), "purpose", "metrics")
		}
	}

	// The management listener is best-effort: a port conflict or bind error
	// must not make the registry listener fail to start. The error is logged
	// loudly and the UI is simply unavailable until the operator fixes it.
	if s.admin != nil && s.cfg.Admin.IsEnabled() && s.cfg.Admin.Listen != "" {
		aaddr := s.cfg.Admin.Listen
		aln, err := net.Listen("tcp", aaddr)
		if err != nil {
			s.log.Error("admin listener unavailable; management UI disabled", "addr", aaddr, "error", err)
		} else {
			s.bound = append(s.bound, bound{
				ln:    aln,
				label: adminLabel,
				srv: &http.Server{
					Handler:           s.admin,
					ReadHeaderTimeout: 10 * time.Second,
					IdleTimeout:       time.Minute,
				},
			})
			s.log.Info("listening", "addr", aln.Addr().String(), "purpose", "admin")
		}
	}

	if len(s.bound) == 0 {
		if len(errs) > 0 {
			return errors.Join(errs...)
		}
		return ErrNoListeners
	}
	return errors.Join(errs...)
}

// metricsLabel names the metrics socket.
const metricsLabel = "<metrics>"

// adminLabel names the management socket.
const adminLabel = "<admin>"

// metricsHandler builds the dedicated metrics/pprof listener handler.
//
// The observability handler owns its own routing (it also serves the embedded
// registry's series), so it is installed as the catch-all rather than being
// wrapped in a second mux that would only know about the metrics path.
func (s *Server) metricsHandler() http.Handler {
	metrics := s.obs.Metrics
	pprofHandler := s.obs.Pprof

	if metrics == nil && pprofHandler == nil {
		return nil
	}
	if pprofHandler == nil {
		return metrics
	}

	mux := http.NewServeMux()
	mux.Handle("/debug/pprof/", pprofHandler)
	if metrics != nil {
		mux.Handle("/", metrics)
	}
	return mux
}

// Addrs returns the bound listener addresses, for tests and startup logs.
func (s *Server) Addrs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.bound))
	for _, b := range s.bound {
		out = append(out, b.ln.Addr().String())
	}
	return out
}

// Serve blocks until ctx is cancelled or a listener fails.
func (s *Server) Serve(ctx context.Context) error {
	s.mu.Lock()
	bs := make([]bound, len(s.bound))
	copy(bs, s.bound)
	s.mu.Unlock()

	if len(bs) == 0 {
		return ErrNoListeners
	}

	// The periodic cleanup policy is independent of the admin listener: run it
	// whenever the management service supports it, even if admin.enabled is
	// false. A derived context lets Serve stop the scheduler before returning.
	schedCtx, cancelSched := context.WithCancel(ctx)
	var schedDone <-chan struct{}
	if runner, ok := s.admin.(interface{ StartRetention(context.Context) }); ok && s.cfg.Cleanup.IsEnabled() {
		done := make(chan struct{})
		schedDone = done
		go func() {
			defer close(done)
			runner.StartRetention(schedCtx)
		}()
	}
	// The content gate's write lock is not interruptible while waiting, so do
	// not wait indefinitely for a scheduler blocked behind a long request.
	// Shutdown proceeds with its own graceful timeout; the scheduler is only
	// waited on until that same deadline.
	waitScheduler := func(shutdownCtx context.Context) {
		if schedDone == nil {
			return
		}
		select {
		case <-schedDone:
		case <-shutdownCtx.Done():
			s.log.Warn("cleanup scheduler did not stop before shutdown deadline")
		}
	}
	defer cancelSched()

	errCh := make(chan error, len(bs))
	for _, b := range bs {
		go func(b bound) {
			err := b.srv.Serve(b.ln)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("serve %s: %w", b.label, err)
				return
			}
			errCh <- nil
		}(b)
	}

	select {
	case <-ctx.Done():
		cancelSched()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.Server.GracefulShutdown.Std())
		defer cancel()
		shutdownErr := s.Shutdown(shutdownCtx)
		waitScheduler(shutdownCtx)
		return shutdownErr
	case err := <-errCh:
		cancelSched()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.Server.GracefulShutdown.Std())
		defer cancel()
		if err != nil {
			_ = s.Shutdown(shutdownCtx)
		}
		waitScheduler(shutdownCtx)
		return err
	}
}

// Shutdown stops the HTTP servers and the namespace engines.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	bs := make([]bound, len(s.bound))
	copy(bs, s.bound)
	s.mu.Unlock()

	var errs []error
	for _, b := range bs {
		if err := b.srv.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown %s: %w", b.label, err))
		}
	}
	if err := s.mgr.Shutdown(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Auth returns the authenticator so callers can report or reload it.
func (s *Server) Auth() *auth.Authenticator { return s.auth }

// Manager returns the namespace engine manager.
func (s *Server) Manager() *registry.Manager { return s.mgr }

// Table returns the routing table.
func (s *Server) Table() *namespace.Table { return s.table }

// Package server implements the sync server HTTP API, archive ingest, and
// operations read endpoints.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

// Version is the server/protocol release reported by diagnostics.
const Version = "v0.0.1"

// Server owns the archive, index, state, and HTTP routes.
type Server struct {
	cfgMu    sync.RWMutex
	cfg      Config
	reloadMu sync.Mutex

	// Pull target lifecycle. pullMu guards the generation fields below; pullOpMu
	// serializes starting/stopping/reconciling pull generations so reloads and
	// shutdown cannot leak goroutines or race each other.
	pullMu         sync.Mutex
	pullOpMu       sync.Mutex
	pullActive     bool
	pullRootCtx    context.Context
	pullRootCancel context.CancelFunc
	pullCancel     context.CancelFunc
	pullWait       func()

	repo *archive.Repo
	idx  *index.Index
	st   *state.State
	mux  *http.ServeMux
}

type contextKey int

const machineIDKey contextKey = iota

// New opens the archive, index, and state stores under cfg.DataDir, ensures
// every configured pull target has a machine record, and builds the router.
func validateConfig(cfg Config) error {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return fmt.Errorf("data_dir must not be empty")
	}
	if strings.TrimSpace(cfg.APIToken) == "" {
		return fmt.Errorf("api_token must not be empty")
	}
	for i, target := range cfg.PullTargets {
		if strings.TrimSpace(target.Name) == "" {
			return fmt.Errorf("pull target %d: name must not be empty", i)
		}
		if strings.TrimSpace(target.URL) == "" {
			return fmt.Errorf("pull target %q: url must not be empty", target.Name)
		}
	}
	return nil
}

func New(cfg Config) (*Server, error) {
	cfg = normalizeConfig(cfg)
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	repo, err := archive.Open(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	idx, err := index.Open(filepath.Join(cfg.DataDir, "index.db"))
	if err != nil {
		return nil, fmt.Errorf("open index: %w", err)
	}
	st, err := state.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		_ = idx.Close()
		return nil, fmt.Errorf("open state: %w", err)
	}
	for _, target := range cfg.PullTargets {
		if _, err := st.BindPullTarget(target.Name, target.MachineID); err != nil {
			_ = idx.Close()
			_ = st.Close()
			return nil, fmt.Errorf("bind pull target %q: %w", target.Name, err)
		}
	}

	s := &Server{
		cfg:  cfg,
		repo: repo,
		idx:  idx,
		st:   st,
		mux:  http.NewServeMux(),
	}
	s.routes()
	return s, nil
}

// Close releases the index and state database handles.
func (s *Server) Close() error {
	var firstErr error
	if s.idx != nil {
		if err := s.idx.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.st != nil {
		if err := s.st.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// apiErrorJSONWriter rewrites the standard library mux's plain-text 404/405
// responses under /api/ into JSON error envelopes, while leaving handlers that
// already wrote JSON untouched.
type apiErrorJSONWriter struct {
	http.ResponseWriter
	path        string
	intercepted bool
}

func (w *apiErrorJSONWriter) WriteHeader(status int) {
	if !w.intercepted &&
		strings.HasPrefix(w.path, "/api/") &&
		(status == http.StatusNotFound || status == http.StatusMethodNotAllowed) &&
		!strings.HasPrefix(strings.ToLower(w.Header().Get("Content-Type")), "application/json") {
		w.intercepted = true
		msg := "not found"
		if status == http.StatusMethodNotAllowed {
			msg = "method not allowed"
		}
		body, _ := json.Marshal(errorResponse{Error: msg})
		body = append(body, '\n')
		w.Header().Set("Content-Type", "application/json")
		w.Header().Del("Content-Length")
		w.ResponseWriter.WriteHeader(status)
		_, _ = w.ResponseWriter.Write(body)
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *apiErrorJSONWriter) Write(p []byte) (int, error) {
	if w.intercepted {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w *apiErrorJSONWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Handler returns the server's HTTP handler.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			s.mux.ServeHTTP(&apiErrorJSONWriter{ResponseWriter: w, path: r.URL.Path}, r)
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handleUI)
	s.mux.HandleFunc("POST /api/v1/ingest", s.requireAgent(s.handleIngest))
	s.mux.HandleFunc("POST /api/v1/deletions", s.requireAgent(s.handleDeletion))
	s.mux.HandleFunc("GET /api/v1/machines", s.requireOps(s.handleMachines))
	s.mux.HandleFunc("POST /api/v1/machines/{ref}/rename", s.requireOps(s.handleRenameMachine))
	s.mux.HandleFunc("GET /api/v1/agent/state", s.requireAgent(s.handleAgentState))
	s.mux.HandleFunc("GET /api/v1/sessions", s.requireOps(s.handleSessions))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}", s.requireOps(s.handleSession))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/raw", s.requireOps(s.handleSessionRaw))
	s.mux.HandleFunc("GET /api/v1/search", s.requireOps(s.handleSearch))
	s.mux.HandleFunc("GET /api/v1/stats", s.requireOps(s.handleStats))
	s.mux.HandleFunc("POST /api/v1/restores", s.requireOps(s.handleRestores))
	s.mux.HandleFunc("/mcp", s.requireOps(s.mcpHandler().ServeHTTP))
}

// Config returns a copy of the server's current configuration.
func (s *Server) Config() Config {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	cfg := s.cfg
	cfg.PullTargets = append([]PullTarget(nil), s.cfg.PullTargets...)
	return cfg
}

// ReloadFromFile reloads pull_targets from path while the server is running.
// Immutable fields (addr, data_dir, api_token) must not change. New targets are
// validated and bound in state before the old target goroutines are stopped.
func (s *Server) ReloadFromFile(path string) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	newCfg, err := LoadConfig(path)
	if err != nil {
		return err
	}
	if err := validateConfig(newCfg); err != nil {
		return err
	}

	s.cfgMu.RLock()
	oldAddr, oldDataDir, oldToken := s.cfg.Addr, s.cfg.DataDir, s.cfg.APIToken
	s.cfgMu.RUnlock()
	if strings.TrimSpace(newCfg.Addr) != strings.TrimSpace(oldAddr) {
		return fmt.Errorf("reload: addr is immutable (current %q, new %q)", oldAddr, newCfg.Addr)
	}
	if filepath.Clean(strings.TrimSpace(newCfg.DataDir)) != filepath.Clean(strings.TrimSpace(oldDataDir)) {
		return fmt.Errorf("reload: data_dir is immutable (current %q, new %q)", oldDataDir, newCfg.DataDir)
	}
	if newCfg.APIToken != oldToken {
		return fmt.Errorf("reload: api_token is immutable")
	}

	for _, target := range newCfg.PullTargets {
		if _, err := s.st.BindPullTarget(target.Name, target.MachineID); err != nil {
			return fmt.Errorf("reload: bind pull target %q: %w", target.Name, err)
		}
	}

	s.cfgMu.Lock()
	s.cfg.PullTargets = append([]PullTarget(nil), newCfg.PullTargets...)
	s.cfgMu.Unlock()

	s.reconcilePullers()
	return nil
}

// Run listens on cfg.Addr, starts the pull schedulers, and serves until ctx
// is canceled.
func (s *Server) Run(ctx context.Context) error {
	s.cfgMu.RLock()
	addr := s.cfg.Addr
	s.cfgMu.RUnlock()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	pullRootCtx, cancelRoot := context.WithCancel(ctx)
	s.pullMu.Lock()
	s.pullActive = true
	s.pullRootCtx = pullRootCtx
	s.pullRootCancel = cancelRoot
	s.pullMu.Unlock()
	s.reconcilePullers()
	err = s.Serve(ctx, ln)
	s.stopPullers()
	return err
}

// Serve serves the handler on ln until ctx is canceled, then gracefully shuts
// down and returns nil.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return fmt.Errorf("serve: nil listener")
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr := srv.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			_ = srv.Close()
		}
		serveErr := <-errCh
		if shutdownErr != nil {
			return fmt.Errorf("shutdown server: %w", shutdownErr)
		}
		return serveErr
	case err := <-errCh:
		return err
	}
}

func bearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

func (s *Server) validOpsToken(token string) bool {
	s.cfgMu.RLock()
	apiToken := s.cfg.APIToken
	s.cfgMu.RUnlock()
	if token == "" || apiToken == "" {
		return false
	}
	got := sha256.Sum256([]byte(token))
	want := sha256.Sum256([]byte(apiToken))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

func (s *Server) requireOps(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validOpsToken(bearerToken(r)) {
			writeError(w, http.StatusUnauthorized, "invalid or missing api token")
			return
		}
		next(w, r)
	}
}

func (s *Server) requireAgent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearerToken(r)
		if token == "" {
			writeError(w, http.StatusUnauthorized, "missing agent token")
			return
		}
		machineID, ok, err := s.st.VerifyAgentToken(token)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok {
			writeError(w, http.StatusUnauthorized, "invalid agent token")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), machineIDKey, machineID)))
	}
}

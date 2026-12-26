// Package server implements the sync server HTTP API, archive ingest, and
// operations read endpoints.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aj002Th/opencode-session-sync/internal/archive"
	"github.com/Aj002Th/opencode-session-sync/internal/index"
	"github.com/Aj002Th/opencode-session-sync/internal/state"
)

// Server owns the archive, index, state, and HTTP routes.
type Server struct {
	cfg     Config
	repo    *archive.Repo
	idx     *index.Index
	st      *state.State
	mux     *http.ServeMux
	httpSrv *http.Server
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

// Handler returns the server's HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handleUI)
	s.mux.HandleFunc("POST /api/v1/ingest", s.requireAgent(s.handleIngest))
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

// Run listens on cfg.Addr, starts the pull schedulers, and serves until ctx
// is canceled.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.cfg.Addr, err)
	}
	pullCtx, cancelPulls := context.WithCancel(ctx)
	waitPulls := s.startPullers(pullCtx)
	err = s.Serve(ctx, ln)
	cancelPulls()
	waitPulls()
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
	s.httpSrv = srv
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
	if token == "" || s.cfg.APIToken == "" {
		return false
	}
	got := sha256.Sum256([]byte(token))
	want := sha256.Sum256([]byte(s.cfg.APIToken))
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

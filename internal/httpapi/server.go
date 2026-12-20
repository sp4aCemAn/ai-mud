// Package httpapi is the web interface for the MUD.
// Health/metadata endpoints plus the tool-call surface the AI harness
// and operators drive: spawn/despawn world content, announce.
package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/sp4aceman/ai-mud/internal/game"
)

// DefaultListenAddr is loopback-only so the admin API is never exposed
// publicly unless an operator explicitly opts in via AIMUD_HTTP_ADDR.
const DefaultListenAddr = "127.0.0.1:8081"

// Config controls the HTTP admin server.
//
// Addr is the listen address (env AIMUD_HTTP_ADDR, default 127.0.0.1:8081).
// AdminToken is the bearer token required on /api/* (env AIMUD_ADMIN_TOKEN).
// When AdminToken is empty the admin routes fail closed with 503 and only
// /healthz is served.
type Config struct {
	Addr       string
	AdminToken string
}

// DefaultConfig reads env configuration. Missing AIMUD_ADMIN_TOKEN leaves
// AdminToken empty (fail-closed /api/* 503); never log or persist it.
func DefaultConfig() Config {
	addr := strings.TrimSpace(os.Getenv("AIMUD_HTTP_ADDR"))
	if addr == "" {
		addr = DefaultListenAddr
	}
	return Config{
		Addr:       addr,
		AdminToken: strings.TrimSpace(os.Getenv("AIMUD_ADMIN_TOKEN")),
	}
}

// NewRouter builds the default router from env configuration (see
// NewRouterWithConfig). Kept for callers that only need env defaults.
func NewRouter(gs *game.Server) http.Handler {
	return NewRouterWithConfig(gs, DefaultConfig())
}

// NewRouterWithConfig serves: /healthz (open) plus the tool routes under
// /api/* (bearer-token protected, fail-closed 503 when no token is
// configured). The game server is injected (nil → /api/* 503; health
// still served). Request logging records method/path/status only — never
// headers or tokens.
func NewRouterWithConfig(gs *game.Server, cfg Config) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok\n"))
	})

	mux.Handle("/api/", requireAdminToken(cfg.AdminToken, apiHandler(gs)))

	return logRequests(mux)
}

func apiHandler(gs *game.Server) http.Handler {
	if gs == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			failJSON(w, &httpStatusError{http.StatusServiceUnavailable, "game server unavailable"})
		})
	}
	return toolRoutes(gs)
}

// requireAdminToken enforces Authorization: Bearer <token> on /api/*.
// With no configured token the API fails closed with 503. Token
// comparison hashes both sides to a fixed length and uses
// subtle.ConstantTimeCompare so neither contents nor length leak.
func requireAdminToken(token string, next http.Handler) http.Handler {
	want := strings.TrimSpace(token)
	wantHash := sha256.Sum256([]byte(want))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want == "" {
			failJSON(w, &httpStatusError{http.StatusServiceUnavailable, "admin api disabled: AIMUD_ADMIN_TOKEN is not configured"})
			return
		}
		got, ok := bearerToken(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ai-mud-admin"`)
			failJSON(w, &httpStatusError{http.StatusUnauthorized, "unauthorized"})
			return
		}
		gotHash := sha256.Sum256([]byte(got))
		if subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ai-mud-admin"`)
			failJSON(w, &httpStatusError{http.StatusUnauthorized, "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// bearerToken parses a single Authorization: Bearer <token> header.
func bearerToken(r *http.Request) (string, bool) {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	tok := h[len(prefix):]
	if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
		return "", false
	}
	return tok, true
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// logRequests logs method, path, and status only. Authorization headers
// and query strings are intentionally omitted so tokens never reach logs.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		slog.Info("http request", "method", r.Method, "path", r.URL.Path, "status", status)
	})
}

const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 15 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 60 * time.Second
	maxHeaderBytes    = 1 << 20 // 1 MiB
)

func newServer(cfg Config, gs *game.Server) *http.Server {
	return &http.Server{
		Addr:              cfg.Addr,
		Handler:           NewRouterWithConfig(gs, cfg),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}
}

// Run starts the HTTP server and blocks until ctx is cancelled.
func Run(ctx context.Context, cfg Config, gs *game.Server) error {
	srv := newServer(cfg, gs)

	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.Error("http shutdown", "err", err)
		}
		close(done)
	}()

	if strings.TrimSpace(cfg.AdminToken) == "" {
		slog.Warn("admin api disabled: AIMUD_ADMIN_TOKEN is not configured; only /healthz is served")
	}
	slog.Info("http server listening", "addr", cfg.Addr, "tools", gs != nil, "admin_auth", strings.TrimSpace(cfg.AdminToken) != "")
	err := srv.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
		return err
	}
	<-done
	return nil
}

// Package smoketest is the thin framework shared by the stored smoke
// tests in this folder. A "smoke" here is a Go test that drives a LIVE
// running server (SSH-smokes stay expect-based; these are API-level:
// they target the tool endpoints and read back world state).
//
// Run against the container/domain (requires AIMUD_ADMIN_TOKEN, the
// same bearer token configured on the server):
//
//	GAME_SMOKE_URL=http://127.0.0.1:8081 AIMUD_ADMIN_TOKEN=... go test ./tests/smokes -count=1
//
// Without GAME_SMOKE_URL the suite runs against a STANDALONE in-process
// stack (game + httpapi, memory accounts) with a fixed W_SEED. Set
// GAME_SMOKE_LIVE_ONLY=1 to forbid that (CI-style: only deployed
// servers). Live mode fails loudly when the target is unreachable or
// the token is missing — it never silently skips into a false green.
package smoketest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sp4aceman/ai-mud/internal/game"
	"github.com/sp4aceman/ai-mud/internal/httpapi"
)

const (
	// testAdminToken is a fixed test-only bearer token for the standalone stack.
	testAdminToken = "smoke-test-admin-token"

	// standaloneWorldSeed matches the fixed seed used by the deterministic
	// game/UI tests (internal/game/testutil_test.go testWorldSeed). Pinning
	// W_SEED keeps standalone smoke worlds reproducible instead of
	// time-seeded.
	standaloneWorldSeed int64 = 20260909

	requestTimeout      = 10 * time.Second
	pingTimeout         = 15 * time.Second
	pingInterval        = 250 * time.Millisecond
	pingAttemptTimeout  = 3 * time.Second
	maxResponseBytes    = 4 << 20
	bodySnippetMaxBytes = 512
)

// Env hands each smoke a prebuilt client against a live or standalone server.
type Env struct {
	t      *testing.T
	base   string
	client *http.Client
	token  string
}

// New picks the target: a live deployed server when GAME_SMOKE_URL is
// set (the deployed-contract mode), or a standalone in-process stack
// otherwise. Set GAME_SMOKE_LIVE_ONLY=1 to forbid the standalone path.
//
// Live mode fails the test (never skips): an unreachable GAME_SMOKE_URL,
// GAME_SMOKE_LIVE_ONLY without a URL, or a missing AIMUD_ADMIN_TOKEN is
// an error, not a false green.
func New(t *testing.T) Env {
	t.Helper()
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("GAME_SMOKE_URL")), "/")
	liveOnly := envFlag("GAME_SMOKE_LIVE_ONLY")
	if base == "" {
		if liveOnly {
			t.Fatal("GAME_SMOKE_LIVE_ONLY is set but GAME_SMOKE_URL is empty — refusing to fall back to standalone")
		}
		return SpinStandalone(t)
	}
	if err := ping(base); err != nil {
		t.Fatalf("live smoke target %s is not reachable: %v", base, err)
	}
	token := strings.TrimSpace(os.Getenv("AIMUD_ADMIN_TOKEN"))
	if token == "" {
		t.Fatalf("live smoke target %s requires AIMUD_ADMIN_TOKEN (bearer token for /api/*)", base)
	}
	return Env{
		t:      t,
		base:   base,
		client: &http.Client{Timeout: requestTimeout},
		token:  token,
	}
}

// envFlag parses a boolean-ish environment variable. Clearly false
// values leave the flag off; any other non-empty value enables it.
func envFlag(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// ping waits briefly for /healthz (the smoke may race a fresh deploy).
// Connection errors and booting 5xx statuses are retried until the
// bounded deadline; non-5xx failures fail immediately. Every response
// body is read/closed and the final error includes the last status and
// body (or transport error) so failures are actionable.
func ping(base string) error {
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	url := strings.TrimRight(base, "/") + "/healthz"
	client := &http.Client{Timeout: pingAttemptTimeout}
	var lastErr error

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return fmt.Errorf("build healthz request %q: %w", url, err)
		}
		res, err := client.Do(req)
		if err != nil {
			if res != nil && res.Body != nil {
				_ = res.Body.Close()
			}
			if ctx.Err() != nil {
				if lastErr != nil {
					return fmt.Errorf("healthz %s not ready within %s: %v", base, pingTimeout, lastErr)
				}
				return fmt.Errorf("healthz %s: %w", base, ctx.Err())
			}
			lastErr = fmt.Errorf("GET %s: %w", url, err)
		} else {
			body, readErr := io.ReadAll(io.LimitReader(res.Body, 1024))
			closeErr := res.Body.Close()
			snippet := bodySnippet(body)
			switch {
			case readErr != nil:
				lastErr = fmt.Errorf("GET %s: read healthz body: %w", url, readErr)
			case closeErr != nil:
				lastErr = fmt.Errorf("GET %s: close healthz body: %w", url, closeErr)
			case res.StatusCode == http.StatusOK:
				return nil
			case res.StatusCode >= 500:
				lastErr = fmt.Errorf("GET %s: status %d body %q", url, res.StatusCode, snippet)
			default:
				return fmt.Errorf("GET %s: status %d body %q", url, res.StatusCode, snippet)
			}
		}

		timer := time.NewTimer(pingInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if lastErr != nil {
				return fmt.Errorf("healthz %s not ready within %s: %v", base, pingTimeout, lastErr)
			}
			return fmt.Errorf("healthz %s: %w", base, ctx.Err())
		case <-timer.C:
		}
	}
}

// WithT returns a copy of the environment whose failures report against
// t (used by subtest wrappers).
func (e Env) WithT(t *testing.T) Env {
	e.t = t
	return e
}

// Request performs one request and returns the status and raw response
// body without failing the test. It is used by cleanup and diagnostic
// helpers; Do/DoStatus wrap it with assertions.
func (e Env) Request(method, path string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal %s %s body: %w", method, path, err)
		}
		reader = bytes.NewReader(raw)
	}

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	url := strings.TrimRight(e.base, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("request %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if e.token != "" {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	client := e.client
	if client == nil {
		client = &http.Client{Timeout: requestTimeout}
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()

	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return res.StatusCode, data, fmt.Errorf("read response body: %w", err)
	}
	if len(data) > maxResponseBytes {
		return res.StatusCode, data[:maxResponseBytes], fmt.Errorf("response body exceeds %d bytes", maxResponseBytes)
	}
	return res.StatusCode, data, nil
}

// Do performs one request and DECODES the JSON reply into out (out may
// be nil). Fails the test on transport/non-2xx/bad JSON errors with the
// status and response body included in the message.
func (e Env) Do(method, path string, body any, out any) int {
	e.t.Helper()
	status, respBody, err := e.Request(method, path, body)
	if err != nil {
		e.t.Fatalf("%s %s: request failed: %v", method, path, err)
	}
	if status < 200 || status >= 300 {
		e.t.Fatalf("%s %s -> %d: %s", method, path, status, bodySnippet(respBody))
	}
	if out != nil {
		if err := decodeJSONBody(respBody, out); err != nil {
			e.t.Fatalf("%s %s -> %d: decode response: %v (body: %s)", method, path, status, err, bodySnippet(respBody))
		}
	}
	return status
}

// DoStatus performs one request and asserts a specific status (used
// when a 4xx reply is the expected contract). If out is non-nil the
// body is decoded as JSON, so callers can assert the {"error": ...}
// reason as well as the status.
func (e Env) DoStatus(method, path string, body any, out any, wantStatus int) int {
	e.t.Helper()
	status, respBody, err := e.Request(method, path, body)
	if err != nil {
		e.t.Fatalf("%s %s: request failed: %v", method, path, err)
	}
	if status != wantStatus {
		e.t.Fatalf("%s %s -> %d, expected %d: %s", method, path, status, wantStatus, bodySnippet(respBody))
	}
	if out != nil {
		if err := decodeJSONBody(respBody, out); err != nil {
			e.t.Fatalf("%s %s -> %d: decode response: %v (body: %s)", method, path, status, err, bodySnippet(respBody))
		}
	}
	return status
}

func decodeJSONBody(data []byte, out any) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty response body")
	}
	return json.Unmarshal(trimmed, out)
}

func bodySnippet(data []byte) string {
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "<empty body>"
	}
	if len(text) > bodySnippetMaxBytes {
		text = text[:bodySnippetMaxBytes] + "…"
	}
	return text
}

// Errorf is a direct alias so smokes read like normal tests.
func (e Env) Errorf(format string, args ...any) { e.t.Errorf(format, args...) }

// Log streams into the same logger the game server uses.
func (e Env) Log(format string, args ...any) {
	slog.Info("SLOW-SMOKE " + fmt.Sprintf(format, args...))
}

// SpinStandalone builds an Env around an in-process server stack:
// game.Server + httpapi (tool routes), no databases (memory accounts).
// It's the local fallback so the suite can run without Docker. The
// standalone world pins W_SEED to the same fixed seed as the deterministic
// game/UI tests instead of relying on a time-seeded world.
func SpinStandalone(t *testing.T) Env {
	t.Helper()
	t.Setenv("W_SEED", strconv.FormatInt(standaloneWorldSeed, 10))
	gs := game.NewServer()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("standalone listener: %v", err)
	}
	srv := &http.Server{
		Handler:           httpapi.NewRouterWithConfig(gs, httpapi.Config{AdminToken: testAdminToken}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			slog.Warn("standalone smoke server stopped", "err", err)
		}
	}()
	t.Cleanup(func() { _ = srv.Close() })

	return Env{
		t:      t,
		base:   "http://" + ln.Addr().String(),
		client: &http.Client{Timeout: requestTimeout},
		token:  testAdminToken,
	}
}

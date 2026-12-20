package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubServer answers all five OpenAI-compatible endpoints with minimal
// valid payloads so the client can be tested without a real LLM server.
func stubServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": "stub-model"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			if req["model"] == "" {
				t.Errorf("chat request missing model")
			}
			json.NewEncoder(w).Encode(map[string]any{
				"id": "chat-1",
				"choices": []map[string]any{{
					"index": 0,
					"message": map[string]string{
						"role": "assistant", "content": "the orc attacks",
					},
					"finish_reason": "stop",
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/completions":
			json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-1",
				"choices": []map[string]any{{"text": "you enter the crypt"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/responses":
			json.NewEncoder(w).Encode(map[string]any{
				"id": "resp-1", "status": "completed",
				"output": []map[string]any{{"type": "message"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/embeddings":
			json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"index": 0, "embedding": []float64{0.1, 0.2, 0.3}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	return NewClient(Config{BaseURL: baseURL + "/v1", Timeout: "5s", Model: "stub-model"})
}

func TestClientEndpoints(t *testing.T) {
	ctx := context.Background()
	c := newTestClient(t, stubServer(t).URL)

	models, err := c.Models(ctx)
	if err != nil || len(models) != 1 || models[0] != "stub-model" {
		t.Fatalf("Models: models=%v err=%v", models, err)
	}

	chat, err := c.ChatCompletion(ctx, ChatRequest{
		Model:    "stub-model",
		Messages: []ChatMessage{{Role: "user", Content: "what happens?"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if got := chat.Text(); got != "the orc attacks" {
		t.Errorf("chat text = %q", got)
	}

	cmpl, err := c.Completion(ctx, CompletionRequest{Model: "stub-model", Prompt: "you"})
	if err != nil || cmpl.Text() != "you enter the crypt" {
		t.Fatalf("Completion: text=%q err=%v", cmpl.Text(), err)
	}

	resp, err := c.Responses(ctx, ResponsesRequest{Model: "stub-model", Input: "hi"})
	if err != nil || resp.ID != "resp-1" || resp.Status != "completed" {
		t.Fatalf("Responses: %+v err=%v", resp, err)
	}

	emb, err := c.Embeddings(ctx, EmbeddingsRequest{Model: "stub-model", Input: []string{"tavern"}})
	if err != nil || len(emb.Data) != 1 || len(emb.Data[0].Embedding) != 3 {
		t.Fatalf("Embeddings: %+v err=%v", emb, err)
	}
}

func TestClientServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model not found", http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	_, err := c.Models(context.Background())
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("expected 404 error with body, got %v", err)
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig("../../configs/harness.yaml")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.BaseURL == "" || !cfg.Enabled {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestClientTemperatureZeroSerialized(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		_ = json.NewDecoder(r.Body).Decode(&got)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(srv.Close)

	c := NewClient(Config{BaseURL: srv.URL + "/v1", Timeout: "5s", Model: "stub-model"})
	if _, err := c.ChatCompletion(context.Background(), ChatRequest{
		Model:       "stub-model",
		Messages:    []ChatMessage{{Role: "user", Content: "hi"}},
		Temperature: 0,
		MaxTokens:   64,
	}); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	v, present := got["temperature"]
	if !present {
		t.Fatalf("temperature 0 must be present in request JSON: %v", got)
	}
	if f, ok := v.(float64); !ok || f != 0 {
		t.Fatalf("temperature = %v (%T), want 0", v, v)
	}
	if mt, ok := got["max_tokens"].(float64); !ok || mt != 64 {
		t.Fatalf("max_tokens = %v, want 64", got["max_tokens"])
	}
}

func TestClientTemperatureZeroOtherRequests(t *testing.T) {
	b, err := json.Marshal(CompletionRequest{Model: "m", Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"temperature":0`) {
		t.Fatalf("completion temperature 0 missing: %s", b)
	}
	b, err = json.Marshal(ResponsesRequest{Model: "m", Input: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"temperature":0`) {
		t.Fatalf("responses temperature 0 missing: %s", b)
	}
}

func TestClientUsageCaptured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"message":{"role":"assistant","content":"hi"}}],
			"usage":{"prompt_tokens":12,"completion_tokens":5,"total_tokens":17}}`))
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(t, srv.URL)
	resp, err := c.ChatCompletion(context.Background(), ChatRequest{
		Model: "stub-model", Messages: []ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if resp.Usage.PromptTokens != 12 || resp.Usage.CompletionTokens != 5 ||
		resp.Usage.TotalTokens != 17 || resp.Usage.Total() != 17 {
		t.Fatalf("usage: %+v", resp.Usage)
	}
	// Total() derives when total_tokens is omitted
	if u := (Usage{PromptTokens: 3, CompletionTokens: 4}); u.Total() != 7 {
		t.Fatalf("derived usage total: %d", u.Total())
	}
}

func TestClientRetriesTransientStatusesBounded(t *testing.T) {
	var mu sync.Mutex
	statuses := []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusOK}
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		idx := attempts
		attempts++
		mu.Unlock()
		code := statuses[len(statuses)-1]
		if idx < len(statuses) {
			code = statuses[idx]
		}
		if code != http.StatusOK {
			http.Error(w, "try later", code)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(srv.Close)

	c := NewClient(Config{BaseURL: srv.URL + "/v1", Timeout: "2s", Model: "stub-model",
		MaxRetries: 2, RetryBackoff: "1ms"})
	if _, err := c.ChatCompletion(context.Background(), ChatRequest{Model: "stub-model"}); err != nil {
		t.Fatalf("expected retry success, got %v", err)
	}
	mu.Lock()
	got := attempts
	mu.Unlock()
	if got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}

	// Bounded retries: always 500, MaxRetries=1 => exactly 2 attempts.
	var alwaysMu sync.Mutex
	alwaysAttempts := 0
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		alwaysMu.Lock()
		alwaysAttempts++
		alwaysMu.Unlock()
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	t.Cleanup(bad.Close)
	c2 := NewClient(Config{BaseURL: bad.URL + "/v1", Timeout: "2s",
		MaxRetries: 1, RetryBackoff: "1ms"})
	_, err := c2.Models(context.Background())
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected 500 error, got %v", err)
	}
	alwaysMu.Lock()
	got = alwaysAttempts
	alwaysMu.Unlock()
	if got != 2 {
		t.Fatalf("bounded attempts = %d, want 2", got)
	}

	// Non-transient 4xx is not retried.
	nonTransient := 0
	nf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nonTransient++
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	t.Cleanup(nf.Close)
	c3 := NewClient(Config{BaseURL: nf.URL + "/v1", Timeout: "2s",
		MaxRetries: 3, RetryBackoff: "1ms"})
	if _, err := c3.Models(context.Background()); err == nil {
		t.Fatal("expected 400 error")
	}
	if nonTransient != 1 {
		t.Fatalf("400 must not retry: attempts=%d", nonTransient)
	}
}

func TestClientTimeoutRetriesAndContextCancel(t *testing.T) {
	// Per-attempt timeout is retried up to MaxRetries, then errors promptly.
	var mu sync.Mutex
	attempts := 0
	timeoutRelease := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		mu.Unlock()
		select {
		case <-r.Context().Done(): // client timeout/cancel
		case <-timeoutRelease:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(timeoutRelease) })

	c := NewClient(Config{BaseURL: srv.URL + "/v1", Timeout: "25ms",
		MaxRetries: 1, RetryBackoff: "1ms"})
	start := time.Now()
	if _, err := c.Models(context.Background()); err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout retries took too long: %s", elapsed)
	}
	mu.Lock()
	got := attempts
	mu.Unlock()
	if got != 2 {
		t.Fatalf("timeout attempts = %d, want 2", got)
	}

	// Parent context cancellation returns promptly and does not retry.
	entered := make(chan struct{}, 1)
	cancelRelease := make(chan struct{})
	blocking := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-cancelRelease:
		}
	}))
	t.Cleanup(blocking.Close)
	t.Cleanup(func() { close(cancelRelease) })
	c2 := NewClient(Config{BaseURL: blocking.URL + "/v1", Timeout: "5s",
		MaxRetries: 5, RetryBackoff: "1ms"})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- func() error { _, err := c2.Models(ctx); return err }() }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("request never reached server")
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected canceled error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled request did not return")
	}
}

func TestClientOversizedResponseRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"` +
			strings.Repeat("x", 4096) + `"}}]}`))
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{BaseURL: srv.URL + "/v1", Timeout: "2s",
		Model: "stub-model", MaxResponseBytes: 128, MaxRetries: -1})
	_, err := c.ChatCompletion(context.Background(), ChatRequest{Model: "stub-model"})
	if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("expected oversized response error, got %v", err)
	}
}

func TestClientSanitizedURLLoggingAndSecrets(t *testing.T) {
	got := redactedURL("http://alice:hunter2@example.com:8080/v1?token=supersecret#frag")
	if got != "http://example.com:8080" {
		t.Fatalf("redactedURL = %q", got)
	}
	if strings.Contains(got, "hunter2") || strings.Contains(got, "supersecret") {
		t.Fatalf("redactedURL leaked credentials: %q", got)
	}
	if redactedURL("://bad") != "<invalid>" {
		t.Fatalf("invalid url should redact to <invalid>: %q", redactedURL("://bad"))
	}

	const secret = "sekret-token-xyz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rejected key "+r.Header.Get("Authorization"), http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{BaseURL: srv.URL + "/v1", Timeout: "2s",
		APIKey: secret, MaxRetries: -1})
	_, err := c.Models(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked API key: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected redaction marker in error: %v", err)
	}
}

func writeTestConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "harness.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigEnvOverridesAndValidation(t *testing.T) {
	// Env overrides are applied after YAML and before validation: an
	// empty YAML base_url/model are satisfied by HARNESS_* overrides.
	path := writeTestConfig(t, "enabled: true\nbase_url: \"\"\nmodel: \"\"\ntemperature: 0.7\nmax_tokens: 128\n")
	t.Setenv("HARNESS_BASE_URL", "http://localhost:9999/v1")
	t.Setenv("HARNESS_MODEL", "env-model")
	t.Setenv("HARNESS_API_KEY", "env-persona-key")
	t.Setenv("HARNESS_INTERPRETER_BASE_URL", "http://localhost:9998/v1")
	t.Setenv("HARNESS_INTERPRETER_API_KEY", "env-interp-key")
	t.Setenv("HARNESS_MAX_RETRIES", "3")
	t.Setenv("HARNESS_RETRY_BACKOFF", "25ms")
	t.Setenv("HARNESS_MAX_RESPONSE_BYTES", "4096")
	t.Setenv("HARNESS_MAX_TURN_TOKENS", "77")
	t.Setenv("HARNESS_COOLDOWN", "0s")

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.BaseURL != "http://localhost:9999/v1" || cfg.Model != "env-model" {
		t.Fatalf("env base/model overrides: %+v", cfg)
	}
	if cfg.APIKey != "env-persona-key" || cfg.InterpreterAPIKey != "env-interp-key" {
		t.Fatalf("env keys not applied")
	}
	if cfg.MaxRetries != 3 || cfg.RetryBackoff != "25ms" ||
		cfg.MaxResponseBytes != 4096 || cfg.MaxTurnTokens != 77 {
		t.Fatalf("env numeric overrides: %+v", cfg)
	}

	t.Setenv("HARNESS_MAX_RETRIES", "abc")
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "HARNESS_MAX_RETRIES") {
		t.Fatalf("invalid env int must fail validation: %v", err)
	}
}

func TestLoadConfigValidationBounds(t *testing.T) {
	base := "enabled: true\nbase_url: http://localhost:1234/v1\nmodel: mock\n"
	cases := []struct {
		name string
		yaml string
	}{
		{"missing model", "enabled: true\nbase_url: http://localhost:1234/v1\n"},
		{"bad base_url", "enabled: false\nbase_url: ftp://example.com/v1\nmodel: mock\n"},
		{"bad temperature high", base + "temperature: 3.0\n"},
		{"bad temperature negative", base + "temperature: -0.1\n"},
		{"bad max_tokens high", base + "max_tokens: 999999\n"},
		{"bad max_tokens zero", base + "max_tokens: 0\n"},
		{"bad cadence", base + "cadence: nonsense\n"},
		{"negative cooldown", base + "cooldown: -1s\n"},
		{"bad retry backoff", base + "retry_backoff: -1s\n"},
		{"bad max retries", base + "max_retries: 99\n"},
		{"bad response bytes", base + "max_response_bytes: -1\n"},
		{"bad turn tokens", base + "max_turn_tokens: -1\n"},
		{"bad interpreter url", base + "interpreter_base_url: not-a-url\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestConfig(t, tc.yaml)
			if _, err := LoadConfig(path); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestLoadConfigCooldownZeroAllowed(t *testing.T) {
	path := writeTestConfig(t, "enabled: true\nbase_url: http://localhost:1234/v1\nmodel: mock\ncooldown: 0s\ntemperature: 0\nmax_tokens: 64\nmax_retries: -1\n")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Cooldown != "0s" || cfg.Temperature != 0 || cfg.MaxTokens != 64 || cfg.MaxRetries != -1 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

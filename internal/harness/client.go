package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to an OpenAI-compatible HTTP API:
//
//	GET  /v1/models
//	POST /v1/responses
//	POST /v1/chat/completions
//	POST /v1/completions
//	POST /v1/embeddings
//
// Config.BaseURL includes the /v1 prefix, so request paths below are
// relative to it (e.g. baseURL + "/chat/completions").
type Client struct {
	baseURL          string
	apiKey           string
	http             *http.Client
	timeout          time.Duration
	maxRetries       int
	retryBackoff     time.Duration
	maxResponseBytes int64
}

const (
	defaultHTTPTimeout      = 30 * time.Second
	defaultMaxRetries       = 2
	maxRetriesCap           = 10
	defaultRetryBackoff     = 500 * time.Millisecond
	maxRetryBackoff         = 5 * time.Second
	defaultMaxResponseBytes = int64(1 << 20) // 1 MiB decoded/success body cap
	errorBodyLimit          = int64(4 << 10) // error body excerpt cap
)

func NewClient(cfg Config) *Client {
	timeout, err := timeoutDuration(cfg.Timeout)
	if err != nil || timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	retries := normalizeMaxRetries(cfg.MaxRetries)
	backoff := defaultRetryBackoff
	if cfg.RetryBackoff != "" {
		if d, perr := time.ParseDuration(cfg.RetryBackoff); perr == nil && d >= 0 {
			backoff = d
		}
	}
	maxBytes := cfg.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxResponseBytes
	}
	return &Client{
		baseURL:          strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:           cfg.APIKey,
		http:             &http.Client{Timeout: timeout},
		timeout:          timeout,
		maxRetries:       retries,
		retryBackoff:     backoff,
		maxResponseBytes: maxBytes,
	}
}

// normalizeMaxRetries: 0 means the default (2 retries); a negative value
// disables retries; positive values are capped to maxRetriesCap.
func normalizeMaxRetries(n int) int {
	switch {
	case n < 0:
		return 0
	case n == 0:
		return defaultMaxRetries
	case n > maxRetriesCap:
		return maxRetriesCap
	default:
		return n
	}
}

// redactedURL returns only scheme://host for logging/error text,
// stripping userinfo, path, query, and fragment so credentials or
// tokens embedded in a base URL never reach logs.
func redactedURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid>"
	}
	return u.Scheme + "://" + u.Host
}

// redact removes secrets/base URLs from arbitrary error text.
func (c *Client) redact(s string) string {
	if c.apiKey != "" {
		s = strings.ReplaceAll(s, c.apiKey, "[redacted]")
	}
	if c.baseURL != "" {
		s = strings.ReplaceAll(s, c.baseURL, redactedURL(c.baseURL))
	}
	return s
}

func (c *Client) formatErr(method, path string, err error) error {
	msg := err.Error()
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		msg = uerr.Err.Error()
	}
	return fmt.Errorf("%s %s (%s): %s", method, path, redactedURL(c.baseURL), c.redact(msg))
}

func (c *Client) backoff(attempt int) time.Duration {
	d := c.retryBackoff
	if d <= 0 {
		return 0
	}
	for i := 0; i < attempt; i++ {
		if d >= maxRetryBackoff/2 {
			return maxRetryBackoff
		}
		d *= 2
	}
	if d > maxRetryBackoff {
		return maxRetryBackoff
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func retryableStatus(code int) bool {
	return code == http.StatusRequestTimeout ||
		code == http.StatusTooManyRequests ||
		(code >= 500 && code <= 599)
}

// do is the shared request/decode path. body may be nil for GETs. It
// retries transient statuses/network failures with bounded exponential
// backoff while respecting ctx cancellation.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		payload = b
	}

	retries := c.maxRetries
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
		var reader io.Reader
		if payload != nil {
			reader = bytes.NewReader(payload)
		}
		attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
		req, err := http.NewRequestWithContext(attemptCtx, method, c.baseURL+path, reader)
		if err != nil {
			cancel()
			return fmt.Errorf("%s %s: build request: %w", method, path, err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.apiKey)
		}

		resp, reqErr := c.http.Do(req)
		if reqErr != nil {
			cancel()
			if ctx.Err() != nil {
				return fmt.Errorf("%s %s: %w", method, path, ctx.Err())
			}
			lastErr = c.formatErr(method, path, reqErr)
			if attempt < retries {
				if serr := sleepCtx(ctx, c.backoff(attempt)); serr != nil {
					return fmt.Errorf("%s %s: %w", method, path, serr)
				}
				continue
			}
			return lastErr
		}

		if resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
			_ = resp.Body.Close()
			cancel()
			statusErr := fmt.Errorf("%s %s: unexpected status %d: %s",
				method, path, resp.StatusCode, c.redact(strings.TrimSpace(string(b))))
			lastErr = statusErr
			if attempt < retries && retryableStatus(resp.StatusCode) {
				if serr := sleepCtx(ctx, c.backoff(attempt)); serr != nil {
					return fmt.Errorf("%s %s: %w", method, path, serr)
				}
				continue
			}
			return statusErr
		}

		if out == nil {
			_ = resp.Body.Close()
			cancel()
			return nil
		}

		data, readErr := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("%s %s: %w", method, path, ctx.Err())
			}
			lastErr = c.formatErr(method, path, readErr)
			if attempt < retries {
				if serr := sleepCtx(ctx, c.backoff(attempt)); serr != nil {
					return fmt.Errorf("%s %s: %w", method, path, serr)
				}
				continue
			}
			return lastErr
		}
		if int64(len(data)) > c.maxResponseBytes {
			return fmt.Errorf("%s %s: response body exceeds limit (%d bytes)",
				method, path, c.maxResponseBytes)
		}
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: decode response: %w", method, path, err)
		}
		return nil
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("%s %s: %w", method, path, ctx.Err())
}

// --- GET /v1/models -------------------------------------------------------

// Models lists the model IDs available on the server.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/models", nil, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// --- POST /v1/chat/completions ---------------------------------------------

type ChatMessage struct {
	Role    string `json:"role"` // "system" | "user" | "assistant" | "tool"
	Content string `json:"content"`
}

// FunctionSpec is one tool's OpenAI function shape (name + JSON schema).
type FunctionSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ToolDef is one function-tool definition (OpenAI function-calling wire).
type ToolDef struct {
	Type     string       `json:"type"` // always "function"
	Function FunctionSpec `json:"function"`
}

// ToolCall is one parsed tool invocation from a model reply.
type ToolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // JSON-encoded param object
	} `json:"function"`
}

// Usage is the token accounting block returned by OpenAI-compatible
// backends (absent/zero when the server does not report it).
type Usage struct {
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
}

// Total returns the total tokens used, deriving it from prompt +
// completion when the server omitted total_tokens.
func (u Usage) Total() int {
	if u.TotalTokens > 0 {
		return u.TotalTokens
	}
	return u.PromptTokens + u.CompletionTokens
}

type ChatRequest struct {
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	Temperature float64       `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	// Tools + ToolChoice are the native function-calling wire; a
	// backend without tool support just ignores them (the loop's
	// fallback parse keeps serving).
	Tools      []ToolDef `json:"tools,omitempty"`
	ToolChoice string    `json:"tool_choice,omitempty"` // "auto"
}

// MarshalJSON sends temperature even when it is explicitly 0 (the
// struct's omitempty tag would otherwise drop a deliberate zero).
func (r ChatRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Model       string        `json:"model"`
		Messages    []ChatMessage `json:"messages"`
		Temperature float64       `json:"temperature"`
		MaxTokens   int           `json:"max_tokens,omitempty"`
		Tools       []ToolDef     `json:"tools,omitempty"`
		ToolChoice  string        `json:"tool_choice,omitempty"`
	}{
		Model:       r.Model,
		Messages:    r.Messages,
		Temperature: r.Temperature,
		MaxTokens:   r.MaxTokens,
		Tools:       r.Tools,
		ToolChoice:  r.ToolChoice,
	})
}

type ChatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			ChatMessage
			// Reasoning models (e.g. some Gemma/Qwen builds served by LM
			// Studio) put their chain-of-thought here; content holds the
			// visible answer. Reasoning tokens still count against max_tokens.
			ReasoningContent string `json:"reasoning_content,omitempty"`
			// ToolCalls: native function-calling replies (Cactus engine,
			// OpenAI-compatible providers). Arguments is a JSON STR.
			ToolCalls []ToolCall `json:"tool_calls,omitempty"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage `json:"usage,omitempty"`
}

// ToolCalls returns the native tool calls when the model used tools.
func (r *ChatResponse) ToolCalls() []ToolCall {
	if len(r.Choices) == 0 {
		return nil
	}
	return r.Choices[0].Message.ToolCalls
}

// Text returns the first choice's message content ("" if none).
func (r *ChatResponse) Text() string {
	if len(r.Choices) == 0 {
		return ""
	}
	return r.Choices[0].Message.Content
}

// ChatCompletion sends a chat request (the main API the game master will use).
func (c *Client) ChatCompletion(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	var out ChatResponse
	if err := c.do(ctx, http.MethodPost, "/chat/completions", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- POST /v1/completions ---------------------------------------------------

// CompletionRequest is the legacy text-completion API (prompt in, text out).
type CompletionRequest struct {
	Model       string  `json:"model"`
	Prompt      string  `json:"prompt"`
	Temperature float64 `json:"temperature,omitempty"`
	MaxTokens   int     `json:"max_tokens,omitempty"`
}

// MarshalJSON preserves an explicit zero temperature.
func (r CompletionRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Model       string  `json:"model"`
		Prompt      string  `json:"prompt"`
		Temperature float64 `json:"temperature"`
		MaxTokens   int     `json:"max_tokens,omitempty"`
	}{
		Model:       r.Model,
		Prompt:      r.Prompt,
		Temperature: r.Temperature,
		MaxTokens:   r.MaxTokens,
	})
}

type CompletionResponse struct {
	ID      string `json:"id"`
	Choices []struct {
		Text string `json:"text"`
	} `json:"choices"`
	Usage Usage `json:"usage,omitempty"`
}

func (r *CompletionResponse) Text() string {
	if len(r.Choices) == 0 {
		return ""
	}
	return r.Choices[0].Text
}

// Completion sends a legacy completion request.
func (c *Client) Completion(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	var out CompletionResponse
	if err := c.do(ctx, http.MethodPost, "/completions", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- POST /v1/responses -----------------------------------------------------

type ResponsesRequest struct {
	Model           string  `json:"model"`
	Input           string  `json:"input"`
	Instructions    string  `json:"instructions,omitempty"`
	Temperature     float64 `json:"temperature,omitempty"`
	MaxOutputTokens int     `json:"max_output_tokens,omitempty"`
}

// MarshalJSON preserves an explicit zero temperature.
func (r ResponsesRequest) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Model           string  `json:"model"`
		Input           string  `json:"input"`
		Instructions    string  `json:"instructions,omitempty"`
		Temperature     float64 `json:"temperature"`
		MaxOutputTokens int     `json:"max_output_tokens,omitempty"`
	}{
		Model:           r.Model,
		Input:           r.Input,
		Instructions:    r.Instructions,
		Temperature:     r.Temperature,
		MaxOutputTokens: r.MaxOutputTokens,
	})
}

type ResponsesResponse struct {
	ID     string          `json:"id"`
	Status string          `json:"status"`
	Output json.RawMessage `json:"output"` // TODO: parse into typed output items
}

// Responses sends a request against the newer Responses API.
func (c *Client) Responses(ctx context.Context, req ResponsesRequest) (*ResponsesResponse, error) {
	var out ResponsesResponse
	if err := c.do(ctx, http.MethodPost, "/responses", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- POST /v1/embeddings ----------------------------------------------------

type EmbeddingsRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type EmbeddingsResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
}

// Embeddings embeds the inputs (e.g. for world-state retrieval later).
func (c *Client) Embeddings(ctx context.Context, req EmbeddingsRequest) (*EmbeddingsResponse, error) {
	var out EmbeddingsResponse
	if err := c.do(ctx, http.MethodPost, "/embeddings", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

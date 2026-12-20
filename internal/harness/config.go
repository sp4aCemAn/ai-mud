package harness

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultCooldown        = "15s"
	defaultRetryBackoffStr = "500ms"
	defaultMaxTurnToken    = 8192
	maxConfigRetries       = 10
	maxConfigTokens        = 32768
	maxConfigResponse      = int64(64 << 20) // 64 MiB
	maxConfigDuration      = 24 * time.Hour
	maxTimeoutDuration     = 10 * time.Minute
)

// Config holds all harness settings. Loaded from a YAML config file so
// the "game master" can be re-aimed (different model, server, persona)
// without recompiling.
type Config struct {
	// Enabled gates the whole harness; off = the component exits immediately.
	Enabled bool `yaml:"enabled"`

	// BaseURL of an OpenAI-compatible server, including the /v1 prefix.
	// Examples (all local):
	//   http://localhost:11434/v1  (Ollama)
	//   http://localhost:1234/v1   (LM Studio — the GM persona stage)
	//   http://localhost:8000/v1   (vLLM)
	BaseURL string `yaml:"base_url"`

	// InterpreterBaseURL / InterpreterModel: the tool-call stage's own
	// provider (the person an interpreter are SEPARATE by design — the
	// persona turns lore; the interpreter turns decisions into tool
	// calls). Empty = same endpoint/model as the persona (single
	// backend runs). When only InterpreterBaseURL is set,
	// InterpreterModel defaults to Model.
	InterpreterBaseURL string `yaml:"interpreter_base_url"`
	InterpreterModel   string `yaml:"interpreter_model"`

	// APIKey is sent as a Bearer token. Most local servers ignore it.
	APIKey string `yaml:"api_key"`

	// InterpreterAPIKey is the bearer token for a separate interpreter
	// provider/host. When InterpreterBaseURL points at a different host
	// this key (even empty) is used instead of APIKey so the persona
	// secret is never forwarded to another host.
	InterpreterAPIKey string `yaml:"interpreter_api_key"`

	// Model to request by default (must exist on the server, see /v1/models).
	Model string `yaml:"model"`

	// Timeout for HTTP calls, e.g. "30s" or "2m".
	Timeout string `yaml:"timeout"`

	// Default sampling parameters used when a request doesn't override them.
	Temperature float64 `yaml:"temperature"`
	MaxTokens   int     `yaml:"max_tokens"`

	// MaxRetries bounds transient HTTP retries (429/408/5xx/timeouts/
	// connection errors). 0 = default (2 retries); negative disables.
	MaxRetries int `yaml:"max_retries"`

	// RetryBackoff is the base exponential backoff between retries
	// (doubles per attempt, capped at 5s). Empty = default 500ms.
	RetryBackoff string `yaml:"retry_backoff"`

	// MaxResponseBytes caps a successful HTTP response body read
	// (error bodies are always capped at 4 KiB). 0 = default 1 MiB.
	MaxResponseBytes int64 `yaml:"max_response_bytes"`

	// MaxTurnTokens caps the token budget across one GM cycle (persona
	// + interpreter requests combined, using response usage when
	// reported). Additional stages are skipped once the budget is spent.
	// 0 = default 8192.
	MaxTurnTokens int `yaml:"max_turn_tokens"`

	// Cadence is how often the game-master loop surveys the world
	// (e.g. "45s", "2m"). The default (45s) is intentionally slow — a
	// quiet world shouldn't burn local LLM budget.
	Cadence string `yaml:"cadence"`

	// Cooldown is the post-turn quiet window (the poke-storm rail: an
	// exploring player triggers frontier turns; the shortest interval
	// between two full model turns). Default "15s" — tuned for dense
	// world-building expoloration.
	Cooldown string `yaml:"cooldown"`

	// ToolsPath points at the verb card (OpenAI function-calling JSON;
	// the interpreter stage's toolset). Empty/missing = the single-stage
	// legacy loop (text protocol only — the CI mock's degradation path).
	ToolsPath string `yaml:"tools_path"`

	// SystemPrompt is the seed of the game-master persona. The loop
	// appends the one-JSON-object tool protocol off this seed.
	SystemPrompt string `yaml:"system_prompt"`
}

// ConfigPath resolves the config file location: $HARNESS_CONFIG or the
// default configs/harness.yaml (relative to the working directory).
func ConfigPath() string {
	if p := os.Getenv("HARNESS_CONFIG"); p != "" {
		return p
	}
	return "configs/harness.yaml"
}

// LoadConfig reads and validates the config file. Defaults are applied
// first, then env overrides are applied, then all values are validated
// together (so an env override can satisfy/fail a check consistently).
func LoadConfig(path string) (Config, error) {
	cfg := Config{
		Enabled:          false,
		BaseURL:          "http://localhost:11434/v1",
		Model:            "",
		Timeout:          "30s",
		Temperature:      0.7,
		MaxTokens:        512,
		MaxRetries:       defaultMaxRetries,
		RetryBackoff:     defaultRetryBackoffStr,
		MaxResponseBytes: defaultMaxResponseBytes,
		MaxTurnTokens:    defaultMaxTurnToken,
		Cadence:          "45s",
		Cooldown:         defaultCooldown,
		ToolsPath:        "configs/gm_tools.json",
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}

	if err := applyConfigEnv(&cfg); err != nil {
		return cfg, fmt.Errorf("config %s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return cfg, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// applyConfigEnv applies HARNESS_* env overrides before validation.
func applyConfigEnv(cfg *Config) error {
	// env overrides — lets e.g. Docker aim at a different host without
	// editing the shared config file (see build/compose.yaml)
	if v := os.Getenv("HARNESS_ENABLED"); v != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid HARNESS_ENABLED %q", v)
		}
		cfg.Enabled = b
	}
	if v := os.Getenv("HARNESS_BASE_URL"); v != "" {
		cfg.BaseURL = v
	}
	if v := os.Getenv("HARNESS_MODEL"); v != "" {
		cfg.Model = v
	}
	if v := os.Getenv("HARNESS_API_KEY"); v != "" {
		cfg.APIKey = v
	}
	// the interpreter stage's own provider (empty = same backend)
	if v := os.Getenv("HARNESS_INTERPRETER_BASE_URL"); v != "" {
		cfg.InterpreterBaseURL = v
	}
	if v := os.Getenv("HARNESS_INTERPRETER_MODEL"); v != "" {
		cfg.InterpreterModel = v
	}
	if v := os.Getenv("HARNESS_INTERPRETER_API_KEY"); v != "" {
		cfg.InterpreterAPIKey = v
	}
	if v := os.Getenv("HARNESS_TIMEOUT"); v != "" {
		cfg.Timeout = v
	}
	if v := os.Getenv("HARNESS_TEMPERATURE"); v != "" {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return fmt.Errorf("invalid HARNESS_TEMPERATURE %q", v)
		}
		cfg.Temperature = f
	}
	if v := os.Getenv("HARNESS_MAX_TOKENS"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid HARNESS_MAX_TOKENS %q", v)
		}
		cfg.MaxTokens = n
	}
	if v := os.Getenv("HARNESS_CADENCE"); v != "" {
		cfg.Cadence = v
	}
	if v := os.Getenv("HARNESS_COOLDOWN"); v != "" {
		cfg.Cooldown = v
	}
	if v := os.Getenv("HARNESS_TOOLS_PATH"); v != "" {
		cfg.ToolsPath = v
	}
	if v := os.Getenv("HARNESS_MAX_RETRIES"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid HARNESS_MAX_RETRIES %q", v)
		}
		cfg.MaxRetries = n
	}
	if v := os.Getenv("HARNESS_RETRY_BACKOFF"); v != "" {
		cfg.RetryBackoff = v
	}
	if v := os.Getenv("HARNESS_MAX_RESPONSE_BYTES"); v != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid HARNESS_MAX_RESPONSE_BYTES %q", v)
		}
		cfg.MaxResponseBytes = n
	}
	if v := os.Getenv("HARNESS_MAX_TURN_TOKENS"); v != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid HARNESS_MAX_TURN_TOKENS %q", v)
		}
		cfg.MaxTurnTokens = n
	}
	return nil
}

func validHTTPURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid url %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("unsupported url scheme %q (want http or https)", u.Scheme)
	}
}

func (cfg *Config) validate() error {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return fmt.Errorf("base_url is required")
	}
	if err := validHTTPURL(cfg.BaseURL); err != nil {
		return fmt.Errorf("base_url: %w", err)
	}
	if cfg.InterpreterBaseURL != "" {
		if err := validHTTPURL(cfg.InterpreterBaseURL); err != nil {
			return fmt.Errorf("interpreter_base_url: %w", err)
		}
	}
	if cfg.Enabled && strings.TrimSpace(cfg.Model) == "" {
		return fmt.Errorf("model is required when harness is enabled")
	}
	timeout, err := timeoutDuration(cfg.Timeout)
	if err != nil {
		return err
	}
	if timeout > maxTimeoutDuration {
		return fmt.Errorf("timeout %s exceeds maximum %s", timeout, maxTimeoutDuration)
	}
	if math.IsNaN(cfg.Temperature) || math.IsInf(cfg.Temperature, 0) ||
		cfg.Temperature < 0 || cfg.Temperature > 2 {
		return fmt.Errorf("temperature %v out of range [0, 2]", cfg.Temperature)
	}
	if cfg.MaxTokens < 1 || cfg.MaxTokens > maxConfigTokens {
		return fmt.Errorf("max_tokens %d out of range [1, %d]", cfg.MaxTokens, maxConfigTokens)
	}
	if cfg.Cadence == "" {
		cfg.Cadence = "45s"
	}
	if cfg.Cooldown == "" {
		cfg.Cooldown = defaultCooldown
	}
	if d, err := time.ParseDuration(cfg.Cadence); err != nil || d <= 0 || d > maxConfigDuration {
		return fmt.Errorf("invalid cadence %q (use e.g. \"45s\", \"2m\")", cfg.Cadence)
	}
	if cfg.Cooldown != "" {
		d, err := time.ParseDuration(cfg.Cooldown)
		if err != nil || d < 0 || d > maxConfigDuration {
			return fmt.Errorf("invalid cooldown %q (use e.g. \"15s\", \"0s\")", cfg.Cooldown)
		}
	}
	if cfg.MaxRetries < -1 || cfg.MaxRetries > maxConfigRetries {
		return fmt.Errorf("max_retries %d out of range [-1, %d]", cfg.MaxRetries, maxConfigRetries)
	}
	if cfg.RetryBackoff != "" {
		d, err := time.ParseDuration(cfg.RetryBackoff)
		if err != nil || d < 0 || d > maxConfigDuration {
			return fmt.Errorf("invalid retry_backoff %q (use e.g. \"500ms\")", cfg.RetryBackoff)
		}
	}
	if cfg.MaxResponseBytes < 0 || cfg.MaxResponseBytes > maxConfigResponse {
		return fmt.Errorf("max_response_bytes %d out of range [0, %d]", cfg.MaxResponseBytes, maxConfigResponse)
	}
	if cfg.MaxTurnTokens < 0 || cfg.MaxTurnTokens > 1_000_000 {
		return fmt.Errorf("max_turn_tokens %d out of range [0, 1000000]", cfg.MaxTurnTokens)
	}
	return nil
}

// timeoutDuration parses cfg.Timeout, falling back to 30s when empty.
func timeoutDuration(s string) (time.Duration, error) {
	if s == "" {
		return 30 * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid timeout %q (use e.g. \"30s\", \"2m\")", s)
	}
	return d, nil
}

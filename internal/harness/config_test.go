package harness

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/sp4aceman/ai-mud/internal/game"
)

// WP-18: config/env/schema alignment tests. These are additive to the
// config tests in client_test.go (which continue to guard the WP-17
// defaults, bounds, and env behavior).

var harnessEnvKeys = []string{
	"HARNESS_ENABLED",
	"HARNESS_BASE_URL",
	"HARNESS_MODEL",
	"HARNESS_API_KEY",
	"HARNESS_INTERPRETER_BASE_URL",
	"HARNESS_INTERPRETER_MODEL",
	"HARNESS_INTERPRETER_API_KEY",
	"HARNESS_TIMEOUT",
	"HARNESS_TEMPERATURE",
	"HARNESS_MAX_TOKENS",
	"HARNESS_CADENCE",
	"HARNESS_COOLDOWN",
	"HARNESS_TOOLS_PATH",
	"HARNESS_MAX_RETRIES",
	"HARNESS_RETRY_BACKOFF",
	"HARNESS_MAX_RESPONSE_BYTES",
	"HARNESS_MAX_TURN_TOKENS",
}

// clearHarnessEnv makes LoadConfig tests deterministic regardless of the
// caller's shell environment (empty env values are ignored by
// applyConfigEnv, so this is equivalent to unsetting the knobs).
func clearHarnessEnv(t *testing.T) {
	t.Helper()
	for _, k := range harnessEnvKeys {
		t.Setenv(k, "")
	}
}

func TestConfigRepoYAMLMatchesDocumentedDefaults(t *testing.T) {
	clearHarnessEnv(t)

	cfg, err := LoadConfig("../../configs/harness.yaml")
	if err != nil {
		t.Fatalf("LoadConfig(repo yaml): %v", err)
	}
	if !cfg.Enabled {
		t.Fatalf("repo yaml enabled = false, want true (TestLoadConfigDefaults also relies on this)")
	}
	if cfg.BaseURL != "http://localhost:1234/v1" {
		t.Fatalf("base_url = %q", cfg.BaseURL)
	}
	if cfg.Model == "" {
		t.Fatal("model is empty in repo yaml")
	}
	if cfg.APIKey != "" || cfg.InterpreterAPIKey != "" {
		t.Fatal("tracked harness.yaml must not carry committed API keys; use env/untracked .env")
	}
	if cfg.InterpreterBaseURL != "" || cfg.InterpreterModel != "" {
		t.Fatalf("interpreter defaults should be empty (same backend): %+v", cfg)
	}
	if cfg.Timeout != "30s" || cfg.Temperature != 0.7 || cfg.MaxTokens != 512 {
		t.Fatalf("sampling/timeout defaults drifted: %+v", cfg)
	}
	if cfg.MaxRetries != defaultMaxRetries || cfg.RetryBackoff != defaultRetryBackoffStr {
		t.Fatalf("retry defaults drifted: %+v", cfg)
	}
	if cfg.MaxResponseBytes != defaultMaxResponseBytes || cfg.MaxTurnTokens != defaultMaxTurnToken {
		t.Fatalf("size/turn-budget defaults drifted: %+v", cfg)
	}
	if cfg.Cadence != "45s" || cfg.Cooldown != defaultCooldown {
		t.Fatalf("cadence/cooldown defaults drifted: %+v", cfg)
	}
	if cfg.ToolsPath != "configs/gm_tools.json" {
		t.Fatalf("tools_path = %q", cfg.ToolsPath)
	}
	if strings.TrimSpace(cfg.SystemPrompt) == "" || !strings.Contains(cfg.SystemPrompt, "game master") {
		t.Fatalf("system_prompt must be present and documented as used: %q", cfg.SystemPrompt)
	}
}

func TestConfigRepoYAMLFieldsAndComments(t *testing.T) {
	raw, err := os.ReadFile("../../configs/harness.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)

	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse harness.yaml: %v", err)
	}
	wantKeys := map[string]bool{
		"enabled":              true,
		"base_url":             true,
		"api_key":              true,
		"model":                true,
		"interpreter_base_url": true,
		"interpreter_model":    true,
		"interpreter_api_key":  true,
		"timeout":              true,
		"temperature":          true,
		"max_tokens":           true,
		"max_retries":          true,
		"retry_backoff":        true,
		"max_response_bytes":   true,
		"max_turn_tokens":      true,
		"cadence":              true,
		"cooldown":             true,
		"tools_path":           true,
		"system_prompt":        true,
	}
	for k := range wantKeys {
		if _, ok := doc[k]; !ok {
			t.Errorf("tracked harness.yaml missing documented field %q", k)
		}
	}
	for k := range doc {
		if !wantKeys[k] {
			t.Errorf("tracked harness.yaml has undocumented field %q", k)
		}
	}
	if got, ok := doc["api_key"].(string); !ok || got != "" {
		t.Errorf("api_key = %v, want empty string (no committed secrets)", doc["api_key"])
	}
	if got, ok := doc["interpreter_api_key"].(string); !ok || got != "" {
		t.Errorf("interpreter_api_key = %v, want empty string (no committed secrets)", doc["interpreter_api_key"])
	}

	for _, stale := range []string{"skeleton", "Not used by the skeleton loop"} {
		if strings.Contains(text, stale) {
			t.Errorf("harness.yaml still contains stale comment wording %q", stale)
		}
	}
	for _, needle := range []string{
		"HARNESS_API_KEY",
		"HARNESS_INTERPRETER_API_KEY",
		"HARNESS_ENABLED",
		"HARNESS_TIMEOUT",
		"HARNESS_TEMPERATURE",
		"HARNESS_MAX_TOKENS",
		"HARNESS_CADENCE",
		"HARNESS_COOLDOWN",
		"HARNESS_TOOLS_PATH",
		"HARNESS_MAX_RETRIES",
		"HARNESS_RETRY_BACKOFF",
		"HARNESS_MAX_RESPONSE_BYTES",
		"HARNESS_MAX_TURN_TOKENS",
		"POSTGRES_USER",
		"POSTGRES_PASSWORD",
		"AIMUD_ADMIN_TOKEN",
		"untracked",
	} {
		if !strings.Contains(text, needle) {
			t.Errorf("harness.yaml missing env/secrets documentation %q", needle)
		}
	}
}

func TestConfigDefaultsWhenFieldsOmitted(t *testing.T) {
	clearHarnessEnv(t)

	path := writeTestConfig(t, "base_url: http://localhost:9999/v1\n")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Enabled {
		t.Fatal("enabled should default false")
	}
	if cfg.Model != "" {
		t.Fatalf("model should default empty when disabled: %q", cfg.Model)
	}
	if cfg.Timeout != "30s" || cfg.Temperature != 0.7 || cfg.MaxTokens != 512 ||
		cfg.MaxRetries != defaultMaxRetries || cfg.RetryBackoff != defaultRetryBackoffStr ||
		cfg.MaxResponseBytes != defaultMaxResponseBytes || cfg.MaxTurnTokens != defaultMaxTurnToken ||
		cfg.Cadence != "45s" || cfg.Cooldown != defaultCooldown ||
		cfg.ToolsPath != "configs/gm_tools.json" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	// Explicit empty cadence/cooldown YAML values fall back to defaults
	// during validation rather than failing or becoming zero.
	path = writeTestConfig(t, "base_url: http://localhost:9999/v1\ncadence: \"\"\ncooldown: \"\"\n")
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig empty cadence/cooldown: %v", err)
	}
	if cfg.Cadence != "45s" || cfg.Cooldown != defaultCooldown {
		t.Fatalf("empty cadence/cooldown defaults: %+v", cfg)
	}
}

func TestConfigEnvOverridesPrecedence(t *testing.T) {
	clearHarnessEnv(t)

	path := writeTestConfig(t, `enabled: true
base_url: http://yaml-host:1111/v1
api_key: yaml-key
model: yaml-model
interpreter_base_url: http://yaml-interp:3333/v1
interpreter_model: yaml-interp-model
interpreter_api_key: yaml-interp-key
timeout: 30s
temperature: 0.7
max_tokens: 512
max_retries: 2
retry_backoff: 500ms
max_response_bytes: 1048576
max_turn_tokens: 8192
cadence: 45s
cooldown: 15s
tools_path: configs/yaml_tools.json
`)
	t.Setenv("HARNESS_ENABLED", "false")
	t.Setenv("HARNESS_BASE_URL", "http://env-host:2222/v1")
	t.Setenv("HARNESS_MODEL", "env-model")
	t.Setenv("HARNESS_API_KEY", "env-key")
	t.Setenv("HARNESS_INTERPRETER_BASE_URL", "http://env-interp:4444/v1")
	t.Setenv("HARNESS_INTERPRETER_MODEL", "env-interp-model")
	t.Setenv("HARNESS_INTERPRETER_API_KEY", "env-interp-key")
	t.Setenv("HARNESS_TIMEOUT", "45s")
	t.Setenv("HARNESS_TEMPERATURE", "0.25")
	t.Setenv("HARNESS_MAX_TOKENS", "256")
	t.Setenv("HARNESS_CADENCE", "2m")
	t.Setenv("HARNESS_COOLDOWN", "0s")
	t.Setenv("HARNESS_TOOLS_PATH", "configs/env_tools.json")
	t.Setenv("HARNESS_MAX_RETRIES", "4")
	t.Setenv("HARNESS_RETRY_BACKOFF", "1s")
	t.Setenv("HARNESS_MAX_RESPONSE_BYTES", "2048")
	t.Setenv("HARNESS_MAX_TURN_TOKENS", "1234")

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Enabled {
		t.Fatal("HARNESS_ENABLED=false must override yaml enabled: true")
	}
	if cfg.BaseURL != "http://env-host:2222/v1" || cfg.Model != "env-model" ||
		cfg.APIKey != "env-key" {
		t.Fatalf("env persona overrides not applied: %+v", cfg)
	}
	if cfg.InterpreterBaseURL != "http://env-interp:4444/v1" ||
		cfg.InterpreterModel != "env-interp-model" ||
		cfg.InterpreterAPIKey != "env-interp-key" {
		t.Fatalf("env interpreter overrides not applied: %+v", cfg)
	}
	if cfg.Timeout != "45s" || cfg.Temperature != 0.25 || cfg.MaxTokens != 256 {
		t.Fatalf("env sampling/timeout overrides not applied: %+v", cfg)
	}
	if cfg.Cadence != "2m" || cfg.Cooldown != "0s" ||
		cfg.ToolsPath != "configs/env_tools.json" {
		t.Fatalf("env timing/tools overrides not applied: %+v", cfg)
	}
	if cfg.MaxRetries != 4 || cfg.RetryBackoff != "1s" ||
		cfg.MaxResponseBytes != 2048 || cfg.MaxTurnTokens != 1234 {
		t.Fatalf("env retry/budget overrides not applied: %+v", cfg)
	}
}

func TestConfigEnvOverridesAppliedBeforeValidation(t *testing.T) {
	t.Run("env satisfies missing yaml base_url and model", func(t *testing.T) {
		clearHarnessEnv(t)
		path := writeTestConfig(t, "enabled: true\nbase_url: \"\"\nmodel: \"\"\n")
		t.Setenv("HARNESS_BASE_URL", "http://localhost:9999/v1")
		t.Setenv("HARNESS_MODEL", "env-model")
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if !cfg.Enabled || cfg.BaseURL != "http://localhost:9999/v1" || cfg.Model != "env-model" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("env enables harness then model requirement applies", func(t *testing.T) {
		clearHarnessEnv(t)
		path := writeTestConfig(t, "enabled: false\nbase_url: http://localhost:1234/v1\n")
		t.Setenv("HARNESS_ENABLED", "true")
		if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "model is required") {
			t.Fatalf("expected model required after HARNESS_ENABLED=true, got %v", err)
		}
		t.Setenv("HARNESS_MODEL", "env-model")
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig with env model: %v", err)
		}
		if !cfg.Enabled || cfg.Model != "env-model" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("env disables harness and relaxes model requirement", func(t *testing.T) {
		clearHarnessEnv(t)
		path := writeTestConfig(t, "enabled: true\nbase_url: http://localhost:1234/v1\nmodel: \"\"\n")
		t.Setenv("HARNESS_ENABLED", "false")
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig disabled via env: %v", err)
		}
		if cfg.Enabled || cfg.Model != "" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})
}

func TestConfigValidationErrors(t *testing.T) {
	base := "enabled: true\nbase_url: http://localhost:1234/v1\nmodel: mock\n"
	cases := []struct {
		name    string
		yaml    string
		env     map[string]string
		wantErr string
	}{
		{"missing model", "enabled: true\nbase_url: http://localhost:1234/v1\n", nil, "model is required"},
		{"whitespace model", "enabled: true\nbase_url: http://localhost:1234/v1\nmodel: \"   \"\n", nil, "model is required"},
		{"empty base url", "enabled: false\nbase_url: \"\"\n", nil, "base_url is required"},
		{"bad base url scheme", "enabled: false\nbase_url: ftp://example.com/v1\n", nil, "base_url"},
		{"bad interpreter url", base + "interpreter_base_url: not-a-url\n", nil, "interpreter_base_url"},
		{"invalid timeout", base + "timeout: nope\n", nil, "invalid timeout"},
		{"zero timeout", base + "timeout: 0s\n", nil, "invalid timeout"},
		{"negative timeout", base + "timeout: -5s\n", nil, "invalid timeout"},
		{"excessive timeout", base + "timeout: 11m\n", nil, "exceeds maximum"},
		{"temperature high", base + "temperature: 3.0\n", nil, "temperature"},
		{"temperature negative", base + "temperature: -0.1\n", nil, "temperature"},
		{"temperature NaN via env", base, map[string]string{"HARNESS_TEMPERATURE": "NaN"}, "temperature"},
		{"max tokens high", base + "max_tokens: 999999\n", nil, "max_tokens"},
		{"max tokens zero", base + "max_tokens: 0\n", nil, "max_tokens"},
		{"invalid cadence", base + "cadence: nonsense\n", nil, "invalid cadence"},
		{"zero cadence", base + "cadence: 0s\n", nil, "invalid cadence"},
		{"negative cadence", base + "cadence: -1s\n", nil, "invalid cadence"},
		{"excessive cadence", base + "cadence: 25h\n", nil, "invalid cadence"},
		{"invalid cooldown", base + "cooldown: nonsense\n", nil, "invalid cooldown"},
		{"negative cooldown", base + "cooldown: -1s\n", nil, "invalid cooldown"},
		{"excessive cooldown", base + "cooldown: 25h\n", nil, "invalid cooldown"},
		{"negative retry backoff", base + "retry_backoff: -1s\n", nil, "invalid retry_backoff"},
		{"max retries low", base + "max_retries: -2\n", nil, "max_retries"},
		{"max retries high", base + "max_retries: 11\n", nil, "max_retries"},
		{"max response bytes negative", base + "max_response_bytes: -1\n", nil, "max_response_bytes"},
		{"max turn tokens negative", base + "max_turn_tokens: -1\n", nil, "max_turn_tokens"},
		{"env invalid enabled", base, map[string]string{"HARNESS_ENABLED": "maybe"}, "HARNESS_ENABLED"},
		{"env invalid temperature", base, map[string]string{"HARNESS_TEMPERATURE": "hot"}, "HARNESS_TEMPERATURE"},
		{"env invalid max tokens", base, map[string]string{"HARNESS_MAX_TOKENS": "lots"}, "HARNESS_MAX_TOKENS"},
		{"env invalid max retries", base, map[string]string{"HARNESS_MAX_RETRIES": "abc"}, "HARNESS_MAX_RETRIES"},
		{"env invalid response bytes", base, map[string]string{"HARNESS_MAX_RESPONSE_BYTES": "abc"}, "HARNESS_MAX_RESPONSE_BYTES"},
		{"env invalid turn tokens", base, map[string]string{"HARNESS_MAX_TURN_TOKENS": "abc"}, "HARNESS_MAX_TURN_TOKENS"},
		{"env timeout validated", base, map[string]string{"HARNESS_TIMEOUT": "nope"}, "invalid timeout"},
		{"env cadence validated", base, map[string]string{"HARNESS_CADENCE": "nope"}, "invalid cadence"},
		{"env cooldown validated", base, map[string]string{"HARNESS_COOLDOWN": "-1s"}, "invalid cooldown"},
		{"env temperature bounds", base, map[string]string{"HARNESS_TEMPERATURE": "3"}, "temperature"},
		{"env max tokens bounds", base, map[string]string{"HARNESS_MAX_TOKENS": "0"}, "max_tokens"},
		{"env base url validated", base, map[string]string{"HARNESS_BASE_URL": "not-a-url"}, "base_url"},
		{"env enabled requires model", "enabled: false\nbase_url: http://localhost:1234/v1\n", map[string]string{"HARNESS_ENABLED": "true"}, "model is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearHarnessEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			path := writeTestConfig(t, tc.yaml)
			_, err := LoadConfig(path)
			if err == nil {
				t.Fatalf("expected validation error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// --- verb-card schema alignment -----------------------------------------

type schemaProperty struct {
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Minimum     *float64 `json:"minimum"`
	Maximum     *float64 `json:"maximum"`
	MinLength   *int     `json:"minLength"`
	MaxLength   *int     `json:"maxLength"`
}

type schemaParameters struct {
	Type                 string                    `json:"type"`
	Properties           map[string]schemaProperty `json:"properties"`
	Required             []string                  `json:"required"`
	AdditionalProperties *bool                     `json:"additionalProperties"`
}

type schemaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string           `json:"name"`
		Description string           `json:"description"`
		Parameters  schemaParameters `json:"parameters"`
	} `json:"function"`
}

func loadRepoToolSchema(t *testing.T) map[string]schemaTool {
	t.Helper()
	raw, err := os.ReadFile("../../configs/gm_tools.json")
	if err != nil {
		t.Fatalf("read gm_tools.json: %v", err)
	}
	var card struct {
		Tools []schemaTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatalf("parse gm_tools.json: %v", err)
	}
	if len(card.Tools) != 3 {
		t.Fatalf("gm_tools.json has %d tools, want 3", len(card.Tools))
	}
	out := make(map[string]schemaTool, len(card.Tools))
	for _, tool := range card.Tools {
		if tool.Type != "function" {
			t.Errorf("tool %q type = %q, want function", tool.Function.Name, tool.Type)
		}
		name := strings.TrimSpace(tool.Function.Name)
		if name == "" {
			t.Fatal("gm_tools.json has a tool with empty name")
		}
		if _, dup := out[name]; dup {
			t.Fatalf("duplicate tool %q", name)
		}
		if strings.TrimSpace(tool.Function.Description) == "" {
			t.Errorf("tool %q missing description", name)
		}
		if tool.Function.Parameters.Type != "object" {
			t.Errorf("tool %q parameters.type = %q, want object", name, tool.Function.Parameters.Type)
		}
		if tool.Function.Parameters.AdditionalProperties == nil ||
			*tool.Function.Parameters.AdditionalProperties {
			t.Errorf("tool %q must set additionalProperties: false", name)
		}
		if len(tool.Function.Parameters.Properties) == 0 {
			t.Errorf("tool %q has no properties", name)
		}
		// required must list each property exactly once.
		req := make(map[string]int, len(tool.Function.Parameters.Required))
		for _, r := range tool.Function.Parameters.Required {
			req[r]++
		}
		if len(tool.Function.Parameters.Required) != len(tool.Function.Parameters.Properties) {
			t.Errorf("tool %q required %v does not match properties %v",
				name, tool.Function.Parameters.Required, tool.Function.Parameters.Properties)
		}
		for pname := range tool.Function.Parameters.Properties {
			if req[pname] != 1 {
				t.Errorf("tool %q property %q must be required exactly once (required=%v)",
					name, pname, tool.Function.Parameters.Required)
			}
		}
		for rname := range req {
			if _, ok := tool.Function.Parameters.Properties[rname]; !ok {
				t.Errorf("tool %q required %q has no property", name, rname)
			}
		}
		out[name] = tool
	}
	return out
}

func TestConfigToolSchemaMatchesLoopAndGameRails(t *testing.T) {
	tools := loadRepoToolSchema(t)

	// 1. The card's verb set must equal the loop whitelist exactly.
	if len(tools) != len(allowedGMVerbs) {
		t.Fatalf("schema verbs %v != allowedGMVerbs %v", tools, allowedGMVerbs)
	}
	for name := range tools {
		if !allowedVerb(name) {
			t.Errorf("schema verb %q is not in allowedGMVerbs", name)
		}
	}
	for name := range allowedGMVerbs {
		if _, ok := tools[name]; !ok {
			t.Errorf("allowedGMVerbs verb %q missing from gm_tools.json", name)
		}
	}

	// 2. announce: non-empty text capped at announceMaxBytes (200) in
	// internal/game/text.go (unexported; update both together).
	announce := tools["announce"].Function.Parameters
	if len(announce.Properties) != 1 {
		t.Fatalf("announce properties = %v, want only text", announce.Properties)
	}
	text, ok := announce.Properties["text"]
	if !ok {
		t.Fatal("announce missing text property")
	}
	if text.Type != "string" || text.MinLength == nil || *text.MinLength != 1 ||
		text.MaxLength == nil || *text.MaxLength != 200 {
		t.Fatalf("announce text schema = %+v, want string 1..200", text)
	}
	if !strings.Contains(text.Description, "200") {
		t.Errorf("announce text description should state the 200 cap: %q", text.Description)
	}

	// 3. spawn_enemies: GMSpawnEnemies clamps count to 1..4 and level to
	// 1..3 (internal/game/gm.go; literals there, keep in sync).
	spawn := tools["spawn_enemies"].Function.Parameters
	if len(spawn.Properties) != 2 {
		t.Fatalf("spawn_enemies properties = %v, want count+level", spawn.Properties)
	}
	count, ok := spawn.Properties["count"]
	if !ok {
		t.Fatal("spawn_enemies missing count property")
	}
	if count.Type != "integer" || count.Minimum == nil || *count.Minimum != 1 ||
		count.Maximum == nil || *count.Maximum != 4 {
		t.Fatalf("spawn_enemies count schema = %+v, want integer 1..4", count)
	}
	level, ok := spawn.Properties["level"]
	if !ok {
		t.Fatal("spawn_enemies missing level property")
	}
	if level.Type != "integer" || level.Minimum == nil || *level.Minimum != 1 ||
		level.Maximum == nil || *level.Maximum != 3 {
		t.Fatalf("spawn_enemies level schema = %+v, want integer 1..3", level)
	}

	// 4. raise_village: name capped at displayNameMaxRunes (32) in
	// internal/game/text.go; prove the bound against the live game rail.
	raise := tools["raise_village"].Function.Parameters
	if len(raise.Properties) != 1 {
		t.Fatalf("raise_village properties = %v, want only name", raise.Properties)
	}
	name, ok := raise.Properties["name"]
	if !ok {
		t.Fatal("raise_village missing name property")
	}
	if name.Type != "string" || name.MinLength == nil || *name.MinLength != 1 ||
		name.MaxLength == nil || *name.MaxLength != 32 {
		t.Fatalf("raise_village name schema = %+v, want string 1..32", name)
	}
	if !strings.Contains(name.Description, "32") {
		t.Errorf("raise_village name description should state the 32 cap: %q", name.Description)
	}
	if !game.ValidDisplayName(strings.Repeat("a", *name.MaxLength)) {
		t.Fatalf("game rejects a %d-rune name; schema maxLength must match displayNameMaxRunes", *name.MaxLength)
	}
	if game.ValidDisplayName(strings.Repeat("a", *name.MaxLength+1)) {
		t.Fatalf("game accepts a %d-rune name; schema maxLength must match displayNameMaxRunes", *name.MaxLength+1)
	}

	// 5. Every schema property name must map to a GMAction JSON field so
	// parseToolCalls/parseFallbackActions can decode the arguments.
	actionFields := map[string]bool{}
	rt := reflect.TypeOf(GMAction{})
	for i := 0; i < rt.NumField(); i++ {
		tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
		if tag != "" && tag != "-" {
			actionFields[tag] = true
		}
	}
	for verb, tool := range tools {
		for prop := range tool.Function.Parameters.Properties {
			if !actionFields[prop] {
				t.Errorf("schema verb %q property %q has no GMAction JSON field", verb, prop)
			}
		}
	}

	// 6. parseToolCalls must accept a well-formed argument object for each
	// schema verb and flatten it to the expected GMAction.
	call := func(name, args string) ToolCall {
		var tc ToolCall
		tc.Function.Name = name
		tc.Function.Arguments = args
		return tc
	}
	actions := parseToolCalls([]ToolCall{
		call("announce", `{"text":"the wind rises"}`),
		call("spawn_enemies", `{"count":2,"level":3}`),
		call("raise_village", `{"name":"Slagmoor"}`),
	})
	if len(actions) != 3 {
		t.Fatalf("parseToolCalls returned %d actions, want 3: %+v", len(actions), actions)
	}
	if actions[0].Type != "announce" || actions[0].Text != "the wind rises" {
		t.Errorf("announce action = %+v", actions[0])
	}
	if actions[1].Type != "spawn_enemies" || actions[1].Count != 2 || actions[1].Level != 3 {
		t.Errorf("spawn_enemies action = %+v", actions[1])
	}
	if actions[2].Type != "raise_village" || actions[2].Name != "Slagmoor" {
		t.Errorf("raise_village action = %+v", actions[2])
	}
}

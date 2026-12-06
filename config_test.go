package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestLoadAppConfigValidMultiProvider(t *testing.T) {
	path := writeTestConfig(t, `{
		"default_provider": "zeta",
		"bash_timeout_seconds": 45,
		"max_iterations": 75,
		"providers": {
			"zeta": {
				"api_type": "openai",
				"api_key": "k1",
				"base_url": "https://zeta.example/v1",
				"models": [
					{"name": "zeta-fast", "context_window": 128000, "reasoning": ["low", "medium", "high"]},
					{"name": "zeta-deep", "context_window": 1000000, "reasoning": ["high", "low"]}
				]
			},
			"alpha": {
				"api_type": "claude",
				"api_key": "k2",
				"base_url": "https://alpha.example",
				"models": [
					{"name": "alpha-one", "context_window": 200000, "reasoning": ["medium", "low"]}
				]
			}
		}
	}`)

	cfg, err := loadAppConfig(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if got := cfg.DefaultProvider; got != "zeta" {
		t.Fatalf("default provider = %q, want zeta", got)
	}
	if got := cfg.BashTimeoutSeconds; got != 45 {
		t.Fatalf("bash timeout = %d, want 45", got)
	}
	if got := cfg.MaxIterations; got != 75 {
		t.Fatalf("max iterations = %d, want 75", got)
	}
	zeta := cfg.Providers["zeta"]
	if got := zeta.APIType; got != apiTypeOpenAI {
		t.Fatalf("zeta api_type = %q", got)
	}
	if len(zeta.Models) != 2 {
		t.Fatalf("zeta models = %d, want 2", len(zeta.Models))
	}
	if got := zeta.Models[1]; got.Name != "zeta-deep" || got.ContextWindow != 1000000 || len(got.Reasoning) != 2 || got.Reasoning[0] != "high" {
		t.Fatalf("unexpected zeta model: %+v", got)
	}
	if got := cfg.Providers["alpha"].Models[0].Reasoning; len(got) != 2 || got[0] != "medium" {
		t.Fatalf("alpha reasoning = %v, want [medium low]", got)
	}

	targets, choices := cfg.modelTargets()
	if len(targets) != 3 || len(choices) != 3 {
		t.Fatalf("targets=%d choices=%d, want 3/3", len(targets), len(choices))
	}
	// 供应商按名称排序，模型保持配置顺序。
	if got := choices[0].label(); got != "alpha / alpha-one" {
		t.Fatalf("first choice = %q", got)
	}
	if got := choices[1].label(); got != "zeta / zeta-fast" {
		t.Fatalf("second choice = %q", got)
	}
	if got := choices[1].ContextWindow; got != 128000 {
		t.Fatalf("context window = %d", got)
	}
}

func TestLoadAppConfigMissingFile(t *testing.T) {
	cfg, err := loadAppConfig(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil {
		t.Fatalf("load missing config: %v", err)
	}
	if cfg.Providers == nil || len(cfg.Providers) != 0 {
		t.Fatalf("providers = %#v, want empty map", cfg.Providers)
	}
	if got := cfg.defaultProviderName(); got != apiTypeOpenAI {
		t.Fatalf("default provider = %q, want openai", got)
	}
	if got := cfg.BashTimeoutSeconds; got != defaultBashTimeoutSeconds {
		t.Fatalf("bash timeout = %d, want default %d", got, defaultBashTimeoutSeconds)
	}
	if got := cfg.MaxIterations; got != defaultMaxIterations {
		t.Fatalf("max iterations = %d, want default %d", got, defaultMaxIterations)
	}
}

func TestLoadAppConfigRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "missing model name",
			body: `{"providers":{"p":{"api_type":"openai","models":[{"context_window":1000}]}}}`,
			want: "name is required",
		},
		{
			name: "zero context window",
			body: `{"providers":{"p":{"api_type":"openai","models":[{"name":"m","context_window":0}]}}}`,
			want: "context_window must be > 0",
		},
		{
			name: "missing reasoning list",
			body: `{"providers":{"p":{"api_type":"openai","models":[{"name":"m","context_window":1000}]}}}`,
			want: "reasoning list is required",
		},
		{
			name: "invalid reasoning",
			body: `{"providers":{"p":{"api_type":"openai","models":[{"name":"m","context_window":1000,"reasoning":["max"]}]}}}`,
			want: "invalid reasoning",
		},
		{
			name: "duplicate reasoning",
			body: `{"providers":{"p":{"api_type":"openai","models":[{"name":"m","context_window":1000,"reasoning":["low","low"]}]}}}`,
			want: "duplicate reasoning",
		},
		{
			name: "duplicate model",
			body: `{"providers":{"p":{"api_type":"openai","models":[{"name":"m","context_window":1000,"reasoning":["off"]},{"name":"m","context_window":2000,"reasoning":["off"]}]}}}`,
			want: "duplicate model",
		},
		{
			name: "invalid api type",
			body: `{"providers":{"p":{"api_type":"gemini","models":[{"name":"m","context_window":1000}]}}}`,
			want: "invalid api_type",
		},
		{
			name: "negative bash timeout",
			body: `{"bash_timeout_seconds":-1,"providers":{}}`,
			want: "bash_timeout_seconds must be >= 0",
		},
		{
			name: "negative max iterations",
			body: `{"max_iterations":-1,"providers":{}}`,
			want: "max_iterations must be > 0",
		},
		{
			name: "invalid json",
			body: `{`,
			want: "parse config",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadAppConfig(writeTestConfig(t, tc.body))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestValidReasoningLevel(t *testing.T) {
	for _, level := range []string{"off", "low", "medium", "high"} {
		if !validReasoningLevel(level) {
			t.Errorf("expected %q to be valid", level)
		}
	}
	for _, level := range []string{"", "max", "HIGH", "none"} {
		if validReasoningLevel(level) {
			t.Errorf("expected %q to be invalid", level)
		}
	}
}

func TestReductionAndSummarizationDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg, err := loadAppConfig(filepath.Join(dir, "missing.json"))
	if err != nil {
		t.Fatalf("loadAppConfig: %v", err)
	}
	r := cfg.Reduction
	if !r.enabled() {
		t.Fatal("reduction should default to enabled")
	}
	if r.MaxOutputChars != defaultReductionMaxOutputChars {
		t.Fatalf("max_output_chars = %d, want %d", r.MaxOutputChars, defaultReductionMaxOutputChars)
	}
	if r.ClearThresholdRatio != defaultReductionClearRatio {
		t.Fatalf("clear_threshold_ratio = %v, want %v", r.ClearThresholdRatio, defaultReductionClearRatio)
	}
	if r.KeepRecentRounds != defaultReductionKeepRecentRound {
		t.Fatalf("keep_recent_rounds = %d, want %d", r.KeepRecentRounds, defaultReductionKeepRecentRound)
	}
	if len(r.ExcludeTools) != 1 || r.ExcludeTools[0] != "skill" {
		t.Fatalf("exclude_tools = %v, want [skill]", r.ExcludeTools)
	}
	if got := r.clearThreshold(1_000_000); got != 600_000 {
		t.Fatalf("clearThreshold(1M) = %d, want 600000", got)
	}
	if got := r.clearThreshold(0); got != 160000 {
		t.Fatalf("clearThreshold(0) = %d, want eino default 160000", got)
	}

	s := cfg.Summarization
	if !s.enabled() {
		t.Fatal("summarization should default to enabled")
	}
	if s.ThresholdRatio != defaultSummarizationRatio {
		t.Fatalf("threshold_ratio = %v, want %v", s.ThresholdRatio, defaultSummarizationRatio)
	}
	if s.KeepRecentTokens != defaultSummarizationKeepTokens {
		t.Fatalf("keep_recent_tokens = %d, want %d", s.KeepRecentTokens, defaultSummarizationKeepTokens)
	}
	if s.retries() != defaultSummarizationRetries {
		t.Fatalf("retries = %d, want %d", s.retries(), defaultSummarizationRetries)
	}
	if got := s.threshold(1_000_000); got != 800_000 {
		t.Fatalf("threshold(1M) = %d, want 800000", got)
	}
}

func TestReductionAndSummarizationCustomValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
	  "reduction": {
	    "enabled": false,
	    "max_output_chars": 1234,
	    "clear_threshold_ratio": 0.4,
	    "clear_threshold_tokens": 5000,
	    "keep_recent_rounds": 5,
	    "clear_at_least_tokens": 1000,
	    "exclude_tools": ["skill", "read"],
	    "offload_dir": "/data/offload"
	  },
	  "summarization": {
	    "enabled": false,
	    "threshold_ratio": 0.7,
	    "threshold_tokens": 42000,
	    "keep_recent_tokens": 8000,
	    "max_retries": 0
	  },
	  "providers": {}
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := loadAppConfig(path)
	if err != nil {
		t.Fatalf("loadAppConfig: %v", err)
	}
	r := cfg.Reduction
	if r.enabled() {
		t.Fatal("reduction.enabled=false must be respected")
	}
	if r.MaxOutputChars != 1234 || r.KeepRecentRounds != 5 || r.ClearAtLeastTokens != 1000 {
		t.Fatalf("reduction = %+v", r)
	}
	if len(r.ExcludeTools) != 2 || r.OffloadDir != "/data/offload" {
		t.Fatalf("reduction tools/dir = %+v", r)
	}
	// 显式 token 阈值优先于比例。
	if got := r.clearThreshold(1_000_000); got != 5000 {
		t.Fatalf("clearThreshold = %d, want explicit 5000", got)
	}

	s := cfg.Summarization
	if s.enabled() {
		t.Fatal("summarization.enabled=false must be respected")
	}
	if got := s.threshold(1_000_000); got != 42000 {
		t.Fatalf("threshold = %d, want explicit 42000", got)
	}
	if s.KeepRecentTokens != 8000 {
		t.Fatalf("keep_recent_tokens = %d", s.KeepRecentTokens)
	}
	if s.retries() != 0 {
		t.Fatalf("retries = %d, want explicit 0", s.retries())
	}
}

func TestReductionAndSummarizationValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"reduction ratio too high", `{"reduction":{"clear_threshold_ratio":1.5},"providers":{}}`, "reduction.clear_threshold_ratio"},
		{"reduction ratio negative", `{"reduction":{"clear_threshold_ratio":-0.1},"providers":{}}`, "reduction.clear_threshold_ratio"},
		{"reduction negative output chars", `{"reduction":{"max_output_chars":-1},"providers":{}}`, "reduction.max_output_chars"},
		{"reduction negative rounds", `{"reduction":{"keep_recent_rounds":-2},"providers":{}}`, "reduction.keep_recent_rounds"},
		{"reduction negative clear tokens", `{"reduction":{"clear_threshold_tokens":-5},"providers":{}}`, "reduction.clear_threshold_tokens"},
		{"reduction negative at least", `{"reduction":{"clear_at_least_tokens":-5},"providers":{}}`, "reduction.clear_at_least_tokens"},
		// 注：ratio 为 0 视为未声明，走默认值，不报错。
		{"summarization ratio too high", `{"summarization":{"threshold_ratio":2},"providers":{}}`, "summarization.threshold_ratio"},
		{"summarization negative tokens", `{"summarization":{"threshold_tokens":-1},"providers":{}}`, "summarization.threshold_tokens"},
		{"summarization negative keep", `{"summarization":{"keep_recent_tokens":-1},"providers":{}}`, "summarization.keep_recent_tokens"},
		{"summarization negative retries", `{"summarization":{"max_retries":-1},"providers":{}}`, "summarization.max_retries"},
	}
	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "c.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			_, err := loadAppConfig(path)
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want contains %q", err, tc.want)
			}
		})
	}
}

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

const (
	apiTypeOpenAI             = "openai"
	apiTypeClaude             = "claude"
	defaultBashTimeoutSeconds = 30
	defaultMaxIterations      = 100

	// reduction 默认值
	defaultReductionMaxOutputChars  = 50000
	defaultReductionClearRatio      = 0.6
	defaultReductionKeepRecentRound = 3
	defaultReductionClearAtLeast    = 20000

	// summarization 默认值
	defaultSummarizationRatio      = 0.8
	defaultSummarizationKeepTokens = 20000
	defaultSummarizationRetries    = 2
)

// modelConfig 是单个模型的完整声明。
// context_window 为输入+输出总上下文上限；reasoning 为该模型允许的思考等级，
// 列表第一项是默认值。
type modelConfig struct {
	Name          string   `json:"name"`
	ContextWindow int      `json:"context_window"`
	Reasoning     []string `json:"reasoning"`
}

// providerConfig 是单个模型后端的连接配置。
type providerConfig struct {
	APIType string        `json:"api_type,omitempty"`
	APIKey  string        `json:"api_key"`
	BaseURL string        `json:"base_url"`
	Models  []modelConfig `json:"models"`
}

// effectiveAPIType 返回实际协议；旧配置没有 api_type 时按 provider 名推断。
func (p providerConfig) effectiveAPIType(provider string) string {
	if t := strings.ToLower(strings.TrimSpace(p.APIType)); t != "" {
		return t
	}
	name := strings.ToLower(provider)
	if strings.Contains(name, "claude") || strings.Contains(name, "anthropic") {
		return apiTypeClaude
	}
	return apiTypeOpenAI
}

func (p providerConfig) modelByName(name string) (modelConfig, bool) {
	for _, m := range p.Models {
		if m.Name == name {
			return m, true
		}
	}
	return modelConfig{}, false
}

func (p providerConfig) defaultModel() (modelConfig, bool) {
	if len(p.Models) == 0 {
		return modelConfig{}, false
	}
	return p.Models[0], true
}

// reductionConfig 控制工具输出的缩减行为（Eino reduction 中间件）。
// 两阶段：单次工具输出超 max_output_chars 即截断并把全文写入 offload_dir；
// 上下文 token 超阈值时把更早的工具参数/结果卸载到文件，只保留最近若干轮。
type reductionConfig struct {
	Enabled              *bool    `json:"enabled,omitempty"`
	MaxOutputChars       int      `json:"max_output_chars,omitempty"`
	ClearThresholdRatio  float64  `json:"clear_threshold_ratio,omitempty"`
	ClearThresholdTokens int64    `json:"clear_threshold_tokens,omitempty"`
	KeepRecentRounds     int      `json:"keep_recent_rounds,omitempty"`
	ClearAtLeastTokens   int64    `json:"clear_at_least_tokens,omitempty"`
	ExcludeTools         []string `json:"exclude_tools,omitempty"`
	OffloadDir           string   `json:"offload_dir,omitempty"`
}

func (c reductionConfig) enabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// clearThreshold 返回触发清理的 token 阈值：显式值优先，否则按上下文窗口比例。
func (c reductionConfig) clearThreshold(contextWindow int) int64 {
	if c.ClearThresholdTokens > 0 {
		return c.ClearThresholdTokens
	}
	if contextWindow <= 0 {
		return 160000 // Eino 默认值
	}
	return int64(float64(contextWindow) * c.ClearThresholdRatio)
}

// summarizationConfig 控制历史压缩（Eino summarization 中间件）。
// 压缩只改写"进入模型的上下文"，完整聊天记录仍以 append-only 方式保留。
type summarizationConfig struct {
	Enabled          *bool   `json:"enabled,omitempty"`
	ThresholdRatio   float64 `json:"threshold_ratio,omitempty"`
	ThresholdTokens  int     `json:"threshold_tokens,omitempty"`
	KeepRecentTokens int     `json:"keep_recent_tokens,omitempty"`
	MaxRetries       *int    `json:"max_retries,omitempty"`
}

func (c summarizationConfig) enabled() bool {
	return c.Enabled == nil || *c.Enabled
}

func (c summarizationConfig) retries() int {
	if c.MaxRetries == nil {
		return defaultSummarizationRetries
	}
	return *c.MaxRetries
}

// threshold 返回触发压缩的 token 阈值：显式值优先，否则按上下文窗口比例。
func (c summarizationConfig) threshold(contextWindow int) int {
	if c.ThresholdTokens > 0 {
		return c.ThresholdTokens
	}
	if contextWindow <= 0 {
		return 160000
	}
	return int(float64(contextWindow) * c.ThresholdRatio)
}

// appConfig 对应 ~/.flycode/config.json。
type appConfig struct {
	DefaultProvider    string                    `json:"default_provider"`
	BashTimeoutSeconds int                       `json:"bash_timeout_seconds,omitempty"`
	MaxIterations      int                       `json:"max_iterations,omitempty"`
	Reduction          reductionConfig           `json:"reduction,omitempty"`
	Summarization      summarizationConfig       `json:"summarization,omitempty"`
	Providers          map[string]providerConfig `json:"providers"`
}

// modelChoice 是暴露给 TUI 的可选模型，不包含密钥等敏感配置。
type modelChoice struct {
	Provider        string
	Model           string
	APIType         string
	ContextWindow   int
	ReasoningLevels []string
}

func (c modelChoice) key() string {
	return modelKey(c.Provider, c.Model)
}

func (c modelChoice) label() string {
	return c.Provider + " / " + c.Model
}

func (c modelChoice) defaultReasoning() string {
	if len(c.ReasoningLevels) == 0 {
		return "off"
	}
	return c.ReasoningLevels[0]
}

func (c modelChoice) allowsReasoning(level string) bool {
	for _, v := range c.ReasoningLevels {
		if v == level {
			return true
		}
	}
	return false
}

// modelTarget 是模型路由器的构造参数与调用配置。
type modelTarget struct {
	choice   modelChoice
	settings providerConfig
}

func modelKey(provider, model string) string {
	return provider + "\x00" + model
}

// loadAppConfig 读取并校验配置；文件不存在时返回空配置（兼容纯环境变量模式）。
func loadAppConfig(path string) (*appConfig, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		cfg := &appConfig{Providers: map[string]providerConfig{}}
		cfg.applyDefaults()
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg appConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]providerConfig{}
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	for name, p := range cfg.Providers {
		p.APIType = p.effectiveAPIType(name)
		if p.APIType != apiTypeOpenAI && p.APIType != apiTypeClaude {
			return nil, fmt.Errorf("provider %q: invalid api_type %q (use openai|claude)", name, p.APIType)
		}
		seen := make(map[string]bool, len(p.Models))
		for i := range p.Models {
			m := &p.Models[i]
			m.Name = strings.TrimSpace(m.Name)
			if m.Name == "" {
				return nil, fmt.Errorf("provider %q: models[%d].name is required", name, i)
			}
			if m.ContextWindow <= 0 {
				return nil, fmt.Errorf("provider %q model %q: context_window must be > 0", name, m.Name)
			}
			if len(m.Reasoning) == 0 {
				return nil, fmt.Errorf("provider %q model %q: reasoning list is required", name, m.Name)
			}
			seenReasoning := make(map[string]bool, len(m.Reasoning))
			for j, level := range m.Reasoning {
				level = strings.ToLower(strings.TrimSpace(level))
				if !validReasoningLevel(level) {
					return nil, fmt.Errorf("provider %q model %q: invalid reasoning %q (use off|low|medium|high)", name, m.Name, level)
				}
				if seenReasoning[level] {
					return nil, fmt.Errorf("provider %q model %q: duplicate reasoning %q", name, m.Name, level)
				}
				seenReasoning[level] = true
				m.Reasoning[j] = level
			}
			if seen[m.Name] {
				return nil, fmt.Errorf("provider %q: duplicate model %q", name, m.Name)
			}
			seen[m.Name] = true
		}
		cfg.Providers[name] = p
	}
	return &cfg, nil
}

func validReasoningLevel(level string) bool {
	switch level {
	case "off", "low", "medium", "high":
		return true
	default:
		return false
	}
}

// applyDefaults 填充未声明字段的默认值。0 / 未出现一律视为"使用默认值"。
func (c *appConfig) applyDefaults() {
	if c.BashTimeoutSeconds == 0 {
		c.BashTimeoutSeconds = defaultBashTimeoutSeconds
	}
	if c.MaxIterations == 0 {
		c.MaxIterations = defaultMaxIterations
	}
	r := &c.Reduction
	if r.MaxOutputChars == 0 {
		r.MaxOutputChars = defaultReductionMaxOutputChars
	}
	if r.ClearThresholdRatio == 0 {
		r.ClearThresholdRatio = defaultReductionClearRatio
	}
	if r.KeepRecentRounds == 0 {
		r.KeepRecentRounds = defaultReductionKeepRecentRound
	}
	if r.ClearAtLeastTokens == 0 {
		r.ClearAtLeastTokens = defaultReductionClearAtLeast
	}
	if len(r.ExcludeTools) == 0 {
		r.ExcludeTools = []string{"skill"}
	}
	s := &c.Summarization
	if s.ThresholdRatio == 0 {
		s.ThresholdRatio = defaultSummarizationRatio
	}
	if s.KeepRecentTokens == 0 {
		s.KeepRecentTokens = defaultSummarizationKeepTokens
	}
}

func (c *appConfig) validate() error {
	if c.BashTimeoutSeconds < 0 {
		return fmt.Errorf("bash_timeout_seconds must be >= 0, got %d", c.BashTimeoutSeconds)
	}
	if c.MaxIterations < 0 {
		return fmt.Errorf("max_iterations must be > 0, got %d", c.MaxIterations)
	}
	r := c.Reduction
	if r.MaxOutputChars < 0 {
		return fmt.Errorf("reduction.max_output_chars must be > 0, got %d", r.MaxOutputChars)
	}
	if r.ClearThresholdRatio <= 0 || r.ClearThresholdRatio > 1 {
		return fmt.Errorf("reduction.clear_threshold_ratio must be in (0,1], got %v", r.ClearThresholdRatio)
	}
	if r.ClearThresholdTokens < 0 {
		return fmt.Errorf("reduction.clear_threshold_tokens must be >= 0, got %d", r.ClearThresholdTokens)
	}
	if r.KeepRecentRounds < 0 {
		return fmt.Errorf("reduction.keep_recent_rounds must be >= 1, got %d", r.KeepRecentRounds)
	}
	if r.ClearAtLeastTokens < 0 {
		return fmt.Errorf("reduction.clear_at_least_tokens must be >= 0, got %d", r.ClearAtLeastTokens)
	}
	s := c.Summarization
	if s.ThresholdRatio <= 0 || s.ThresholdRatio > 1 {
		return fmt.Errorf("summarization.threshold_ratio must be in (0,1], got %v", s.ThresholdRatio)
	}
	if s.ThresholdTokens < 0 {
		return fmt.Errorf("summarization.threshold_tokens must be >= 0, got %d", s.ThresholdTokens)
	}
	if s.KeepRecentTokens < 0 {
		return fmt.Errorf("summarization.keep_recent_tokens must be >= 0, got %d", s.KeepRecentTokens)
	}
	if s.MaxRetries != nil && *s.MaxRetries < 0 {
		return fmt.Errorf("summarization.max_retries must be >= 0, got %d", *s.MaxRetries)
	}
	return nil
}

func (c *appConfig) providerNames() []string {
	if c == nil {
		return nil
	}
	names := make([]string, 0, len(c.Providers))
	for name := range c.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// defaultProviderName 在未显式指定时给出稳定的默认供应商。
func (c *appConfig) defaultProviderName() string {
	if c == nil {
		return apiTypeOpenAI
	}
	if c.DefaultProvider != "" {
		return c.DefaultProvider
	}
	if _, ok := c.Providers[apiTypeOpenAI]; ok {
		return apiTypeOpenAI
	}
	names := c.providerNames()
	if len(names) > 0 {
		return names[0]
	}
	return apiTypeOpenAI
}

// modelTargets 展开所有供应商的模型，顺序稳定：供应商按名称排序，模型按配置顺序。
func (c *appConfig) modelTargets() (map[string]modelTarget, []modelChoice) {
	targets := make(map[string]modelTarget)
	var choices []modelChoice
	if c == nil {
		return targets, choices
	}
	for _, provider := range c.providerNames() {
		settings := c.Providers[provider]
		apiType := settings.effectiveAPIType(provider)
		for _, m := range settings.Models {
			choice := modelChoice{
				Provider:        provider,
				Model:           m.Name,
				APIType:         apiType,
				ContextWindow:   m.ContextWindow,
				ReasoningLevels: append([]string(nil), m.Reasoning...),
			}
			targets[choice.key()] = modelTarget{choice: choice, settings: settings}
			choices = append(choices, choice)
		}
	}
	return targets, choices
}

package main

import (
	"context"
	"fmt"
	"sync"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/cloudwego/eino-ext/components/model/claude"
	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

func newModel(ctx context.Context, apiType string, s providerConfig, name string) (model.ToolCallingChatModel, error) {
	switch apiType {
	case apiTypeOpenAI:
		return openai.NewChatModel(ctx, &openai.ChatModelConfig{
			APIKey:  s.APIKey,
			BaseURL: s.BaseURL,
			Model:   name,
		})
	case apiTypeClaude:
		baseURL := s.BaseURL
		return claude.NewChatModel(ctx, &claude.Config{
			APIKey:    s.APIKey,
			BaseURL:   &baseURL,
			Model:     name,
			MaxTokens: 4096,
		})
	default:
		return nil, fmt.Errorf("unknown api_type: %s (use openai|claude)", apiType)
	}
}

// modelOptions 把统一的 --reasoning 等级翻译成各 provider 的调用期选项。
// 只传推理等级对应的 option；off 时返回 nil，沿用模型构造时的默认行为。
func modelOptions(apiType, level string) ([]model.Option, error) {
	if level == "" || level == "off" {
		return nil, nil
	}

	switch apiType {
	case apiTypeOpenAI:
		var effort openai.ReasoningEffortLevel
		switch level {
		case "low":
			effort = openai.ReasoningEffortLevelLow
		case "medium":
			effort = openai.ReasoningEffortLevelMedium
		case "high":
			effort = openai.ReasoningEffortLevelHigh
		default:
			return nil, fmt.Errorf("invalid --reasoning %q: use off|low|medium|high", level)
		}
		return []model.Option{openai.WithReasoningEffort(effort)}, nil

	case apiTypeClaude:
		var budget int64
		switch level {
		case "low":
			budget = 1024 // Anthropic 要求 budget_tokens >= 1024
		case "medium":
			budget = 4096
		case "high":
			budget = 8192
		default:
			return nil, fmt.Errorf("invalid --reasoning %q: use off|low|medium|high", level)
		}
		cfg := anthropic.ThinkingConfigParamOfEnabled(budget)
		return []model.Option{
			claude.WithThinkingConfig(&cfg),
			model.WithMaxTokens(int(budget) + 2048), // Anthropic 要求 max_tokens > budget_tokens
		}, nil

	default:
		return nil, fmt.Errorf("unknown api_type: %s", apiType)
	}
}

// switchableChatModel 是 Agent 持有的稳定模型句柄。
// Agent 和 Runner 只构造一次，切换供应商/模型时替换内部实现，
// 避免重建整个 Agent；工具绑定会同步应用到新模型。
type switchableChatModel struct {
	mu      sync.RWMutex
	current model.ToolCallingChatModel
	targets map[string]modelTarget
	tools   []*schema.ToolInfo
	build   func(context.Context, modelTarget) (model.ToolCallingChatModel, error)
}

func newSwitchableChatModel(base model.ToolCallingChatModel, targets map[string]modelTarget) *switchableChatModel {
	return &switchableChatModel{
		current: base,
		targets: targets,
		build:   buildTargetModel,
	}
}

func buildTargetModel(ctx context.Context, target modelTarget) (model.ToolCallingChatModel, error) {
	return newModel(ctx, target.choice.APIType, target.settings, target.choice.Model)
}

func (s *switchableChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	s.mu.RLock()
	current := s.current
	s.mu.RUnlock()
	return current.Generate(ctx, input, opts...)
}

func (s *switchableChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	s.mu.RLock()
	current := s.current
	s.mu.RUnlock()
	return current.Stream(ctx, input, opts...)
}

func (s *switchableChatModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bound, err := s.current.WithTools(tools)
	if err != nil {
		return nil, err
	}
	s.current = bound
	s.tools = append([]*schema.ToolInfo(nil), tools...)
	return s, nil
}

// Switch 构造目标模型并替换当前实现；未在配置中声明的组合会报错。
func (s *switchableChatModel) Switch(ctx context.Context, provider, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	target, ok := s.targets[modelKey(provider, name)]
	if !ok {
		return fmt.Errorf("未配置模型 %s/%s", provider, name)
	}
	next, err := s.build(ctx, target)
	if err != nil {
		return err
	}
	if len(s.tools) > 0 {
		next, err = next.WithTools(s.tools)
		if err != nil {
			return fmt.Errorf("bind tools for %s/%s: %w", provider, name, err)
		}
	}
	s.current = next
	return nil
}

// summaryModel 持有摘要用的独立模型实例。它不绑定任何工具，
// 否则摘要请求会携带工具定义，模型可能继续调用工具而不是总结对话。
type summaryModel struct {
	mu      sync.RWMutex
	current model.BaseModel[*schema.Message]
	targets map[string]modelTarget
}

func newSummaryModel(base model.ToolCallingChatModel, targets map[string]modelTarget) *summaryModel {
	return &summaryModel{current: base, targets: targets}
}

func (s *summaryModel) get() model.BaseModel[*schema.Message] {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

// Switch 跟随 /model 切换摘要模型，保持与主模型同供应商。
func (s *summaryModel) Switch(ctx context.Context, provider, name string) error {
	target, ok := s.targets[modelKey(provider, name)]
	if !ok {
		return fmt.Errorf("未配置模型 %s/%s", provider, name)
	}
	next, err := newModel(ctx, target.choice.APIType, target.settings, target.choice.Model)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.current = next
	s.mu.Unlock()
	return nil
}

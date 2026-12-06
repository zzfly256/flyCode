package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/summarization"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// ---------------------------------------------------------------------------
// token 估算
//
// Eino 默认按"4 字符 = 1 token"估算，对中文明显偏低（中文常见 1~2 token/字）。
// 这里做 CJK 感知：ASCII 按 4 字符/token，CJK 按 1.5 token/字，宁可高估以免压缩触发过晚。
// ---------------------------------------------------------------------------

func isWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F, // Hangul Jamo
		r == 0x2329, r == 0x232A,
		r >= 0x2E80 && r <= 0xA4CF && r != 0x303F, // CJK 部首、假名、汉字
		r >= 0xAC00 && r <= 0xD7A3,                // Hangul 音节
		r >= 0xF900 && r <= 0xFAFF,                // CJK 兼容汉字
		r >= 0xFE30 && r <= 0xFE6F,                // CJK 兼容形式
		r >= 0xFF00 && r <= 0xFF60,                // 全角 ASCII
		r >= 0xFFE0 && r <= 0xFFE6,
		r >= 0x20000 && r <= 0x2FFFD,
		r >= 0x30000 && r <= 0x3FFFD:
		return true
	}
	return false
}

// estimateTokens 估算单段文本的 token 数。
func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	var ascii, wide int
	for _, r := range s {
		if isWideRune(r) {
			wide++
		} else {
			ascii++
		}
	}
	return ascii/4 + wide*3/2
}

// estimateMessageTokens 估算单条消息（含工具调用与推理内容）的 token 数。
func estimateMessageTokens(m *schema.Message) int {
	if m == nil {
		return 0
	}
	tokens := 4 // role 与消息结构开销
	tokens += estimateTokens(m.Content)
	tokens += estimateTokens(m.ReasoningContent)
	tokens += estimateTokens(m.Name)
	tokens += estimateTokens(m.ToolCallID)
	for _, tc := range m.ToolCalls {
		tokens += 8 + estimateTokens(tc.Function.Name) + estimateTokens(tc.Function.Arguments)
	}
	return tokens
}

// estimateMessagesTokens 估算消息列表的 token 数。
func estimateMessagesTokens(msgs []*schema.Message) int {
	total := 0
	for _, m := range msgs {
		total += estimateMessageTokens(m)
	}
	return total
}

// estimateToolInfosTokens 估算工具定义占用的 token 数。
func estimateToolInfosTokens(tools []*schema.ToolInfo) int {
	total := 0
	for _, t := range tools {
		if t == nil {
			continue
		}
		total += 8 + estimateTokens(t.Name) + estimateTokens(t.Desc)
		if t.ParamsOneOf != nil {
			if b, err := json.Marshal(t.ParamsOneOf); err == nil {
				total += estimateTokens(string(b))
			}
		}
	}
	return total
}

// reductionTokenCounter 供 reduction 中间件使用的 CJK 感知 token 计数。
func reductionTokenCounter(_ context.Context, msgs []*schema.Message, tools []*schema.ToolInfo) (int64, error) {
	return int64(estimateMessagesTokens(msgs) + estimateToolInfosTokens(tools)), nil
}

// ---------------------------------------------------------------------------
// 压缩后保留的近期原文
// ---------------------------------------------------------------------------

// selectRecentTail 从消息尾部保留约 budget tokens 的原文，并保证不切断
// tool_call / tool_result 配对：尾部不能以 tool 消息开头，必要时向前回退到
// 发起该批工具调用的 assistant 消息。system 消息由摘要路径统一保留，不进尾部。
func selectRecentTail(msgs []*schema.Message, budget int) []*schema.Message {
	if budget <= 0 || len(msgs) == 0 {
		return nil
	}
	start := len(msgs)
	used := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m == nil || m.Role == schema.System {
			continue
		}
		t := estimateMessageTokens(m)
		if start == len(msgs) {
			// 至少保留最后一条，避免压缩后上下文完全没有近期信息。
			start = i
			used += t
			continue
		}
		if used+t > budget {
			break
		}
		start = i
		used += t
	}
	if start >= len(msgs) {
		return nil
	}
	for start > 0 && msgs[start] != nil && msgs[start].Role == schema.Tool {
		start--
	}

	tail := make([]*schema.Message, 0, len(msgs)-start)
	for _, m := range msgs[start:] {
		if m == nil || m.Role == schema.System {
			continue
		}
		tail = append(tail, m)
	}
	return tail
}

// splitLeadingSystem 拆出开头的 system 消息，与 summarization 内部拆分口径一致。
func splitLeadingSystem(msgs []*schema.Message) (system, rest []*schema.Message) {
	for _, m := range msgs {
		if m == nil {
			continue
		}
		if m.Role != schema.System {
			break
		}
		system = append(system, m)
	}
	return system, msgs[len(system):]
}

// ---------------------------------------------------------------------------
// 压缩器
// ---------------------------------------------------------------------------

// Compactor 把当前模型上下文压缩为「system + 摘要 + 近期原文」。
type Compactor interface {
	// Compact 返回压缩后的完整上下文。instruction 为 /compact 的聚焦指令，可为空；
	// transcriptPath 是会话文件路径，会写进摘要供模型用 read 工具回查原始记录。
	Compact(ctx context.Context, msgs []*schema.Message, instruction, transcriptPath string) ([]*schema.Message, error)
}

// summarizationCompactor 基于 Eino summarization 中间件实现压缩。
// 摘要模型是独立实例、不绑定工具，避免模型在摘要请求里继续调用工具。
type summarizationCompactor struct {
	cfg     summarizationConfig
	modelFn func() model.BaseModel[*schema.Message]
}

var _ Compactor = (*summarizationCompactor)(nil)

func newSummarizationCompactor(cfg summarizationConfig, modelFn func() model.BaseModel[*schema.Message]) *summarizationCompactor {
	return &summarizationCompactor{cfg: cfg, modelFn: modelFn}
}

func (c *summarizationCompactor) Compact(ctx context.Context, msgs []*schema.Message, instruction, transcriptPath string) ([]*schema.Message, error) {
	if len(msgs) == 0 {
		return nil, errors.New("没有可压缩的上下文")
	}
	if c.modelFn == nil {
		return nil, errors.New("摘要模型未配置")
	}
	summaryModel := c.modelFn()
	if summaryModel == nil {
		return nil, errors.New("摘要模型不可用")
	}

	keepRecent := c.cfg.KeepRecentTokens
	retries := c.cfg.retries()

	mw, err := summarization.New(ctx, &summarization.Config{
		Model: summaryModel,
		Retry: &summarization.RetryConfig{MaxRetries: &retries},
		Finalize: func(fctx context.Context, original []*schema.Message, summary *schema.Message) ([]*schema.Message, error) {
			// 先用官方后处理：保留 system、替换 <all_user_messages>、加前后缀并打内部标记。
			base, err := summarization.DefaultFinalize(fctx, original, summary)
			if err != nil {
				return nil, err
			}
			if transcriptPath != "" && len(base) > 0 {
				if last := base[len(base)-1]; last != nil {
					last.Content = last.Content + "\n\n" + transcriptHint(transcriptPath)
				}
			}
			// 再追加近期原文，避免压缩后模型完全失去最近几轮的工具细节。
			return append(base, selectRecentTail(original, keepRecent)...), nil
		},
		GenModelInput: func(_ context.Context, sysInstruction, userInstruction *schema.Message, original []*schema.Message) ([]*schema.Message, error) {
			_, contextMsgs := splitLeadingSystem(original)
			input := make([]*schema.Message, 0, len(contextMsgs)+3)
			input = append(input, sysInstruction)
			input = append(input, contextMsgs...)
			input = append(input, userInstruction)
			if focus := strings.TrimSpace(instruction); focus != "" {
				input = append(input, schema.UserMessage("额外聚焦要求（优先级最高，摘要中必须体现）：\n"+focus))
			}
			return input, nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("构造摘要中间件失败: %w", err)
	}

	typed, ok := mw.(*summarization.TypedMiddleware[*schema.Message])
	if !ok {
		return nil, fmt.Errorf("摘要中间件类型不符合预期: %T", mw)
	}
	// Summarize 不检查触发条件，触发判断由应用层按配置阈值完成。
	out, err := typed.Summarize(ctx, &adk.ChatModelAgentState{Messages: msgs})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("压缩结果为空")
	}
	return out, nil
}

func transcriptHint(path string) string {
	return fmt.Sprintf("完整对话记录保存在 %s（append-only，含压缩前的原始消息）。"+
		"需要更早的细节时，用 read 工具回查该文件。", path)
}

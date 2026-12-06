package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// ---------------------------------------------------------------------------
// token 估算
// ---------------------------------------------------------------------------

func TestEstimateTokensIsCJKAware(t *testing.T) {
	// 纯 ASCII：4 字符 ≈ 1 token。
	if got := estimateTokens(strings.Repeat("a", 400)); got != 100 {
		t.Fatalf("ascii tokens = %d, want 100", got)
	}
	// 中文按 1.5 token/字，明显高于 Eino 默认的 1/4 估算。
	if got := estimateTokens(strings.Repeat("中", 100)); got != 150 {
		t.Fatalf("cjk tokens = %d, want 150", got)
	}
	if got := estimateTokens(""); got != 0 {
		t.Fatalf("empty tokens = %d, want 0", got)
	}
	if estimateTokens("中文abc") <= estimateTokens("abc") {
		t.Fatal("mixed text should cost more than ascii-only")
	}
}

func TestEstimateMessageTokensCountsToolCallsAndReasoning(t *testing.T) {
	plain := &schema.Message{Role: schema.Assistant, Content: "hello"}
	withExtras := &schema.Message{
		Role:             schema.Assistant,
		Content:          "hello",
		ReasoningContent: strings.Repeat("想", 40),
		ToolCalls: []schema.ToolCall{
			{ID: "1", Function: schema.FunctionCall{Name: "bash", Arguments: `{"command":"ls -la"}`}},
		},
	}
	if estimateMessageTokens(nil) != 0 {
		t.Fatal("nil message should cost 0")
	}
	if estimateMessageTokens(withExtras) <= estimateMessageTokens(plain) {
		t.Fatal("tool calls and reasoning must add tokens")
	}
	if got := estimateMessagesTokens([]*schema.Message{plain, withExtras}); got != estimateMessageTokens(plain)+estimateMessageTokens(withExtras) {
		t.Fatalf("sum mismatch: %d", got)
	}
}

func TestEstimateToolInfosTokens(t *testing.T) {
	if got := estimateToolInfosTokens(nil); got != 0 {
		t.Fatalf("nil tools = %d, want 0", got)
	}
	tools := []*schema.ToolInfo{{Name: "read", Desc: "读取文件内容"}}
	if estimateToolInfosTokens(tools) <= 8 {
		t.Fatalf("tool tokens = %d, want > 8", estimateToolInfosTokens(tools))
	}
}

func TestReductionTokenCounterMatchesEstimator(t *testing.T) {
	msgs := []*schema.Message{schema.UserMessage("你好"), {Role: schema.Assistant, Content: "hi"}}
	got, err := reductionTokenCounter(context.Background(), msgs, nil)
	if err != nil {
		t.Fatalf("reductionTokenCounter: %v", err)
	}
	if int(got) != estimateMessagesTokens(msgs) {
		t.Fatalf("counter = %d, want %d", got, estimateMessagesTokens(msgs))
	}
}

// ---------------------------------------------------------------------------
// 压缩后保留的近期原文
// ---------------------------------------------------------------------------

func TestSelectRecentTailKeepsBudgetAndOrder(t *testing.T) {
	msgs := []*schema.Message{
		schema.UserMessage(strings.Repeat("a", 4000)), // ~1000 tokens
		schema.UserMessage(strings.Repeat("b", 4000)),
		schema.UserMessage("recent"),
	}
	tail := selectRecentTail(msgs, 100)
	if len(tail) != 1 || tail[0].Content != "recent" {
		t.Fatalf("tail = %d msgs, want only the last one", len(tail))
	}
	// 预算足够时保留多条，且顺序不变。
	tail = selectRecentTail(msgs, 5000)
	if len(tail) != 3 || tail[0].Content != msgs[0].Content || tail[2].Content != "recent" {
		t.Fatalf("tail order wrong: %d msgs", len(tail))
	}
}

func TestSelectRecentTailAlwaysKeepsLastMessage(t *testing.T) {
	msgs := []*schema.Message{schema.UserMessage(strings.Repeat("x", 100000))}
	tail := selectRecentTail(msgs, 1)
	if len(tail) != 1 {
		t.Fatalf("tail = %d, want 1 (至少保留最后一条)", len(tail))
	}
}

func TestSelectRecentTailDoesNotCutToolPairs(t *testing.T) {
	// assistant 很大、tool 结果很小：预算只够覆盖 tool 结果时，边界会落在 tool 上，
	// 此时必须回退到发起调用的 assistant，否则上下文里出现孤立的 tool 结果。
	msgs := []*schema.Message{
		schema.UserMessage("任务"),
		{
			Role:      schema.Assistant,
			Content:   strings.Repeat("推理", 2000),
			ToolCalls: []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "bash", Arguments: "{}"}}},
		},
		{Role: schema.Tool, ToolCallID: "c1", ToolName: "bash", Content: "ok"},
		schema.UserMessage("继续"),
	}
	tail := selectRecentTail(msgs, 50)
	if len(tail) < 3 {
		t.Fatalf("tail = %d msgs, want assistant+tool+user", len(tail))
	}
	if tail[0].Role != schema.Assistant || len(tail[0].ToolCalls) == 0 {
		t.Fatalf("tail must start with the tool-calling assistant, got role=%s", tail[0].Role)
	}
	for i, m := range tail {
		if m.Role == schema.Tool && i == 0 {
			t.Fatal("tail starts with orphan tool result")
		}
	}
	// 回退后 tool 结果必须仍然在尾部内。
	found := false
	for _, m := range tail {
		if m.Role == schema.Tool && m.ToolCallID == "c1" {
			found = true
		}
	}
	if !found {
		t.Fatal("tool result lost after back-off")
	}
}

func TestSelectRecentTailSkipsSystemMessages(t *testing.T) {
	msgs := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("u1"),
		schema.SystemMessage("sys2"),
		schema.UserMessage("u2"),
	}
	tail := selectRecentTail(msgs, 10000)
	for _, m := range tail {
		if m.Role == schema.System {
			t.Fatal("system message must not appear in tail")
		}
	}
	if len(tail) != 2 {
		t.Fatalf("tail = %d, want 2", len(tail))
	}
}

func TestSelectRecentTailEdgeCases(t *testing.T) {
	if got := selectRecentTail(nil, 100); got != nil {
		t.Fatalf("nil input = %+v", got)
	}
	if got := selectRecentTail([]*schema.Message{schema.UserMessage("x")}, 0); got != nil {
		t.Fatalf("zero budget = %+v, want nil", got)
	}
}

func TestSplitLeadingSystem(t *testing.T) {
	msgs := []*schema.Message{
		schema.SystemMessage("s1"),
		schema.SystemMessage("s2"),
		schema.UserMessage("u"),
		schema.SystemMessage("s3"),
	}
	sys, rest := splitLeadingSystem(msgs)
	if len(sys) != 2 || len(rest) != 2 {
		t.Fatalf("sys=%d rest=%d, want 2/2", len(sys), len(rest))
	}
	if rest[1].Role != schema.System {
		t.Fatal("non-leading system message must stay in rest")
	}
}

// ---------------------------------------------------------------------------
// 压缩器
// ---------------------------------------------------------------------------

// fakeSummaryModel 实现 model.BaseModel[*schema.Message]，返回固定摘要文本。
type fakeSummaryModel struct {
	reply   string
	err     error
	calls   int
	lastIn  []*schema.Message
	toolsIn int
}

func (f *fakeSummaryModel) Generate(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	f.calls++
	f.lastIn = input
	if f.err != nil {
		return nil, f.err
	}
	return schema.AssistantMessage(f.reply, nil), nil
}

func (f *fakeSummaryModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("stream not supported in fake")
}

func TestCompactorReplacesHistoryWithSummaryAndTail(t *testing.T) {
	fake := &fakeSummaryModel{reply: "<analysis>x</analysis>\n<summary>压缩摘要</summary>"}
	c := newSummarizationCompactor(summarizationConfig{KeepRecentTokens: 100000}, func() model.BaseModel[*schema.Message] { return fake })

	msgs := []*schema.Message{
		schema.SystemMessage("系统指令"),
		schema.UserMessage("第一个问题"),
		{Role: schema.Assistant, Content: "第一个回答"},
		schema.UserMessage("第二个问题"),
	}
	out, err := c.Compact(context.Background(), msgs, "", "/tmp/session.jsonl")
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("summary model calls = %d, want 1", fake.calls)
	}
	if len(out) < 3 {
		t.Fatalf("out = %d msgs, want system + summary + tail", len(out))
	}
	if out[0].Role != schema.System || out[0].Content != "系统指令" {
		t.Fatalf("system message not preserved: %+v", out[0])
	}
	joined := ""
	for _, m := range out {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "压缩摘要") {
		t.Fatalf("summary missing: %q", joined)
	}
	if !strings.Contains(joined, "/tmp/session.jsonl") {
		t.Fatalf("transcript hint missing: %q", joined)
	}
	// 近期原文必须保留。
	if !strings.Contains(joined, "第二个问题") {
		t.Fatalf("recent tail missing: %q", joined)
	}
}

func TestCompactorPassesFocusInstruction(t *testing.T) {
	fake := &fakeSummaryModel{reply: "<summary>s</summary>"}
	c := newSummarizationCompactor(summarizationConfig{KeepRecentTokens: 0}, func() model.BaseModel[*schema.Message] { return fake })

	_, err := c.Compact(context.Background(), []*schema.Message{schema.UserMessage("q")}, "重点保留数据库迁移细节", "")
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	found := false
	for _, m := range fake.lastIn {
		if strings.Contains(m.Content, "重点保留数据库迁移细节") {
			found = true
		}
	}
	if !found {
		t.Fatalf("focus instruction not sent to model: %+v", fake.lastIn)
	}
}

func TestCompactorKeepsRecentTailWithinBudget(t *testing.T) {
	fake := &fakeSummaryModel{reply: "<summary>s</summary>"}
	c := newSummarizationCompactor(summarizationConfig{KeepRecentTokens: 1}, func() model.BaseModel[*schema.Message] { return fake })

	msgs := []*schema.Message{
		schema.UserMessage(strings.Repeat("a", 4000)),
		schema.UserMessage(strings.Repeat("b", 4000)),
		schema.UserMessage("最近一条"),
	}
	out, err := c.Compact(context.Background(), msgs, "", "")
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	tailCount := 0
	for _, m := range out {
		if m.Content == "最近一条" {
			tailCount++
		}
		if strings.HasPrefix(m.Content, "aaaa") || strings.HasPrefix(m.Content, "bbbb") {
			t.Fatal("old messages must be dropped when budget is tiny")
		}
	}
	if tailCount != 1 {
		t.Fatalf("recent message count = %d, want 1", tailCount)
	}
}

func TestCompactorPropagatesModelError(t *testing.T) {
	fake := &fakeSummaryModel{err: errors.New("boom")}
	c := newSummarizationCompactor(summarizationConfig{}, func() model.BaseModel[*schema.Message] { return fake })
	if _, err := c.Compact(context.Background(), []*schema.Message{schema.UserMessage("q")}, "", ""); err == nil {
		t.Fatal("expected error")
	}
}

func TestCompactorRejectsEmptyInputAndMissingModel(t *testing.T) {
	c := newSummarizationCompactor(summarizationConfig{}, func() model.BaseModel[*schema.Message] { return nil })
	if _, err := c.Compact(context.Background(), nil, "", ""); err == nil {
		t.Fatal("expected error for empty input")
	}
	if _, err := c.Compact(context.Background(), []*schema.Message{schema.UserMessage("q")}, "", ""); err == nil {
		t.Fatal("expected error for nil model")
	}
}

func TestCompactorRetriesOnFailure(t *testing.T) {
	fake := &fakeSummaryModel{err: errors.New("transient")}
	retries := 2
	c := newSummarizationCompactor(summarizationConfig{MaxRetries: &retries}, func() model.BaseModel[*schema.Message] { return fake })
	if _, err := c.Compact(context.Background(), []*schema.Message{schema.UserMessage("q")}, "", ""); err == nil {
		t.Fatal("expected error")
	}
	if fake.calls != 3 {
		t.Fatalf("model calls = %d, want 3 (1 + 2 retries)", fake.calls)
	}
}

func TestTranscriptHintMentionsReadTool(t *testing.T) {
	hint := transcriptHint("/tmp/a.jsonl")
	if !strings.Contains(hint, "/tmp/a.jsonl") || !strings.Contains(hint, readToolName) {
		t.Fatalf("hint = %q", hint)
	}
}

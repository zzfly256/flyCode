package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"charm.land/bubbles/v2/viewport"

	"charm.land/lipgloss/v2"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	"github.com/cloudwego/eino/schema"
)

func testChoices() []modelChoice {
	return []modelChoice{
		{Provider: "alpha", Model: "fast", APIType: apiTypeOpenAI, ContextWindow: 128000, ReasoningLevels: []string{"low", "medium", "high"}},
		{Provider: "alpha", Model: "deep", APIType: apiTypeOpenAI, ContextWindow: 1000000, ReasoningLevels: []string{"high", "medium"}},
		{Provider: "beta", Model: "fast", APIType: apiTypeClaude, ContextWindow: 200000, ReasoningLevels: []string{"medium", "low"}},
		{Provider: "beta", Model: "org/model", APIType: apiTypeClaude, ContextWindow: 64000, ReasoningLevels: []string{"off"}},
	}
}

func TestResolveModelChoice(t *testing.T) {
	choices := testChoices()
	cases := []struct {
		name     string
		spec     string
		provider string
		want     string
		ok       bool
	}{
		{name: "exact provider model", spec: "beta/fast", provider: "alpha", want: "beta / fast", ok: true},
		{name: "unique model in any provider", spec: "deep", provider: "alpha", want: "alpha / deep", ok: true},
		{name: "same name prefers current provider", spec: "fast", provider: "beta", want: "beta / fast", ok: true},
		{name: "ambiguous across providers", spec: "fast", provider: "gamma", want: "", ok: false},
		{name: "model name contains slash", spec: "beta/org/model", provider: "alpha", want: "beta / org/model", ok: true},
		{name: "unknown model", spec: "missing", provider: "alpha", want: "", ok: false},
		{name: "empty spec", spec: "", provider: "alpha", want: "", ok: false},
	}
	m := &tuiModel{cfg: TUIConfig{Provider: "alpha", Models: choices}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m.cfg.Provider = tc.provider
			got, ok := m.resolveModelChoice(tc.spec)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (got %+v)", ok, tc.ok, got)
			}
			if ok && got.label() != tc.want {
				t.Fatalf("choice = %q, want %q", got.label(), tc.want)
			}
		})
	}
}

func TestApplyModelChoiceSuccess(t *testing.T) {
	choices := testChoices()
	var switchedProvider, switchedModel string
	m := &tuiModel{cfg: TUIConfig{
		Provider:  "alpha",
		APIType:   apiTypeOpenAI,
		Model:     "fast",
		Reasoning: "low",
		Models:    choices,
		SwitchModel: func(_ context.Context, provider, name string) error {
			switchedProvider, switchedModel = provider, name
			return nil
		},
	}}

	cmd := m.applyModelChoice(choices[1])
	if cmd == nil {
		t.Fatal("expected notice command")
	}
	msg, ok := cmd().(noticeMsg)
	if !ok || msg.isErr {
		t.Fatalf("notice = %#v", msg)
	}
	if switchedProvider != "alpha" || switchedModel != "deep" {
		t.Fatalf("switch called with %s/%s", switchedProvider, switchedModel)
	}
	if m.cfg.Provider != "alpha" || m.cfg.Model != "deep" || m.cfg.Reasoning != "high" {
		t.Fatalf("cfg not updated: %+v", m.cfg)
	}
	if got := m.cfg.ReasoningLevels; len(got) != 2 || got[0] != "high" || got[1] != "medium" {
		t.Fatalf("reasoning levels = %v, want [high medium]", got)
	}
}

func TestApplyModelChoiceKeepsStateOnFailure(t *testing.T) {
	choices := testChoices()
	m := &tuiModel{cfg: TUIConfig{
		Provider:  "alpha",
		APIType:   apiTypeOpenAI,
		Model:     "fast",
		Reasoning: "low",
		Models:    choices,
		SwitchModel: func(context.Context, string, string) error {
			return errors.New("network down")
		},
	}}

	cmd := m.applyModelChoice(choices[2])
	msg, ok := cmd().(noticeMsg)
	if !ok || !msg.isErr {
		t.Fatalf("notice = %#v, want error", msg)
	}
	if m.cfg.Provider != "alpha" || m.cfg.Model != "fast" || m.cfg.Reasoning != "low" {
		t.Fatalf("cfg changed after failure: %+v", m.cfg)
	}
}

func TestApplyModelChoiceSameModelDoesNotSwitch(t *testing.T) {
	choices := testChoices()
	calls := 0
	m := &tuiModel{cfg: TUIConfig{
		Provider: "alpha",
		APIType:  apiTypeOpenAI,
		Model:    "fast",
		Models:   choices,
		SwitchModel: func(context.Context, string, string) error {
			calls++
			return nil
		},
	}}
	cmd := m.applyModelChoice(choices[0])
	msg, ok := cmd().(noticeMsg)
	if !ok || msg.isErr {
		t.Fatalf("notice = %#v", msg)
	}
	if calls != 0 {
		t.Fatalf("SwitchModel called %d times, want 0", calls)
	}
}

func TestScrollWindowBoundsAndWindow(t *testing.T) {
	var w scrollWindow
	for range 10 {
		w.move(1, 10)
	}
	if w.index != 9 || w.offset != 2 {
		t.Fatalf("after down: index=%d offset=%d, want 9/2", w.index, w.offset)
	}
	start, end := w.visibleRange(10)
	if start != 2 || end != 10 {
		t.Fatalf("visible range = %d:%d, want 2:10", start, end)
	}
	w.move(-20, 10)
	if w.index != 0 || w.offset != 0 {
		t.Fatalf("after up: index=%d offset=%d, want 0/0", w.index, w.offset)
	}
}

func TestModelPickerOpensAtCurrentChoice(t *testing.T) {
	choices := testChoices()
	var p modelPicker
	p.openWith(choices, choices[3])
	if !p.open || p.scroll.index != 3 {
		t.Fatalf("open=%v index=%d, want true/3", p.open, p.scroll.index)
	}
	if got := p.height(); got != len(choices)+1 {
		t.Fatalf("height = %d, want %d", got, len(choices)+1)
	}
	selected, ok := p.selected()
	if !ok || selected.label() != "beta / org/model" {
		t.Fatalf("selected = %+v, ok=%v", selected, ok)
	}
}

func TestFormatContextWindow(t *testing.T) {
	cases := map[int]string{
		0:       "?",
		128000:  "128K",
		200000:  "200K",
		1000000: "1M",
		1234:    "1234",
	}
	for in, want := range cases {
		if got := formatContextWindow(in); got != want {
			t.Errorf("formatContextWindow(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestIsToolError(t *testing.T) {
	for _, result := range []string{"ERROR: boom", "  ERROR: timeout", "\nERROR: x"} {
		if !isToolError(result) {
			t.Errorf("expected error tool result %q", result)
		}
	}
	for _, result := range []string{"", "ok", "error: lowercase", "warning ERROR: inside"} {
		if isToolError(result) {
			t.Errorf("unexpected error tool result %q", result)
		}
	}
}

func TestReadMessageStreamEmitsChunksAndConcats(t *testing.T) {
	chunks := []*schema.Message{
		{Role: schema.Assistant, ReasoningContent: "think ", Content: "he"},
		{Role: schema.Assistant, ReasoningContent: "more", Content: "llo"},
	}
	var seen []string
	full, err := readMessageStream(schema.StreamReaderFromArray(chunks), func(chunk *schema.Message) {
		seen = append(seen, chunk.Content)
	})
	if err != nil {
		t.Fatalf("readMessageStream: %v", err)
	}
	if len(seen) != 2 || seen[0] != "he" || seen[1] != "llo" {
		t.Fatalf("seen chunks = %v", seen)
	}
	if full.Content != "hello" || full.ReasoningContent != "think more" {
		t.Fatalf("full message = %+v", full)
	}
}

func TestAppendStreamChunkSeparatesThinkingAndContent(t *testing.T) {
	m := &tuiModel{thinkingIdx: -1, assistantIdx: -1}
	for _, chunk := range []struct {
		reasoning string
		content   string
	}{
		{"想", ""},
		{"一下", ""},
		{"", "答"},
		{"", "案"},
	} {
		m.appendStreamChunk(streamChunkMsg{
			msg:  &schema.Message{Role: schema.Assistant, ReasoningContent: chunk.reasoning, Content: chunk.content},
			role: schema.Assistant,
		})
	}
	if len(m.blocks) != 2 {
		t.Fatalf("blocks = %d, want 2", len(m.blocks))
	}
	if m.blocks[0].kind != blockThinking || m.blocks[0].text != "想一下" {
		t.Fatalf("thinking block = %+v", m.blocks[0])
	}
	if m.blocks[1].kind != blockAssistant || m.blocks[1].raw != "答案" {
		t.Fatalf("assistant block = %+v", m.blocks[1])
	}
}

func TestFinishStreamAddsToolCallsWithoutDuplicatingContent(t *testing.T) {
	m := &tuiModel{thinkingIdx: -1, assistantIdx: -1}
	m.appendStreamChunk(streamChunkMsg{
		msg:  &schema.Message{Role: schema.Assistant, Content: "calling"},
		role: schema.Assistant,
	})
	m.finishStream(streamDoneMsg{
		msg: &schema.Message{
			Role:    schema.Assistant,
			Content: "calling",
			ToolCalls: []schema.ToolCall{
				{ID: "call-1", Function: schema.FunctionCall{Name: "read", Arguments: `{"path":"a"}`}},
			},
		},
		role:     schema.Assistant,
		streamed: true,
	})
	if len(m.blocks) != 2 {
		t.Fatalf("blocks = %d, want assistant + tool", len(m.blocks))
	}
	if m.blocks[0].kind != blockAssistant || m.blocks[0].raw != "calling" {
		t.Fatalf("assistant block = %+v", m.blocks[0])
	}
	if m.blocks[1].kind != blockTool || m.blocks[1].name != "read" {
		t.Fatalf("tool block = %+v", m.blocks[1])
	}
}

func TestToolStreamChunksAccumulateAndFinalize(t *testing.T) {
	m := &tuiModel{thinkingIdx: -1, assistantIdx: -1}
	m.appendToolCalls([]schema.ToolCall{{ID: "call-1", Function: schema.FunctionCall{Name: "bash"}}})
	for _, part := range []string{"par", "tial"} {
		m.appendStreamChunk(streamChunkMsg{
			msg:  &schema.Message{Role: schema.Tool, ToolCallID: "call-1", Content: part},
			role: schema.Tool,
		})
	}
	m.finishStream(streamDoneMsg{
		msg:      &schema.Message{Role: schema.Tool, ToolCallID: "call-1", Content: "partial"},
		role:     schema.Tool,
		streamed: true,
	})
	tool := m.blocks[len(m.blocks)-1]
	if tool.kind != blockTool || tool.result != "partial" || !tool.done {
		t.Fatalf("tool block = %+v", tool)
	}
}

func TestViewModelFitsTerminal(t *testing.T) {
	m := newTUIModel(TUIConfig{}, nil, "")
	m.width, m.height = 120, 36
	m.layout()
	m.composer.Focus()
	m.composer.SetValue("你好年")
	v := m.View()
	t.Logf("cursor=%+v content width=%d height=%d", v.Cursor, lipgloss.Width(v.Content), lipgloss.Height(v.Content))
	if v.Cursor == nil {
		t.Fatal("cursor is nil")
	}
	if v.Cursor.X < 0 || v.Cursor.X >= m.width || v.Cursor.Y < 0 || v.Cursor.Y >= m.height {
		t.Fatalf("cursor out of bounds: %+v", v.Cursor)
	}
	if got := lipgloss.Height(v.Content); got > m.height {
		t.Fatalf("view height = %d, terminal height = %d", got, m.height)
	}
	if got := lipgloss.Width(v.Content); got > m.width {
		t.Fatalf("view width = %d, terminal width = %d", got, m.width)
	}
	for i, line := range strings.Split(v.Content, "\n") {
		if got := lipgloss.Width(line); got > m.width {
			t.Fatalf("line %d width = %d, terminal width = %d", i, got, m.width)
		}
	}
}

func TestReasoningPickerSwitchesAllowedLevel(t *testing.T) {
	m := &tuiModel{cfg: TUIConfig{
		APIType:         apiTypeOpenAI,
		Reasoning:       "medium",
		ReasoningLevels: []string{"medium", "low", "high"},
	}}
	if cmd := m.openReasoningPicker(); cmd != nil {
		t.Fatalf("openReasoningPicker command = %v, want nil", cmd)
	}
	if !m.reasoningPicker.open || m.reasoningPicker.scroll.index != 0 {
		t.Fatalf("picker open=%v index=%d", m.reasoningPicker.open, m.reasoningPicker.scroll.index)
	}
	m.reasoningPicker.move(1)
	cmd := m.acceptReasoning()
	msg, ok := cmd().(noticeMsg)
	if !ok || msg.isErr {
		t.Fatalf("notice = %#v", msg)
	}
	if m.cfg.Reasoning != "low" || m.reasoningPicker.open {
		t.Fatalf("reasoning=%q pickerOpen=%v", m.cfg.Reasoning, m.reasoningPicker.open)
	}
}

func TestReasoningRejectsLevelOutsideModelList(t *testing.T) {
	m := &tuiModel{cfg: TUIConfig{
		APIType:         apiTypeOpenAI,
		Reasoning:       "medium",
		ReasoningLevels: []string{"medium", "high"},
	}}
	cmd := m.applyReasoning("off")
	msg, ok := cmd().(noticeMsg)
	if !ok || !msg.isErr {
		t.Fatalf("notice = %#v, want error", msg)
	}
	if m.cfg.Reasoning != "medium" {
		t.Fatalf("reasoning changed to %q", m.cfg.Reasoning)
	}
}

func TestReasoningSingleLevelDoesNotOpenPicker(t *testing.T) {
	m := &tuiModel{cfg: TUIConfig{
		APIType:         apiTypeOpenAI,
		Reasoning:       "off",
		ReasoningLevels: []string{"off"},
	}}
	cmd := m.openReasoningPicker()
	if cmd == nil {
		t.Fatal("expected notice command")
	}
	if _, ok := cmd().(noticeMsg); !ok {
		t.Fatal("expected notice message")
	}
	if m.reasoningPicker.open {
		t.Fatal("picker should stay closed for a single level")
	}
}

func TestModelChoiceReasoningHelpers(t *testing.T) {
	c := modelChoice{ReasoningLevels: []string{"high", "low"}}
	if got := c.defaultReasoning(); got != "high" {
		t.Fatalf("default = %q, want high", got)
	}
	if !c.allowsReasoning("low") || c.allowsReasoning("medium") {
		t.Fatal("allowsReasoning returned unexpected result")
	}
}

func TestSlashItemsIncludeCommandsBeforeSkills(t *testing.T) {
	m := &tuiModel{skills: []skill.FrontMatter{
		{Name: "hello", Description: "示例技能"},
		{Name: "helper", Description: "另一个技能"},
	}}
	items := m.slashItems()
	if len(items) != len(builtinCommandList)+2 {
		t.Fatalf("items = %d, want %d", len(items), len(builtinCommandList)+2)
	}
	if items[0].display() != "/help" || !items[0].builtin {
		t.Fatalf("first item = %+v, want /help first", items[0])
	}
	last := items[len(items)-1]
	if last.display() != "helper" || last.builtin {
		t.Fatalf("last item = %+v, want skill helper", last)
	}

	matches := filterSlashItems(items, "he")
	var names []string
	for _, item := range matches {
		names = append(names, item.display())
	}
	if strings.Join(names, ",") != "/help,hello,helper" {
		t.Fatalf("filtered items = %v", names)
	}
}

func TestSlashItemInsertion(t *testing.T) {
	cases := []struct {
		item slashItem
		want string
	}{
		{slashItem{name: "help", builtin: true}, "/help"},
		{slashItem{name: "model", builtin: true}, "/model"},
		{slashItem{name: "resume", builtin: true, takesArg: true}, "/resume "},
		{slashItem{name: "hello"}, "/hello "},
	}
	for _, tc := range cases {
		if got := tc.item.insertion(); got != tc.want {
			t.Errorf("%s insertion = %q, want %q", tc.item.display(), got, tc.want)
		}
	}
}

func TestIsBuiltinCommand(t *testing.T) {
	for _, token := range []string{"/help", "help", "/model", "/reasoning"} {
		if !isBuiltinCommand(token) {
			t.Errorf("expected %q to be builtin", token)
		}
	}
	for _, token := range []string{"", "/hello", "sessionx"} {
		if isBuiltinCommand(token) {
			t.Errorf("expected %q not to be builtin", token)
		}
	}
}

func TestFormatTurnErrorMaxIterations(t *testing.T) {
	m := &tuiModel{cfg: TUIConfig{MaxIterations: 42}}
	msg := m.formatTurnError(errors.New("run node[ChatModel] pre processor fail: exceeds max iterations"))
	if !strings.Contains(msg, "最大迭代次数 42") || !strings.Contains(msg, "max_iterations") {
		t.Fatalf("message = %q", msg)
	}
	other := "network down"
	if got := m.formatTurnError(errors.New(other)); got != other {
		t.Fatalf("other error = %q, want unchanged", got)
	}
}

// ---------------------------------------------------------------------------
// 上下文压缩
// ---------------------------------------------------------------------------

type fakeStorage struct {
	msgs        []*schema.Message
	compactions []Compaction
	session     *Session
	found       bool
}

func (f *fakeStorage) Load(context.Context, string) (*Session, bool, error) {
	return f.session, f.found, nil
}

func (f *fakeStorage) Append(_ context.Context, _ string, msgs []*schema.Message) error {
	f.msgs = append(f.msgs, msgs...)
	return nil
}

func (f *fakeStorage) AppendCompaction(_ context.Context, _ string, c Compaction) (Compaction, error) {
	c.Boundary = len(f.msgs)
	f.compactions = append(f.compactions, c)
	return c, nil
}

func (f *fakeStorage) List(context.Context) ([]string, error) { return nil, nil }

type fakeCompactor struct {
	out            []*schema.Message
	err            error
	gotInstruction string
	gotTranscript  string
	gotInput       int
}

func (f *fakeCompactor) Compact(_ context.Context, msgs []*schema.Message, instruction, transcript string) ([]*schema.Message, error) {
	f.gotInput = len(msgs)
	f.gotInstruction = instruction
	f.gotTranscript = transcript
	if f.err != nil {
		return nil, f.err
	}
	return f.out, nil
}

func newCompactTestModel(storage SessionStorage, compactor Compactor) *tuiModel {
	m := &tuiModel{
		cfg: TUIConfig{
			Storage:       storage,
			Compactor:     compactor,
			Summarization: summarizationConfig{ThresholdRatio: 0.8, KeepRecentTokens: 100},
			ContextWindow: 1000,
			SessionID:     "s1",
			SessionPath:   func(id string) string { return "/tmp/" + id + ".jsonl" },
		},
		ctx:          context.Background(),
		thinkingIdx:  -1,
		assistantIdx: -1,
		view:         viewport.New(),
	}
	m.context = []*schema.Message{schema.UserMessage("q1")}
	m.history = []*schema.Message{schema.UserMessage("q1")}
	return m
}

func TestShouldAutoCompact(t *testing.T) {
	storage := &fakeStorage{}
	compactor := &fakeCompactor{}

	m := newCompactTestModel(storage, compactor)
	if m.shouldAutoCompact() {
		t.Fatal("small context should not trigger compaction")
	}

	// 阈值 = 1000 * 0.8 = 800 tokens；构造超过阈值的历史。
	m.context = []*schema.Message{schema.UserMessage(strings.Repeat("a", 4000))}
	if !m.shouldAutoCompact() {
		t.Fatal("context over threshold must trigger compaction")
	}

	// 未启用或没有压缩器时不触发。
	off := false
	m.cfg.Summarization.Enabled = &off
	if m.shouldAutoCompact() {
		t.Fatal("disabled summarization must not trigger")
	}
	m.cfg.Summarization.Enabled = nil
	m.cfg.Compactor = nil
	if m.shouldAutoCompact() {
		t.Fatal("nil compactor must not trigger")
	}
}

func TestCompactCmdPassesInstructionAndTranscript(t *testing.T) {
	storage := &fakeStorage{}
	compactor := &fakeCompactor{out: []*schema.Message{schema.UserMessage("summary")}}
	m := newCompactTestModel(storage, compactor)

	cmd := m.compactCmd("manual", "聚焦数据库迁移")
	if cmd == nil {
		t.Fatal("compactCmd returned nil")
	}
	msg, ok := cmd().(compactDoneMsg)
	if !ok {
		t.Fatalf("msg type = %T, want compactDoneMsg", msg)
	}
	if msg.err != nil {
		t.Fatalf("compact error: %v", msg.err)
	}
	if compactor.gotInstruction != "聚焦数据库迁移" {
		t.Fatalf("instruction = %q", compactor.gotInstruction)
	}
	if compactor.gotTranscript != "/tmp/s1.jsonl" {
		t.Fatalf("transcript = %q", compactor.gotTranscript)
	}
	if compactor.gotInput != 1 {
		t.Fatalf("input msgs = %d, want 1", compactor.gotInput)
	}
	if msg.after != estimateMessagesTokens(compactor.out) {
		t.Fatalf("after tokens = %d", msg.after)
	}
}

func TestFinishCompactAppliesContextAndPersists(t *testing.T) {
	storage := &fakeStorage{}
	compactor := &fakeCompactor{}
	m := newCompactTestModel(storage, compactor)
	// 模拟已落盘的一条历史消息，压缩记录的 boundary 应等于它。
	storage.msgs = append(storage.msgs, schema.UserMessage("q1"))
	m.busy = true
	m.compacting = true

	compacted := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("摘要"),
	}
	cmd := m.finishCompact(compactDoneMsg{
		context: compacted,
		before:  1000,
		after:   100,
		reason:  "manual",
	})
	if cmd != nil {
		t.Fatal("no pending turn should return nil cmd")
	}
	if len(m.context) != 2 || m.context[1].Content != "摘要" {
		t.Fatalf("context not replaced: %+v", m.context)
	}
	// 完整历史不受压缩影响。
	if len(m.history) != 1 || m.history[0].Content != "q1" {
		t.Fatalf("history must stay intact: %+v", m.history)
	}
	if len(storage.compactions) != 1 {
		t.Fatalf("compactions = %d, want 1", len(storage.compactions))
	}
	rec := storage.compactions[0]
	if rec.Reason != "manual" || rec.BeforeTokens != 1000 || rec.AfterTokens != 100 || rec.Boundary != 1 {
		t.Fatalf("record = %+v", rec)
	}
	if m.busy || m.compacting {
		t.Fatalf("busy=%v compacting=%v, want false/false", m.busy, m.compacting)
	}
	last := m.blocks[len(m.blocks)-1]
	if last.kind != blockNotice || !strings.Contains(last.text, "手动压缩") {
		t.Fatalf("notice = %+v", last)
	}
}

func TestFinishCompactContinuesPendingTurn(t *testing.T) {
	storage := &fakeStorage{}
	compactor := &fakeCompactor{}
	m := newCompactTestModel(storage, compactor)
	m.busy = true
	m.compacting = true
	pending := schema.UserMessage("本轮输入")
	m.pendingTurn = pending

	m.finishCompact(compactDoneMsg{
		context: []*schema.Message{schema.UserMessage("摘要")},
		before:  900,
		after:   90,
		reason:  "auto",
	})
	// 待执行的用户输入必须在压缩之后追加进 history 与 context。
	if len(m.context) != 2 || m.context[1].Content != "本轮输入" {
		t.Fatalf("context = %+v", m.context)
	}
	if len(m.history) != 2 || m.history[1].Content != "本轮输入" {
		t.Fatalf("history = %+v", m.history)
	}
	if m.pendingTurn != nil {
		t.Fatal("pendingTurn should be cleared")
	}
}

func TestFinishCompactErrorKeepsContext(t *testing.T) {
	storage := &fakeStorage{}
	compactor := &fakeCompactor{}
	m := newCompactTestModel(storage, compactor)
	m.busy = true
	m.compacting = true
	before := append([]*schema.Message(nil), m.context...)

	m.finishCompact(compactDoneMsg{err: errors.New("摘要失败"), reason: "auto"})
	if len(m.context) != len(before) || m.context[0].Content != before[0].Content {
		t.Fatalf("context must stay unchanged on error: %+v", m.context)
	}
	if len(storage.compactions) != 0 {
		t.Fatal("failed compaction must not be persisted")
	}
	last := m.blocks[len(m.blocks)-1]
	if !last.isErr || !strings.Contains(last.text, "摘要失败") {
		t.Fatalf("notice = %+v", last)
	}
	if m.busy {
		t.Fatal("busy should be cleared when no turn is pending")
	}
}

func TestCompactCommandGuards(t *testing.T) {
	m := newCompactTestModel(&fakeStorage{}, &fakeCompactor{out: []*schema.Message{schema.UserMessage("s")}})

	m.busy = true
	if msg, ok := m.command("/compact")().(noticeMsg); !ok || msg.isErr {
		t.Fatalf("busy guard = %#v", msg)
	}

	m.busy = false
	m.cfg.Compactor = nil
	if msg, ok := m.command("/compact")().(noticeMsg); !ok || !msg.isErr {
		t.Fatalf("missing compactor guard = %#v", msg)
	}

	m.cfg.Compactor = &fakeCompactor{}
	m.context = nil
	if msg, ok := m.command("/compact")().(noticeMsg); !ok || msg.isErr {
		t.Fatalf("empty context guard = %#v", msg)
	}
}

func TestCompactCommandStartsCompaction(t *testing.T) {
	m := newCompactTestModel(&fakeStorage{}, &fakeCompactor{out: []*schema.Message{schema.UserMessage("s")}})
	cmd := m.command("/compact 只保留接口设计")
	if cmd == nil {
		t.Fatal("expected compaction command")
	}
	if !m.busy || !m.compacting {
		t.Fatalf("busy=%v compacting=%v, want true/true", m.busy, m.compacting)
	}
}

func TestContextUsageWarnsNearThreshold(t *testing.T) {
	m := newCompactTestModel(&fakeStorage{}, &fakeCompactor{})
	m.context = []*schema.Message{schema.UserMessage("hi")}
	usage, warn := m.contextUsage()
	if warn {
		t.Fatalf("small context should not warn: %q", usage)
	}
	if !strings.Contains(usage, "ctx") {
		t.Fatalf("usage = %q", usage)
	}

	m.context = []*schema.Message{schema.UserMessage(strings.Repeat("a", 3600))}
	if _, warn := m.contextUsage(); !warn {
		t.Fatal("context near threshold must warn")
	}
}

func TestStartTurnAppendsToHistoryAndContext(t *testing.T) {
	m := newCompactTestModel(&fakeStorage{}, &fakeCompactor{})
	user := schema.UserMessage("第二轮")
	if cmd := m.startTurn(user); cmd == nil {
		t.Fatal("startTurn should return a command")
	}
	if len(m.history) != 2 || len(m.context) != 2 {
		t.Fatalf("history=%d context=%d, want 2/2", len(m.history), len(m.context))
	}
}

func TestRequestMessagesUsesContext(t *testing.T) {
	m := newCompactTestModel(&fakeStorage{}, &fakeCompactor{})
	m.history = []*schema.Message{schema.UserMessage("完整历史里的旧消息")}
	m.context = []*schema.Message{schema.UserMessage("压缩后的上下文")}
	got := m.requestMessages()
	if len(got) != 1 || got[0].Content != "压缩后的上下文" {
		t.Fatalf("requestMessages = %+v, want context only", got)
	}
}

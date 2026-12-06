package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"charm.land/lipgloss/v2"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	"github.com/cloudwego/eino/schema"
)

// TUIConfig 是终端层需要的全部外部依赖。main.go 只负责装配并传入。
type TUIConfig struct {
	Runner       *adk.Runner
	Storage      SessionStorage
	SkillBackend skill.Backend
	SessionID    string
	// SessionPath 返回会话文件路径，用于在摘要里提示模型回查原始记录。
	SessionPath func(id string) string
	Provider    string
	APIType     string
	Model       string
	// ContextWindow 是当前模型的上下文上限，用于计算压缩阈值与状态栏用量。
	ContextWindow      int
	Models             []modelChoice
	SwitchModel        func(context.Context, string, string) error
	SwitchSummaryModel func(context.Context, string, string) error
	Reasoning          string
	ReasoningLevels    []string
	MaxIterations      int
	Summarization      summarizationConfig
	Compactor          Compactor
	CWD                string
}

const (
	maxComposerHeight = 8
	maxPickerItems    = 8
	minViewportHeight = 3
)

// 视觉层级：用户消息用亮色引导符，助手正文保持原样（完成态转 Markdown），
// 工具调用/系统提示弱化，错误单独标红，避免干扰正文阅读。
var (
	userStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("86")).Bold(true)
	toolTitleStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("75"))
	toolBodyStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	thinkHeadStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("243")).Bold(true)
	thinkingStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Italic(true)
	dimStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	warnStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	errorStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	statusStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Background(lipgloss.Color("235")).Padding(0, 1)
	composerStyle  = lipgloss.NewStyle().Background(lipgloss.Color("235")).Padding(1, 4)
	pickerStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("245")).Background(lipgloss.Color("236")).Padding(0, 1)
	pickSelStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("230")).Background(lipgloss.Color("62")).Padding(0, 1)
)

// ---------------------------------------------------------------------------
// 消息块：一次工具调用与其结果合并为一个块，状态随事件流推进。
// ---------------------------------------------------------------------------

type blockKind int

const (
	blockUser blockKind = iota
	blockThinking
	blockAssistant
	blockTool
	blockNotice
)

type block struct {
	kind  blockKind
	text  string // 渲染后的文本
	raw   string // assistant 的 Markdown 源文本
	isErr bool   // notice 是否为错误

	// tool 专用
	callID string
	name   string
	args   string
	result string
	done   bool
}

// ---------------------------------------------------------------------------
// 列表选择器：Skill 与模型共用同一套滚动窗口状态。
// ---------------------------------------------------------------------------

type scrollWindow struct {
	index  int // 全部结果中的选中位置
	offset int // 可视窗口起始位置
}

func (w *scrollWindow) reset() {
	w.index = 0
	w.offset = 0
}

func (w *scrollWindow) move(delta, total int) {
	if total == 0 {
		return
	}
	w.index += delta
	if w.index < 0 {
		w.index = 0
	}
	if w.index >= total {
		w.index = total - 1
	}
	w.ensureVisible(total)
}

// ensureVisible 让选中项始终位于最多 maxPickerItems 行的滚动窗口内。
func (w *scrollWindow) ensureVisible(total int) {
	if w.index < w.offset {
		w.offset = w.index
	}
	if w.index >= w.offset+maxPickerItems {
		w.offset = w.index - maxPickerItems + 1
	}
	maxOffset := total - maxPickerItems
	if maxOffset < 0 {
		maxOffset = 0
	}
	if w.offset > maxOffset {
		w.offset = maxOffset
	}
}

func (w *scrollWindow) visibleRange(total int) (int, int) {
	start := w.offset
	end := start + maxPickerItems
	if end > total {
		end = total
	}
	return start, end
}

func (w *scrollWindow) visibleHeight(total int) int {
	start, end := w.visibleRange(total)
	return end - start
}

type slashItem struct {
	name        string // 不带前导 /
	description string
	builtin     bool
	takesArg    bool
}

func (i slashItem) display() string {
	if i.builtin {
		return "/" + i.name
	}
	return i.name
}

func (i slashItem) insertion() string {
	s := "/" + i.name
	if i.takesArg || !i.builtin {
		s += " "
	}
	return s
}

type slashPicker struct {
	open    bool
	query   string
	scroll  scrollWindow
	matches []slashItem
}

func (p *slashPicker) reset() {
	p.open = false
	p.query = ""
	p.scroll.reset()
	p.matches = nil
}

func (p *slashPicker) move(delta int) {
	p.scroll.move(delta, len(p.matches))
}

func (p *slashPicker) height() int {
	if !p.open || len(p.matches) == 0 {
		return 0
	}
	return p.scroll.visibleHeight(len(p.matches)) + 1 // 标题行 + 可视候选
}

func (p *slashPicker) selected() (slashItem, bool) {
	if !p.open || p.scroll.index < 0 || p.scroll.index >= len(p.matches) {
		return slashItem{}, false
	}
	return p.matches[p.scroll.index], true
}

type modelPicker struct {
	open    bool
	scroll  scrollWindow
	matches []modelChoice
}

func (p *modelPicker) openWith(matches []modelChoice, current modelChoice) {
	p.open = true
	p.scroll.reset()
	p.matches = append([]modelChoice(nil), matches...)
	for i, c := range p.matches {
		if c.key() == current.key() {
			p.scroll.index = i
			break
		}
	}
	p.scroll.ensureVisible(len(p.matches))
}

func (p *modelPicker) close() {
	p.open = false
	p.scroll.reset()
	p.matches = nil
}

func (p *modelPicker) move(delta int) {
	p.scroll.move(delta, len(p.matches))
}

func (p *modelPicker) height() int {
	if !p.open || len(p.matches) == 0 {
		return 0
	}
	return p.scroll.visibleHeight(len(p.matches)) + 1
}

func (p *modelPicker) selected() (modelChoice, bool) {
	if !p.open || p.scroll.index < 0 || p.scroll.index >= len(p.matches) {
		return modelChoice{}, false
	}
	return p.matches[p.scroll.index], true
}

type reasoningPicker struct {
	open    bool
	scroll  scrollWindow
	matches []string
}

func (p *reasoningPicker) openWith(levels []string, current string) {
	p.open = true
	p.scroll.reset()
	p.matches = append([]string(nil), levels...)
	for i, level := range p.matches {
		if level == current {
			p.scroll.index = i
			break
		}
	}
	p.scroll.ensureVisible(len(p.matches))
}

func (p *reasoningPicker) close() {
	p.open = false
	p.scroll.reset()
	p.matches = nil
}

func (p *reasoningPicker) move(delta int) {
	p.scroll.move(delta, len(p.matches))
}

func (p *reasoningPicker) height() int {
	if !p.open || len(p.matches) == 0 {
		return 0
	}
	return p.scroll.visibleHeight(len(p.matches)) + 1
}

func (p *reasoningPicker) selected() (string, bool) {
	if !p.open || p.scroll.index < 0 || p.scroll.index >= len(p.matches) {
		return "", false
	}
	return p.matches[p.scroll.index], true
}

// ---------------------------------------------------------------------------
// TUI 模型
// ---------------------------------------------------------------------------

type tuiModel struct {
	cfg     TUIConfig
	program *tea.Program
	ctx     context.Context

	// history 是完整聊天记录（界面展示 + 落盘），永不压缩；
	// context 是进入模型的上下文，压缩只改写它。
	history      []*schema.Message
	context      []*schema.Message
	blocks       []block
	thinkingIdx  int // 本轮正在追加的 thinking 块；-1 表示尚未出现推理
	assistantIdx int // 本轮正在追加的 assistant 块；-1 表示尚未出现文本

	view            viewport.Model
	composer        textarea.Model
	spinner         spinner.Model
	picker          slashPicker
	modelPicker     modelPicker
	reasoningPicker reasoningPicker
	skills          []skill.FrontMatter

	width   int
	height  int
	busy    bool
	md      *glamour.TermRenderer
	mdWidth int

	// 当前轮次
	turnStart       time.Time
	turnBlockStart  int
	turnSkillText   string
	cancel          context.CancelFunc
	cancelRequested bool

	// 压缩状态
	compacting  bool
	pendingTurn *schema.Message // 压缩完成后要继续执行的轮次

	showTools bool
}

type streamChunkMsg struct {
	msg      *schema.Message
	role     schema.RoleType
	toolName string
}
type streamDoneMsg struct {
	msg      *schema.Message
	role     schema.RoleType
	toolName string
	streamed bool
}
type turnDoneMsg struct {
	user     *schema.Message
	produced []*schema.Message
	err      error
}

// compactDoneMsg 是上下文压缩的结果。压缩只改写 context，history 保持完整。
type compactDoneMsg struct {
	context     []*schema.Message
	before      int
	after       int
	reason      string
	instruction string
	err         error
}
type noticeMsg struct {
	text  string
	isErr bool
}

func newTUIModel(cfg TUIConfig, session *Session, initial string) *tuiModel {
	ta := textarea.New()
	ta.Placeholder = "给 Agent 发消息…  Enter 发送 · Cmd/Ctrl+Enter 换行 · / 命令与 Skill"
	ta.Prompt = "› "
	ta.ShowLineNumbers = false
	ta.SetHeight(1)
	ta.MaxHeight = maxComposerHeight
	ta.DynamicHeight = true
	// 使用真实终端光标：IME 候选框会跟随光标，虚拟光标会让候选框漂移。
	ta.SetVirtualCursor(false)
	// macOS 终端把 Command+Enter 上报为 alt+enter；Kitty 协议把 Ctrl+Enter 上报为 ctrl+enter。
	ta.KeyMap.InsertNewline.SetKeys("alt+enter", "ctrl+enter")
	if initial != "" {
		ta.SetValue(initial)
	}

	sp := spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(toolTitleStyle))

	m := &tuiModel{
		cfg:          cfg,
		ctx:          context.Background(),
		thinkingIdx:  -1,
		assistantIdx: -1,
		composer:     ta,
		spinner:      sp,
		view:         viewport.New(),
	}
	if session != nil {
		m.history = append([]*schema.Message(nil), session.History...)
		m.context = append([]*schema.Message(nil), session.Context...)
	}
	for _, msg := range m.history {
		m.appendMessage(msg)
	}
	if session != nil && len(session.Compactions) > 0 {
		last := session.Compactions[len(session.Compactions)-1]
		m.blocks = append(m.blocks, block{
			kind: blockNotice,
			text: fmt.Sprintf("已加载会话 %s：%d 条消息，%d 次压缩；当前上下文约 %s tokens（最近一次 %s → %s）",
				cfg.SessionID, len(session.History), len(session.Compactions),
				formatTokens(estimateMessagesTokens(m.context)),
				formatTokens(last.BeforeTokens), formatTokens(last.AfterTokens)),
		})
	}
	m.thinkingIdx = -1
	m.assistantIdx = -1
	if cfg.SkillBackend != nil {
		listed, err := cfg.SkillBackend.List(m.ctx)
		if err != nil {
			log.Printf("list skills: %v", err)
		} else {
			m.skills = listed
		}
	}
	m.refresh()
	return m
}

func (m *tuiModel) Init() tea.Cmd {
	return m.composer.Focus()
}

// ---------------------------------------------------------------------------
// Update：按键先走交互状态（选择器 > 生成中 > 普通），其余交给子组件。
// ---------------------------------------------------------------------------

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		if m.width != m.mdWidth {
			m.mdWidth = m.width
			m.md = newMarkdownRenderer(m.width)
		}
		m.layout()
		m.refresh()
		return m, nil

	case tea.KeyPressMsg:
		if cmd, handled := m.handleKey(msg); handled {
			return m, cmd
		}

	case spinner.TickMsg:
		if !m.busy {
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case streamChunkMsg:
		m.appendStreamChunk(msg)
		m.refresh()
		return m, nil

	case streamDoneMsg:
		m.finishStream(msg)
		m.refresh()
		return m, nil

	case turnDoneMsg:
		m.finishTurn(msg)
		return m, nil

	case compactDoneMsg:
		return m, m.finishCompact(msg)

	case noticeMsg:
		m.blocks = append(m.blocks, block{kind: blockNotice, text: msg.text, isErr: msg.isErr})
		m.refresh()
		return m, nil
	}

	var cmd tea.Cmd
	m.composer, cmd = m.composer.Update(msg)
	vm, vcmd := m.view.Update(msg)
	m.view = vm
	m.syncPicker()
	m.layout()
	return m, tea.Batch(cmd, vcmd)
}

func (m *tuiModel) handleKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	key := msg.String()

	if m.reasoningPicker.open {
		switch key {
		case "ctrl+c":
			return tea.Quit, true
		case "esc":
			m.closeReasoningPicker()
			return nil, true
		case "up":
			m.reasoningPicker.move(-1)
			return nil, true
		case "down":
			m.reasoningPicker.move(1)
			return nil, true
		case "enter", "tab":
			return m.acceptReasoning(), true
		}
		return nil, true
	}

	if m.modelPicker.open {
		switch key {
		case "ctrl+c":
			return tea.Quit, true
		case "esc":
			m.closeModelPicker()
			return nil, true
		case "up":
			m.modelPicker.move(-1)
			return nil, true
		case "down":
			m.modelPicker.move(1)
			return nil, true
		case "enter", "tab":
			return m.acceptModel(), true
		}
		return nil, true
	}

	if m.picker.open {
		switch key {
		case "ctrl+c":
			return tea.Quit, true
		case "esc":
			m.closePicker()
			return nil, true
		case "up":
			m.picker.move(-1)
			return nil, true
		case "down":
			m.picker.move(1)
			return nil, true
		case "enter":
			if isBuiltinCommand(strings.TrimSpace(m.composer.Value())) {
				m.closePicker()
				return m.submit(), true
			}
			m.acceptSlashItem()
			return nil, true
		case "tab":
			m.acceptSlashItem()
			return nil, true
		}
		return nil, false
	}

	switch key {
	case "ctrl+c":
		if m.cancel != nil {
			m.cancel()
		}
		return tea.Quit, true
	case "esc":
		if m.busy && m.cancel != nil {
			m.cancelRequested = true
			m.cancel()
			return nil, true
		}
		return nil, true
	case "enter":
		return m.submit(), true
	case "ctrl+t":
		m.showTools = !m.showTools
		m.refresh()
		return nil, true
	case "ctrl+l":
		m.blocks = nil
		m.refresh()
		return nil, true
	case "pgup":
		m.view.PageUp()
		return nil, true
	case "pgdown":
		m.view.PageDown()
		return nil, true
	}
	return nil, false
}

// ---------------------------------------------------------------------------
// 提交与斜杠命令
// ---------------------------------------------------------------------------

func (m *tuiModel) submit() tea.Cmd {
	if m.busy {
		return m.notify("正在生成中，按 Esc 取消")
	}
	raw := strings.TrimSpace(m.composer.Value())
	if raw == "" {
		return nil
	}
	m.closePicker()

	text := raw
	if strings.HasPrefix(raw, "/") {
		token := strings.Fields(raw)[0]
		if isBuiltinCommand(token) {
			m.composer.Reset()
			return m.command(raw)
		}
		if m.cfg.SkillBackend != nil {
			name := strings.TrimPrefix(token, "/")
			sk, err := m.cfg.SkillBackend.Get(m.ctx, name)
			if err != nil {
				return m.notifyError("加载 skill 失败: " + err.Error())
			}
			rest := strings.TrimSpace(strings.TrimPrefix(raw, token))
			if rest == "" {
				return m.notify("请在 /" + name + " 后输入任务内容")
			}
			m.turnSkillText = skillSystemMessage(sk)
			text = "/" + name + " " + rest
		}
	}

	m.composer.Reset()
	m.turnBlockStart = len(m.blocks)
	userMsg := schema.UserMessage(text)
	m.blocks = append(m.blocks, block{kind: blockUser, text: text})
	m.thinkingIdx = -1
	m.assistantIdx = -1
	m.busy = true
	m.cancelRequested = false
	m.turnStart = time.Now()
	m.refresh()

	// 轮前压缩：按当前上下文（不含本轮输入）判断，超阈值先压缩再执行本轮。
	// 压缩记录只覆盖已落盘的消息，因此本轮输入在压缩完成后再追加。
	if m.shouldAutoCompact() {
		m.compacting = true
		m.pendingTurn = userMsg
		return tea.Batch(m.compactCmd("auto", ""), m.spinner.Tick)
	}
	return m.startTurn(userMsg)
}

// startTurn 把本轮用户输入追加进完整历史与模型上下文，然后发起 Agent 调用。
func (m *tuiModel) startTurn(userMsg *schema.Message) tea.Cmd {
	m.history = append(m.history, userMsg)
	m.context = append(m.context, userMsg)
	return tea.Batch(m.runTurn(userMsg), m.spinner.Tick)
}

func (m *tuiModel) notify(text string) tea.Cmd {
	return func() tea.Msg { return noticeMsg{text: text} }
}

func (m *tuiModel) notifyError(text string) tea.Cmd {
	return func() tea.Msg { return noticeMsg{text: text, isErr: true} }
}

// ---------------------------------------------------------------------------
// 上下文压缩
// ---------------------------------------------------------------------------

// shouldAutoCompact 判断当前模型上下文是否超过配置的压缩阈值。
func (m *tuiModel) shouldAutoCompact() bool {
	if m.cfg.Compactor == nil || !m.cfg.Summarization.enabled() || len(m.context) == 0 {
		return false
	}
	threshold := m.cfg.Summarization.threshold(m.cfg.ContextWindow)
	if threshold <= 0 {
		return false
	}
	return estimateMessagesTokens(m.context) > threshold
}

// compactCmd 在后台执行压缩；压缩只改写 context，完整历史不动。
func (m *tuiModel) compactCmd(reason, instruction string) tea.Cmd {
	before := estimateMessagesTokens(m.context)
	input := append([]*schema.Message(nil), m.context...)
	compactor := m.cfg.Compactor
	transcript := ""
	if m.cfg.SessionPath != nil {
		transcript = m.cfg.SessionPath(m.cfg.SessionID)
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancel = cancel

	return func() tea.Msg {
		defer cancel()
		out, err := compactor.Compact(ctx, input, instruction, transcript)
		if err != nil {
			return compactDoneMsg{before: before, reason: reason, instruction: instruction, err: err}
		}
		return compactDoneMsg{
			context:     out,
			before:      before,
			after:       estimateMessagesTokens(out),
			reason:      reason,
			instruction: instruction,
		}
	}
}

// finishCompact 应用压缩结果、落盘压缩记录，并继续被推迟的轮次。
func (m *tuiModel) finishCompact(res compactDoneMsg) tea.Cmd {
	m.compacting = false
	m.cancel = nil
	pending := m.pendingTurn
	m.pendingTurn = nil

	if res.err != nil {
		m.blocks = append(m.blocks, block{kind: blockNotice, text: "上下文压缩失败: " + res.err.Error(), isErr: true})
	} else {
		m.context = res.context
		record := Compaction{
			Time:         time.Now(),
			Context:      res.context,
			BeforeTokens: res.before,
			AfterTokens:  res.after,
			Reason:       res.reason,
			Instruction:  res.instruction,
		}
		if m.cfg.Storage != nil {
			saved, err := m.cfg.Storage.AppendCompaction(m.ctx, m.cfg.SessionID, record)
			if err != nil {
				log.Printf("save compaction: %v", err)
			} else {
				record = saved
			}
		}
		label := "自动压缩"
		if res.reason == "manual" {
			label = "手动压缩"
		}
		savedPct := 0
		if res.before > 0 && res.after <= res.before {
			savedPct = 100 - res.after*100/res.before
		}
		m.blocks = append(m.blocks, block{
			kind: blockNotice,
			text: fmt.Sprintf("%s完成：上下文 %s → %s tokens（−%d%%）；完整历史仍保留在会话文件中",
				label, formatTokens(res.before), formatTokens(res.after), savedPct),
		})
	}

	if pending == nil {
		m.busy = false
		m.refresh()
		return nil
	}
	m.refresh()
	return m.startTurn(pending)
}

func (m *tuiModel) command(line string) tea.Cmd {
	parts := strings.Fields(line)
	switch parts[0] {
	case "/help":
		return m.notify(strings.Join([]string{
			fmt.Sprintf("%s v%s · 一个简单的 Coding Agent", appName, Version),
			"命令：/help /sessions /resume <id> /session <id> /model [provider/model] /reasoning [level] /compact [聚焦指令] /clear",
			"斜杠：输入 / 弹出命令与 Skill 候选，↑↓ 选择，Enter 选择；完整命令回车直接执行",
			"按键：Enter 发送 · Cmd/Ctrl+Enter 换行 · Esc 取消生成 · Ctrl+T 展开工具 · Ctrl+L 清屏 · Ctrl+C 退出",
			"上下文：超过阈值自动压缩；/compact 手动压缩，压缩只影响模型上下文，完整历史保留在会话文件",
		}, "\n"))
	case "/clear":
		m.blocks = nil
		m.refresh()
		return m.notify("视图已清空；完整历史仍在会话文件中")
	case "/sessions":
		ids, err := m.cfg.Storage.List(m.ctx)
		if err != nil {
			return m.notifyError("列出会话失败: " + err.Error())
		}
		if len(ids) == 0 {
			return m.notify("暂无会话")
		}
		return m.notify("会话: " + strings.Join(ids, ", "))
	case "/resume", "/session":
		if len(parts) < 2 {
			return m.notify("用法: " + parts[0] + " <session-id>")
		}
		id := parts[1]
		sess, found, err := m.cfg.Storage.Load(m.ctx, id)
		if err != nil {
			return m.notifyError("加载会话失败: " + err.Error())
		}
		if parts[0] == "/resume" && !found {
			return m.notifyError("会话不存在: " + id)
		}
		m.cfg.SessionID = id
		m.history = nil
		m.context = nil
		m.blocks = nil
		if sess != nil {
			m.history = append([]*schema.Message(nil), sess.History...)
			m.context = append([]*schema.Message(nil), sess.Context...)
		}
		for _, msg := range m.history {
			m.appendMessage(msg)
		}
		m.thinkingIdx = -1
		m.assistantIdx = -1
		m.refresh()
		note := fmt.Sprintf("已切换到会话 %s：%d 条消息，当前上下文约 %s tokens", id, len(m.history), formatTokens(estimateMessagesTokens(m.context)))
		if sess != nil && len(sess.Compactions) > 0 {
			note += fmt.Sprintf("，已应用 %d 次压缩", len(sess.Compactions))
		}
		return m.notify(note)
	case "/compact":
		if m.busy {
			return m.notify("正在生成中，按 Esc 取消后再压缩")
		}
		if m.cfg.Compactor == nil || !m.cfg.Summarization.enabled() {
			return m.notifyError("上下文压缩未启用（检查 config.json 的 summarization.enabled）")
		}
		if len(m.context) == 0 {
			return m.notify("当前上下文为空，无需压缩")
		}
		instruction := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), parts[0]))
		m.busy = true
		m.compacting = true
		m.cancelRequested = false
		m.turnStart = time.Now()
		m.refresh()
		return tea.Batch(m.compactCmd("manual", instruction), m.spinner.Tick)
	case "/model":
		if len(parts) < 2 {
			return m.openModelPicker()
		}
		return m.switchModel(parts[1])
	case "/reasoning":
		if len(parts) < 2 {
			return m.openReasoningPicker()
		}
		return m.applyReasoning(parts[1])
	default:
		return m.notifyError("未知命令: " + parts[0] + "（/help 查看）")
	}
}

type builtinCommandSpec struct {
	name     string
	desc     string
	takesArg bool
}

var builtinCommandList = []builtinCommandSpec{
	{name: "help", desc: "查看命令、Skill 与按键帮助"},
	{name: "sessions", desc: "列出当前 workspace 的会话"},
	{name: "resume", desc: "恢复指定会话", takesArg: true},
	{name: "session", desc: "切换或指定会话", takesArg: true},
	{name: "model", desc: "切换供应商与模型"},
	{name: "reasoning", desc: "切换当前模型的推理等级"},
	{name: "compact", desc: "手动压缩上下文（可带聚焦指令）", takesArg: true},
	{name: "clear", desc: "清空当前视图（不删历史）"},
}

func isBuiltinCommand(token string) bool {
	token = strings.TrimPrefix(token, "/")
	for _, cmd := range builtinCommandList {
		if cmd.name == token {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Agent 调用
// ---------------------------------------------------------------------------

func (m *tuiModel) runTurn(userMsg *schema.Message) tea.Cmd {
	opts, err := modelOptions(m.cfg.APIType, m.cfg.Reasoning)
	if err != nil {
		return func() tea.Msg { return turnDoneMsg{user: userMsg, err: err} }
	}
	inputMsgs := m.requestMessages()
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancel = cancel
	program := m.program

	return func() tea.Msg {
		defer cancel()
		iter := m.cfg.Runner.Run(ctx, inputMsgs, adk.WithChatModelOptions(opts))
		var produced []*schema.Message
		var runErr error
		for {
			event, ok := iter.Next()
			if !ok {
				break
			}
			if event.Err != nil {
				runErr = errors.Join(runErr, event.Err)
				log.Printf("agent event error: %v", event.Err)
				continue
			}
			if event.Output == nil || event.Output.MessageOutput == nil {
				continue
			}
			mo := event.Output.MessageOutput
			role := mo.Role
			toolName := mo.ToolName

			if mo.IsStreaming {
				if mo.MessageStream == nil {
					continue
				}
				full, err := readMessageStream(mo.MessageStream, func(chunk *schema.Message) {
					if chunk == nil {
						return
					}
					program.Send(streamChunkMsg{msg: chunk, role: role, toolName: toolName})
				})
				if err != nil {
					runErr = errors.Join(runErr, err)
					log.Printf("read agent message stream: %v", err)
					continue
				}
				if full == nil {
					continue
				}
				produced = append(produced, full)
				program.Send(streamDoneMsg{msg: full, role: role, toolName: toolName, streamed: true})
				continue
			}

			msg := mo.Message
			if msg == nil {
				continue
			}
			if role == "" {
				role = msg.Role
			}
			if toolName == "" {
				toolName = msg.ToolName
			}
			produced = append(produced, msg)
			program.Send(streamDoneMsg{msg: msg, role: role, toolName: toolName})
		}
		return turnDoneMsg{user: userMsg, produced: produced, err: runErr}
	}
}

// readMessageStream 逐 chunk 回调，最后用官方 ConcatMessages 生成可落盘的完整消息。
func readMessageStream(stream *schema.StreamReader[*schema.Message], onChunk func(*schema.Message)) (*schema.Message, error) {
	defer stream.Close()
	var chunks []*schema.Message
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if chunk == nil {
			continue
		}
		chunks = append(chunks, chunk)
		if onChunk != nil {
			onChunk(chunk)
		}
	}
	if len(chunks) == 0 {
		return nil, nil
	}
	return schema.ConcatMessages(chunks)
}

func (m *tuiModel) requestMessages() []*schema.Message {
	inputMsgs := append([]*schema.Message(nil), m.context...)
	if m.turnSkillText == "" || len(inputMsgs) == 0 {
		return inputMsgs
	}
	// 把选中的 Skill 作为 system message 放在本轮 user 之前。
	sys := schema.SystemMessage(m.turnSkillText)
	last := len(inputMsgs) - 1
	return append(inputMsgs[:last], append([]*schema.Message{sys}, inputMsgs[last:]...)...)
}

func (m *tuiModel) formatTurnError(err error) string {
	if err == nil {
		return ""
	}
	if strings.Contains(err.Error(), "exceeds max iterations") {
		limit := m.cfg.MaxIterations
		if limit <= 0 {
			limit = defaultMaxIterations
		}
		return fmt.Sprintf("本轮工具调用达到最大迭代次数 %d，已中止。可在 ~/%s/config.json 调大 max_iterations 后重试。", limit, dataDirName)
	}
	return err.Error()
}

func (m *tuiModel) finishTurn(res turnDoneMsg) {
	m.busy = false
	m.thinkingIdx = -1
	m.assistantIdx = -1
	m.turnSkillText = ""
	m.cancel = nil

	cancelled := m.cancelRequested
	m.cancelRequested = false
	if cancelled {
		res.err = nil
	}

	if len(res.produced) == 0 {
		switch {
		case res.err != nil:
			m.blocks = append(m.blocks, block{kind: blockNotice, text: m.formatTurnError(res.err), isErr: true})
		case cancelled:
			m.blocks = append(m.blocks, block{kind: blockNotice, text: "已取消本次生成"})
		default:
			// 没有任何输出：回滚本轮，避免历史里出现连续 user。
			m.blocks = m.blocks[:m.turnBlockStart]
			if len(m.history) > 0 {
				m.history = m.history[:len(m.history)-1]
			}
			if len(m.context) > 0 {
				m.context = m.context[:len(m.context)-1]
			}
		}
		m.refresh()
		return
	}

	m.history = append(m.history, res.produced...)
	m.context = append(m.context, res.produced...)
	if res.user != nil {
		msgs := append([]*schema.Message{res.user}, res.produced...)
		if err := m.cfg.Storage.Append(m.ctx, m.cfg.SessionID, msgs); err != nil {
			log.Printf("save transcript: %v", err)
		}
	}
	if cancelled {
		m.blocks = append(m.blocks, block{kind: blockNotice, text: "已取消本次生成"})
	}
	if res.err != nil {
		m.blocks = append(m.blocks, block{kind: blockNotice, text: m.formatTurnError(res.err), isErr: true})
	}

	// 完成态：只渲染本轮新增的 assistant 块。
	for i := m.turnBlockStart; i < len(m.blocks); i++ {
		if m.blocks[i].kind != blockAssistant || m.blocks[i].raw == "" {
			continue
		}
		m.blocks[i].text = m.renderMarkdown(m.blocks[i].raw)
	}
	m.refresh()
}

// ---------------------------------------------------------------------------
// 事件流 -> 消息块
// ---------------------------------------------------------------------------

func (m *tuiModel) appendMessage(msg *schema.Message) {
	if msg == nil {
		return
	}
	switch msg.Role {
	case schema.User:
		m.blocks = append(m.blocks, block{kind: blockUser, text: msg.Content})
	case schema.Assistant:
		if msg.ReasoningContent != "" {
			m.appendThinking(msg.ReasoningContent)
		}
		if len(msg.ToolCalls) > 0 {
			m.appendToolCalls(msg.ToolCalls)
		}
		if msg.Content != "" {
			m.appendAssistantContent(msg.Content)
		}
	case schema.Tool:
		m.setToolResult(msg.ToolCallID, msg.ToolName, msg.Content)
	}
}

// appendStreamChunk 只处理增量内容。工具调用要等流结束后用完整消息落块，
// 避免参数被分片时生成多个残缺工具块。
func (m *tuiModel) appendStreamChunk(ev streamChunkMsg) {
	if ev.msg == nil {
		return
	}
	role := ev.role
	if role == "" {
		role = ev.msg.Role
	}
	if role == schema.Tool {
		m.appendToolChunk(ev.toolName, ev.msg.ToolCallID, ev.msg.Content)
		return
	}
	if ev.msg.ReasoningContent != "" {
		m.appendThinking(ev.msg.ReasoningContent)
	}
	if ev.msg.Content != "" {
		m.appendAssistantContent(ev.msg.Content)
	}
}

func (m *tuiModel) finishStream(ev streamDoneMsg) {
	if ev.msg == nil {
		return
	}
	role := ev.role
	if role == "" {
		role = ev.msg.Role
	}
	if !ev.streamed {
		m.appendMessage(ev.msg)
		return
	}
	switch role {
	case schema.Tool:
		m.setToolResult(ev.msg.ToolCallID, ev.toolName, ev.msg.Content)
	case schema.Assistant:
		if len(ev.msg.ToolCalls) > 0 {
			m.appendToolCalls(ev.msg.ToolCalls)
		}
	default:
		m.appendMessage(ev.msg)
	}
}

func (m *tuiModel) appendThinking(text string) {
	if text == "" {
		return
	}
	if m.thinkingIdx < 0 || m.thinkingIdx >= len(m.blocks) || m.blocks[m.thinkingIdx].kind != blockThinking {
		m.blocks = append(m.blocks, block{kind: blockThinking})
		m.thinkingIdx = len(m.blocks) - 1
	}
	m.blocks[m.thinkingIdx].raw += text
	m.blocks[m.thinkingIdx].text += text
}

func (m *tuiModel) appendAssistantContent(text string) {
	if text == "" {
		return
	}
	if m.assistantIdx < 0 || m.assistantIdx >= len(m.blocks) || m.blocks[m.assistantIdx].kind != blockAssistant {
		m.blocks = append(m.blocks, block{kind: blockAssistant})
		m.assistantIdx = len(m.blocks) - 1
	}
	m.blocks[m.assistantIdx].raw += text
	m.blocks[m.assistantIdx].text += text
	m.thinkingIdx = -1
}

func (m *tuiModel) appendToolCalls(calls []schema.ToolCall) {
	for _, tc := range calls {
		m.blocks = append(m.blocks, block{
			kind:   blockTool,
			callID: tc.ID,
			name:   tc.Function.Name,
			args:   tc.Function.Arguments,
		})
	}
	// 工具调用是事件边界：后续文本或推理另起块。
	m.thinkingIdx = -1
	m.assistantIdx = -1
}

func (m *tuiModel) appendToolChunk(toolName, callID, text string) {
	idx := m.findToolBlock(callID)
	if idx < 0 {
		m.blocks = append(m.blocks, block{kind: blockTool, callID: callID, name: toolName})
		idx = len(m.blocks) - 1
	}
	m.blocks[idx].result += text
}

func (m *tuiModel) setToolResult(callID, toolName, result string) {
	idx := m.findToolBlock(callID)
	if idx < 0 {
		m.blocks = append(m.blocks, block{kind: blockTool, callID: callID, name: toolName, result: result, done: true})
	} else {
		m.blocks[idx].result = result
		m.blocks[idx].done = true
	}
	m.thinkingIdx = -1
	m.assistantIdx = -1
}

func (m *tuiModel) findToolBlock(callID string) int {
	for i := len(m.blocks) - 1; i >= 0; i-- {
		b := &m.blocks[i]
		if b.kind != blockTool {
			continue
		}
		if callID != "" && b.callID == callID {
			return i
		}
		if callID == "" && !b.done {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// 渲染与布局
// ---------------------------------------------------------------------------

func (m *tuiModel) View() tea.View {
	sections := []string{m.view.View()}
	if m.picker.open {
		sections = append(sections, m.renderPicker())
	}
	if m.modelPicker.open {
		sections = append(sections, m.renderModelPicker())
	}
	if m.reasoningPicker.open {
		sections = append(sections, m.renderReasoningPicker())
	}
	prefix := strings.Join(sections, "\n")
	body := prefix + "\n" + m.renderComposer() + "\n" + m.statusBar()

	v := tea.NewView(body)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	if c := m.composer.Cursor(); c != nil {
		frameX, frameY := composerStyle.GetFrameSize()
		c.X += frameX / 2
		c.Y += lipgloss.Height(prefix) + frameY/2
		v.Cursor = c
	}
	return v
}

func (m *tuiModel) renderComposer() string {
	return composerStyle.Render(m.composer.View())
}

func (m *tuiModel) composerFrameHeight() int {
	_, frameY := composerStyle.GetFrameSize()
	return m.composer.Height() + frameY
}

func (m *tuiModel) layout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	frameX, _ := composerStyle.GetFrameSize()
	// 留出最后一列，避免终端在恰好写满宽度的行上触发自动换行。
	m.composer.SetWidth(m.width - frameX - 1)

	// 视口 = 终端高度 - 输入区 - 状态栏 - 选择器；换行只是区块边界，不额外占行。
	reserve := m.composerFrameHeight() + 1 + m.picker.height() + m.modelPicker.height() + m.reasoningPicker.height()
	viewH := m.height - reserve
	if viewH < minViewportHeight {
		viewH = minViewportHeight
	}
	m.view.SetWidth(m.width)
	m.view.SetHeight(viewH)
}

func (m *tuiModel) refresh() {
	var b strings.Builder
	for i, blk := range m.blocks {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(m.renderBlock(blk))
	}
	m.view.SetContent(b.String())
	if m.busy || m.view.AtBottom() {
		m.view.GotoBottom()
	}
}

func (m *tuiModel) renderBlock(b block) string {
	switch b.kind {
	case blockUser:
		return userStyle.Render("❯ ") + b.text
	case blockThinking:
		return thinkHeadStyle.Render("✱ Thinking") + "\n" + thinkingStyle.Render(quoteLines(b.text))
	case blockAssistant:
		return b.text
	case blockNotice:
		if b.isErr {
			return errorStyle.Render("✗ " + b.text)
		}
		return dimStyle.Render("· " + b.text)
	case blockTool:
		return m.renderTool(b)
	}
	return ""
}

func (m *tuiModel) renderTool(b block) string {
	failed := isToolError(b.result)
	icon := "✓"
	if failed {
		icon = "✗"
	}
	if !b.done {
		if m.busy {
			icon = m.spinner.View()
		} else {
			icon = "•"
		}
	}
	titleText := icon + " " + b.name
	var title string
	if failed {
		title = errorStyle.Render(titleText)
	} else {
		title = toolTitleStyle.Render(titleText)
	}
	if s := summarize(b.args, 56); s != "" {
		title += "  " + dimStyle.Render(s)
	}

	resultStyle := toolBodyStyle
	if failed {
		resultStyle = errorStyle
	}
	if m.showTools {
		parts := []string{title}
		if b.args != "" {
			parts = append(parts, toolBodyStyle.Render(indent(b.args)))
		}
		if b.result != "" {
			parts = append(parts, resultStyle.Render(indent(b.result)))
		}
		return strings.Join(parts, "\n")
	}
	if b.result == "" {
		return title
	}
	return title + "\n" + resultStyle.Render(indent(summarize(b.result, 100)))
}

func isToolError(result string) bool {
	return strings.HasPrefix(strings.TrimSpace(result), "ERROR:")
}

func (m *tuiModel) statusBar() string {
	var left string
	switch {
	case m.compacting:
		left = fmt.Sprintf(" %s 正在压缩上下文… ", m.spinner.View())
	case m.busy:
		elapsed := time.Since(m.turnStart).Round(time.Second)
		left = fmt.Sprintf(" %s 生成中 %s · Esc 取消 ", m.spinner.View(), elapsed)
		if m.cancelRequested {
			left = " 取消中… "
		}
	default:
		left = fmt.Sprintf(" %s · %s · %s ", m.cfg.SessionID, m.cfg.Provider, m.cfg.Model)
	}
	usage, warn := m.contextUsage()
	if usage != "" {
		style := dimStyle
		if warn {
			style = warnStyle
		}
		left += style.Render(usage) + " "
	}
	right := " Enter 发送 · / 命令 · Ctrl+T 工具 · /help 帮助 "

	width := m.width - 3
	if width < 20 {
		width = 78
	}
	if gap := width - lipgloss.Width(left) - lipgloss.Width(right); gap >= 1 {
		return statusStyle.Render(left + strings.Repeat(" ", gap) + right)
	}
	return statusStyle.Render(truncate(left, width))
}

// contextUsage 返回状态栏的上下文用量文案，以及是否接近压缩阈值。
func (m *tuiModel) contextUsage() (string, bool) {
	tokens := estimateMessagesTokens(m.context)
	window := m.cfg.ContextWindow
	if window <= 0 {
		return fmt.Sprintf("· ctx %s", formatTokens(tokens)), false
	}
	pct := tokens * 100 / window
	warn := false
	if m.cfg.Summarization.enabled() {
		if threshold := m.cfg.Summarization.threshold(window); threshold > 0 && tokens >= threshold*9/10 {
			warn = true
		}
	}
	return fmt.Sprintf("· ctx %s/%s (%d%%)", formatTokens(tokens), formatContextWindow(window), pct), warn
}

func (m *tuiModel) renderPicker() string {
	start, end := m.picker.scroll.visibleRange(len(m.picker.matches))
	header := fmt.Sprintf(" 命令 / Skill · %d/%d · ↑↓ 选择 · Enter 选择 · Esc 关闭", m.picker.scroll.index+1, len(m.picker.matches))
	header += windowHint(start, end, len(m.picker.matches))
	lines := []string{pickerStyle.Render(header)}
	for i := start; i < end; i++ {
		item := m.picker.matches[i]
		prefix := "  "
		if i == m.picker.scroll.index {
			prefix = "› "
		}
		line := fmt.Sprintf("%s%s  %s", prefix, item.display(), summarize(item.description, 60))
		if i == m.picker.scroll.index {
			line = pickSelStyle.Render(line)
		} else {
			line = pickerStyle.Render(line)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func (m *tuiModel) renderModelPicker() string {
	start, end := m.modelPicker.scroll.visibleRange(len(m.modelPicker.matches))
	header := fmt.Sprintf(" 模型 · %d/%d · ↑↓ 选择 · Enter 切换 · Esc 关闭", m.modelPicker.scroll.index+1, len(m.modelPicker.matches))
	header += windowHint(start, end, len(m.modelPicker.matches))
	lines := []string{pickerStyle.Render(header)}
	for i := start; i < end; i++ {
		c := m.modelPicker.matches[i]
		prefix := "  "
		if i == m.modelPicker.scroll.index {
			prefix = "› "
		}
		line := fmt.Sprintf("%s%s  [%s] · %s ctx · reasoning %s", prefix, c.label(), c.APIType, formatContextWindow(c.ContextWindow), reasoningSummary(c))
		if m.width > 6 {
			line = truncate(line, m.width-4)
		}
		if i == m.modelPicker.scroll.index {
			line = pickSelStyle.Render(line)
		} else {
			line = pickerStyle.Render(line)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func (m *tuiModel) renderReasoningPicker() string {
	start, end := m.reasoningPicker.scroll.visibleRange(len(m.reasoningPicker.matches))
	header := fmt.Sprintf(" 推理等级 · %d/%d · ↑↓ 选择 · Enter 切换 · Esc 关闭", m.reasoningPicker.scroll.index+1, len(m.reasoningPicker.matches))
	header += windowHint(start, end, len(m.reasoningPicker.matches))
	lines := []string{pickerStyle.Render(header)}
	for i := start; i < end; i++ {
		prefix := "  "
		if i == m.reasoningPicker.scroll.index {
			prefix = "› "
		}
		line := prefix + m.reasoningPicker.matches[i]
		if i == m.reasoningPicker.scroll.index {
			line = pickSelStyle.Render(line)
		} else {
			line = pickerStyle.Render(line)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func windowHint(start, end, total int) string {
	var hint string
	if start > 0 {
		hint += fmt.Sprintf(" · ↑ %d", start)
	}
	if end < total {
		hint += fmt.Sprintf(" · ↓ %d", total-end)
	}
	return hint
}

func formatContextWindow(n int) string {
	switch {
	case n <= 0:
		return "?"
	case n >= 1_000_000 && n%1_000_000 == 0:
		return fmt.Sprintf("%dM", n/1_000_000)
	case n >= 1_000 && n%1_000 == 0:
		return fmt.Sprintf("%dK", n/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// formatTokens 把 token 估算值压成状态栏可读的短文案。
func formatTokens(n int) string {
	switch {
	case n <= 0:
		return "0"
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%dK", n/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func reasoningSummary(c modelChoice) string {
	if len(c.ReasoningLevels) <= 1 {
		return c.defaultReasoning()
	}
	return fmt.Sprintf("%s (+%d)", c.defaultReasoning(), len(c.ReasoningLevels)-1)
}

func (m *tuiModel) renderMarkdown(raw string) string {
	if m.md != nil {
		if out, err := m.md.Render(raw); err == nil {
			return strings.TrimRight(out, "\n")
		}
	}
	return raw
}

// ---------------------------------------------------------------------------
// 斜杠命令与 Skill 选择器驱动
// ---------------------------------------------------------------------------

func (m *tuiModel) syncPicker() {
	if m.busy {
		m.closePicker()
		return
	}
	q, ok := slashQuery(m.composer.Value())
	if !ok {
		m.closePicker()
		return
	}
	matches := filterSlashItems(m.slashItems(), q)
	if len(matches) == 0 {
		m.closePicker()
		return
	}
	if q != m.picker.query {
		m.picker.scroll.reset()
	}
	m.picker.open = true
	m.picker.query = q
	m.picker.matches = matches
	if m.picker.scroll.index >= len(matches) {
		m.picker.scroll.index = len(matches) - 1
	}
	m.picker.scroll.ensureVisible(len(matches))
}

func (m *tuiModel) slashItems() []slashItem {
	items := make([]slashItem, 0, len(builtinCommandList)+len(m.skills))
	for _, cmd := range builtinCommandList {
		items = append(items, slashItem{
			name:        cmd.name,
			description: cmd.desc,
			builtin:     true,
			takesArg:    cmd.takesArg,
		})
	}
	for _, s := range m.skills {
		items = append(items, slashItem{name: s.Name, description: s.Description})
	}
	return items
}

func (m *tuiModel) closePicker() {
	if m.picker.open {
		m.picker.reset()
		m.layout()
	}
}

func (m *tuiModel) acceptSlashItem() {
	item, ok := m.picker.selected()
	if !ok {
		return
	}
	m.composer.SetValue(item.insertion())
	m.composer.CursorEnd()
	m.closePicker()
}

// ---------------------------------------------------------------------------
// 模型选择器驱动
// ---------------------------------------------------------------------------

func (m *tuiModel) openModelPicker() tea.Cmd {
	if len(m.cfg.Models) == 0 {
		return m.notifyError("没有可用的模型配置")
	}
	m.closePicker()
	current := modelChoice{Provider: m.cfg.Provider, Model: m.cfg.Model, APIType: m.cfg.APIType}
	m.modelPicker.openWith(m.cfg.Models, current)
	m.layout()
	return nil
}

func (m *tuiModel) closeModelPicker() {
	if m.modelPicker.open {
		m.modelPicker.close()
		m.layout()
	}
}

func (m *tuiModel) acceptModel() tea.Cmd {
	c, ok := m.modelPicker.selected()
	if !ok {
		return nil
	}
	return m.applyModelChoice(c)
}

func (m *tuiModel) switchModel(spec string) tea.Cmd {
	c, ok := m.resolveModelChoice(strings.TrimSpace(spec))
	if !ok {
		return m.notifyError("未找到模型 " + spec + "；输入 /model 查看候选")
	}
	return m.applyModelChoice(c)
}

func (m *tuiModel) resolveModelChoice(spec string) (modelChoice, bool) {
	if spec == "" {
		return modelChoice{}, false
	}
	// 完整 provider/model 优先，兼容模型名自身含 / 的情况。
	for _, c := range m.cfg.Models {
		if c.Provider+"/"+c.Model == spec {
			return c, true
		}
	}
	if strings.Contains(spec, "/") {
		return modelChoice{}, false
	}
	var found []modelChoice
	for _, c := range m.cfg.Models {
		if c.Model == spec {
			found = append(found, c)
		}
	}
	// 同名模型跨供应商时，优先留在当前供应商。
	for _, c := range found {
		if c.Provider == m.cfg.Provider {
			return c, true
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return modelChoice{}, false
}

func (m *tuiModel) applyModelChoice(c modelChoice) tea.Cmd {
	m.closeModelPicker()
	if c.Provider == m.cfg.Provider && c.Model == m.cfg.Model {
		return m.notify("当前已是 " + c.label())
	}
	if m.cfg.SwitchModel == nil {
		return m.notifyError("当前运行时不支持切换模型")
	}
	if err := m.cfg.SwitchModel(m.ctx, c.Provider, c.Model); err != nil {
		return m.notifyError("切换模型失败: " + err.Error())
	}
	if m.cfg.SwitchSummaryModel != nil {
		if err := m.cfg.SwitchSummaryModel(m.ctx, c.Provider, c.Model); err != nil {
			log.Printf("switch summary model: %v", err)
		}
	}
	m.cfg.Provider = c.Provider
	m.cfg.APIType = c.APIType
	m.cfg.Model = c.Model
	m.cfg.ContextWindow = c.ContextWindow
	m.cfg.ReasoningLevels = append([]string(nil), c.ReasoningLevels...)
	m.cfg.Reasoning = c.defaultReasoning()
	return m.notify(fmt.Sprintf("已切换到 %s (%s · %s ctx · reasoning %s)", c.label(), c.APIType, formatContextWindow(c.ContextWindow), m.cfg.Reasoning))
}

func (m *tuiModel) openReasoningPicker() tea.Cmd {
	if len(m.cfg.ReasoningLevels) == 0 {
		return m.notifyError("当前模型没有配置 reasoning 等级")
	}
	if len(m.cfg.ReasoningLevels) == 1 {
		return m.notify("当前模型仅支持推理等级 " + m.cfg.ReasoningLevels[0])
	}
	m.reasoningPicker.openWith(m.cfg.ReasoningLevels, m.cfg.Reasoning)
	m.layout()
	return nil
}

func (m *tuiModel) closeReasoningPicker() {
	if m.reasoningPicker.open {
		m.reasoningPicker.close()
		m.layout()
	}
}

func (m *tuiModel) acceptReasoning() tea.Cmd {
	level, ok := m.reasoningPicker.selected()
	if !ok {
		return nil
	}
	return m.applyReasoning(level)
}

func (m *tuiModel) applyReasoning(level string) tea.Cmd {
	level = strings.ToLower(strings.TrimSpace(level))
	allowed := false
	for _, v := range m.cfg.ReasoningLevels {
		if v == level {
			allowed = true
			break
		}
	}
	if !allowed {
		return m.notifyError(fmt.Sprintf("推理等级 %q 不可用；当前模型支持: %s", level, strings.Join(m.cfg.ReasoningLevels, ", ")))
	}
	if _, err := modelOptions(m.cfg.APIType, level); err != nil {
		return m.notifyError(err.Error())
	}
	m.closeReasoningPicker()
	if level == m.cfg.Reasoning {
		return m.notify("当前推理等级已是 " + level)
	}
	m.cfg.Reasoning = level
	return m.notify("推理等级已设为 " + level)
}

func slashQuery(v string) (string, bool) {
	if !strings.HasPrefix(v, "/") || strings.Contains(v, "\n") {
		return "", false
	}
	q := strings.TrimPrefix(v, "/")
	if strings.ContainsAny(q, " \t") {
		return "", false
	}
	return q, true
}

func filterSlashItems(all []slashItem, query string) []slashItem {
	q := strings.ToLower(query)
	var out []slashItem
	for _, item := range all {
		if q == "" || strings.Contains(strings.ToLower(item.name), q) || strings.Contains(strings.ToLower(item.description), q) {
			out = append(out, item)
		}
	}
	return out
}

func skillSystemMessage(sk skill.Skill) string {
	// 与官方 skill middleware 的 inline tool result 保持同样的内容形态。
	return fmt.Sprintf("用户已显式选择 skill：%s\n\nLaunching skill: %s\nBase directory for this skill: %s\n\n%s",
		sk.Name, sk.Name, sk.BaseDirectory, sk.Content)
}

// ---------------------------------------------------------------------------
// 工具函数与入口
// ---------------------------------------------------------------------------

func newMarkdownRenderer(width int) *glamour.TermRenderer {
	wrap := width - 4
	if wrap > 100 {
		wrap = 100
	}
	if wrap < 20 {
		wrap = 20
	}
	r, err := glamour.NewTermRenderer(glamour.WithWordWrap(wrap), glamour.WithStandardStyle("dark"))
	if err != nil {
		log.Printf("init markdown renderer: %v", err)
		return nil
	}
	return r
}

func indent(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = "  " + line
	}
	return strings.Join(lines, "\n")
}

func quoteLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = "│ " + line
	}
	return strings.Join(lines, "\n")
}

func summarize(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func truncate(s string, width int) string {
	r := []rune(s)
	if len(r) <= width {
		return s
	}
	return string(r[:width-1]) + "…"
}

// RunTUI 启动终端界面。日志改写到文件，避免破坏 TUI 的屏幕控制。
func RunTUI(cfg TUIConfig, session *Session, initial string) error {
	logPath := filepath.Join(os.Getenv("HOME"), dataDirName, "tui.log")
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		log.SetOutput(f)
		defer f.Close()
	}

	m := newTUIModel(cfg, session, initial)
	p := tea.NewProgram(m)
	m.program = p
	_, err := p.Run()
	return err
}

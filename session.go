package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
)

// SessionStorage 持久化会话。存储介质替换（Redis / DB / 对象存储）只需实现此接口。
//
// 会话文件是唯一事实来源，append-only：
//   - 消息行：一条完整的 schema.Message（含 Role / Content / ToolCalls / ReasoningContent）。
//   - 压缩行：type=compaction，记录被替换的消息条数与压缩后的上下文前缀。
//
// 完整聊天记录（History）永不删改；进入模型的上下文（Context）由最近一次压缩行派生。
type SessionStorage interface {
	// Load 读取会话。id 不存在时返回 (nil, false, nil)。
	Load(ctx context.Context, id string) (*Session, bool, error)
	// Append 追加消息到会话末尾；会话不存在时创建。
	Append(ctx context.Context, id string, msgs []*schema.Message) error
	// AppendCompaction 追加一条压缩记录。Boundary 由存储按文件内实际消息条数修正，
	// 返回写入后的记录，避免内存态与磁盘态漂移。
	AppendCompaction(ctx context.Context, id string, c Compaction) (Compaction, error)
	// List 返回当前 workspace 下的所有会话 ID。
	List(ctx context.Context) ([]string, error)
}

// Session 是一次会话的两份视图。
type Session struct {
	// History 是完整聊天记录，用于界面加载与审计，永不压缩。
	History []*schema.Message
	// Context 是派生出的模型上下文：最近一次压缩的 Context + 其后追加的消息。
	Context []*schema.Message
	// Compactions 按时间顺序记录所有压缩点，便于回溯与展示。
	Compactions []Compaction
}

// Compaction 是一次上下文压缩的记录。
type Compaction struct {
	ID   string    `json:"id"`
	Time time.Time `json:"time"`
	// Boundary 是被本次压缩替换掉的消息条数（从文件开头计数）。
	Boundary int `json:"boundary"`
	// Context 是压缩完成后的完整上下文前缀（system + 摘要 + 保留的近期原文）。
	Context []*schema.Message `json:"context"`
	// BeforeTokens / AfterTokens 是压缩前后的 token 估算，用于界面提示。
	BeforeTokens int `json:"before_tokens"`
	AfterTokens  int `json:"after_tokens"`
	// Reason 取值 auto（阈值触发）或 manual（/compact）。
	Reason string `json:"reason"`
	// Instruction 是 /compact 传入的聚焦指令。
	Instruction string `json:"instruction,omitempty"`
}

// compactionEntry 是文件中的压缩行；消息行直接是 schema.Message 的 JSON。
type compactionEntry struct {
	Type string `json:"type"`
	Compaction
}

const compactionEntryType = "compaction"

// FileSessionStorage 把每个会话存为 JSONL 文件：~/.flycode/<workspace>/<sessionID>.jsonl。
type FileSessionStorage struct {
	root string
}

var _ SessionStorage = (*FileSessionStorage)(nil)

// NewFileSessionStorage 以 cwd 的哈希作为 workspace 标识创建文件存储。
func NewFileSessionStorage(cwd string) (*FileSessionStorage, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home dir: %w", err)
	}
	root := filepath.Join(home, dataDirName, workspaceID(cwd))
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create session dir %s: %w", root, err)
	}
	return &FileSessionStorage{root: root}, nil
}

func (s *FileSessionStorage) path(id string) string {
	return filepath.Join(s.root, id+".jsonl")
}

// SessionPath 返回会话文件的绝对路径，用于在摘要中提示模型回查原始记录。
func (s *FileSessionStorage) SessionPath(id string) string {
	return s.path(id)
}

// Root 返回会话目录，供 offload 等同目录数据使用。
func (s *FileSessionStorage) Root() string {
	return s.root
}

func (s *FileSessionStorage) Load(_ context.Context, id string) (*Session, bool, error) {
	f, err := os.Open(s.path(id))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	sess := &Session{}
	var last *Compaction
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024) // 单条消息最大 8 MiB
	line := 0
	for scanner.Scan() {
		line++
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}
		var probe struct {
			Type string `json:"type"`
			Role string `json:"role"`
		}
		if err := json.Unmarshal([]byte(text), &probe); err != nil {
			return nil, false, fmt.Errorf("decode %s line %d: %w", id, line, err)
		}
		if probe.Type == compactionEntryType {
			var entry compactionEntry
			if err := json.Unmarshal([]byte(text), &entry); err != nil {
				return nil, false, fmt.Errorf("decode compaction %s line %d: %w", id, line, err)
			}
			c := entry.Compaction
			// Boundary 以文件内实际消息条数为准，防止记录与内容漂移。
			c.Boundary = len(sess.History)
			sess.Compactions = append(sess.Compactions, c)
			latest := c
			last = &latest
			continue
		}
		var m schema.Message
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			return nil, false, fmt.Errorf("decode %s line %d: %w", id, line, err)
		}
		sess.History = append(sess.History, &m)
	}
	if err := scanner.Err(); err != nil {
		return nil, false, fmt.Errorf("read %s: %w", id, err)
	}

	sess.Context = deriveContext(sess.History, last)
	return sess, true, nil
}

// deriveContext 由完整历史派生模型上下文：压缩前缀 + 压缩点之后的消息。
func deriveContext(history []*schema.Message, last *Compaction) []*schema.Message {
	if last == nil {
		return append([]*schema.Message(nil), history...)
	}
	boundary := last.Boundary
	if boundary < 0 || boundary > len(history) {
		boundary = len(history)
	}
	out := make([]*schema.Message, 0, len(last.Context)+len(history)-boundary)
	out = append(out, last.Context...)
	out = append(out, history[boundary:]...)
	return out
}

func (s *FileSessionStorage) Append(_ context.Context, id string, msgs []*schema.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	f, err := os.OpenFile(s.path(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	w := bufio.NewWriter(f)
	for _, m := range msgs {
		b, err := json.Marshal(m)
		if err != nil {
			return fmt.Errorf("encode message: %w", err)
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return w.Flush()
}

func (s *FileSessionStorage) AppendCompaction(ctx context.Context, id string, c Compaction) (Compaction, error) {
	sess, found, err := s.Load(ctx, id)
	if err != nil {
		return c, err
	}
	if !found {
		return c, fmt.Errorf("session %q not found in %s", id, s.root)
	}
	c.Boundary = len(sess.History)
	if c.ID == "" {
		c.ID = newCompactionID()
	}
	if c.Time.IsZero() {
		c.Time = time.Now()
	}
	entry := compactionEntry{Type: compactionEntryType, Compaction: c}
	b, err := json.Marshal(entry)
	if err != nil {
		return c, fmt.Errorf("encode compaction: %w", err)
	}

	f, err := os.OpenFile(s.path(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return c, err
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return c, err
	}
	return c, nil
}

func (s *FileSessionStorage) List(_ context.Context) ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		ids = append(ids, strings.TrimSuffix(e.Name(), ".jsonl"))
	}
	return ids, nil
}

// workspaceID 用 cwd 的稳定哈希 + 目录基名生成符合文件系统规则的标识。
func workspaceID(cwd string) string {
	sum := sha256.Sum256([]byte(cwd))
	base := filepath.Base(cwd)
	var b strings.Builder
	for _, r := range base {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		b.WriteString("workspace")
	}
	return fmt.Sprintf("%s-%s", b.String(), hex.EncodeToString(sum[:4]))
}

// newSessionID 生成形如 20261129-205003-a1b2c3d4e5f6 的会话 ID（时间戳 + 随机后缀）。
func newSessionID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

// newCompactionID 生成压缩记录 ID。
func newCompactionID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("c%d", time.Now().UnixNano())
	}
	return "c" + hex.EncodeToString(b[:])
}

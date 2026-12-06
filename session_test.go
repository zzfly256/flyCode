package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
)

func TestNewSessionIDIsCanonicalUUIDv7(t *testing.T) {
	seen := make(map[string]struct{}, 64)
	for i := 0; i < 64; i++ {
		id := newSessionID()
		parsed, err := uuid.Parse(id)
		if err != nil {
			t.Fatalf("newSessionID() = %q, not a UUID: %v", id, err)
		}
		if parsed.String() != id {
			t.Fatalf("id %q is not canonical form (%q)", id, parsed.String())
		}
		if parsed.Version() != 7 {
			t.Fatalf("id %q has version %d, want 7", id, parsed.Version())
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate session id %q", id)
		}
		seen[id] = struct{}{}
	}
}

func newTestStorage(t *testing.T) *FileSessionStorage {
	t.Helper()
	return &FileSessionStorage{root: t.TempDir()}
}

func TestLoadMissingSession(t *testing.T) {
	s := newTestStorage(t)
	sess, found, err := s.Load(context.Background(), "nope")
	if err != nil || found || sess != nil {
		t.Fatalf("Load = (%v, %v, %v), want (nil, false, nil)", sess, found, err)
	}
}

func TestAppendAndLoadWithoutCompaction(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	msgs := []*schema.Message{
		schema.UserMessage("hi"),
		{Role: schema.Assistant, Content: "hello", ReasoningContent: "think"},
	}
	if err := s.Append(ctx, "s1", msgs); err != nil {
		t.Fatalf("Append: %v", err)
	}
	sess, found, err := s.Load(ctx, "s1")
	if err != nil || !found {
		t.Fatalf("Load = (%v, %v)", found, err)
	}
	if len(sess.History) != 2 || len(sess.Context) != 2 {
		t.Fatalf("history=%d context=%d, want 2/2", len(sess.History), len(sess.Context))
	}
	if sess.History[1].ReasoningContent != "think" {
		t.Fatalf("reasoning lost: %+v", sess.History[1])
	}
	if len(sess.Compactions) != 0 {
		t.Fatalf("compactions = %d, want 0", len(sess.Compactions))
	}
}

func TestCompactionDerivesContextAndKeepsHistory(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	var msgs []*schema.Message
	for i := 0; i < 6; i++ {
		msgs = append(msgs, schema.UserMessage(strings.Repeat("x", i+1)))
	}
	if err := s.Append(ctx, "s2", msgs); err != nil {
		t.Fatalf("Append: %v", err)
	}

	compacted := []*schema.Message{
		schema.SystemMessage("sys"),
		schema.UserMessage("summary of earlier turns"),
		schema.UserMessage("xxxxxx"),
	}
	rec, err := s.AppendCompaction(ctx, "s2", Compaction{
		Context:      compacted,
		BeforeTokens: 900,
		AfterTokens:  90,
		Reason:       "auto",
	})
	if err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}
	if rec.Boundary != 6 {
		t.Fatalf("boundary = %d, want 6", rec.Boundary)
	}
	if rec.ID == "" || rec.Time.IsZero() {
		t.Fatalf("record not filled: %+v", rec)
	}

	// 压缩后再追加两条消息。
	if err := s.Append(ctx, "s2", []*schema.Message{schema.UserMessage("after-1"), schema.UserMessage("after-2")}); err != nil {
		t.Fatalf("Append after compaction: %v", err)
	}

	sess, _, err := s.Load(ctx, "s2")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(sess.History) != 8 {
		t.Fatalf("history = %d, want 8 (完整历史不压缩)", len(sess.History))
	}
	if len(sess.Compactions) != 1 {
		t.Fatalf("compactions = %d, want 1", len(sess.Compactions))
	}
	// context = 压缩前缀 + 压缩点之后的消息
	if len(sess.Context) != len(compacted)+2 {
		t.Fatalf("context = %d, want %d", len(sess.Context), len(compacted)+2)
	}
	if sess.Context[0].Role != schema.System || sess.Context[1].Content != "summary of earlier turns" {
		t.Fatalf("context prefix = %+v", sess.Context[:2])
	}
	if sess.Context[len(sess.Context)-1].Content != "after-2" {
		t.Fatalf("context tail = %+v", sess.Context[len(sess.Context)-1])
	}
}

func TestMultipleCompactionsUseLatest(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	if err := s.Append(ctx, "s3", []*schema.Message{schema.UserMessage("a"), schema.UserMessage("b")}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := s.AppendCompaction(ctx, "s3", Compaction{Context: []*schema.Message{schema.UserMessage("sum-1")}, Reason: "auto"}); err != nil {
		t.Fatalf("first compaction: %v", err)
	}
	if err := s.Append(ctx, "s3", []*schema.Message{schema.UserMessage("c")}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := s.AppendCompaction(ctx, "s3", Compaction{Context: []*schema.Message{schema.UserMessage("sum-2")}, Reason: "manual"}); err != nil {
		t.Fatalf("second compaction: %v", err)
	}
	if err := s.Append(ctx, "s3", []*schema.Message{schema.UserMessage("d")}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	sess, _, err := s.Load(ctx, "s3")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(sess.History) != 4 {
		t.Fatalf("history = %d, want 4", len(sess.History))
	}
	if len(sess.Compactions) != 2 {
		t.Fatalf("compactions = %d, want 2", len(sess.Compactions))
	}
	if len(sess.Context) != 2 || sess.Context[0].Content != "sum-2" || sess.Context[1].Content != "d" {
		t.Fatalf("context = %+v, want [sum-2 d]", sess.Context)
	}
}

func TestCompactionBoundaryIgnoresStaleValue(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	if err := s.Append(ctx, "s4", []*schema.Message{schema.UserMessage("a"), schema.UserMessage("b")}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// 调用方给了一个错误的 boundary，存储必须按文件内实际条数修正。
	rec, err := s.AppendCompaction(ctx, "s4", Compaction{Boundary: 99, Context: []*schema.Message{schema.UserMessage("sum")}})
	if err != nil {
		t.Fatalf("AppendCompaction: %v", err)
	}
	if rec.Boundary != 2 {
		t.Fatalf("boundary = %d, want 2", rec.Boundary)
	}
	sess, _, err := s.Load(ctx, "s4")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(sess.Context) != 1 || sess.Context[0].Content != "sum" {
		t.Fatalf("context = %+v", sess.Context)
	}
}

func TestAppendCompactionRequiresSession(t *testing.T) {
	s := newTestStorage(t)
	if _, err := s.AppendCompaction(context.Background(), "missing", Compaction{}); err == nil {
		t.Fatal("expected error for missing session")
	}
}

func TestLoadLegacyFileWithoutTypeField(t *testing.T) {
	s := newTestStorage(t)
	path := filepath.Join(s.root, "legacy.jsonl")
	lines := []string{
		`{"role":"user","content":"q"}`,
		`{"role":"assistant","content":"a","tool_calls":[{"id":"1","type":"function","function":{"name":"read","arguments":"{}"}}]}`,
		`{"role":"tool","content":"r","tool_call_id":"1","tool_name":"read"}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}
	sess, found, err := s.Load(context.Background(), "legacy")
	if err != nil || !found {
		t.Fatalf("Load = (%v, %v)", found, err)
	}
	if len(sess.History) != 3 || sess.History[2].ToolName != "read" {
		t.Fatalf("history = %+v", sess.History)
	}
	if len(sess.Context) != 3 {
		t.Fatalf("context = %d, want 3", len(sess.Context))
	}
}

func TestLoadRejectsBrokenLine(t *testing.T) {
	s := newTestStorage(t)
	path := filepath.Join(s.root, "broken.jsonl")
	if err := os.WriteFile(path, []byte("{not json}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := s.Load(context.Background(), "broken"); err == nil {
		t.Fatal("expected decode error")
	} else if !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("error = %v, want line info", err)
	}
}

func TestListIgnoresNonJSONL(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	if err := s.Append(ctx, "keep", []*schema.Message{schema.UserMessage("x")}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := os.WriteFile(filepath.Join(s.root, "note.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(s.root, "offload"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	ids, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(ids) != 1 || ids[0] != "keep" {
		t.Fatalf("ids = %v, want [keep]", ids)
	}
}

func TestSessionPathAndRoot(t *testing.T) {
	s := newTestStorage(t)
	if got := s.SessionPath("abc"); got != filepath.Join(s.root, "abc.jsonl") {
		t.Fatalf("SessionPath = %q", got)
	}
	if s.Root() != s.root {
		t.Fatalf("Root = %q, want %q", s.Root(), s.root)
	}
}

func TestDeriveContextClampsBoundary(t *testing.T) {
	history := []*schema.Message{schema.UserMessage("a")}
	last := &Compaction{Boundary: 10, Context: []*schema.Message{schema.UserMessage("sum")}}
	got := deriveContext(history, last)
	if len(got) != 1 || got[0].Content != "sum" {
		t.Fatalf("deriveContext = %+v", got)
	}
	if deriveContext(nil, nil) != nil && len(deriveContext(nil, nil)) != 0 {
		t.Fatalf("deriveContext(nil,nil) = %+v", deriveContext(nil, nil))
	}
}

func TestAppendSkipsEmpty(t *testing.T) {
	s := newTestStorage(t)
	if err := s.Append(context.Background(), "empty", nil); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, found, err := s.Load(context.Background(), "empty"); err != nil || found {
		t.Fatalf("Load = (%v, %v), want not found", found, err)
	}
}

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/components/tool"
)

func filesystemWriteRequest(path, content string) *filesystem.WriteRequest {
	return &filesystem.WriteRequest{FilePath: path, Content: content}
}

func TestOffloadBackendWritesFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "offload")
	b, err := newOffloadBackend(root)
	if err != nil {
		t.Fatalf("newOffloadBackend: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("root not created: %v", err)
	}
	if err := b.Write(context.Background(), filesystemWriteRequest(filepath.Join(root, "trunc", "call-1"), "hello")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "trunc", "call-1"))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("content = %q", got)
	}
}

func TestOffloadBackendResolvesRelativePath(t *testing.T) {
	root := t.TempDir()
	b, err := newOffloadBackend(root)
	if err != nil {
		t.Fatalf("newOffloadBackend: %v", err)
	}
	if err := b.Write(context.Background(), filesystemWriteRequest("trunc/call-2", "x")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "trunc", "call-2")); err != nil {
		t.Fatalf("relative path not resolved under root: %v", err)
	}
}

func TestOffloadBackendRejectsEscape(t *testing.T) {
	root := filepath.Join(t.TempDir(), "offload")
	b, err := newOffloadBackend(root)
	if err != nil {
		t.Fatalf("newOffloadBackend: %v", err)
	}
	cases := []string{
		filepath.Join(root, "..", "evil.txt"),
		root + "-sibling/file.txt",
		"../../etc/passwd",
	}
	for _, p := range cases {
		if err := b.Write(context.Background(), filesystemWriteRequest(p, "x")); err == nil {
			t.Fatalf("path %q should be rejected", p)
		}
	}
	if err := b.Write(context.Background(), filesystemWriteRequest("", "x")); err == nil {
		t.Fatal("empty path should be rejected")
	}
	if err := b.Write(context.Background(), nil); err == nil {
		t.Fatal("nil request should be rejected")
	}
}

func TestNewOffloadBackendRequiresDir(t *testing.T) {
	if _, err := newOffloadBackend("  "); err == nil {
		t.Fatal("expected error for empty dir")
	}
}

func TestOffloadDirDefaultsUnderSessionRoot(t *testing.T) {
	got := offloadDir("/root/.flycode/ws", "sess-1", "")
	want := filepath.Join("/root/.flycode/ws", "offload", "sess-1")
	if got != want {
		t.Fatalf("offloadDir = %q, want %q", got, want)
	}
	if got := offloadDir("/root/.eino/ws", "sess-1", "/data/offload"); got != "/data/offload" {
		t.Fatalf("configured offloadDir = %q", got)
	}
}

func TestReductionMiddlewareTruncatesLargeToolOutput(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "offload")
	cfg := reductionConfig{
		MaxOutputChars:      20,
		ClearThresholdRatio: 0.6,
		KeepRecentRounds:    3,
		ClearAtLeastTokens:  20000,
		ExcludeTools:        []string{"skill"},
	}
	mw, err := newReductionMiddleware(context.Background(), cfg, dir, 1000000)
	if err != nil {
		t.Fatalf("newReductionMiddleware: %v", err)
	}

	endpoint := func(_ context.Context, _ string, _ ...tool.Option) (string, error) {
		return strings.Repeat("A", 500), nil
	}
	wrapped, err := mw.WrapInvokableToolCall(context.Background(), endpoint, &adk.ToolContext{Name: "bash", CallID: "call-9"})
	if err != nil {
		t.Fatalf("WrapInvokableToolCall: %v", err)
	}
	out, err := wrapped(context.Background(), `{"command":"yes"}`)
	if err != nil {
		t.Fatalf("wrapped call: %v", err)
	}
	if len(out) >= 500 {
		t.Fatalf("output not truncated: len=%d", len(out))
	}
	if !strings.Contains(out, "persisted-output") {
		t.Fatalf("truncation notice missing: %q", out)
	}
	if !strings.Contains(out, readToolName) {
		t.Fatalf("notice must point to %q tool: %q", readToolName, out)
	}

	// 完整输出必须落盘。
	var found string
	err = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		b, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if string(b) == strings.Repeat("A", 500) {
			found = path
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk offload dir: %v", err)
	}
	if found == "" {
		t.Fatal("full output was not persisted to the offload dir")
	}
}

func TestReductionMiddlewareKeepsSmallOutput(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "offload")
	cfg := reductionConfig{MaxOutputChars: 1000, ClearThresholdRatio: 0.6, KeepRecentRounds: 1, ClearAtLeastTokens: 0}
	mw, err := newReductionMiddleware(context.Background(), cfg, dir, 1000000)
	if err != nil {
		t.Fatalf("newReductionMiddleware: %v", err)
	}
	endpoint := func(_ context.Context, _ string, _ ...tool.Option) (string, error) { return "small", nil }
	wrapped, err := mw.WrapInvokableToolCall(context.Background(), endpoint, &adk.ToolContext{Name: "read", CallID: "c"})
	if err != nil {
		t.Fatalf("WrapInvokableToolCall: %v", err)
	}
	out, err := wrapped(context.Background(), "{}")
	if err != nil {
		t.Fatalf("wrapped: %v", err)
	}
	if out != "small" {
		t.Fatalf("small output should pass through, got %q", out)
	}
}

func TestReductionMiddlewareSkipsExcludedTool(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "offload")
	cfg := reductionConfig{MaxOutputChars: 5, ClearThresholdRatio: 0.6, KeepRecentRounds: 1, ExcludeTools: []string{"skill"}}
	mw, err := newReductionMiddleware(context.Background(), cfg, dir, 1000000)
	if err != nil {
		t.Fatalf("newReductionMiddleware: %v", err)
	}
	endpoint := func(_ context.Context, _ string, _ ...tool.Option) (string, error) {
		return strings.Repeat("B", 100), nil
	}
	wrapped, err := mw.WrapInvokableToolCall(context.Background(), endpoint, &adk.ToolContext{Name: "skill", CallID: "s1"})
	if err != nil {
		t.Fatalf("WrapInvokableToolCall: %v", err)
	}
	out, err := wrapped(context.Background(), "{}")
	if err != nil {
		t.Fatalf("wrapped: %v", err)
	}
	if len(out) != 100 {
		t.Fatalf("excluded tool output must not be truncated, len=%d", len(out))
	}
}

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
)

func invokeTool(t *testing.T, tools []tool.BaseTool, name, args string) (string, error) {
	t.Helper()
	ctx := context.Background()
	for _, base := range tools {
		inv, ok := base.(tool.InvokableTool)
		if !ok {
			continue
		}
		info, err := inv.Info(ctx)
		if err != nil {
			t.Fatalf("tool info: %v", err)
		}
		if info.Name == name {
			return inv.InvokableRun(ctx, args)
		}
	}
	t.Fatalf("tool %q not found", name)
	return "", nil
}

func TestToolFailuresReturnErrorText(t *testing.T) {
	cwd := t.TempDir()
	tools := newToolset(cwd, time.Second)

	out, err := invokeTool(t, tools, "read", `{"path":"missing.txt"}`)
	if err != nil {
		t.Fatalf("read error should be tool output, got %v", err)
	}
	if !strings.HasPrefix(out, "ERROR: read") || !strings.Contains(out, "missing.txt") {
		t.Fatalf("read output = %q", out)
	}

	path := filepath.Join(cwd, "note.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = invokeTool(t, tools, "edit", `{"path":"note.txt","old_string":"absent","new_string":"x"}`)
	if err != nil {
		t.Fatalf("edit error should be tool output, got %v", err)
	}
	if !strings.HasPrefix(out, "ERROR: edit") || !strings.Contains(out, "not found") {
		t.Fatalf("edit output = %q", out)
	}

	out, err = invokeTool(t, tools, "bash", `{"command":"echo boom >&2; exit 7"}`)
	if err != nil {
		t.Fatalf("bash failure should be tool output, got %v", err)
	}
	if !strings.HasPrefix(out, "ERROR: bash") || !strings.Contains(out, "boom") || !strings.Contains(out, "exit status 7") {
		t.Fatalf("bash output = %q", out)
	}
}

func TestBashSuccess(t *testing.T) {
	out, err := runBash(context.Background(), t.TempDir(), "printf hello", time.Second)
	if err != nil {
		t.Fatalf("runBash: %v", err)
	}
	if out != "hello" {
		t.Fatalf("output = %q, want hello", out)
	}
}

func TestBashTimeoutReturnsErrorMessage(t *testing.T) {
	start := time.Now()
	out, err := runBash(context.Background(), t.TempDir(), "sleep 5", 100*time.Millisecond)
	if err != nil {
		t.Fatalf("timeout should be tool output, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took %s", elapsed)
	}
	if !strings.Contains(out, "ERROR: bash timed out after 100ms") {
		t.Fatalf("timeout output = %q", out)
	}
}

func TestBashParentCancelReturnsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := runBash(ctx, t.TempDir(), "sleep 5", 5*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

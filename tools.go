package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
)

type pathArgs struct {
	Path string `json:"path" jsonschema:"路径，相对于当前工作目录"`
}

type writeArgs struct {
	Path    string `json:"path" jsonschema:"文件路径，相对于当前工作目录"`
	Content string `json:"content" jsonschema:"要写入的内容"`
}

type editArgs struct {
	Path      string `json:"path" jsonschema:"文件路径，相对于当前工作目录"`
	OldString string `json:"old_string" jsonschema:"要替换的原文本"`
	NewString string `json:"new_string" jsonschema:"替换后的新文本"`
}

type bashArgs struct {
	Command string `json:"command" jsonschema:"要执行的 shell 命令"`
}

// newToolset 构造 read/write/edit/bash。
// 工具的业务失败以 "ERROR:" 文本返回（error 为 nil），让模型能读取错误并自主重试；
// 只有请求被取消等控制流错误才返回 Go error。
func newToolset(cwd string, bashTimeout time.Duration) []tool.BaseTool {
	bashDesc := "执行 shell 命令，工作目录为程序启动目录"
	if bashTimeout > 0 {
		bashDesc += fmt.Sprintf("，超时 %s", bashTimeout)
	}
	return []tool.BaseTool{
		infer("read", "读取文件内容；失败时返回以 ERROR: 开头的文本", func(_ context.Context, in pathArgs) (string, error) {
			b, err := os.ReadFile(resolvePath(cwd, in.Path))
			if err != nil {
				return toolFailure("read %q: %v", in.Path, err), nil
			}
			return string(b), nil
		}),
		infer("write", "写入文件（覆盖创建）；失败时返回以 ERROR: 开头的文本", func(_ context.Context, in writeArgs) (string, error) {
			p := resolvePath(cwd, in.Path)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return toolFailure("create parent directory for %q: %v", in.Path, err), nil
			}
			if err := os.WriteFile(p, []byte(in.Content), 0o644); err != nil {
				return toolFailure("write %q: %v", in.Path, err), nil
			}
			return "ok", nil
		}),
		infer("edit", "替换文件中的文本；失败时返回以 ERROR: 开头的文本", func(_ context.Context, in editArgs) (string, error) {
			if in.OldString == "" {
				return toolFailure("edit %q: old_string must not be empty", in.Path), nil
			}
			p := resolvePath(cwd, in.Path)
			b, err := os.ReadFile(p)
			if err != nil {
				return toolFailure("read %q: %v", in.Path, err), nil
			}
			count := strings.Count(string(b), in.OldString)
			if count == 0 {
				return toolFailure("edit %q: old_string not found", in.Path), nil
			}
			updated := strings.ReplaceAll(string(b), in.OldString, in.NewString)
			if err := os.WriteFile(p, []byte(updated), 0o644); err != nil {
				return toolFailure("write %q: %v", in.Path, err), nil
			}
			return fmt.Sprintf("ok: replaced %d occurrence(s)", count), nil
		}),
		infer("bash", bashDesc, func(ctx context.Context, in bashArgs) (string, error) {
			return runBash(ctx, cwd, in.Command, bashTimeout)
		}),
	}
}

func resolvePath(cwd, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(cwd, p)
}

func toolFailure(format string, args ...any) string {
	return "ERROR: " + fmt.Sprintf(format, args...)
}

// runBash 把非零退出码和超时都转成工具结果，方便模型修正命令后重试。
// 父 context 被取消（例如用户按 Esc）时仍返回 context error，终止本轮。
func runBash(ctx context.Context, cwd, command string, timeout time.Duration) (string, error) {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = cwd
	// 独立进程组，超时时可以连带子进程一起结束。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output

	if err := cmd.Start(); err != nil {
		return toolFailure("bash start: %v", err), nil
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}

	select {
	case err := <-done:
		if ctx.Err() != nil {
			return output.String(), ctx.Err()
		}
		if err != nil {
			return bashFailure(err, output.String()), nil
		}
		return output.String(), nil

	case <-timer:
		killProcessGroup(cmd)
		<-done
		msg := fmt.Sprintf("ERROR: bash timed out after %s", timeout)
		if out := strings.TrimSpace(output.String()); out != "" {
			msg += "\n" + out
		}
		return msg, nil

	case <-ctx.Done():
		killProcessGroup(cmd)
		<-done
		return output.String(), ctx.Err()
	}
}

func bashFailure(err error, output string) string {
	msg := fmt.Sprintf("ERROR: bash command failed: %v", err)
	if out := strings.TrimSpace(output); out != "" {
		msg += "\n" + out
	}
	return msg
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}

func infer[T, D any](name, desc string, fn func(context.Context, T) (D, error)) tool.InvokableTool {
	t, err := utils.InferTool(name, desc, fn)
	if err != nil {
		log.Fatalf("register tool %s: %v", name, err)
	}
	return t
}

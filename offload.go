package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/adk/middlewares/reduction"
)

// readToolName 是本项目读取文件的工具名。reduction 卸载内容后会在上下文里
// 提示模型用该工具回查，必须与实际注册的工具名一致（Eino 默认是 read_file）。
const readToolName = "read"

// offloadBackend 把超大工具输出与被清理的历史工具结果写入本地文件系统。
// 只实现 reduction.Backend 需要的 Write，避免引入完整 filesystem backend 的重依赖。
type offloadBackend struct {
	root string
}

var _ reduction.Backend = (*offloadBackend)(nil)

func newOffloadBackend(root string) (*offloadBackend, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("offload dir is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve offload dir %s: %w", root, err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("create offload dir %s: %w", abs, err)
	}
	return &offloadBackend{root: abs}, nil
}

func (b *offloadBackend) Write(_ context.Context, req *filesystem.WriteRequest) error {
	if req == nil {
		return errors.New("nil write request")
	}
	path, err := b.resolve(req.FilePath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(req.Content), 0o644)
}

// resolve 归一化路径并拒绝越出 root 的写入，防止 tool_call_id 里的 ../ 逃逸。
func (b *offloadBackend) resolve(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("empty offload path")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(b.root, p)
	}
	p = filepath.Clean(p)
	if p != b.root && !strings.HasPrefix(p, b.root+string(os.PathSeparator)) {
		return "", fmt.Errorf("offload path %q escapes root %q", p, b.root)
	}
	return p, nil
}

// offloadDir 决定卸载目录：显式配置优先，否则落在会话目录下，重启不丢。
func offloadDir(sessionRoot, sessionID, configured string) string {
	if strings.TrimSpace(configured) != "" {
		return configured
	}
	return filepath.Join(sessionRoot, "offload", sessionID)
}

// newReductionMiddleware 构造工具输出缩减中间件：
//  1. 截断：单次工具输出超 max_output_chars，全文写入 offload 目录，上下文只留预览 + 路径；
//  2. 清理：上下文 token 超阈值时，把更早的工具参数/结果卸载成文件，保留最近若干轮。
func newReductionMiddleware(ctx context.Context, cfg reductionConfig, dir string, contextWindow int) (adk.ChatModelAgentMiddleware, error) {
	backend, err := newOffloadBackend(dir)
	if err != nil {
		return nil, err
	}
	mw, err := reduction.New(ctx, &reduction.Config{
		Backend:                   backend,
		ReadFileToolName:          readToolName,
		RootDir:                   backend.root,
		MaxLengthForTrunc:         cfg.MaxOutputChars,
		TruncExcludeTools:         cfg.ExcludeTools,
		ClearExcludeTools:         cfg.ExcludeTools,
		MaxTokensForClear:         cfg.clearThreshold(contextWindow),
		ClearRetentionSuffixLimit: cfg.KeepRecentRounds,
		ClearAtLeastTokens:        cfg.ClearAtLeastTokens,
		TokenCounter:              reductionTokenCounter,
	})
	if err != nil {
		return nil, fmt.Errorf("create reduction middleware: %w", err)
	}
	return mw, nil
}

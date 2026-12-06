package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudwego/eino-ext/adk/backend/local"
	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	"gopkg.in/yaml.v3"
)

// multiSkillBackend 按顺序合并多个 skill.Backend；先注册者优先（用于项目级覆盖用户级）。
type multiSkillBackend struct {
	backends []skill.Backend
}

func (m *multiSkillBackend) List(ctx context.Context) ([]skill.FrontMatter, error) {
	seen := make(map[string]bool)
	var out []skill.FrontMatter
	for _, b := range m.backends {
		items, err := b.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if seen[it.Name] {
				continue
			}
			seen[it.Name] = true
			out = append(out, it)
		}
	}
	return out, nil
}

func (m *multiSkillBackend) Get(ctx context.Context, name string) (skill.Skill, error) {
	for _, b := range m.backends {
		items, err := b.List(ctx)
		if err != nil {
			return skill.Skill{}, err
		}
		for _, it := range items {
			if it.Name == name {
				return b.Get(ctx, name)
			}
		}
	}
	return skill.Skill{}, fmt.Errorf("skill not found: %s", name)
}

// dirSkillBackend 扫描单个根目录下的一级 SKILL.md，实现官方 skill.Backend 接口。
// 与官方 filesystem backend 的区别：单个文件 frontmatter 非法时只跳过该文件，
// 不会让整个目录失效（用户级 ~/.agents/skills 不受本程序控制）。
type dirSkillBackend struct {
	fs      filesystem.Backend
	baseDir string
}

func (b *dirSkillBackend) List(ctx context.Context) ([]skill.FrontMatter, error) {
	all, err := b.loadAll(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]skill.FrontMatter, 0, len(all))
	for _, s := range all {
		out = append(out, s.FrontMatter)
	}
	return out, nil
}

func (b *dirSkillBackend) Get(ctx context.Context, name string) (skill.Skill, error) {
	all, err := b.loadAll(ctx)
	if err != nil {
		return skill.Skill{}, err
	}
	for _, s := range all {
		if s.Name == name {
			return s, nil
		}
	}
	return skill.Skill{}, fmt.Errorf("skill not found: %s", name)
}

func (b *dirSkillBackend) loadAll(ctx context.Context) ([]skill.Skill, error) {
	entries, err := b.fs.GlobInfo(ctx, &filesystem.GlobInfoRequest{
		Path: b.baseDir, Pattern: "*/SKILL.md",
	})
	if err != nil {
		return nil, fmt.Errorf("glob skills under %s: %w", b.baseDir, err)
	}
	var out []skill.Skill
	for _, e := range entries {
		p := e.Path
		if !filepath.IsAbs(p) {
			p = filepath.Join(b.baseDir, p)
		}
		s, err := b.load(ctx, p)
		if err != nil {
			log.Printf("skip invalid skill %s: %v", p, err)
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func (b *dirSkillBackend) load(ctx context.Context, path string) (skill.Skill, error) {
	r, err := b.fs.Read(ctx, &filesystem.ReadRequest{FilePath: path})
	if err != nil {
		return skill.Skill{}, err
	}
	// local backend 可能返回带行号前缀的内容，按官方逻辑去掉前缀
	lines := strings.Split(r.Content, "\n")
	for i, line := range lines {
		if idx := strings.Index(line, "\t"); idx != -1 {
			lines[i] = line[idx+1:]
		}
	}
	data := strings.TrimSpace(strings.Join(lines, "\n"))
	if !strings.HasPrefix(data, "---") {
		return skill.Skill{}, fmt.Errorf("missing frontmatter delimiter")
	}
	rest := data[3:]
	end := strings.Index(rest, "\n---")
	if end == -1 {
		return skill.Skill{}, fmt.Errorf("frontmatter closing delimiter not found")
	}
	var fm skill.FrontMatter
	if err := yaml.Unmarshal([]byte(strings.TrimSpace(rest[:end])), &fm); err != nil {
		return skill.Skill{}, fmt.Errorf("parse frontmatter: %w", err)
	}
	content := strings.TrimPrefix(rest[end+4:], "\n")
	return skill.Skill{
		FrontMatter:   fm,
		Content:       strings.TrimSpace(content),
		BaseDirectory: filepath.Dir(path),
	}, nil
}

// newSkillBackend 聚合两个扫描目录：CWD/.agents/skills 与 ~/.agents/skills。
// 项目目录总是创建；用户目录仅在已存在时加入，不代为创建。
func newSkillBackend(ctx context.Context, cwd string) (skill.Backend, error) {
	fsBackend, err := local.NewBackend(ctx, &local.Config{})
	if err != nil {
		return nil, err
	}

	projectDir := filepath.Join(cwd, ".agents", "skills")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		return nil, err
	}
	dirs := []string{projectDir}
	if home, err := os.UserHomeDir(); err == nil {
		userDir := filepath.Join(home, ".agents", "skills")
		if info, err := os.Stat(userDir); err == nil && info.IsDir() {
			dirs = append(dirs, userDir)
		}
	}

	backends := make([]skill.Backend, 0, len(dirs))
	for _, dir := range dirs {
		// 优先用官方 backend；仅当该目录含无法解析的 SKILL.md 时降级到逐文件容错版
		official, err := skill.NewBackendFromFilesystem(ctx, &skill.BackendFromFilesystemConfig{
			Backend: fsBackend,
			BaseDir: dir,
		})
		if err == nil {
			if _, listErr := official.List(ctx); listErr == nil {
				backends = append(backends, official)
				continue
			} else {
				log.Printf("official skill backend failed for %s, using tolerant loader: %v", dir, listErr)
			}
		}
		backends = append(backends, &dirSkillBackend{fs: fsBackend, baseDir: dir})
	}
	return &multiSkillBackend{backends: backends}, nil
}

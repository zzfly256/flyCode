package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	"github.com/cloudwego/eino/compose"
)

func main() {
	modelFlag := flag.String("model", "", "覆盖模型名（优先于环境变量）")
	reasoningFlag := flag.String("reasoning", "", "覆盖模型配置的思考等级：off|low|medium|high；留空则使用模型默认值")
	sessionFlag := flag.String("session", "", "会话 ID；不指定则自动生成（--resume 优先）")
	resumeFlag := flag.String("resume", "", "恢复指定会话的历史（会话不存在则报错）")
	listFlag := flag.Bool("list-sessions", false, "列出当前 workspace 下的所有会话 ID")
	versionFlag := flag.Bool("version", false, "打印版本号并退出")
	flag.Parse()

	if *versionFlag {
		fmt.Printf("%s %s\n", appName, Version)
		return
	}

	ctx := context.Background()

	cwd, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}

	// 可选配置：~/.flycode/config.json。文件不存在时完全沿用环境变量。
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	configPath := filepath.Join(home, dataDirName, "config.json")
	cfg, err := loadAppConfig(configPath)
	if err != nil {
		log.Fatal(err)
	}
	if info, err := os.Stat(configPath); err == nil && info.Mode().Perm()&0o077 != 0 {
		log.Printf("warning: %s mode %o is readable by others; chmod 600 recommended", configPath, info.Mode().Perm())
	}

	// SessionStorage：transcript 落盘到 ~/.flycode/<workspace>/<sessionID>.jsonl
	storage, err := NewFileSessionStorage(cwd)
	if err != nil {
		log.Fatal(err)
	}
	if *listFlag {
		ids, err := storage.List(ctx)
		if err != nil {
			log.Fatal(err)
		}
		for _, id := range ids {
			fmt.Println(id)
		}
		return
	}

	// 会话 ID：--resume > --session > 自动生成
	sessionID := *resumeFlag
	if sessionID == "" {
		sessionID = *sessionFlag
	}
	if sessionID == "" {
		sessionID = newSessionID()
	}
	sess, found, err := storage.Load(ctx, sessionID)
	if err != nil {
		log.Fatal(err)
	}
	if *resumeFlag != "" && !found {
		log.Fatalf("session %q not found in %s", sessionID, storage.root)
	}

	// 配置优先级：命令行 > 环境变量 > config.json > 内置默认值
	providerName := env("LLM_PROVIDER", cfg.DefaultProvider)
	if providerName == "" {
		providerName = cfg.defaultProviderName()
	}

	// -model 支持已配置供应商的 provider/model 形式，也支持只写模型名。
	// 只有当斜杠前缀确实是已配置供应商时才拆分，避免误伤本身含 / 的模型名。
	modelOverride := strings.TrimSpace(*modelFlag)
	if p, m, ok := strings.Cut(modelOverride, "/"); ok && p != "" && m != "" {
		if _, exists := cfg.Providers[p]; exists {
			providerName, modelOverride = p, m
		}
	}

	settings, exists := cfg.Providers[providerName]
	if !exists {
		if len(cfg.Providers) > 0 {
			log.Fatalf("unknown provider %q (configured: %s)", providerName, strings.Join(cfg.providerNames(), ", "))
		}
		settings = providerConfig{}
	}
	apiType := settings.effectiveAPIType(providerName)

	keyEnv, baseEnv, modelEnv := "OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_MODEL"
	if apiType == apiTypeClaude {
		keyEnv, baseEnv, modelEnv = "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL"
	}
	settings.APIKey = env(keyEnv, settings.APIKey)
	settings.BaseURL = env(baseEnv, settings.BaseURL)

	defaultName := ""
	defaultConfig, hasDefault := settings.defaultModel()
	if hasDefault {
		defaultName = defaultConfig.Name
	}
	modelName := env(modelEnv, defaultName)
	if modelName == "" {
		modelName = defaultModelName(apiType)
	}
	if modelOverride != "" {
		modelName = modelOverride
	}
	currentModelConfig, configuredModel := settings.modelByName(modelName)
	reasoningLevels := []string{"off", "low", "medium", "high"}
	contextWindow := 0
	if configuredModel {
		reasoningLevels = append([]string(nil), currentModelConfig.Reasoning...)
		contextWindow = currentModelConfig.ContextWindow
	}
	current := modelChoice{
		Provider:        providerName,
		Model:           modelName,
		APIType:         apiType,
		ContextWindow:   contextWindow,
		ReasoningLevels: reasoningLevels,
	}
	reasoningLevel := current.defaultReasoning()
	if *reasoningFlag != "" {
		if !current.allowsReasoning(*reasoningFlag) {
			log.Fatalf("reasoning %q is not allowed for %s (allowed: %s)", *reasoningFlag, current.label(), strings.Join(current.ReasoningLevels, ", "))
		}
		reasoningLevel = *reasoningFlag
	}
	if _, err := modelOptions(apiType, reasoningLevel); err != nil {
		log.Fatal(err)
	}

	targets, choices := cfg.modelTargets()
	targets[current.key()] = modelTarget{choice: current, settings: settings}
	choices = upsertModelChoice(choices, current)

	chatModel, err := newModel(ctx, apiType, settings, modelName)
	if err != nil {
		log.Fatal(err)
	}
	switcher := newSwitchableChatModel(chatModel, targets)

	// 摘要模型：独立实例、不绑定工具，避免摘要请求里模型继续调用工具。
	summaryBase, err := newModel(ctx, apiType, settings, modelName)
	if err != nil {
		log.Fatal(err)
	}
	summarizer := newSummaryModel(summaryBase, targets)

	bashTimeout := time.Duration(cfg.BashTimeoutSeconds) * time.Second
	tools := newToolset(cwd, bashTimeout)

	// Skill：项目级（CWD/.agents/skills）优先，用户级（~/.agents/skills）兜底
	skillBackend, err := newSkillBackend(ctx, cwd)
	if err != nil {
		log.Fatal(err)
	}
	skillHandler, err := skill.NewMiddleware(ctx, &skill.Config{Backend: skillBackend})
	if err != nil {
		log.Fatal(err)
	}

	handlers := []adk.ChatModelAgentMiddleware{skillHandler}

	// 工具输出缩减：超大输出落盘到文件系统，旧工具结果按阈值卸载。
	if cfg.Reduction.enabled() {
		dir := offloadDir(storage.Root(), sessionID, cfg.Reduction.OffloadDir)
		reductionHandler, err := newReductionMiddleware(ctx, cfg.Reduction, dir, contextWindow)
		if err != nil {
			log.Fatal(err)
		}
		handlers = append(handlers, reductionHandler)
	}

	agent, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:          appName,
		Instruction:   "你是 flyCode，一个简洁的编码助手。使用工具完成任务，直接给出结果。工具结果以 ERROR: 开头表示执行失败，请阅读错误信息、修正参数后重试。",
		Model:         switcher,
		MaxIterations: cfg.MaxIterations,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{Tools: tools},
		},
		Handlers: handlers,
	})
	if err != nil {
		log.Fatal(err)
	}

	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: agent, EnableStreaming: true})

	var compactor Compactor
	if cfg.Summarization.enabled() {
		compactor = newSummarizationCompactor(cfg.Summarization, summarizer.get)
	}

	// 终端交互全部交给 tui.go；命令行参数作为首轮输入预填。
	initial := strings.Join(flag.Args(), " ")
	tuiCfg := TUIConfig{
		Runner:             runner,
		Storage:            storage,
		SkillBackend:       skillBackend,
		SessionID:          sessionID,
		SessionPath:        storage.SessionPath,
		Provider:           providerName,
		APIType:            apiType,
		Model:              modelName,
		ContextWindow:      contextWindow,
		Models:             choices,
		SwitchModel:        switcher.Switch,
		SwitchSummaryModel: summarizer.Switch,
		Reasoning:          reasoningLevel,
		ReasoningLevels:    current.ReasoningLevels,
		MaxIterations:      cfg.MaxIterations,
		Summarization:      cfg.Summarization,
		Compactor:          compactor,
		CWD:                cwd,
	}
	if err := RunTUI(tuiCfg, sess, initial); err != nil {
		log.Fatal(err)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func defaultModelName(apiType string) string {
	if apiType == apiTypeClaude {
		return "claude-sonnet-4-5"
	}
	return "gpt-4o-mini"
}

func upsertModelChoice(choices []modelChoice, current modelChoice) []modelChoice {
	for i := range choices {
		if choices[i].key() == current.key() {
			return choices
		}
	}
	return append(choices, current)
}

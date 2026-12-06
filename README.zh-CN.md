# flyCode

一个住在终端里的小型编码 Agent。

flyCode 基于 [Eino ADK](https://github.com/cloudwego/eino) 构建，给模型四个工具（`read` / `write` / `edit` / `bash`）、一个支持流式输出的 Bubble Tea TUI、可恢复的会话，以及两级上下文压缩。全部实现约 3k 行 Go、九个文件——小到可以一口气读完，完整到可以日常使用。

[English](README.md) · [架构说明](docs/architecture.md) · [贡献指南](CONTRIBUTING.md)

## 特性

- **四个工具，没有魔法**：`read` / `write` / `edit` / `bash`。工具执行失败时以 `ERROR: ...` 文本作为结果回传模型，模型可自行修正参数重试，而不是整轮中止。
- **流式 TUI**：思考与正文分别流式进入不同区块；整轮结束后正文用 Glamour 重新渲染为 Markdown（代码高亮、表格自适应宽度）。使用真实终端光标，中文输入法候选框不会漂移。
- **任意 OpenAI / Anthropic 兼容后端**：一个配置文件里声明任意数量供应商，会话中 `/model` 直接切换。
- **思考等级**：每个模型声明自己允许的等级集合（`off` / `low` / `medium` / `high`），`/reasoning` 切换；分别映射到 `reasoning_effort` 与 Claude 的 `thinking` 预算。
- **Skill**：在 `.agents/skills/<name>/`（项目级）或 `~/.agents/skills/<name>/`（用户级）放入 `SKILL.md`，即可出现在 `/` 候选中，选中后注入本轮请求。
- **会话**：`~/.flycode/` 下的 append-only JSONL，可用 `-resume` 恢复。
- **两级上下文压缩**：超大工具输出落盘（`reduction`）；历史过长时自动摘要或 `/compact` 手动压缩，完整聊天记录始终保留。

## 安装

需要 Go 1.26+ 与 POSIX shell（macOS / Linux）。

```bash
git clone https://github.com/zzfly256/flycode.git
cd flycode
make build           # 产出 ./flycode
./flycode --version  # flyCode 0.1.0
```

或安装到 `$GOBIN`：

```bash
go install github.com/zzfly256/flycode@latest
```

## 配置

flyCode 读取 `~/.flycode/config.json`。复制示例并填入密钥：

```bash
mkdir -p ~/.flycode
cp config.example.json ~/.flycode/config.json
chmod 600 ~/.flycode/config.json     # 文件内含明文密钥
$EDITOR ~/.flycode/config.json
```

每个供应商声明 `api_type`（`openai` 或 `claude`）、`api_key`、可选 `base_url`，以及模型列表。同一供应商内第一个模型为默认模型；每个模型必须声明 `context_window` 与 `reasoning` 等级列表——**列表第一项即该模型的默认等级**。

| 顶层字段 | 默认 | 说明 |
|---|---|---|
| `default_provider` | 第一个供应商 | 启动时使用的供应商 |
| `bash_timeout_seconds` | `30` | 单条 bash 命令超时，超时杀掉整个进程组 |
| `max_iterations` | `100` | 单轮模型/工具循环上限 |
| `reduction` | 启用 | 超大工具输出落盘 |
| `summarization` | 启用 | 上下文将满时摘要历史 |

优先级：**命令行参数 > 环境变量 > `config.json` > 内置默认值**。没有配置文件时退化为 `LLM_PROVIDER` + `OPENAI_API_KEY` / `OPENAI_BASE_URL` / `OPENAI_MODEL`（或 `ANTHROPIC_*`）。

## 使用

请在**希望 Agent 操作的目录内**启动——当前工作目录即工作区根，工具、Skill 扫描与会话存储都以它为基准。

```bash
flycode                              # 新建会话，自动生成 UUIDv7 ID
flycode "列出这个仓库的文件"           # 预填首轮输入
flycode -session refactor-auth       # 续接或创建指定 ID 的会话
flycode -resume refactor-auth        # 恢复会话，不存在则报错
flycode -list-sessions               # 列出当前工作区的会话
flycode -model anthropic/claude-sonnet-4-5 -reasoning high
```

### 斜杠命令

| 命令 | 作用 |
|---|---|
| `/help` | 命令、按键与版本 |
| `/model [provider/model]` | 运行时切换模型 |
| `/reasoning [level]` | 切换思考等级 |
| `/compact [聚焦指令]` | 立即压缩上下文 |
| `/sessions`、`/resume <id>`、`/session <id>` | 会话管理 |
| `/clear` | 清空视图（不删历史） |

输入 `/` 弹出内置命令与已发现 Skill 的合并列表，`↑`/`↓` 移动、`Enter` 选择。`Esc` 取消当前生成，`Ctrl+T` 展开工具块，`Ctrl+C` 退出。

## 上下文压缩

两层机制相互独立，均在 `config.json` 中配置：

1. **reduction**：单次工具结果超过 `max_output_chars` 时写入 `~/.flycode/<workspace>/offload/<session>/`，上下文中替换为模型可 `read` 的指针；上下文超过窗口 `clear_threshold_ratio` 后清理较早的工具结果。
2. **summarization**：用量达到 `threshold_ratio` 时，由独立的摘要模型实例（不绑定工具）压缩较早前缀，保留 `keep_recent_tokens` 的近期原文，且从不切断 `tool_call` / `tool_result` 配对。

会话文件是唯一事实来源：消息行永久保留，压缩作为独立记录追加。加载时分别派生出「完整聊天记录」与「模型上下文」（最近一次压缩前缀 + 其后消息）。

消息流、存储格式与设计取舍详见 [docs/architecture.md](docs/architecture.md)。

## 开发

```bash
make test     # 单元测试，跳过真实 API 测试
make vet
make smoke    # 无网络的 PTY 冒烟测试（需 python3 + pyte）
make test-all # 含真实 API 测试，读取 ~/.flycode/config.json
```

## 已知限制

- **没有沙箱**：`bash` 与文件工具直接以你的权限操作本地文件系统。不要把 flyCode 指向不可信输入或不可信仓库。
- 单进程、单用户；会话是本地文件，不是服务。
- 仅支持 Linux / macOS（依赖 PTY 与 `/bin/sh`）。

## 许可证

[MIT](LICENSE) © 2026 Rytia

# 架构说明

本文记录 flyCode 0.1.0 的内部结构、关键数据流与设计取舍。目标是：读完能独立修改代码，不需要先通读 Eino 源码。

## 1. 分层与文件职责

| 文件 | 职责 |
|---|---|
| `main.go` | 参数解析、配置加载、模型/工具/中间件装配、启动 TUI |
| `version.go` | 程序名、数据目录名、版本号（可用 `-ldflags -X main.Version=` 覆盖） |
| `config.go` | `~/.flycode/config.json` 解析与严格校验、多供应商/多模型展开 |
| `model.go` | 构造 OpenAI / Claude 模型、思考等级翻译、运行时模型路由器 `switchableChatModel` |
| `tools.go` | `read` / `write` / `edit` / `bash` 四个工具 |
| `skill.go` | Skill 后端：项目级 + 用户级双目录聚合 |
| `session.go` | `SessionStorage` 接口与 `FileSessionStorage`（append-only JSONL） |
| `compact.go` | CJK 感知 token 估算、近期原文选择、summarization 压缩器 |
| `offload.go` | reduction 的本地文件 Backend 与中间件装配 |
| `tui.go` | Bubble Tea v2 模型：消息块渲染、流式消费、斜杠命令、三个选择器 |

依赖方向是单向的：`tui.go` 只通过 `TUIConfig` 接收 `Runner`、`SessionStorage`、`Compactor` 等接口，不感知模型与工具实现；`main.go` 不含任何终端渲染代码。这样 TUI 可以整体替换（例如换成 HTTP API + Web 前端）而不动 Agent 逻辑。

## 2. 一轮对话的数据流

```
用户输入
  └─ TUI startTurn
      ├─ 追加 user 消息到 History 与 Context
      ├─ 若 usage > threshold：先压缩（Summarization）
      └─ tea.Cmd 中执行 runner.Run(ctx, session.Context, ...)
            ├─ 事件 IsStreaming → 逐 chunk Recv()
            │     ├─ ReasoningContent → ✱ Thinking 块增量追加
            │     └─ Content          → assistant 块增量追加
            │     同时用 schema.ConcatMessages 汇总完整消息
            └─ 非流式事件 → 直接取 Message
      结束后
      ├─ 完整消息（assistant tool_calls / tool result / 最终回复）写入 History 与 Context
      ├─ 整轮一次性 append 到会话文件
      └─ 正文用 Glamour 重渲染为 Markdown
```

关键点：**不使用会阻塞到整条 stream 结束的 `GetMessage()`**。流式事件按 chunk 读取，实时送入 TUI，同时汇总完整消息落盘；工具调用只在流结束后落块，避免参数分片产生多个残缺工具块。

取消通过 `context.WithCancel` 传递到 `Runner.Run`，已产生的部分消息仍保留并落盘；错误不静默丢弃，界面显示错误块。

## 3. 工具层

- `read` / `write` / `edit` 的路径相对 CWD，均拒绝越出工作区根目录。
- `bash` 在 CWD 下通过 `/bin/sh -c` 执行，使用独立进程组；超时后向整个进程组发送 `SIGKILL`，避免子进程残留。
- **业务失败不是 Go error**：文件不存在、`old_string` 未命中、bash 非零退出、超时，都返回以 `ERROR:` 开头的字符串作为工具结果（Go error 为 nil）。这样错误进入模型上下文，模型可以修正参数后自主重试；只有 ctx 取消仍返回 `context.Canceled`，以区分「工具失败」与「用户中止」。
- 工具用官方 `utils.InferTool` 从函数签名生成 JSON Schema。

## 4. 会话存储（单文件 + 派生）

会话文件：`~/.flycode/<workspace>/<sessionID>.jsonl`，`workspace` 由 CWD 的 SHA-256 前 4 字节 + 目录基名生成，不同工作目录互不干扰。

会话 ID 由程序自动生成时使用 RFC 9562 **UUIDv7**（规范 36 字符形式，无前缀）；高 48 位为毫秒时间戳，因此按字典序排列即为创建顺序。`-session` / `-resume` 仍接受任意用户自定的 ID 字符串。

| 行类型 | 内容 |
|---|---|
| 消息行 | 一条完整 `Message`（role / content / tool_calls / tool_call_id / reasoning_content），永不删改 |
| 压缩行 | `{"type":"compaction", ...}`，记录 `boundary`、压缩后的上下文前缀 `context`、压缩前后 token、原因与聚焦指令 |

`Load` 返回两份视图：

- `Session.History`：完整聊天记录，用于界面与审计，永不压缩；
- `Session.Context`：模型上下文 = 最近一次压缩行的 `context` + 该压缩点之后追加的消息；无压缩时等于全量历史。

`boundary` 在写入时按文件内实际消息条数修正，避免内存态与磁盘态漂移。旧格式（只有消息行）可直接读取。

`SessionStorage` 是接口（`Load` / `Append` / `AppendCompaction` / `List`），换成 Redis / DB 只需另写实现并替换 `NewFileSessionStorage`。注意它与 Eino 的 `CheckPointStore` 是两套机制：前者管对话上下文，后者管中断执行状态。

## 5. 上下文压缩

### 5.1 reduction（工具输出层）

- 单次工具结果超过 `max_output_chars` → 全文写入 `offload_dir`（默认为 `~/.flycode/<workspace>/offload/<sessionID>/`），上下文里只留摘要 + 文件路径，提示模型用 `read` 取回。
- 上下文超过窗口 `clear_threshold_ratio` 后，按 `keep_recent_rounds` 保留最近若干轮，清理更早的工具结果，直到释放至少 `clear_at_least_tokens`。
- `exclude_tools` 中的工具（默认 `skill`）永不清理。
- Backend 拒绝越出 root 的路径，`ReadFileToolName` 固定为项目自己的 `read`。

### 5.2 summarization（历史层）

- 用量超过 `threshold_ratio` 时触发，由**独立的摘要模型实例**执行——不绑定任何工具，否则摘要请求会携带工具定义，模型可能继续调工具而不是总结。
- 保留 system、摘要与 `keep_recent_tokens` 的近期原文；**从不切断 `tool_call` / `tool_result` 配对**，避免下次请求被 API 判为非法消息序列。
- 失败按 `max_retries` 重试；`/compact [聚焦指令]` 可手动触发并传入聚焦要求。

### 5.3 token 估算

Eino 默认按「4 字符 = 1 token」估算，对中文明显偏低（中文常见 1~2 token/字）。`compact.go` 使用 CJK 感知估算：CJK 字符按 1.5 token/字，其余按 4 字符/token。这是估算而非分词，用于阈值判断，不用于计费。

## 6. 模型层

- 官方 `eino-ext` 组件：`components/model/openai` 与 `components/model/claude`（后者即 Anthropic Messages API，也支持 Bedrock / Vertex 网关）。注意官方路径名是 `claude`，不是 `anthropic`。
- `-reasoning` 到请求参数的翻译：

| 等级 | OpenAI | Claude |
|---|---|---|
| `off` | 不发送 `reasoning_effort` | 不发送 `thinking` |
| `low` / `medium` / `high` | `reasoning_effort` 同值 | `thinking.budget_tokens` = 1024 / 4096 / 8192，并自动把 `max_tokens` 提高到预算 + 2048 |

- `switchableChatModel` 通过原子替换内部模型实现运行时切换；切换时重新绑定 tools，并把目标模型 `reasoning` 列表第一项设为默认等级。切换失败保持原模型不变。

## 7. Skill

- 扫描 `CWD/.agents/skills` 与 `~/.agents/skills` 下含 `SKILL.md` 的一级子目录；项目级优先，同名以项目级为准；用户目录不存在则跳过，不代为创建。
- 只挂**一个**官方 `skill.NewMiddleware`。原因：官方 middleware 默认都注入名为 `skill` 的工具，框架对同名工具不做去重——两份同名定义都会发给模型，而 `ToolsNode` 的索引由后注册者覆盖，行为不可靠。正确做法是聚合 Backend，由聚合层确定性决定优先级。
- 每个目录优先使用官方 `skill.NewBackendFromFilesystem`；解析失败时降级到逐文件容错版，单个非法 `SKILL.md` 只跳过该文件并告警。
- 在 `/` 选择器里选中 Skill 时，本轮请求前注入一条与官方 inline tool result 同形的 system 消息（`Launching skill` + `Base directory` + 正文），模型立即遵循；模型自己调用 `skill` 工具的路径不受影响。

## 8. TUI

- 技术栈：Bubble Tea v2 + Bubbles v2 + Lip Gloss v2 + Glamour v2。v2 的 `View()` 返回 `tea.View`（非 `string`），按键为 `tea.KeyPressMsg`。
- 输入区关闭 textarea 虚拟光标、启用真实终端光标，中文 IME 候选框跟随输入位置；输入块为深色背景、无外边框、上下 1 行左右 4 列内边距，并预留终端最后一列避免边界自动换行。
- 渲染策略：流式期间 reasoning 与正文分别增量渲染；结束后正文用 Glamour 重渲染，thinking 保留原文。一次工具调用与其结果合并为一个块，运行中显示 spinner，完成后显示参数与结果摘要，`Ctrl+T` 展开全文。
- 日志写入 `~/.flycode/tui.log`，不破坏屏幕控制；管道输入输出不适用，`-list-sessions` 仍为纯 stdout。

## 9. 测试策略

| 层级 | 内容 |
|---|---|
| Go 单元测试 | 配置校验、工具失败语义、token 估算、尾部选择边界、压缩器行为、会话派生、模型路由、TUI 布局与选择器 |
| PTY 冒烟（`test/tui_smoke.py`） | 临时 HOME + fixture（`base_url` 指向不可达地址），`pyte` 模拟终端，等屏幕出现目标文本再断言，避免固定 sleep 抖动 |
| 真实请求（`--live`） | 只把真实配置复制到临时 HOME；验证思考块可见性与工具失败重试 |

`make test` 会跳过 `TestLive*`；`make test-all` 才会发真实请求。

## 10. 已知约束

- **无沙箱**：工具直接操作本地文件系统，这是刻意的取舍（0.1.0 定位是可读的本地工具），接入不可信输入前必须替换为远程沙箱 backend。
- reduction 的清理阈值在启动时按当前模型 `context_window` 计算，运行中 `/model` 切换后不重算；自动压缩阈值是动态的，仍按新模型窗口生效。
- 单进程单用户；无并发会话锁。
- 仅 Linux / macOS。

# flyCode

A small, readable coding agent that lives in your terminal.

flyCode is a minimal coding agent built on [Eino ADK](https://github.com/cloudwego/eino). It gives a model four tools (`read`, `write`, `edit`, `bash`), a Bubble Tea TUI with streaming output, resumable sessions, and two-stage context compression. The whole agent is roughly 3k lines of Go across nine files — small enough to read end to end, complete enough to use daily.

[中文文档](README.zh-CN.md) · [Architecture](docs/architecture.md) · [Contributing](CONTRIBUTING.md)

## Features

- **Four tools, no magic** — `read` / `write` / `edit` / `bash`. Tool failures are returned to the model as `ERROR: ...` text so it can self-correct and retry instead of aborting the turn.
- **Streaming TUI** — reasoning and answer stream into separate blocks; Markdown is re-rendered with syntax highlighting when a turn completes. Real terminal cursor, so IME candidate windows do not drift.
- **Any OpenAI- or Anthropic-compatible backend** — declare any number of providers in one config file and switch models mid-session with `/model`.
- **Reasoning levels** — each model declares its own allowed set (`off` / `low` / `medium` / `high`); switch with `/reasoning`, mapping to `reasoning_effort` or Claude `thinking` budgets.
- **Skills** — drop a `SKILL.md` under `.agents/skills/<name>/` (project) or `~/.agents/skills/<name>/` (user); it appears in the `/` picker and is injected on selection.
- **Sessions** — append-only JSONL transcripts under `~/.flycode/`, resumable with `-resume`.
- **Two-stage context compression** — oversized tool output is offloaded to disk (`reduction`); long histories are summarized automatically or on demand via `/compact`, while the full transcript stays intact.

## Install

Requires Go 1.26+ and a POSIX shell (macOS or Linux).

```bash
git clone https://github.com/zzfly256/flycode.git
cd flycode
make build          # produces ./flycode
./flycode --version # flyCode 0.1.0
```

Or install into `$GOBIN`:

```bash
go install github.com/zzfly256/flycode@latest
```

## Configure

flyCode reads `~/.flycode/config.json`. Copy the example and fill in your key:

```bash
mkdir -p ~/.flycode
cp config.example.json ~/.flycode/config.json
chmod 600 ~/.flycode/config.json     # the file contains a plaintext key
$EDITOR ~/.flycode/config.json
```

Each provider declares `api_type` (`openai` or `claude`), `api_key`, optional `base_url`, and a list of models. Within a provider, the first model is the default; each model must declare `context_window` and its `reasoning` levels — **the first level in the list is that model's default**.

| Top-level key | Default | Meaning |
|---|---|---|
| `default_provider` | first provider | Provider used at startup |
| `bash_timeout_seconds` | `30` | Per-command bash timeout; the whole process group is killed |
| `max_iterations` | `100` | Model/tool loop cap per turn |
| `reduction` | enabled | Offload oversized tool output to disk |
| `summarization` | enabled | Summarize history when the context window fills |

Configuration precedence: **flags > environment variables > `config.json` > built-in defaults**. Without a config file, flyCode falls back to `LLM_PROVIDER` plus `OPENAI_API_KEY` / `OPENAI_BASE_URL` / `OPENAI_MODEL` or the `ANTHROPIC_*` equivalents.

## Use

Run it **inside the directory you want the agent to work on** — the current working directory is the workspace root for tools, skills, and session storage.

```bash
flycode                                # new session, auto-generated UUIDv7 id
flycode "list the files in this repo"  # prefills the prompt
flycode -session refactor-auth         # continue or create a named session
flycode -resume refactor-auth          # resume, error if missing
flycode -list-sessions                 # list sessions for this workspace
flycode -model anthropic/claude-sonnet-4-5 -reasoning high
```

### Slash commands

| Command | Purpose |
|---|---|
| `/help` | Commands, keys, version |
| `/model [provider/model]` | Switch model at runtime |
| `/reasoning [level]` | Switch thinking level |
| `/compact [focus]` | Summarize context now |
| `/sessions`, `/resume <id>`, `/session <id>` | Session management |
| `/clear` | Clear the view (history is kept) |

Typing `/` opens a picker combining built-in commands and discovered skills; `↑`/`↓` to move, `Enter` to select. `Esc` cancels a running turn, `Ctrl+T` expands a tool block, `Ctrl+C` exits.

## Context compression

Two independent layers, both configurable in `config.json`:

1. **Reduction** — a single tool result larger than `max_output_chars` is written to `~/.flycode/<workspace>/offload/<session>/` and replaced in context by a pointer the model can `read`. Older tool results are cleared once the context passes `clear_threshold_ratio` of the window.
2. **Summarization** — when usage crosses `threshold_ratio`, the older prefix is summarized by a dedicated model instance (no tools bound), keeping `keep_recent_tokens` of verbatim tail and never splitting a `tool_call` / `tool_result` pair.

Sessions are the single source of truth: every message line is kept forever, and a compaction is appended as its own record. Loading derives the model context (latest compaction prefix + everything after it) separately from the full chat history.

See [docs/architecture.md](docs/architecture.md) for the message flow, storage format, and design trade-offs.

## Development

```bash
make test     # unit tests, skips tests that call real APIs
make vet
make smoke    # hermetic PTY test (needs python3 + pyte)
make test-all # also runs live API tests against ~/.flycode/config.json
```

## Limitations

- **No sandbox.** `bash` and the file tools operate directly on your filesystem with your privileges. Do not point flyCode at untrusted input or untrusted repositories.
- Single-process, single-user; sessions are local files, not a service.
- Linux/macOS only (PTY + `/bin/sh`).

## License

[MIT](LICENSE) © 2026 Rytia

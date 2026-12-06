# Contributing

Thanks for taking a look. flyCode is intentionally small — the bar for new code is that it either fixes a defect or removes a limitation listed in the README.

## Getting started

```bash
git clone https://github.com/zzfly256/flycode.git
cd flycode
make build      # ./flycode
make test       # unit tests, no network
make smoke      # PTY smoke test (python3 + pyte)
```

For live API tests, create `~/.flycode/config.json` (see `config.example.json`) and run `make test-all`.

## Before opening a pull request

1. `gofmt -w .` and `make vet` are clean.
2. `make test` passes. If you touched streaming, tools, or the TUI, also run `make smoke`.
3. New behavior has a test. Prefer table-driven tests in the existing `*_test.go` files; keep them hermetic (no network, no real keys).
4. Commits are focused and messages describe the change and its motivation.

## Code conventions

- Comments and user-facing strings are in Chinese today; English comments are welcome in new code. Do not mix languages inside one file without reason.
- Keep the dependency direction: `tui.go` must not reach into model or tool internals; everything it needs goes through `TUIConfig`.
- Tool failures belong in the model context as `ERROR: ...` text (Go error `nil`). Only cancellation returns `context.Canceled`.
- Do not add a second `skill` middleware; aggregate the backend instead (see `docs/architecture.md` §7).

## Reporting issues

Include the flyCode version (`flycode --version`), OS, model/provider, and a minimal reproduction. Redact API keys and session contents from logs.

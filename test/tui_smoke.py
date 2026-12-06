#!/usr/bin/env python3
"""PTY smoke tests for the flyCode TUI.

Default mode is hermetic: builds the binary, creates a temporary HOME with a
fixture config, and never calls a model API.  `--live` copies the real
~/.flycode/config.json into a temporary HOME and runs live chat/tool-retry cases.

Requires: Python 3.10+, pyte (`python3 -m pip install pyte`).
"""

from __future__ import annotations

import argparse
import fcntl
import json
import os
import pty
import select
import shutil
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import time
from pathlib import Path

try:
    import pyte
except ImportError:
    sys.exit("pyte is required: python3 -m pip install pyte")

ROOT = Path(__file__).resolve().parents[1]

FIXTURE_CONFIG = {
    "default_provider": "alpha",
    "providers": {
        "alpha": {
            "api_type": "openai",
            "api_key": "test-key",
            "base_url": "http://127.0.0.1:9/v1",
            "models": [
                {"name": "alpha-fast", "context_window": 128000, "reasoning": ["low", "medium"]},
                {"name": "alpha-deep", "context_window": 1000000, "reasoning": ["high", "low"]},
            ],
        },
        "beta": {
            "api_type": "claude",
            "api_key": "test-key",
            "base_url": "http://127.0.0.1:9",
            "models": [
                {"name": "beta-fast", "context_window": 200000, "reasoning": ["medium", "low", "off"]},
            ],
        },
    },
}


class TUI:
    def __init__(self, binary: Path, home: Path, cwd: Path, cols: int = 120, rows: int = 36):
        self.cols, self.rows = cols, rows
        self.screen = pyte.Screen(cols, rows)
        self.stream = pyte.Stream(self.screen)
        self.master, slave = pty.openpty()
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
        env = os.environ.copy()
        env["HOME"] = str(home)
        env["TERM"] = "xterm-256color"
        self.proc = subprocess.Popen(
            [str(binary), "-session", "smoke"],
            stdin=slave,
            stdout=slave,
            stderr=slave,
            env=env,
            cwd=str(cwd),
        )
        os.close(slave)

    def pump(self, seconds: float) -> None:
        end = time.time() + seconds
        while time.time() < end:
            ready, _, _ = select.select([self.master], [], [], 0.05)
            if not ready:
                if self.proc.poll() is not None:
                    return
                continue
            try:
                data = os.read(self.master, 65536)
            except OSError:
                return
            if not data:
                return
            self.stream.feed(data.decode("utf-8", "replace"))

    def text(self) -> str:
        return "\n".join(self.screen.display)

    def send(self, data: bytes, pause: float = 0.15) -> None:
        os.write(self.master, data)
        self.pump(pause)

    def wait_until(self, predicate, timeout: float, label: str) -> None:
        end = time.time() + timeout
        while time.time() < end:
            if predicate(self.text()):
                return
            self.pump(0.1)
        raise AssertionError(f"timeout waiting for {label}\n--- screen ---\n{self.text()}")

    def wait_for(self, needle: str, timeout: float = 8.0) -> None:
        self.wait_until(lambda t: needle in t, timeout, repr(needle))

    def close(self) -> int:
        if self.proc.poll() is None:
            try:
                os.write(self.master, b"\x03")
            except OSError:
                pass
        # 必须持续读取 PTY，否则子进程可能因输出缓冲写满而无法处理 Ctrl+C。
        for _ in range(60):
            if self.proc.poll() is not None:
                break
            self.pump(0.05)
        if self.proc.poll() is None:
            self.proc.send_signal(signal.SIGTERM)
            for _ in range(40):
                if self.proc.poll() is not None:
                    break
                self.pump(0.05)
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()
        try:
            os.close(self.master)
        except OSError:
            pass
        return self.proc.returncode


def build_binary(out_dir: Path) -> Path:
    binary = out_dir / "flycode"
    subprocess.run(
        ["go", "build", "-buildvcs=false", "-o", str(binary), "."],
        cwd=ROOT,
        check=True,
    )
    return binary


SKILL_FIXTURE = """---
name: hello
description: 一个示例技能，用于冒烟测试的候选列表断言。
---

# Hello

用一句简短中文回应。
"""


def prepare_workspace(base: Path) -> Path:
    """Create a minimal workspace with one skill, so the picker test does not
    depend on whatever happens to be checked into the repository."""
    workspace = base / "ws"
    skill_dir = workspace / ".agents" / "skills" / "hello"
    skill_dir.mkdir(parents=True)
    (skill_dir / "SKILL.md").write_text(SKILL_FIXTURE, encoding="utf-8")
    return workspace


def prepare_home(base: Path, live: bool) -> Path:
    home = base / "home"
    flycode_dir = home / ".flycode"
    flycode_dir.mkdir(parents=True)
    if live:
        source = Path.home() / ".flycode" / "config.json"
        if not source.exists():
            raise SystemExit(f"live mode requires {source}")
        shutil.copy2(source, flycode_dir / "config.json")
        os.chmod(flycode_dir / "config.json", 0o600)
    else:
        (flycode_dir / "config.json").write_text(
            json.dumps(FIXTURE_CONFIG, ensure_ascii=False, indent=2) + "\n",
            encoding="utf-8",
        )
        os.chmod(flycode_dir / "config.json", 0o600)
    return home


def assert_contains(haystack: str, needle: str) -> None:
    if needle not in haystack:
        raise AssertionError(f"missing {needle!r}\n--- screen ---\n{haystack}")


def run_hermetic(binary: Path, home: Path, workspace: Path, timeout: float) -> None:
    app = TUI(binary, home, workspace)
    try:
        app.wait_for("smoke · alpha · alpha-fast", timeout)
        assert_contains(app.text(), "ctx 0/128K")
        print("PASS startup_default_model")
        print("PASS status_bar_shows_context_usage")

        app.send(b"/model\r")
        app.wait_for("模型 · 1/3", timeout)
        screen = app.text()
        assert_contains(screen, "alpha / alpha-fast  [openai] · 128K ctx · reasoning low (+1)")
        assert_contains(screen, "alpha / alpha-deep  [openai] · 1M ctx · reasoning high (+1)")
        assert_contains(screen, "beta / beta-fast  [claude] · 200K ctx · reasoning medium (+2)")
        print("PASS model_picker_lists_all_models")

        app.send(b"\x1b[B")
        app.send(b"\x1b[B")
        app.send(b"\r")
        app.wait_for("已切换到 beta / beta-fast", timeout)
        app.wait_for("smoke · beta · beta-fast", timeout)
        assert_contains(app.text(), "200K ctx · reasoning medium")
        print("PASS model_picker_switches_cross_provider")

        app.send(b"/model alpha/alpha-deep\r")
        app.wait_for("已切换到 alpha / alpha-deep", timeout)
        app.wait_for("smoke · alpha · alpha-deep", timeout)
        assert_contains(app.text(), "reasoning high")
        print("PASS model_direct_switch")

        app.send(b"/reasoning\r")
        app.wait_for("推理等级 · 1/2", timeout)
        assert_contains(app.text(), "high")
        assert_contains(app.text(), "low")
        app.send(b"\x1b[B")
        app.send(b"\r")
        app.wait_for("推理等级已设为 low", timeout)
        print("PASS reasoning_picker_switches")

        app.send(b"/reasoning off\r")
        app.wait_for("不可用", timeout)
        assert_contains(app.text(), "当前模型支持: high, low")
        print("PASS reasoning_rejects_unlisted_level")

        app.send(b"/model missing\r")
        app.wait_for("未找到模型 missing", timeout)
        assert_contains(app.text(), "smoke · alpha · alpha-deep")
        print("PASS model_unknown_keeps_state")

        app.send(b"/")
        app.wait_for("命令 / Skill ·", timeout)
        screen = app.text()
        assert_contains(screen, "/help")
        assert_contains(screen, "/model")
        assert_contains(screen, "/reasoning")
        assert_contains(screen, "/clear")
        assert_contains(screen, "/compact")
        # 内置命令占满首屏，Skill 需要向下滚动才能看到。
        app.send(b"\x1b[B" * 8)
        app.wait_for("hello", timeout)
        app.send(b"\x1b")
        app.wait_until(lambda t: "命令 / Skill ·" not in t, timeout, "slash picker close")
        print("PASS slash_picker_lists_commands_and_skills")

        app.send(b"\x7f")  # 清掉残留的 "/"
        app.send(b"/help")
        app.send(b"\r")
        app.wait_for("命令：/help", timeout)
        print("PASS builtin_exact_enter_executes")

        app.send(b"/compact\r")
        app.wait_for("当前上下文为空", timeout)
        print("PASS compact_guards_empty_context")
    finally:
        code = app.close()
    if code != 0:
        raise AssertionError(f"process exit code = {code}, want 0")
    print("PASS exit_clean")


def run_live(binary: Path, home: Path, timeout: float) -> None:
    app = TUI(binary, home, ROOT)
    try:
        app.wait_for("给 Agent 发消息", timeout)
        app.send("请仔细思考：17*23+9 等于多少？只回复数字。".encode(), pause=0.2)
        app.send(b"\r")
        app.wait_until(
            lambda t: any(line.strip() == "400" for line in t.splitlines()),
            timeout=max(timeout, 60),
            label="live model reply 400",
        )
        print("PASS live_chat")
        if "✱ Thinking" in app.text():
            print("PASS live_thinking_visible")
        else:
            print("SKIP live_thinking_visible (model returned no reasoning)")

        app.wait_until(
            lambda t: "生成中" not in t and "Esc 取消" not in t,
            timeout=max(timeout, 30),
            label="turn finish before next prompt",
        )
        app.send(
            "请用 bash 工具执行命令 `exit 7`。如果工具返回错误，请再执行 `echo recovered` 并只回复 recovered。".encode(),
            pause=0.2,
        )
        app.send(b"\r")
        app.wait_until(
            lambda t: (
                "✗ bash" in t
                and "✓ bash" in t
                and "ERROR: bash command failed" in t
                and any(line.strip() == "recovered" for line in t.splitlines())
            ),
            timeout=max(timeout, 90),
            label="live tool error retry",
        )
        print("PASS live_tool_error_retry")

        app.wait_until(
            lambda t: "生成中" not in t and "Esc 取消" not in t,
            timeout=max(timeout, 30),
            label="turn finish before compaction",
        )
        app.send("请只回复 done".encode(), pause=0.2)
        app.send(b"\r")
        app.wait_until(
            lambda t: any(line.strip() == "done" for line in t.splitlines()),
            timeout=max(timeout, 60),
            label="second live reply",
        )

        app.send("/compact 只保留工具重试的结论".encode(), pause=0.2)
        app.send(b"\r")
        app.wait_until(
            lambda t: "手动压缩完成" in t or "上下文压缩失败" in t,
            timeout=max(timeout, 120),
            label="manual compaction",
        )
        if "上下文压缩失败" in app.text():
            raise AssertionError("manual compaction failed\n--- screen ---\n" + app.text())
        print("PASS live_manual_compact")
    finally:
        code = app.close()
    if code != 0:
        raise AssertionError(f"process exit code = {code}, want 0")
    print("PASS live_exit_clean")

    # 单文件 append-only：压缩记录与原始消息必须同时存在。
    session_files = sorted((home / ".flycode").rglob("smoke.jsonl"))
    if not session_files:
        raise AssertionError("session file not found under " + str(home / ".flycode"))
    lines = session_files[0].read_text(encoding="utf-8").splitlines()
    if not any('"type":"compaction"' in line for line in lines):
        raise AssertionError("compaction entry missing in " + str(session_files[0]))
    if not any('"role":"user"' in line for line in lines):
        raise AssertionError("raw history messages missing in " + str(session_files[0]))
    print("PASS live_compaction_persisted_append_only")

    # resume 必须从最近一次压缩点派生上下文。
    resumed = TUI(binary, home, ROOT)
    try:
        resumed.wait_for("已加载会话", timeout)
        assert_contains(resumed.text(), "1 次压缩")
        print("PASS live_resume_derives_context")
    finally:
        resumed.close()


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, help="existing flycode binary; build one if omitted")
    parser.add_argument("--live", action="store_true", help="run one real model request instead of the hermetic suite")
    parser.add_argument("--timeout", type=float, default=10.0, help="TUI operation timeout in seconds")
    args = parser.parse_args()

    with tempfile.TemporaryDirectory(prefix="flycode-tui-smoke-") as tmp:
        tmp_path = Path(tmp)
        binary = args.binary.resolve() if args.binary else build_binary(tmp_path)
        if not binary.exists():
            raise SystemExit(f"binary not found: {binary}")
        home = prepare_home(tmp_path, args.live)
        try:
            if args.live:
                run_live(binary, home, args.timeout)
            else:
                workspace = prepare_workspace(tmp_path)
                run_hermetic(binary, home, workspace, args.timeout)
        except AssertionError as exc:
            print(f"FAIL {exc}", file=sys.stderr)
            sys.exit(1)


if __name__ == "__main__":
    main()

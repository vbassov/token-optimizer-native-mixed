"""Seeding helpers for the dashboard scenarios (not a scenario: the name starts with "_").

Everything is timed relative to the scenario's `now`.
"""
import json
import os
import uuid
from datetime import datetime, timezone

OPUS, SONNET, HAIKU = "claude-opus-4-5-20251101", "claude-sonnet-4-5-20250929", "claude-haiku-4-5-20251001"
PROJECT = "C--Users-demo-proj-alpha"
DAY = 86400


def sid(name):
    return str(uuid.uuid5(uuid.NAMESPACE_URL, "dashboard-eq/" + name))


def put(home, rel, text, mtime):
    path = home / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(text.encode("utf-8"))
    os.utime(path, (mtime, mtime))
    return path


def iso(epoch):
    return datetime.fromtimestamp(epoch, timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.000Z")


def usage(inp, out, read=0, w1h=0, w5m=0):
    return {"input_tokens": inp, "output_tokens": out, "cache_read_input_tokens": read,
            "cache_creation_input_tokens": w1h + w5m,
            "cache_creation": {"ephemeral_1h_input_tokens": w1h, "ephemeral_5m_input_tokens": w5m}}


def transcript(session, start, turns, model=OPUS, sidechain=False):
    """`turns` user/assistant pairs one minute apart, each with a tool call and its result."""
    def record(kind, at, message, **extra):
        return dict({"type": kind, "sessionId": session, "timestamp": iso(at), "version": "2.1.0",
                     "cwd": "C:\\Users\\demo\\proj", "isSidechain": sidechain, "message": message}, **extra)

    lines = []
    for i in range(turns):
        at = start + i * 120
        tool = f"toolu_{session[:8]}_{int(sidechain)}_{i}"
        lines.append(record("user", at, {"role": "user", "content": f"Step {i}: refactor the parser, caf\u00e9"}))
        lines.append(record("assistant", at + 30, {
            "id": f"msg_{tool}", "role": "assistant", "model": model,
            "usage": usage(900 + 11 * i, 120 + 7 * i, 4000 * i, w1h=300 if i % 3 == 0 else 0, w5m=200),
            "content": [{"type": "text", "text": "Done."},
                        {"type": "tool_use", "id": tool, "name": ("Read", "Bash", "Edit")[i % 3],
                         "input": {"file_path": f"C:/Users/demo/proj/{i % 4}.go", "command": "go test ./..."}}]},
            requestId=f"req_{tool}"))
        lines.append(record("user", at + 60, {"role": "user", "content": [
            {"type": "tool_result", "tool_use_id": tool, "content": "package main\n" * (1 + i % 5)}]}))
    return "".join(json.dumps(line) + "\n" for line in lines)


def setup(home, now):
    """A small but complete ~/.claude: instructions, skill, agent, command, rule, memory, hooks."""
    old = now - 10 * DAY
    put(home, ".claude/CLAUDE.md", "# Rules\n\nNEVER commit secrets.\n" + "Keep answers short.\n" * 40, old)
    put(home, ".claude/settings.json", json.dumps({
        "env": {"MAX_THINKING_TOKENS": "10000"},
        "hooks": {"PostToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "echo ok"}]}]},
        "permissions": {"deny": ["Read(./node_modules/**)"]},
    }, indent=2), old)
    put(home, ".claude/skills/review/SKILL.md",
        "---\nname: review\ndescription: Review a diff for bugs.\n---\n\nRead the diff.\n", old)
    put(home, ".claude/agents/explorer.md", "---\nname: explorer\ndescription: Search the code.\n---\nSearch.\n", old)
    put(home, ".claude/commands/ship.md", "Run the tests, then commit.\n", old)
    put(home, ".claude/rules/go.md", "Use the standard library first.\n", old)
    put(home, f".claude/projects/{PROJECT}/memory/MEMORY.md", "- [Style](style.md) — short answers\n", old)
    put(home, f".claude/projects/{PROJECT}/memory/style.md", "Set 2026-01-05. Answer briefly.\n", old)


def sessions(home, now):
    """Three sessions on three days, one with a subagent."""
    for name, age, turns, model in (("one", 1, 8, OPUS), ("two", 3, 5, SONNET), ("three", 9, 14, OPUS)):
        start = now - age * DAY - 3600
        put(home, f".claude/projects/{PROJECT}/{sid(name)}.jsonl",
            transcript(sid(name), start, turns, model), start + turns * 120)
    start = now - DAY - 3000
    put(home, f".claude/projects/{PROJECT}/{sid('one')}/subagents/agent-a1.jsonl",
        transcript(sid("one"), start, 3, HAIKU, sidechain=True), start + 360)


def events():
    """Savings and compression rows, written by Python's own loggers."""
    return [
        {"kind": "savings", "ago": DAY, "args": {
            "event_type": "tool_archive", "tokens_saved": 5400, "session_id": sid("one"), "model": OPUS}},
        {"kind": "savings", "ago": 3 * DAY, "args": {
            "event_type": "checkpoint_restore", "tokens_saved": 12000, "session_id": sid("two"), "model": SONNET}},
        {"kind": "compression", "ago": DAY, "args": {
            "feature": "bash_compress", "original_text": "line of build output\n" * 400,
            "compressed_text": "400 lines, no errors\n", "session_id": sid("one"), "command_pattern": "go build"}},
    ]

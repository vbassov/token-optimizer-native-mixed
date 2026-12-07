"""plan: the rule-based recommendations with most rules firing.

A 230-line MEMORY.md for the cwd project, a 260-line global CLAUDE.md with domain
headings, a project CLAUDE.md and two nested package CLAUDE.md files (monorepo stack),
24 commands, 7 rule files, an opus-heavy model mix with a pinned opus defaultModel,
effortLevel xhigh, CLAUDE_CODE_EFFORT_LEVEL=max, a max-effort agent (global and via an
enabled plugin), a broken skill symlink when the OS allows one, a verbose skill
description, and transcript records for transcript_product: an initial skill_listing,
deferred_tools_delta / mcp_instructions_delta for two connectors (one of them called),
and a subagent transcript."""
import json
import os
import re

from . import _lib


def _attachment(session, at, body):
    return json.dumps({"type": "attachment", "sessionId": session, "timestamp": _lib.iso(at), "attachment": body}) + "\n"


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 10 * _lib.DAY
    work = home / "work"
    project = re.sub(r"[^A-Za-z0-9]", "-", str(work))
    plugin = home / ".claude" / "plugins" / "cache" / "mkt" / "deep" / "1.0.0"

    headings = ["## Testing", "## Frontend", "## Database migrations", "## Deploy"]
    body = []
    for i in range(260):
        if i % 65 == 0:
            body.append(headings[i // 65])
        else:
            body.append(f"Rule {i}: keep the service handlers small, typed, and covered by integration tests.")
    _lib.put(home, ".claude/CLAUDE.md", "\n".join(body) + "\n", old)
    _lib.put(work, "CLAUDE.md", "# Project\n\nUse tabs.\n" + "Prefer pure functions.\n" * 30, old)
    _lib.put(work, "packages/api/CLAUDE.md", "API package rules.\n" * 20, old)
    _lib.put(work, "packages/web/.claude/CLAUDE.md", "Web package rules.\n" * 20, old)
    _lib.put(work, "node_modules/x/CLAUDE.md", "Skipped.\n", old)

    _lib.put(home, f".claude/projects/{project}/memory/MEMORY.md",
             "# Memory\n" + "".join(f"- note {i}: the build uses the cached toolchain\n" for i in range(230)), old)
    for i in range(24):
        _lib.put(home, f".claude/commands/cmd{i:02d}.md", f"Command {i}: run the checks and report.\n", old)
    for i in range(7):
        _lib.put(home, f".claude/rules/rule{i}.md", "Always follow the house style for this area. " * 12 + "\n", old)
    _lib.put(home, ".claude/skills/wordy/SKILL.md",
             "---\nname: wordy\ndescription: " + "Explains the release process in detail. " * 5 + "\n---\nBody.\n", old)

    _lib.put(home, ".claude/settings.json", json.dumps({
        "env": {"MAX_THINKING_TOKENS": "10000", "SLASH_COMMAND_TOOL_CHAR_BUDGET": "4000"},
        "hooks": {"PostToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "echo ok"}]}]},
        "permissions": {"deny": ["Read(./node_modules/**)"]},
        "effortLevel": "xhigh",
        "model": "claude-opus-4-5",
        "enabledPlugins": {"deep@mkt": True},
    }, indent=2), old)
    _lib.put(home, ".claude/plugins/installed_plugins.json", json.dumps({"version": 2, "plugins": {
        "deep@mkt": [{"installPath": str(plugin), "version": "1.0.0"}]}}), old)
    _lib.put(plugin, "agents/thinker.md", "---\nname: thinker\neffort: max  # deliberate\n---\nThink.\n", old)
    _lib.put(home, ".claude/agents/explorer.md",
             "---\nname: explorer\ndescription: Search the code.\neffort: \"xhigh\"\n---\nSearch.\n", old)
    _lib.put(home, ".claude/agents/calm.md", "---\nname: calm\neffort: high\n---\nCalm.\n", old)
    try:
        os.symlink(str(home / "gone-skill"), str(home / ".claude" / "skills" / "dangling"), target_is_directory=True)
    except OSError:
        pass

    session = _lib.sid("plan-mcp")
    start = now - 2 * _lib.DAY
    text = _lib.transcript(session, start, 3, _lib.OPUS)
    text += _attachment(session, start + 5, {"type": "skill_listing", "isInitial": True, "skillCount": 12,
                                             "content": "- review: Review a diff\n" * 40})
    text += _attachment(session, start + 6, {"type": "deferred_tools_delta",
                                             "addedNames": ["mcp__github__search", "mcp__notes__add"],
                                             "addedLines": ["mcp__github__search Search GitHub issues and pull requests",
                                                            "mcp__notes__add Add a note to the notebook", "Bash x"]})
    text += _attachment(session, start + 7, {"type": "mcp_instructions_delta", "addedNames": ["github", "notes"],
                                             "addedBlocks": ["Use GitHub for issues.", "Notes server: " + "n" * 120]})
    text += json.dumps({"type": "assistant", "sessionId": session, "timestamp": _lib.iso(start + 500),
                        "message": {"role": "assistant", "content": [
                            {"type": "tool_use", "id": "toolu_gh_1", "name": "mcp__github__search", "input": {}}]}}) + "\n"
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{session}.jsonl", text, start + 600)
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{session}/subagents/agent-b2.jsonl",
             _lib.transcript(session, start + 100, 2, _lib.HAIKU, sidechain=True), start + 400)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed, "env": {"CLAUDE_CODE_EFFORT_LEVEL": "max"}}

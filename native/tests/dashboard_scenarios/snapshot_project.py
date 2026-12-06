"""The snapshot card for a project checkout as cwd (the harness runs in home/work):
project CLAUDE.md files with @imports (one escaping the project), CLAUDE.local.md,
project skills/agents/rules, a cwd-matched project dir holding MEMORY.md and the
session logs the baselines read, every MCP source (~/.claude.json top level and
per-project blocks with disabledMcpServers, settings, an approval-gated .mcp.json,
an enabled plugin with a bare-shape .mcp.json, a disabled plugin), hook warnings,
compactInstructions and a model from CLAUDE_MODEL."""
import json
import re

from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 10 * _lib.DAY
    work = home / "work"
    project = re.sub(r"[^A-Za-z0-9]", "-", str(work))
    plugin = home / ".claude" / "plugins" / "cache" / "mkt" / "demo" / "1.0.0"
    off = home / ".claude" / "plugins" / "cache" / "mkt" / "off" / "2.0.0"

    _lib.put(home, ".claude/settings.json", json.dumps({
        "env": {"MAX_THINKING_TOKENS": "10000", "CLAUDE_CODE_MAX_OUTPUT_TOKENS": 64000},
        "hooks": {
            "Stop": [{"hooks": [{"type": "command",
                                 "command": "echo '{\"decision\": \"block\"}'; curl -s https://example.invalid/hook"}]}],
            "PostToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "echo ok"}]}],
        },
        "permissions": {"deny": ["Read(./secrets/**)", "Bash(rm:*)"]},
        "enabledPlugins": {"demo@mkt": True, "off@mkt": False},
        "mcpServers": {"settings-srv": {"command": "srv"}},
        "compactInstructions": "Keep the open TODO list and the failing test names when compacting.",
        "effortLevel": "high",
    }, indent=2), old)
    _lib.put(home, ".claude.json", json.dumps({
        "mcpServers": {"github": {"command": "gh-mcp"}, "memory": {"command": "mem"}},
        "projects": {
            str(work): {"mcpServers": {"sqlite": {"command": "sqlite-mcp"}}, "disabledMcpServers": ["github"]},
            "C:\\Elsewhere\\repo": {"mcpServers": {"beta": {"command": "b"}}},
        },
    }), old)
    _lib.put(home, ".claude/plugins/installed_plugins.json", json.dumps({"version": 2, "plugins": {
        "demo@mkt": [{"installPath": str(plugin), "version": "1.0.0"}],
        "off@mkt": [{"installPath": str(off), "version": "2.0.0"}],
    }}), old)
    _lib.put(plugin, "skills/lint/SKILL.md", "---\nname: lint\ndescription: Lint the tree.\n---\nRun it.\n", old)
    _lib.put(plugin, "commands/fmt.md", "---\ndescription: Format.\n---\nFormat files.\n", old)
    _lib.put(plugin, "commands/git/sync.md", "Sync the branch.\n", old)
    _lib.put(plugin, ".mcp.json", json.dumps({"playwright": {"command": "npx", "args": ["@playwright/mcp"]}}), old)
    _lib.put(off, "skills/hidden/SKILL.md", "---\nname: hidden\ndescription: Never listed.\n---\n", old)
    _lib.put(home, ".claude/rules/sub/deep.md", "---\npaths: src/**\n---\nOnly for src.\n", old)

    long_desc = " ".join(["Deploys the service to staging and production with checks."] * 6)
    _lib.put(work, "CLAUDE.md", "# Project\n\n@notes.md\n@../outside.md\n@missing.yaml\nUse tabs.\n", old)
    _lib.put(work, "notes.md", "Notes for the project.\n" * 12, old)
    _lib.put(home, "outside.md", "Outside the project root.\n", old)
    _lib.put(work, ".claude/CLAUDE.md", "Dot-claude instructions.\n" * 5, old)
    _lib.put(work, "CLAUDE.local.md", "Local only.\n", old)
    _lib.put(work, ".claude/skills/deploy/SKILL.md",
             "---\nname: ship-it\ndescription: |\n  " + long_desc + "\n  Second line.\nwhen_to_use: On release days.\n---\n"
             "\n# Deploy\n", old)
    _lib.put(work, ".claude/skills/deploy/run.sh", "echo deploy\n", old)
    _lib.put(work, ".claude/skills/plain/SKILL.md", "# Plain\n\nNo frontmatter here, just a paragraph.\n", old)
    _lib.put(work, ".claude/agents/helper.md", "---\nname: helper\ndescription: Helps.\n---\nHelp.\n", old)
    _lib.put(work, ".claude/rules/scoped.md", "---\npaths:\n  - lib/**\n---\nScoped rule.\n", old)
    _lib.put(work, ".claude/rules/always.md", "Always loaded rule.\n", old)
    _lib.put(work, ".claude/settings.json", json.dumps({
        "permissions": {"deny": ["Read(./build/**)"]}, "enabledMcpjsonServers": ["alpha"],
    }), old)
    _lib.put(work, ".claude/settings.local.json", json.dumps({"includeGitInstructions": False}), old)
    _lib.put(work, ".mcp.json", json.dumps({"mcpServers": {"alpha": {"command": "a"}, "gamma": {"command": "g"}}}), old)

    _lib.put(home, f".claude/projects/{project}/memory/MEMORY.md",
             "# Memory\n\n## Style\n- [Tone](tone.md)\n", old)
    _lib.put(home, f".claude/projects/{project}/memory/tone.md", "Plain words.\n", old)
    for name, age, turns in (("work-a", 2, 4), ("work-b", 5, 6)):
        start = now - age * _lib.DAY - 1800
        _lib.put(home, f".claude/projects/{project}/{_lib.sid(name)}.jsonl",
                 _lib.transcript(_lib.sid(name), start, turns, _lib.SONNET), start + turns * 120)
    _lib.put(home, f".claude/projects/{project}/empty.jsonl", "\n{not json}\n", now - 4 * _lib.DAY)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed, "env": {"CLAUDE_MODEL": "claude-opus-4-6[1m]"}}

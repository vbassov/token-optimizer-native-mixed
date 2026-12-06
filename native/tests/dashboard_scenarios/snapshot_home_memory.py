"""The snapshot card with MEMORY.md in the HOME project (what Claude Code injects
from any cwd), ~/CLAUDE.md, the window from settings.json's model (no model in
the environment), eager MCP loading (CLAUDE_CODE_DISABLE_MCP_DEFERRED=1). The cwd (home/work)
matches the HOME project through its parent, which holds no session logs: no
baselines, calibration without data."""
import json
import re

from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 10 * _lib.DAY
    home_project = re.sub(r"[^A-Za-z0-9]", "-", str(home))
    _lib.put(home, ".claude/settings.json", json.dumps({
        "model": "claude-sonnet-4-6",
        "env": {"MAX_THINKING_TOKENS": "10000"},
        "mcpServers": {"filesystem": {"command": "fs"}, "custom-thing": {"url": "http://localhost:9"}},
    }, indent=2), old)
    _lib.put(home, "CLAUDE.md", "Home-level instructions.\n" * 8, old)
    _lib.put(home, f".claude/projects/{home_project}/memory/MEMORY.md",
             "# Memory\n\n## Prefs\n- [Prefs](prefs.md)\n- [Gone](gone.md)\n", old)
    _lib.put(home, f".claude/projects/{home_project}/memory/prefs.md", "Prefer Go.\n", old)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed, "env": {"CLAUDE_CODE_DISABLE_MCP_DEFERRED": "1"}}

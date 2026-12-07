"""The Manage tab and the v5 headline with something in every list: local MCP
servers (tools as a list, a dict and missing; a name that needs shlex quoting),
disabled servers, Claude Desktop servers (one shadowed by settings.json), two
skill archive dirs (a real skill with a description, a symlink record, a dir
without SKILL.md, a file, a non-archive dir), v5 switches set through config
(off) and env (off), so recommended, opt-in and env-managed features all show."""
import json

from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 10 * _lib.DAY
    settings = {
        "mcpServers": {
            "github": {"command": "npx", "tools": ["a", "b", "c"]},
            "my server's": {"command": "node", "tools": {"x": 1}},
            "bare": {},
        },
        "_disabledMcpServers": {"slack": {"command": "uvx"}},
    }
    _lib.put(home, ".claude/settings.json", json.dumps(settings, indent=2), old)
    backups = ".claude/_backups"
    _lib.put(home, f"{backups}/skills-archived-20261201/old-review/SKILL.md",
             "---\nname: old-review\ndescription:   Review old diffs carefully, caf\u00e9  \n---\nBody.\n", old)
    _lib.put(home, f"{backups}/skills-archived-20261201/linked/.symlink-target", "C:\\elsewhere\\linked", old)
    _lib.put(home, f"{backups}/skills-archived-20261201/empty/notes.txt", "nothing", old)
    _lib.put(home, f"{backups}/skills-archived-20261201/stray.txt", "x", old)
    _lib.put(home, f"{backups}/skills-deduped-20261203/dup/SKILL.md", "no front matter\n", old)
    _lib.put(home, f"{backups}/other-20261201/kept/SKILL.md", "---\ndescription: hidden\n---\n", old)
    _lib.put(home, "Library/Application Support/Claude/claude_desktop_config.json", json.dumps({
        "mcpServers": {"github": {"command": "npx"}, "drive": {"command": "drive-mcp"}, "notes": {}},
    }), old)
    _lib.put(home, "snap/config/config.json", json.dumps({
        "v5_delta_mode": False, "v5_structure_map_beta": False, "v5_first_read_active": "off",
    }), old)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed, "env": {"TOKEN_OPTIMIZER_LOOP_DETECTION": "0"}}

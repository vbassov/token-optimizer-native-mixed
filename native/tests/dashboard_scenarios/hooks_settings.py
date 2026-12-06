"""The hooks card with Token Optimizer's own settings.json entries: a generated
SessionEnd flush (owned through its exact shape), a user's look-alike measure.py
that is not ours, smart-compact hooks for three of the four events, and a plugin
cache whose hooks.json adds the Stop runner (another cache file is not JSON)."""
import json

from . import _lib

MP = "${CLAUDE_PLUGIN_ROOT}/skills/token-optimizer/scripts/measure.py"


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 10 * _lib.DAY
    settings = {
        "hooks": {
            "SessionEnd": [
                {"hooks": [{"type": "command", "command": "python3 /home/me/tools/measure.py collect --quiet"}]},
                {"matcher": "", "hooks": [{"type": "command", "command": f"python3 '{MP}' session-end-flush --trigger end"}]},
            ],
            "PreCompact": [{"hooks": [{"type": "command", "command": f"python3 '{MP}' compact-capture --trigger auto"}]}],
            "SessionStart": [{"hooks": [{"type": "command", "command": "echo hello"},
                                        {"type": "command", "command": f"python3 '{MP}' compact-restore"}]}],
        },
    }
    _lib.put(home, ".claude/settings.json", json.dumps(settings, indent=2), old)
    cache = ".claude/plugins/cache"
    _lib.put(home, f"{cache}/mkt/token-optimizer/1.0.0/hooks/hooks.json", json.dumps({"hooks": {
        "Stop": [{"hooks": [{"type": "command", "command": 'python "${CLAUDE_PLUGIN_ROOT}/hooks/stop_runner.py"'}]}],
    }}), old)
    _lib.put(home, f"{cache}/mkt/token-optimizer/0.9.0/hooks/hooks.json", "{not json", old)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

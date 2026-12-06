"""The hooks card fed by the plugin cache only: SessionEnd tracking found in a cached
hooks.json (not in settings.json), and smart compaction partial (PreCompact and
SessionEnd only)."""
import json

from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 10 * _lib.DAY
    mp = '"${CLAUDE_PLUGIN_ROOT}/skills/token-optimizer/scripts/measure.py"'
    _lib.put(home, ".claude/plugins/cache/market/token-optimizer/2.0.0/hooks/hooks.json", json.dumps({"hooks": {
        "SessionEnd": [{"hooks": [{"type": "command", "command": f"python {mp} session-end-flush --trigger end"}]}],
        "PreCompact": [{"matcher": "auto", "hooks": [
            {"type": "command", "command": f"python {mp} compact-capture --trigger auto"}]}],
    }}), old)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

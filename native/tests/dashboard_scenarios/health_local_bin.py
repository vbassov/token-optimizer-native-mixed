"""Session health when `claude` is not on PATH but a file sits at the local
installer path (CLAUDE_DIR/local/claude): _resolve_runtime_bin picks it, the
`--version` spawn fails (not an executable), so installed_version stays None.
A sessions/<pid>.json record for a pid no claude process has is never read."""
import json

from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 10 * _lib.DAY
    _lib.put(home, ".claude/local/claude", "not a program\n", old)
    _lib.put(home, ".claude/sessions/4.json", json.dumps({
        "pid": 4, "sessionId": _lib.sid("one"), "cwd": "C:\\Users\\demo\\proj", "status": "busy",
        "startedAt": int((now - 3600) * 1000), "updatedAt": int((now - 60) * 1000)}), old)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

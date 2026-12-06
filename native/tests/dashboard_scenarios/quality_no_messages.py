"""The quality card when the newest transcript has no user or assistant
message (only system rows): the parse is a dict with parse_reason
"no_messages", which is truthy, so the score is still computed."""
import json

from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    sid = _lib.sid("quiet")
    rows = [{"type": "system", "sessionId": sid, "timestamp": _lib.iso(now - 900 + 10 * i),
             "subtype": "informational", "content": f"note {i}"} for i in range(3)]
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{sid}.jsonl",
             "".join(json.dumps(r) + "\n" for r in rows), now - 600)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

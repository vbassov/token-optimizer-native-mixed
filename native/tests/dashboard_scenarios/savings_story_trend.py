"""savings-story: a cost-per-message trend over two months and a dollar headline.

Sessions 40 and 2 days old put session_activity rows in two calendar months (the trend
indexes the newer month against the older one) next to a Haiku sidechain that the trend
leaves out. A large tool-archive credit lifts the 30-day action savings over the $60
headline threshold with tokens kept out of context; a verbosity row is taken out of the
logged total and the token headline, and a followed hint picks hint_followed as the
avoided-search source."""
from . import _lib

DAY = _lib.DAY


def _sessions(home, now):
    project = f".claude/projects/{_lib.PROJECT}"
    for name, age, turns, model in (("old", 40, 6, _lib.OPUS), ("mid", 12, 4, _lib.SONNET),
                                    ("new", 2, 9, _lib.SONNET)):
        start = now - age * DAY - 3600
        _lib.put(home, f"{project}/{_lib.sid(name)}.jsonl",
                 _lib.transcript(_lib.sid(name), start, turns, model), start + turns * 120)
    start = now - 2 * DAY - 3000
    _lib.put(home, f"{project}/{_lib.sid('new')}/subagents/agent-b1.jsonl",
             _lib.transcript(_lib.sid("new"), start, 2, _lib.HAIKU, sidechain=True), start + 240)


def seed(home, now):
    _lib.setup(home, now)
    _sessions(home, now)
    new, mid = _lib.sid("new"), _lib.sid("mid")
    events = _lib.events() + [
        {"kind": "savings", "ago": 2 * DAY, "args": {
            "event_type": "tool_archive", "tokens_saved": 21_000_000, "session_id": new,
            "model": _lib.SONNET, "cost_per_mtok": 5.0}},
        {"kind": "savings", "ago": 4 * DAY, "args": {
            "event_type": "verbosity_steer_measured", "tokens_saved": 4000, "session_id": mid,
            "model": _lib.SONNET, "cost_per_mtok": 15.0}},
        {"kind": "savings", "ago": 3 * DAY, "args": {
            "event_type": "hint_followed", "tokens_saved": 2500, "session_id": mid, "model": _lib.SONNET}},
    ]
    return {"collect": True, "events": events}


SCENARIO = {"seed": seed}

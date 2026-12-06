"""cache_health.keepwarm_auto with automatic keep-warm switched on: a spend ledger with pings,
an orphaned firing, a cancelled attempt, a failed proof, a duplicated realized marker whose
pause trends.db does not know, a manual ping, rows outside the 7-day window, an attempt without
a session at `now` (the caps), and junk lines; a pending headless proof still inside its grace
period."""
import json

from . import _lib

DAY = _lib.DAY


def _ledger(now):
    def auto(**row):
        return dict({"source": "claude-code-mod", "action": "warm", "auto": True}, **row)

    rows = [
        auto(status="firing", session_id="s1", action_id="a1", ts=now - 3600, est_cost_usd=0.05),
        auto(status="ok", proof=True, session_id="s1", action_id="a1", ts=now - 3590, cost_usd=0.04),
        auto(status="ok", proof=True, session_id="s2", action_id="a2", ts=now - 7200, cost_usd=0,
             prefix_proxy=150000, model=_lib.OPUS),
        auto(status="error", proof=False, session_id="s2", action_id="a3", ts=now - 2 * DAY, cost_usd=0.02),
        dict(auto(status="timeout", session_id="s3", action_id="a4", ts=now - 3 * DAY, cost_usd="0.01"),
             source="keepwarm-headless"),
        auto(status="firing", session_id="s3", action_id="a5", ts=now - 4 * DAY, est_cost_usd=0.03),
        auto(status="firing", session_id="s4", action_id="a6", ts=now - 5 * DAY, est_cost_usd=0.03),
        auto(status="cancelled", session_id="s4", action_id="a6", ts=now - 5 * DAY + 1),
        {"status": "realized", "session_id": "s1", "pause_key": "s1|1", "realized_usd": 0.5, "ts": now - 3000},
        {"status": "realized", "session_id": "s1", "pause_key": "s1|1", "realized_usd": 0.5, "ts": now - 2900},
        {"status": "loss", "session_id": "s2", "pause_key": "s2|1", "ts": now - 2000},
        auto(status="ok", proof=True, session_id="s5", action_id="a7", ts=now - 10 * DAY, cost_usd=0.04),
        auto(status="ok", proof=True, action_id="a8", ts=now, cost_usd=0.01),
        {"source": "claude-code-mod", "action": "warm", "status": "ok", "session_id": "s6",
         "action_id": "m1", "ts": now - 100, "cost_usd": 0.01},
    ]
    lines = [json.dumps(r) for r in rows]
    lines[3:3] = ["not json", "", "[1, 2]"]
    return "\n".join(lines) + "\n"


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    _lib.put(home, "snap/config/config.json", json.dumps({"keepwarm_auto": True}), now - DAY)
    _lib.put(home, "snap/keepwarm_ledger.jsonl", _ledger(now), now - 50)
    _lib.put(home, "snap/keepwarm-headless-unproved", "pending headless-4567 4242", now - 60)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

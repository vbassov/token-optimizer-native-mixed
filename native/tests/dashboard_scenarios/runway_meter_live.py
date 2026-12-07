"""runway: a fresh rate-limit meter (millisecond timestamp, a numeric seven-day reset two days
ahead) over the counted ledger, so both windows render, the weekly dollars come from the
counted transcript window aligned to the reset, and the spine re-reads the cached week."""
import json

from . import _lib
from .savings_counted_ledger import _ledger

DAY = _lib.DAY


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    _ledger(home, now)
    meter = {
        "timestamp": int((now - 60) * 1000),
        "five_hour": {"used_percentage": 42.5, "resets_at": now + 3 * 3600},
        "seven_day": {"used_percentage": 61, "resets_at": now + 2 * DAY},
    }
    _lib.put(home, ".claude/token-optimizer/rate-limits.json", json.dumps(meter), now - 60)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

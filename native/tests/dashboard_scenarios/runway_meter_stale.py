"""runway: a meter reading eight days old (a seconds timestamp, an ISO "Z" seven-day reset,
a capped seven-day share) so both windows drop for age: the card stays on the ledger with
empty windows, last_known_windows carries the stored reading, and the weekly spine runs on
its own (cache miss)."""
import json
from datetime import datetime, timezone

from . import _lib

DAY = _lib.DAY


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    resets = datetime.fromtimestamp(now - DAY, timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    meter = {
        "timestamp": now - 8 * DAY,
        "five_hour": {"used_percentage": 90.0},
        "seven_day": {"used_percentage": 99.8, "resets_at": resets},
    }
    _lib.put(home, ".claude/token-optimizer/rate-limits.json", json.dumps(meter), now - 8 * DAY)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

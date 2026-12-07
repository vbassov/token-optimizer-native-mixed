"""runway: no logged savings (the multiplier stays under 1.02) but a fresh weekly_full_value.json
for this subscription week with a positive full-workload value, so the weekly signal keeps the
card; the seven-day reset is numeric and the meter's five-hour window has no share."""
import json
from datetime import datetime, timedelta, timezone
from pathlib import Path

from . import _lib

DAY = _lib.DAY


def _version():
    plugin = Path(__file__).resolve().parents[3] / ".claude-plugin" / "plugin.json"
    return json.loads(plugin.read_text(encoding="utf-8"))["version"].strip()


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    resets = float(now + 3 * DAY)
    start = datetime.fromtimestamp(resets, timezone.utc) - timedelta(days=7)
    _lib.put(home, "snap/weekly_full_value.json", json.dumps({
        "computed_at": now - 10, "start": start.isoformat(), "anchor_stamp": None,
        "activity_basis": 2, "version": _version(),
        "value": {"saved_usd": 12.5, "method": "full workload"},
    }), now - 10)
    meter = {
        "timestamp": now - 120,
        "five_hour": {"used_percentage": "n/a"},
        "seven_day": {"used_percentage": 18.25, "resets_at": resets},
    }
    _lib.put(home, ".claude/token-optimizer/rate-limits.json", json.dumps(meter), now - 120)
    return {"collect": True, "events": []}


SCENARIO = {"seed": seed}

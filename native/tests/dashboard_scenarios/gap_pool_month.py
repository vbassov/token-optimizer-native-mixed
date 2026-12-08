"""The work-unit (session-weight) pool on a calendar-month anchor: a version-4 baseline (no
window dates, so no pinned pre-install anchor and no install anchor), more than two months of
history whose first month is partial, so the previous month is the anchor. The first build
captures it to workload_anchor.json (_stable_workload_anchor), compared byte for byte; the pool
then supersedes the other before/after pools. A seven-day meter makes the runway price the
weekly whole-workload pool over the activity window too (weekly_full_value.json is not compared
here: its anchor_stamp is the mtime of the anchor each build just wrote)."""
import json
from datetime import datetime, timedelta

from . import _lib

DAY = _lib.DAY


def months(now):
    """(first day of the month before last, first day of last month), local time."""
    midday = datetime.fromtimestamp(now).replace(day=1, hour=12, minute=0, second=0, microsecond=0)
    last = (midday - timedelta(days=1)).replace(day=1)
    before = (last - timedelta(days=1)).replace(day=1)
    return before, last


def session(home, name, start, turns, model=_lib.OPUS):
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{_lib.sid(name)}.jsonl",
             _lib.transcript(_lib.sid(name), start, turns, model), start + turns * 120)


def history(home, now):
    """A partial first month, a heavier anchor month, and lighter recent sessions."""
    first, anchor = months(now)
    for day in (10, 20):
        session(home, f"pool-early-{day}", first.replace(day=day).timestamp(), 8)
    for day in (5, 12, 19, 26):
        session(home, f"pool-anchor-{day}", anchor.replace(day=day).timestamp(), 14)
    session(home, "pool-recent", now - 2 * DAY - 3600, 4)


def meters(home, now):
    _lib.put(home, ".claude/token-optimizer/rate-limits.json", json.dumps({
        "five_hour": {"used_percentage": 20, "resets_at": now + 3600},
        "seven_day": {"used_percentage": 40, "resets_at": now + 3 * DAY},
        "timestamp": now}), now - 60)


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    history(home, now)
    meters(home, now)
    _lib.put(home, "snap/baseline_state.json", json.dumps({
        "version": 4, "activity_basis": 1,
        "typical_session": {"fresh_input": 1800.0, "cache_write": 9000.0, "cache_read": 400000.0, "output": 2400.0},
        "opus_share": 0.6, "opus_share_source": "robust_earliest", "model_shares": {"opus": 0.6, "sonnet": 0.4},
        "window": {"sessions_used": 40, "sessions_total": 44, "elapsed": True, "coverage": "post_install"},
        "method": "winsorized_mean", "winsor_pct": 10, "captured_at": "2026-02-01T09:30:00"}, indent=2), now - 30 * DAY)
    return {"collect": True, "events": []}


SCENARIO = {
    "seed": seed,
    "env": {"TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS": "3", "TOKEN_OPTIMIZER_AFTER_MIN_SESSIONS": "2"},
    "files": {"anchor": "snap/workload_anchor.json"},
}

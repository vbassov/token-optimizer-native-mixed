"""The work-unit (session-weight) pool on a dated anchor: a version-5 baseline whose window
covers last month, so the pool prices that window (the pinned pre-install anchor collect builds
from it, or install_baseline.workload_anchor) instead of capturing a calendar month, and
workload_anchor.json is never written. A seven-day meter makes the runway price the weekly
whole-workload pool over the activity window; weekly_full_value.json (anchor_stamp null) is
compared byte for byte."""
import json

from . import _lib
from .gap_pool_month import history, meters, months

DAY = _lib.DAY


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    history(home, now)
    meters(home, now)
    _, anchor = months(now)
    _lib.put(home, "snap/baseline_state.json", json.dumps({
        "version": 5, "activity_basis": 1,
        "typical_session": {"fresh_input": 1800.0, "cache_write": 9000.0, "cache_read": 400000.0, "output": 2400.0},
        "opus_share": 0.6, "opus_share_source": "robust_earliest", "model_shares": {"opus": 0.6, "sonnet": 0.4},
        "window": {"start": anchor.strftime("%Y-%m-%d"), "end": anchor.replace(day=28).strftime("%Y-%m-%d"),
                   "sessions_used": 4, "sessions_total": 4, "elapsed": True, "coverage": "post_install"},
        "method": "winsorized_mean", "winsor_pct": 10, "captured_at": "2026-02-01T09:30:00"}, indent=2), now - 30 * DAY)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {
    "seed": seed,
    "env": {"TOKEN_OPTIMIZER_WEIGHT_MIN_ANCHOR_SESSIONS": "3", "TOKEN_OPTIMIZER_AFTER_MIN_SESSIONS": "2"},
    "files": {"anchor": "snap/workload_anchor.json", "weekly": "snap/weekly_full_value.json",
              "pretool": "snap/workload_anchor_pretool.json"},
}

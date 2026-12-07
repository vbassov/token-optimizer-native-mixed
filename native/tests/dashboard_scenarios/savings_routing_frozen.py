"""savings-routing: a frozen v5 baseline from well before install drives both routing keys.

baseline_state.json carries a pre-install window (coverage "pre_install"), a heavy Opus mix
and a typical session with a poor cache pattern, so model_routing takes the frozen baseline
(source "frozen_baseline" with its provenance) and before_after runs the full path: the
frozen-anchor arms, the subagent pool (the base fixture's Haiku sidechain, written to
subagent_pool.json), the short-session pool, the estimated-volume pools, the waterfall and,
with the old way this much dearer, the spend cap. The work-unit pool finds no rows in the
frozen window and stays off. AFTER_MIN_SESSIONS=1 lets the three fixture sessions count."""
import json
from datetime import datetime

from . import _lib

DAY = _lib.DAY


def _day(epoch):
    return datetime.fromtimestamp(epoch).strftime("%Y-%m-%d")


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    state = {
        "version": 5, "activity_basis": 1,
        "typical_session": {"fresh_input": 180000.0, "cache_write": 4000.0, "cache_read": 20000.0,
                            "output": 6000.0},
        "opus_share": 0.95, "opus_share_source": "robust_earliest",
        "model_shares": {"opus": 0.95, "sonnet": 0.05},
        "window": {"start": _day(now - 400 * DAY), "end": _day(now - 371 * DAY), "sessions_used": 42,
                   "sessions_total": 42, "elapsed": True, "coverage": "pre_install"},
        "method": "winsorized_mean", "winsor_pct": 0.99, "structural_overhead_tokens": 0,
        "captured_at": datetime.fromtimestamp(now - 300 * DAY).isoformat(), "source": "frozen_from_history",
    }
    _lib.put(home, "snap/baseline_state.json", json.dumps(state, indent=2), now - 300 * DAY)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed, "env": {"TOKEN_OPTIMIZER_AFTER_MIN_SESSIONS": "1"}}

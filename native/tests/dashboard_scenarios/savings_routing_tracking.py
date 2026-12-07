"""savings-routing: a frozen baseline with no measured mix, captured after install.

baseline_state.json has a typical session but no model_shares and opus_share 0, and its
window is marked post_install, so before_after's before-arm tracks the current mix (routing
lever zero, no Opus-floor consent), the pools price counterfactual = actual, and the
transformation provenance carries the post-install copy. With the old cache pattern close to
today's the net lands in the not-headlined shape. model_routing falls through to the earliest
history mix because the frozen window is not pre-install."""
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
        "typical_session": {"fresh_input": 1500.0, "cache_write": 700.0, "cache_read": 9000.0, "output": 400.0},
        "opus_share": 0.0, "opus_share_source": "unavailable", "model_shares": {},
        "window": {"start": _day(now - 60 * DAY), "end": _day(now - 31 * DAY), "sessions_used": 31,
                   "sessions_total": 31, "elapsed": True, "coverage": "post_install"},
        "method": "winsorized_mean", "winsor_pct": 0.99, "structural_overhead_tokens": 0,
    }
    _lib.put(home, "snap/baseline_state.json", json.dumps(state, indent=2), now - 30 * DAY)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed, "env": {"TOKEN_OPTIMIZER_AFTER_MIN_SESSIONS": "2"}}

"""install_baseline.get with no baseline_state.json and too little history to capture one: the
orphaned baseline of a sibling plugin identity (token-optimizer-b; -a is the active one) is
adopted (_adopt_orphaned_baseline, oldest captured_at first) and migrated from version 4.
A second, newer sibling baseline and a malformed one are passed over."""
import json

from . import _lib

DAY = _lib.DAY


def _baseline(captured, cache_read, version=4):
    return json.dumps({
        "version": version, "activity_basis": 1,
        "typical_session": {"fresh_input": 1800.0, "cache_write": 9000.0, "cache_read": cache_read, "output": 2400.0},
        "opus_share": 0.6, "opus_share_source": "robust_earliest",
        "model_shares": {"opus": 0.6, "sonnet": 0.4},
        "window": {"start": "2026-01-10", "end": "2026-01-23", "sessions_used": 40, "sessions_total": 44,
                   "elapsed": True, "coverage": "post_install"},
        "method": "winsorized_mean", "winsor_pct": 10, "captured_at": captured}, indent=2)


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 30 * DAY
    _lib.put(home, ".claude/plugins/data/token-optimizer-a/data/keep.txt", "active identity\n", old)
    _lib.put(home, ".claude/plugins/data/token-optimizer-b/data/baseline_state.json",
             _baseline("2026-02-01T09:30:00.123456", 400000.0), old)
    _lib.put(home, ".claude/plugins/data/token-optimizer-b/data.old/baseline_state.json",
             _baseline("2026-05-01T09:30:00", 250000.0, version=5), old)
    _lib.put(home, ".claude/plugins/data/token-optimizer-c/data/baseline_state.json",
             json.dumps({"version": 5, "typical_session": {"fresh_input": -1}}), old)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

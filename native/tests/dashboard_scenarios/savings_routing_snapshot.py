"""savings-routing: the first-run snapshot's model mix is the routing baseline.

snapshot_before.json (five days old, earlier than every logged event) carries an
activity-basis model mix, so model_routing reads source "snapshot" and its provenance takes
the snapshot-proved pre-install window. No baseline_state.json exists and too few sessions
lie before install to freeze one, so before_after reports insufficient_history with the
baseline-building progress."""
import json
from datetime import datetime

from . import _lib

DAY = _lib.DAY


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    snap = {"timestamp": datetime.fromtimestamp(now - 5 * DAY).isoformat(),
            "model_mix": {"activity_basis": 1, "shares": {"opus": 0.95, "sonnet": 0.05}},
            "totals": {"estimated_total": 18000}}
    _lib.put(home, "snap/snapshot_before.json", json.dumps(snap, indent=2), now - 5 * DAY)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

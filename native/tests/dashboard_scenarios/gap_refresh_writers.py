"""The two savings-refresh writers after cold_guard (poc_commands.on_savings_refresh).

keepwarm_auto: no return history yet, so it is rebuilt from the 30-day transcripts, and the kw2
markers are pruned (old kw2-ended- / kw2-owner- files in the snapshot dir and an old kw2-ended-
file in kw2-ends go; a recent kw2-stop-, an old file of another prefix and an old kw2-owner- in
kw2-ends stay).

next_actions: a plan cached this instant (an item without a kind whose id names an unused skill,
so the skill-list action overlaps) makes apply_safe the firm action; its history record is two
days old with a string amount below half the new one, so the record is kept and the nudge shows
its first_seen. The files both builds leave are compared byte for byte."""
import json
from datetime import datetime, timezone

from . import _lib

DAY = _lib.DAY


def _aware(epoch):
    return datetime.fromtimestamp(epoch, timezone.utc).isoformat()


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    plan = {"computed_at": _aware(now), "plan": {
        "schema": 1, "window_days": 30, "total_net_usd_month": 12.5,
        "items": [{"id": "unused_skill:review", "kind": "", "net_usd_month": 3.5}, "not a dict"]}}
    _lib.put(home, "snap/next_apply_plan.json", json.dumps(plan), now - 60)
    history = {"apply_safe": {"first_seen": _aware(now - 2 * DAY), "net_usd_month": "10", "note": "kept"},
               "writes": [1, 2]}
    _lib.put(home, "snap/next_action_history.json", json.dumps(history), now - 2 * DAY)
    _lib.put(home, "snap/next_declined.json", json.dumps({"routing": "2026-01-01"}), now - DAY)
    for rel, age in (("snap/kw2-ended-old", 20), ("snap/kw2-owner-old", 15), ("snap/kw2-stop-new", 1),
                     ("snap/kw2-other-old", 20), ("snap/kw2-ends/kw2-ended-old2", 20),
                     ("snap/kw2-ends/kw2-owner-old2", 20)):
        _lib.put(home, rel, "x", now - age * DAY)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed, "files": {
    "return_history": "snap/keepwarm_return_history.json",
    "next_action": "snap/next_action.json",
    "next_history": "snap/next_action_history.json",
    "next_plan": "snap/next_apply_plan.json",
    "ended_old": "snap/kw2-ended-old",
    "owner_old": "snap/kw2-owner-old",
    "stop_new": "snap/kw2-stop-new",
    "other_old": "snap/kw2-other-old",
    "ends_ended_old": "snap/kw2-ends/kw2-ended-old2",
    "ends_owner_old": "snap/kw2-ends/kw2-owner-old2",
}}

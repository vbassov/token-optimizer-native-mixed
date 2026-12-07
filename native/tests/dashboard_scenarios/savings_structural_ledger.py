"""The structural savings cards with a trim ledger: a measured audit trim valued on
the claimed requests since it, a detected (unattributed) trim closed two days ago,
a listing trim still pending its transcript check, a voided batch, a repeated id,
and a dated skill archive the discovery pass turns into an estimated trim. Recent
and older sessions carry an initial skill_listing attachment, so the skill-listing
growth card has a current and a baseline month."""
import json

from . import _lib

DAY = _lib.DAY


def _iso(epoch):
    return _lib.iso(epoch).replace(".000Z", "+00:00")


def _listing(session, at, chars):
    return json.dumps({"type": "attachment", "sessionId": session, "timestamp": _lib.iso(at),
                       "attachment": {"type": "skill_listing", "isInitial": True, "content": "s" * chars}}) + "\n"


def seed(home, now):
    _lib.setup(home, now)
    project = f".claude/projects/{_lib.PROJECT}"
    plan = [("r1", now - 1 * DAY, 8, _lib.OPUS, 6000), ("r2", now - 2 * DAY, 5, _lib.SONNET, 6100),
            ("r3", now - 3 * DAY, 6, _lib.OPUS, 5900), ("plain", now - 9 * DAY, 4, _lib.OPUS, 0)]
    plan += [(f"o{i}", now - 45 * DAY + i * 3600, 4, _lib.SONNET, 4000 + 10 * i) for i in range(3)]
    for name, start, turns, model, chars in plan:
        sid = _lib.sid(name)
        head = _listing(sid, start - 5, chars) if chars else ""
        _lib.put(home, f"{project}/{sid}.jsonl", head + _lib.transcript(sid, start, turns, model), start + turns * 120)

    def trim(component, item, before, after, ts, source, tier, **extra):
        row = {"kind": "trim", "schema": 1, "component": component, "item": item, "scope": "global",
               "tokens_before": before, "tokens_after": after, "ts": ts, "source": source, "tier": tier,
               "evidence": "", "origin": extra.pop("origin", source), "batch": extra.pop("batch", ""), "note": "",
               "id": extra.pop("id")}
        return row

    rows = [
        trim("claude_md_global", "CLAUDE.md", 600, 100, _iso(now - 6 * DAY), "audit_action", "measured", id="a" * 20),
        trim("rules", "go.md", 300, 0, _iso(now - 20 * DAY), "detected", "unattributed", id="b" * 20),
        {"kind": "close", "trim_id": "b" * 20, "ts": _iso(now - 2 * DAY), "reason": "item came back"},
        trim("commands", "ship.md", 200, 0, _iso(now - 4 * DAY), "apply_safe", "estimated", id="c" * 20),
        trim("attested_setup", "historic_prefix", 1000, 0, _iso(now - 40 * DAY), "attested", "estimated",
             id="d" * 20, batch="seed-1"),
        {"kind": "void", "batch": "seed-1"},
        trim("claude_md_global", "CLAUDE.md", 900, 100, _iso(now - 5 * DAY), "audit_action", "measured", id="a" * 20),
    ]
    _lib.put(home, "snap/structural_trims.jsonl", "".join(json.dumps(r) + "\n" for r in rows), now - DAY)
    from datetime import datetime, timezone
    stamp = datetime.fromtimestamp(now - 12 * DAY, timezone.utc).strftime("%Y%m%d")
    _lib.put(home, f".claude/_backups/skills-archived-{stamp}/oldskill/SKILL.md",
             "---\nname: oldskill\ndescription: An archived helper that used to load in every session.\n---\nBody.\n",
             now - 12 * DAY)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

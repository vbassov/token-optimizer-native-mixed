"""lean_resume_carry.verified_summary with resume_lean events in the window (and the
resume_lean reprice of the estimated pool). A warm lean resume names its receiver in the
detail; the old session stopped before it and twelve auto compactions in the history make the
survival weights usable. A cold 1h resume names no receiver: collect links it from the marker
the new session received, and with no compaction history above its 500K the effective compact
window applies. An event whose old transcript is missing and one outside the 30-day window
(the old session kept running after it) score nothing."""
import json
import sqlite3
from datetime import datetime

from . import _lib

DAY = _lib.DAY
_SAVINGS = ("CREATE TABLE IF NOT EXISTS savings_events (id INTEGER PRIMARY KEY AUTOINCREMENT, "
            "timestamp TEXT NOT NULL, event_type TEXT NOT NULL, tokens_saved INTEGER DEFAULT 0, "
            "cost_saved_usd REAL DEFAULT 0.0, session_id TEXT, session_uuid TEXT, detail TEXT, model TEXT, "
            "unjoinable INTEGER DEFAULT 0)")
_SIZES = (70000, 80000, 90000, 100000, 120000, 150000, 180000, 200000, 250000, 300000, 350000, 400000)


def _local(epoch):
    return datetime.fromtimestamp(epoch).isoformat()


def _project(home, session, text, mtime):
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{session}.jsonl", text, mtime)


def _marker(session, target, at):
    return json.dumps({
        "type": "attachment", "sessionId": session, "timestamp": _lib.iso(at), "isSidechain": False,
        "attachment": {"type": "hook_additional_context", "hookName": "SessionStart",
                       "content": [f"Cold-resume lean (session {target[:8]}, 3 files, 2 decisions)"]}}) + "\n"


def _history(session, start):
    lines = []
    for k, size in enumerate(_SIZES):
        lines.append(json.dumps({"type": "system", "subtype": "compact_boundary", "sessionId": session,
                                 "timestamp": _lib.iso(start + k * 600), "isSidechain": False,
                                 "compactMetadata": {"trigger": "auto", "preTokens": size}}) + "\n")
    return _lib.transcript(session, start - 600, 2) + "".join(lines)


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old1, new1, old2, new2, old3 = (_lib.sid(n) for n in ("lean-old1", "lean-new1", "lean-old2", "lean-new2",
                                                          "lean-old3"))
    warm, cold, gone, stale = now - 2 * DAY, now - 3 * DAY, now - 4 * DAY, now - 40 * DAY
    hist = _lib.sid("lean-hist")
    _project(home, hist, _history(hist, warm - 10 * DAY), warm - 9 * DAY)
    _project(home, old1, _lib.transcript(old1, warm - 3600, 4), warm - 3000)
    _project(home, new1, _marker(new1, old1, warm + 30) + _lib.transcript(new1, warm + 60, 5),
             warm + 60 + 5 * 120)
    _project(home, old2, _lib.transcript(old2, cold - 3600, 3, _lib.OPUS), cold - 3100)
    _project(home, new2, _marker(new2, old2, cold + 20) + _lib.transcript(new2, cold + 60, 4),
             cold + 60 + 4 * 120)
    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        conn.execute(_SAVINGS)
        rows = [  # at, tokens, usd, target, detail
            (warm, 60000, 0.03, old1, f"lean resume warm cache-read receiver={new1}"),
            (cold, 500000, 3.0, old2, "lean resume cold 1h cache-write"),
            (gone, 40000, 0.02, old3, f"lean resume warm cache-read receiver={new1}"),
            (stale, 50000, 0.025, old1, f"lean resume warm cache-read receiver={new1}"),
        ]
        for at, tokens, usd, target, detail in rows:
            conn.execute("INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, "
                         "session_id, session_uuid, detail, model) VALUES (?,?,?,?,?,?,?,?)",
                         (_local(at), "resume_lean", tokens, usd, target, target, detail, "opus"))
        conn.commit()
    finally:
        conn.close()
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

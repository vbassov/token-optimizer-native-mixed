"""savings-estimators: nudge follow-through settled before the savings summary.

Pending nudge_events rows: one followed by a /clear inside its own transcript (booked as a
nudge_followed savings row), one followed by the next session of the project after the nudged
one ended (booked from the successor's requests), one still pending (too few replies, no later
session), one whose transcript is gone (a nudge-resolve.log diagnostic), one already settled
and one without a transcript path (both left alone)."""
import json
import sqlite3
from datetime import datetime, timezone

from . import _lib

DAY = _lib.DAY

# nudge_followthrough._schema.
_NUDGES = ('CREATE TABLE IF NOT EXISTS nudge_events (id INTEGER PRIMARY KEY, session_uuid TEXT NOT NULL, '
           'kind TEXT NOT NULL, ts TEXT NOT NULL, context_tokens INTEGER, model TEXT, transcript_path TEXT, '
           'status TEXT NOT NULL DEFAULT "pending", action_ts TEXT, savings_event_id INTEGER)')


def _aware(epoch):
    """nudge_followthrough.record's stamp: datetime.now(timezone.utc).isoformat()."""
    return datetime.fromtimestamp(epoch, timezone.utc).isoformat()


def _clear(session, at):
    return json.dumps({"type": "user", "sessionId": session, "timestamp": _lib.iso(at), "version": "2.1.0",
                       "cwd": "C:\\Users\\demo\\proj", "isSidechain": False,
                       "message": {"role": "user", "content": "  /clear\n"}}) + "\n"


def seed(home, now):
    _lib.setup(home, now)
    project = home / ".claude" / "projects" / _lib.PROJECT
    cleared, ended, successor, waiting = (_lib.sid(n) for n in ("n-clear", "n-ended", "n-next", "n-wait"))

    start = now - 2 * DAY
    after = _lib.transcript(cleared, start + 600, 3).replace(f"toolu_{cleared[:8]}_0_", f"toolu_{cleared[:8]}_0_b")
    text = _lib.transcript(cleared, start, 3) + _clear(cleared, start + 400) + after
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{cleared}.jsonl", text, start + 600 + 360)

    start = now - 4 * DAY
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{ended}.jsonl",
             _lib.transcript(ended, start, 3, _lib.SONNET), start + 360)
    nxt = start + 360 + 900
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{successor}.jsonl",
             _lib.transcript(successor, nxt, 4, _lib.SONNET), nxt + 480)

    start = now - 600
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{waiting}.jsonl",
             _lib.transcript(waiting, start, 2), start + 240)

    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        conn.execute(_NUDGES)
        rows = [  # session, kind, ts, context, model, transcript, status
            (cleared, "fresh_session", now - 2 * DAY + 200, 180000, _lib.OPUS, project / f"{cleared}.jsonl", "pending"),
            (ended, "compact_tip", now - 4 * DAY + 300, 240000, _lib.SONNET, project / f"{ended}.jsonl", "pending"),
            (waiting, "context_size", now - 500, 90000, _lib.OPUS, project / f"{waiting}.jsonl", "pending"),
            (_lib.sid("gone"), "fresh_session", now - DAY, 120000, _lib.OPUS, project / "gone.jsonl", "pending"),
            (cleared, "compact_tip", now - 2 * DAY + 100, 170000, _lib.OPUS, project / f"{cleared}.jsonl", "ignored"),
            (waiting, "fresh_session", now - 400, 95000, _lib.OPUS, "", "pending"),
        ]
        for session, kind, ts, context, model, path, status in rows:
            conn.execute("INSERT INTO nudge_events(session_uuid,kind,ts,context_tokens,model,transcript_path,status) "
                         "VALUES (?,?,?,?,?,?,?)", (session, kind, _aware(ts), context, model, str(path), status))
        conn.commit()
    finally:
        conn.close()
    return {"collect": True, "events": []}


SCENARIO = {"seed": seed}

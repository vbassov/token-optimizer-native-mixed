"""The small cards with data: archive verdicts (warning streak), the Bash coverage
counters, a holdout that is not ready yet, feature-health history (a feature that
went quiet, a twin-confirmed false positive), a HOME-project MEMORY.md over the line
limit with broken and orphaned links, and a non-default pricing tier."""
import json
import re
import sqlite3
from datetime import datetime

from . import _lib

DAY = _lib.DAY

_ARCHIVE = ("CREATE TABLE IF NOT EXISTS archive_verifications (tool_use_id TEXT, session_id TEXT, event_id INTEGER, "
            "tool_name TEXT, original_chars INTEGER, pointer_chars INTEGER, transcript_path TEXT, "
            "logged_at TEXT, verdict TEXT, checked_at TEXT, PRIMARY KEY(session_id, tool_use_id))")
_COVERAGE = ("CREATE TABLE IF NOT EXISTS bash_coverage (id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp TEXT NOT NULL, "
             "session_uuid TEXT, gate TEXT NOT NULL, reason TEXT, pattern TEXT, tokens INTEGER DEFAULT 0, "
             "removed_tokens INTEGER DEFAULT 0)")
_HOLDOUT = ("CREATE TABLE IF NOT EXISTS holdout_sessions (session_uuid TEXT PRIMARY KEY, arm TEXT NOT NULL, "
            "share REAL NOT NULL, assigned_at TEXT NOT NULL)")


def _local(epoch):
    return datetime.fromtimestamp(epoch).isoformat()


def _ledgers(home, now):
    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        conn.execute(_ARCHIVE)
        verdicts = ["pointer", "full", "pointer", "full", "full", "full"]  # newest last: a streak of 3
        for i, verdict in enumerate(verdicts):
            at = _local(now - (len(verdicts) - i) * 3600)
            conn.execute("INSERT INTO archive_verifications VALUES (?,?,?,?,?,?,?,?,?,?)",
                         (f"toolu_{i}", _lib.sid("one"), i, "Bash", 9000, 300, "x.jsonl", at, verdict, at))
        conn.execute("INSERT INTO archive_verifications (tool_use_id, session_id, verdict) VALUES ('p', 's', NULL)")
        conn.execute(_COVERAGE)
        rows = [
            (1, "not_read_only", "glued-operator-in-token", None, 1200, 0),
            (2, "not_read_only", "redirect", None, 900, 0),
            (3, "not_read_only", None, None, 1200, 0),
            (4, "compressed", None, "git_log", 5000, 4100),
            (5, "compressed", None, "pytest", 3000, 2500),
            (6, "compressed", None, None, 700, 500),
            (7, "error_or_short", "short", None, 40, 0),
            (8, "error_or_short", "failed_command", None, 400, 0),
            (9, "under_10pct", None, "ls", 800, 30),
            (10, "already_compressed", None, None, 300, 0),
            (11, "not_a_gate", "x", None, 999, 0),
            (45, "compressed", None, "old", 100000, 90000),  # outside the 30-day window
        ]
        for days, gate, reason, pattern, tokens, removed in rows:
            conn.execute("INSERT INTO bash_coverage (timestamp, session_uuid, gate, reason, pattern, tokens, "
                         "removed_tokens) VALUES (?,?,?,?,?,?,?)",
                         (_local(now - days * DAY + 60), _lib.sid("one"), gate, reason, pattern, tokens, removed))
        conn.execute(_HOLDOUT)
        for name, arm in (("one", "control"), ("two", "treatment"), ("three", "treatment")):
            conn.execute("INSERT INTO holdout_sessions VALUES (?,?,?,?)", (_lib.sid(name), arm, 0.5, _local(now - 20 * DAY)))
        conn.commit()
    finally:
        conn.close()


def _memory(home, now):
    project = re.sub(r"[^A-Za-z0-9]", "-", str(home))
    base = f".claude/projects/{project}/memory"
    lines = ["# Memory", "", "- [Style](style.md) short answers", "- [Web](https://example.com/x.md)",
             "## Build (Set 2026-01-05, Updated 2026-02-01)", "- [Gone](references/gone.md) and [Style](./style.md)",
             "## Tools", "[a [b](notes.MD)](tools.md) trailing"]
    lines += [f"- fact {i}" for i in range(205)]
    _lib.put(home, f"{base}/MEMORY.md", "\r\n".join(lines) + "\r\n", now - 2 * DAY)
    for name in ("style.md", "tools.md", "orphan.md", "Upper.MD", ".hidden.md", "notes.txt"):
        _lib.put(home, f"{base}/{name}", "Set 2026-01-05.\n", now - 2 * DAY)


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    _memory(home, now)
    _lib.put(home, "snap/config/config.json", json.dumps({"pricing_tier": "vertex-global"}), now - DAY)
    _ledgers(home, now)
    events = _lib.events()
    for ago in (40, 47, 55, 61, 70, 82, 90, 101, 120, 150):  # fired before, silent for 30 days
        events.append({"kind": "savings", "ago": ago * DAY, "args": {
            "event_type": "delta_read", "tokens_saved": 800, "session_id": _lib.sid("three"), "model": _lib.OPUS}})
    for ago, cmd in ((DAY + 7200, "cat a.go"), (2 * DAY, "cat b.go"), (60 * DAY, "cat c.go")):
        events.append({"kind": "compression", "ago": ago, "args": {
            "feature": "bash_compress_pipeline", "original_text": "x\n" * 300, "compressed_text": "x\n",
            "session_id": _lib.sid("one"), "command_pattern": cmd}})
        events.append({"kind": "compression", "ago": ago, "args": {
            "feature": "crossturn_dedup", "original_text": "y\n" * 200, "compressed_text": "[same]",
            "session_id": _lib.sid("one"), "command_pattern": cmd}})
    events.append({"kind": "compression", "ago": 5 * DAY, "args": {
        "feature": "crossturn_dedup", "original_text": "z\n" * 200, "compressed_text": "[same]",
        "session_id": _lib.sid("two"), "command_pattern": "cat lonely.go"}})
    return {"collect": True, "events": events}


SCENARIO = {"seed": seed}

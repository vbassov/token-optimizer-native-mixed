"""savings-effect: coverage classes, TO injections and the evidence cache.

Next to the three base sessions: a long local session with counted rows, TO injections
(additionalContext list and str, a restore payload, a system message, a measure.py expand
call) and a compaction (ledger, net of overhead, verified best); a session whose ledger rows
were rebuilt from its transcript (origin transcript_backfill: the cloud bucket); a session
with only an injection (ran_unlogged); a plain session with a matching evidence cache row
(cache hit) and the base session "three" with a stale row (scanner version 3: rescanned)."""
import json
import sqlite3
from datetime import datetime

from . import _lib

DAY = _lib.DAY

_SAVINGS = ("CREATE TABLE IF NOT EXISTS savings_events (id INTEGER PRIMARY KEY AUTOINCREMENT, "
            "timestamp TEXT NOT NULL, event_type TEXT NOT NULL, tokens_saved INTEGER DEFAULT 0, "
            "cost_saved_usd REAL DEFAULT 0.0, session_id TEXT, session_uuid TEXT, detail TEXT, model TEXT, "
            "unjoinable INTEGER DEFAULT 0, origin TEXT)")
_COUNTED = ("CREATE TABLE IF NOT EXISTS counted_reread (event_key TEXT PRIMARY KEY, source TEXT, session_uuid TEXT, "
            "event_ts TEXT, event_month TEXT, tokens INTEGER DEFAULT 0, oneshot_usd REAL DEFAULT 0.0, "
            "reread_tokens INTEGER DEFAULT 0, reread_usd REAL DEFAULT 0.0, turns_counted INTEGER DEFAULT 0, "
            "transcript_mtime REAL, computed_at TEXT, pricing_detail TEXT)")
_EVIDENCE = ("CREATE TABLE IF NOT EXISTS to_session_evidence (jsonl_path TEXT PRIMARY KEY, size INTEGER, mtime REAL, "
             "scanner_version INTEGER, markers INTEGER, injections INTEGER, restore_tokens INTEGER, days_json TEXT, "
             "scanned_at TEXT)")
_COVERAGE = ("oneshot_unpriced_credit_tokens", "oneshot_unpriced_debit_tokens", "reread_unpriced_credit_tokens",
             "reread_unpriced_debit_tokens", "priced_oneshot_events", "priced_reread_turns", "oneshot_class_events",
             "oneshot_floor_events", "oneshot_floor_tokens")


def _local(epoch):
    return datetime.fromtimestamp(epoch).isoformat()


def _detail():
    detail = dict.fromkeys(_COVERAGE, 0)
    detail.update(version="9", refresh_incomplete=False, priced_oneshot_events=1, priced_reread_turns=2)
    return json.dumps(detail)


def _attachment(session, at, kind, content):
    return {"type": "attachment", "sessionId": session, "timestamp": _lib.iso(at),
            "attachment": {"type": kind, "content": content}}


def _with_extras(session, start, turns, model, extras):
    """_lib.transcript plus extra records, each inserted after the given line index."""
    lines = _lib.transcript(session, start, turns, model).splitlines(keepends=True)
    for index, record in sorted(extras, key=lambda item: -item[0]):
        lines.insert(index, json.dumps(record) + "\n")
    return "".join(lines)


def _big(session, start):
    expand = {"type": "assistant", "sessionId": session, "timestamp": _lib.iso(start + 400), "isSidechain": False,
              "requestId": "req_expand_" + session[:8],
              "message": {"id": "msg_expand_" + session[:8], "role": "assistant", "model": _lib.OPUS,
                          "usage": _lib.usage(950, 40, 9000, w5m=100),
                          "content": [{"type": "tool_use", "id": "toolu_expand_1", "name": "Bash",
                                       "input": {"command": "python3 ~/.claude/skills/token-optimizer/scripts/"
                                                            "measure.py expand ab12cd"}},
                                      {"type": "tool_use", "id": "toolu_expand_2", "name": "Bash",
                                       "input": {"command": "python3 measure.py --runtime claude expand zz9\n"}},
                                      {"type": "tool_use", "id": "toolu_other", "name": "Bash",
                                       "input": {"command": "echo measure.py expanded"}}]}}
    extras = [
        (1, _attachment(session, start + 10, "hook_additional_context",
                        ["[Token Optimizer] Context is 40% full; prefer targeted reads.", "unrelated"])),
        (4, _attachment(session, start + 200, "hook_additional_context",
                        "  [Token Optimizer] Archived the last Bash output (24,000 chars).")),
        (7, expand),
        (10, _attachment(session, start + 500, "hook_system_message", "[Token Optimizer] Saved 12k tokens.")),
        (13, _attachment(session, start + 600, "hook_additional_context",
                         "[Token Optimizer] Post-compact recovery: " + "restored decisions. " * 30)),
        (16, {"type": "system", "subtype": "compact_boundary", "sessionId": session,
              "timestamp": _lib.iso(start + 700), "content": "Conversation compacted"}),
        (40, _attachment(session, start + 1500, "hook_additional_context",
                         ["[Token Optimizer] Checkpoint saved; resume with /resume-checkpoint."])),
    ]
    return _with_extras(session, start, 24, _lib.OPUS, extras)


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    project = home / ".claude" / "projects" / _lib.PROJECT
    big, cloudy, quiet, plain = (_lib.sid(n) for n in ("effect-big", "effect-cloud", "effect-quiet", "effect-plain"))

    start = now - 2 * DAY - 7200
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{big}.jsonl", _big(big, start), start + 24 * 120)
    start = now - 4 * DAY
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{cloudy}.jsonl",
             _lib.transcript(cloudy, start, 6, _lib.SONNET), start + 6 * 120)
    start = now - 5 * DAY
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{quiet}.jsonl", _with_extras(quiet, start, 5, _lib.SONNET, [
        (2, _attachment(quiet, start + 40, "hook_additional_context", "[Token Optimizer] Warm cache kept."))]),
        start + 5 * 120)
    start = now - 6 * DAY
    text = _lib.transcript(plain, start, 4, _lib.HAIKU)
    plain_path = _lib.put(home, f".claude/projects/{_lib.PROJECT}/{plain}.jsonl", text, start + 4 * 120)

    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        conn.execute(_SAVINGS)
        conn.execute(_COUNTED)
        conn.execute(_EVIDENCE)
        conn.execute("INSERT INTO savings_events (id, timestamp, event_type, tokens_saved, cost_saved_usd, session_id, "
                     "session_uuid, detail, model, origin) VALUES (7101, ?, 'tool_archive', 2600, 0.013, ?, ?, "
                     "'replaced Bash (10,400 chars)', ?, 'transcript_backfill')",
                     (_local(now - 4 * DAY + 300), cloudy, cloudy, _lib.SONNET))
        stamp = _local(now - 3600)
        for key, session, at, tokens, oneshot, rereads, reread_usd in (
                ("se:7001", big, now - 2 * DAY - 5000, 6000, 0.03, 18000, 0.009),
                ("se:7002", big, now - 2 * DAY - 4000, 2500, 0.0125, 4000, 0.002),
                ("se:7201", cloudy, now - 4 * DAY + 400, 1800, 0.0054, 3600, 0.00108)):
            ts = _local(at)
            conn.execute("INSERT INTO counted_reread (event_key, source, session_uuid, event_ts, event_month, tokens, "
                         "oneshot_usd, reread_tokens, reread_usd, turns_counted, transcript_mtime, computed_at, "
                         "pricing_detail) VALUES (?,'se',?,?,?,?,?,?,?,3,NULL,?,?)",
                         (key, session, ts, ts[:7], tokens, oneshot, rereads, reread_usd, stamp, _detail()))
        day = datetime.fromtimestamp(now - 6 * DAY).strftime("%Y-%m-%d")
        conn.execute("INSERT INTO to_session_evidence VALUES (?,?,?,4,1,1,0,?,?)",
                     (str(plain_path), len(text.encode("utf-8")), float(start + 4 * 120),
                      json.dumps({day: [120, 360, 0, 0], "2001-01-01": [5, 5, 5, 5]}), stamp))
        conn.execute("INSERT INTO to_session_evidence VALUES (?,1,0.0,3,9,9,9,'{}',?)",
                     (str(project / f"{_lib.sid('three')}.jsonl"), stamp))
        conn.commit()
    finally:
        conn.close()
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

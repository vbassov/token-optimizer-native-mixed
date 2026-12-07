"""savings-story: since_install, the day closes and both headlines.

The first savings event (20 days ago) is the install date, so since_install covers a
21-day window. trends.db starts with earlier closes: a counted day now recounted lower
(held, still inside the seven-day hold), a day held for nine days (a recount correction), a
day closed under an older pricing version (a repricing correction), a closed day whose
source rows are gone (missing), and a since-install balance above today's figure whose
evidence lists a session that no longer exists (the balance is kept). A negative
autocompact estimate is a recorded cost. The corrections land today, so both headlines carry
the latest one."""
import json
import sqlite3
from datetime import UTC, datetime

from . import _lib

DAY = _lib.DAY

# measure._SCHEMA's statements for the tables seeded here; _init_trends_db adds the later
# columns when collect opens the database.
_SAVINGS = ("CREATE TABLE IF NOT EXISTS savings_events (id INTEGER PRIMARY KEY AUTOINCREMENT, "
            "timestamp TEXT NOT NULL, event_type TEXT NOT NULL, tokens_saved INTEGER DEFAULT 0, "
            "cost_saved_usd REAL DEFAULT 0.0, session_id TEXT, session_uuid TEXT, detail TEXT, model TEXT, "
            "unjoinable INTEGER DEFAULT 0)")
_COUNTED = ("CREATE TABLE IF NOT EXISTS counted_reread (event_key TEXT PRIMARY KEY, source TEXT, session_uuid TEXT, "
            "event_ts TEXT, event_month TEXT, tokens INTEGER DEFAULT 0, oneshot_usd REAL DEFAULT 0.0, "
            "reread_tokens INTEGER DEFAULT 0, reread_usd REAL DEFAULT 0.0, turns_counted INTEGER DEFAULT 0, "
            "transcript_mtime REAL, computed_at TEXT, pricing_detail TEXT)")
_CLOSES = ("CREATE TABLE IF NOT EXISTS counted_day_close (day TEXT PRIMARY KEY, usd REAL NOT NULL, "
           "tokens INTEGER NOT NULL, pricing_version TEXT, updated_at TEXT NOT NULL)")
_OVERALL = ("CREATE TABLE IF NOT EXISTS overall_day_close (day TEXT PRIMARY KEY, usd REAL NOT NULL, "
            "since TEXT NOT NULL, pricing_version TEXT, held_since TEXT, estimated_usd REAL, last_30d_usd REAL)")
_META = "CREATE TABLE IF NOT EXISTS token_optimizer_meta (key TEXT PRIMARY KEY, value TEXT)"
_COVERAGE = ("oneshot_unpriced_credit_tokens", "oneshot_unpriced_debit_tokens", "reread_unpriced_credit_tokens",
             "reread_unpriced_debit_tokens", "priced_oneshot_events", "priced_reread_turns", "oneshot_class_events",
             "oneshot_floor_events", "oneshot_floor_tokens")


def _local(epoch):
    return datetime.fromtimestamp(epoch).isoformat()


def _day(epoch):
    return datetime.fromtimestamp(epoch, UTC).date().isoformat()


def _detail():
    detail = dict.fromkeys(_COVERAGE, 0)
    detail.update(version="9", refresh_incomplete=False, priced_oneshot_events=1, priced_reread_turns=2)
    return json.dumps(detail)


def _ledger(home, now):
    uuid1, uuid2, uuid3 = (_lib.sid(n) for n in ("one", "two", "three"))
    first = now - 20 * DAY
    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        for sql in (_SAVINGS, _COUNTED, _CLOSES, _OVERALL, _META):
            conn.execute(sql)
        savings = [  # epoch, type, tokens, usd, session
            (first, "tool_archive", 3000, 0.015, uuid3),
            (now - 5 * DAY, "autocompact_window_estimated", 0, -0.42, uuid2),
        ]
        for at, kind, tokens, usd, session in savings:
            conn.execute("INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, "
                         "session_id, session_uuid, model) VALUES (?,?,?,?,?,?,?)",
                         (_local(at), kind, tokens, usd, session, session, _lib.OPUS))
        stamp = _local(now - 3600)
        days = {"held": now - 3 * DAY, "recount": now - 9 * DAY, "reprice": now - 12 * DAY}
        rows = [  # key, session, epoch, tokens, oneshot, rereads, reread_usd
            ("se:9101", uuid1, days["held"], 4000, 0.02, 8000, 0.0024),
            ("se:9102", uuid3, days["recount"], 2500, 0.0125, 5000, 0.0015),
            ("se:9103", uuid2, days["reprice"], 1200, 0.006, 2400, 0.00072),
        ]
        for key, session, at, tokens, oneshot, rereads, reread_usd in rows:
            ts = _local(at)
            conn.execute("INSERT INTO counted_reread (event_key, source, session_uuid, event_ts, event_month, tokens, "
                         "oneshot_usd, reread_tokens, reread_usd, turns_counted, transcript_mtime, computed_at, "
                         "pricing_detail) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
                         (key, "se", session, ts, ts[:7], tokens, oneshot, rereads, reread_usd, 2, float(at),
                          stamp, _detail()))
        gone = _day(now - 15 * DAY)
        closes = [  # day, usd, tokens, pricing_version
            (_day(days["held"]), 2.5, 12000, "9"),
            (_day(days["recount"]), 1.75, 7500, "9"),
            (_day(days["reprice"]), 0.9, 3600, "8"),
            (gone, 0.4, 900, "9"),
        ]
        for day, usd, tokens, version in closes:
            conn.execute("INSERT INTO counted_day_close (day, usd, tokens, pricing_version, updated_at) "
                         "VALUES (?,?,?,?,?)", (day, usd, tokens, version, stamp))
        held = {_day(days["recount"]): _day(now - 9 * DAY), gone: _day(now - 2 * DAY)}
        conn.execute("INSERT INTO token_optimizer_meta (key, value) VALUES (?, ?)",
                     ("counted_held_since", json.dumps(held, sort_keys=True)))
        install = _day(first)
        conn.execute("INSERT INTO overall_day_close (day, usd, since, pricing_version, held_since, estimated_usd, "
                     "last_30d_usd) VALUES (?,?,?,?,?,?,?)", (_day(now - DAY), 500.0, install, "9", None, 1.0, 2.0))
        evidence = {"since": install, "costs": {"keepwarm": 0.0, "autocompact": 0.1}, "usd": 500.0,
                    "sources": ["session:a-session-that-is-gone"]}
        conn.execute("INSERT INTO token_optimizer_meta (key, value) VALUES (?, ?)",
                     ("overall_close_evidence", json.dumps(evidence, separators=(",", ":"))))
        conn.commit()
    finally:
        conn.close()


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    _ledger(home, now)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

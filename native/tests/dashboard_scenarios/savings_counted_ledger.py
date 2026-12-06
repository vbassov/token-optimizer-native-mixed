"""savings-counted: the counted ledger with real rows.

Removal events are in trends.db before collect, so Python's own collect pass
(_update_counted_cumulative, the marker backfill) scores them against the transcripts and
writes their counted_reread rows: an archive with eleven later turns, a negative re-read,
a structure map, a measured compression and a screenshot archive (no image in the
transcript: a $0 media row). Next to them sit durable-history rows the collect pass leaves
alone or only marks incomplete: a legacy row priced on its session's recorded model mix,
an older pricing version (re-measuring), pre-ledger markers (one with an aware timestamp
inside the 30-day window), a sized media archive, a row outside the window with
write-class evidence, a row without a timestamp (the None month), a row the counted views
exclude and one whose event left the counted set (orphaned). Events without a transcript,
without a session, or logged after collect stay unmeasured (credits and a debit)."""
import json
import sqlite3
from datetime import datetime, timezone

from . import _lib

DAY = _lib.DAY

# measure._SCHEMA's statements for the three tables seeded here; _init_trends_db adds the
# later columns when collect opens the database.
_SAVINGS = ("CREATE TABLE IF NOT EXISTS savings_events (id INTEGER PRIMARY KEY AUTOINCREMENT, "
            "timestamp TEXT NOT NULL, event_type TEXT NOT NULL, tokens_saved INTEGER DEFAULT 0, "
            "cost_saved_usd REAL DEFAULT 0.0, session_id TEXT, session_uuid TEXT, detail TEXT, model TEXT, "
            "unjoinable INTEGER DEFAULT 0)")
_COMPRESSION = ("CREATE TABLE IF NOT EXISTS compression_events (id INTEGER PRIMARY KEY AUTOINCREMENT, "
                "timestamp TEXT NOT NULL, session_id TEXT, session_uuid TEXT, feature TEXT NOT NULL, "
                "command_pattern TEXT, original_tokens INTEGER DEFAULT 0, compressed_tokens INTEGER DEFAULT 0, "
                "compression_ratio REAL DEFAULT 0.0, quality_preserved INTEGER DEFAULT 1, verified INTEGER DEFAULT 0, "
                "detail TEXT, model TEXT, tier TEXT)")
_COUNTED = ("CREATE TABLE IF NOT EXISTS counted_reread (event_key TEXT PRIMARY KEY, source TEXT, session_uuid TEXT, "
            "event_ts TEXT, event_month TEXT, tokens INTEGER DEFAULT 0, oneshot_usd REAL DEFAULT 0.0, "
            "reread_tokens INTEGER DEFAULT 0, reread_usd REAL DEFAULT 0.0, turns_counted INTEGER DEFAULT 0, "
            "transcript_mtime REAL, computed_at TEXT, pricing_detail TEXT)")
_COVERAGE = ("oneshot_unpriced_credit_tokens", "oneshot_unpriced_debit_tokens", "reread_unpriced_credit_tokens",
             "reread_unpriced_debit_tokens", "priced_oneshot_events", "priced_reread_turns", "oneshot_class_events",
             "oneshot_floor_events", "oneshot_floor_tokens")


def _local(epoch):
    """Savings events carry naive local ISO timestamps."""
    return datetime.fromtimestamp(epoch).isoformat()


def _detail(version="9", **extra):
    detail = dict.fromkeys(_COVERAGE, 0)
    detail.update(version=version, refresh_incomplete=False, **extra)
    return json.dumps(detail)


def _ledger(home, now):
    one, two, three = (now - age * DAY - 3600 for age in (1, 3, 9))  # session starts, as _lib.sessions
    uuid1, uuid2, uuid3, ghost = (_lib.sid(n) for n in ("one", "two", "three", "ghost"))
    fixture = "test-session-fixture"
    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        conn.execute(_SAVINGS)
        conn.execute(_COMPRESSION)
        conn.execute(_COUNTED)
        savings = [  # id, epoch, type, tokens, usd, session, detail, model
            (1, three + 2 * 120 + 75, "tool_archive", 6000, 0.03, uuid3, "replaced Bash (24,000 chars)", _lib.OPUS),
            (2, two + 130, "delta_read_reread", 900, 0.0, uuid2, "reread src/a.go", _lib.SONNET),
            (3, one + 4 * 120 + 75, "structure_map", 2500, 0.0125, uuid1, "map of src/", _lib.OPUS),
            (4, now - 2 * DAY, "tool_archive", 1800, 0.009, None, "replaced Read (7,200 chars)", _lib.OPUS),
            (5, now - 40 * DAY, "tool_archive", 2200, 0.011, ghost, "replaced Grep (8,800 chars)", _lib.OPUS),
            (6, one + 5 * 120 + 75, "checkpoint_restore", 4000, 0.02, uuid1, "restored", _lib.OPUS),
            (7, now - 6 * DAY, "tool_archive", 1200, 0.006, fixture, "replaced Bash (4,800 chars)", _lib.OPUS),
            (8, one + 2 * 120 + 80, "tool_archive", 5000, 0.025, uuid1,
             "replaced mcp__claude-in-chrome__computer (20,000 chars)", _lib.OPUS),
        ]
        for rid, at, kind, tokens, usd, session, detail, model in savings:
            conn.execute("INSERT INTO savings_events (id, timestamp, event_type, tokens_saved, cost_saved_usd, "
                         "session_id, session_uuid, detail, model) VALUES (?,?,?,?,?,?,?,?,?)",
                         (rid, _local(at), kind, tokens, usd, session, session, detail, model))
        conn.execute("INSERT INTO compression_events (id, timestamp, session_id, session_uuid, feature, command_pattern, "
                     "original_tokens, compressed_tokens, compression_ratio, quality_preserved, verified, detail, model) "
                     "VALUES (1,?,?,?,'bash_compress','go build',4000,400,0.9,1,1,'build output',?)",
                     (_local(one + 120 + 75), uuid1, uuid1, _lib.OPUS))
        stamp = _local(now - 3600)
        rows = [  # key, source, session, event_ts, tokens, oneshot, rereads, reread_usd, turns, mtime, detail
            ("se:9001", "se", uuid2, _local(two + 200), 3000, 0.0, 12000, 0.0, 4, None, None),
            ("se:9002", "se", ghost, _local(now - 5 * DAY), -500, -0.0025, -1500, -0.00045, 3,
             float(now - 5 * DAY), _detail("8", priced_oneshot_events=1, priced_reread_turns=3)),
            ("mk:pre-era-session:0", "mk", "pre-era-session", "2026-03-10T10:00:00", 3100, 0.0155, 9300, 0.00279, 3,
             None, _detail(magnitude_basis="estimated_marker", priced_oneshot_events=1, priced_reread_turns=3)),
            ("mk:pre-era-other:1", "mk", "pre-era-other",
             datetime.fromtimestamp(now - 4 * DAY, timezone.utc).isoformat(), 1200, 0.006, 2400, 0.00072, 2,
             None, _detail(magnitude_basis="sized_marker", priced_oneshot_events=1, priced_reread_turns=2)),
            ("md:9003", "md", uuid1, _local(one + 300), 1500, 0.0075, 0, 0.0, 0, float(one + 8 * 120),
             _detail(magnitude_basis="media_image_net", priced_oneshot_events=1, oneshot_floor_events=1,
                     oneshot_floor_tokens=1500)),
            ("ce:9004", "ce", uuid3, _local(now - 50 * DAY), 1000, 0.00625, 3000, 0.00715, 3, float(now - 49 * DAY),
             _detail(reread_miss_turns=1, reread_miss_premium_usd=0.00525, oneshot_class_events=1,
                     oneshot_class_premium_usd=0.00125, priced_oneshot_events=1, priced_reread_turns=3)),
            ("se:9005", "se", uuid3, None, 700, 0.0035, 0, 0.0, 0, None, _detail(priced_oneshot_events=1)),
            ("se:6", "se", uuid1, _local(one + 5 * 120 + 75), 4000, 0.02, 8000, 0.0024, 2, float(one + 8 * 120),
             _detail(priced_oneshot_events=1, priced_reread_turns=2)),
            ("se:7", "se", fixture, _local(now - 6 * DAY), 1200, 0.006, 2400, 0.00072, 2, float(now - 6 * DAY),
             _detail(priced_oneshot_events=1, priced_reread_turns=2)),
        ]
        for key, source, session, ts, tokens, oneshot, rereads, reread_usd, turns, mtime, detail in rows:
            conn.execute("INSERT INTO counted_reread (event_key, source, session_uuid, event_ts, event_month, tokens, "
                         "oneshot_usd, reread_tokens, reread_usd, turns_counted, transcript_mtime, computed_at, "
                         "pricing_detail) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
                         (key, source, session, ts, ts[:7] if ts else None, tokens, oneshot, rereads, reread_usd,
                          turns, mtime, stamp, detail))
        conn.commit()
    finally:
        conn.close()


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    _ledger(home, now)
    events = _lib.events()
    events.append({"kind": "savings", "ago": 2 * DAY, "args": {
        "event_type": "tool_archive_reexpand", "tokens_saved": 650, "session_id": _lib.sid("two"),
        "model": _lib.SONNET}})
    return {"collect": True, "events": events}


SCENARIO = {"seed": seed}

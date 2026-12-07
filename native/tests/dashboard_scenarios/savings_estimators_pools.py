"""savings-estimators: rows that reach every estimated pool of the merged savings view.

Eight sessions (one dispatches a sub-agent) give the cohorts: four carry checkpoint_restore /
tool_archive rows (handover and retrieval cohorts), six fired a quality nudge and three of
those heeded it. Loop-detection rows carry `count=N` details. The summary pops setup, hint,
steer, checkpoint, autocompact and nudge-followed rows and a measured verbosity steer. Mod
fresh receipts and mod compaction observations (one with its receipt) sit in their tables.
The keep-warm ledger holds outcome pings, a claimed and an orphaned firing, a priced-by-prefix
ping, manual mod pings (one cancelled) and an unbooked realized marker; no armed records, so
the booking step has nothing to do. Cold-guard markers hold a priced fresh start, an unpriced
one (no handover), a repeat of the first target, a block before the window and a warn."""
import hashlib
import json
import sqlite3
from datetime import datetime

from . import _lib

DAY = _lib.DAY

# measure._SCHEMA's statements for the tables seeded here; _init_trends_db adds the later
# columns when collect opens the database.
_SAVINGS = ("CREATE TABLE IF NOT EXISTS savings_events (id INTEGER PRIMARY KEY AUTOINCREMENT, "
            "timestamp TEXT NOT NULL, event_type TEXT NOT NULL, tokens_saved INTEGER DEFAULT 0, "
            "cost_saved_usd REAL DEFAULT 0.0, session_id TEXT, session_uuid TEXT, detail TEXT, model TEXT, "
            "unjoinable INTEGER DEFAULT 0)")
_COMPRESSION = ("CREATE TABLE IF NOT EXISTS compression_events (id INTEGER PRIMARY KEY AUTOINCREMENT, "
                "timestamp TEXT NOT NULL, session_id TEXT, session_uuid TEXT, feature TEXT NOT NULL, "
                "command_pattern TEXT, original_tokens INTEGER DEFAULT 0, compressed_tokens INTEGER DEFAULT 0, "
                "compression_ratio REAL DEFAULT 0.0, quality_preserved INTEGER DEFAULT 1, verified INTEGER DEFAULT 0, "
                "detail TEXT, model TEXT, tier TEXT)")
# mod_fresh_booking / mod_compaction_booking's tables.
_MOD_FRESH = ("CREATE TABLE IF NOT EXISTS mod_fresh_receipts (action_id TEXT PRIMARY KEY, "
              "session_uuid TEXT NOT NULL UNIQUE, timestamp TEXT NOT NULL, dropped_tokens INTEGER, "
              "prior_turns INTEGER, estimated_turns REAL, estimated_usd REAL, cohort_size INTEGER NOT NULL, "
              "model TEXT, detail TEXT NOT NULL)")
_MOD_RECEIPTS = ("CREATE TABLE IF NOT EXISTS mod_action_receipts (action_id TEXT PRIMARY KEY, "
                 "session_uuid TEXT NOT NULL, compaction_id TEXT NOT NULL, compression_event_id INTEGER NOT NULL, "
                 "cost_event_id INTEGER NOT NULL, action TEXT NOT NULL, ttl_kind TEXT, "
                 "UNIQUE(session_uuid, compaction_id))")
_MOD_OBS = ("CREATE TABLE IF NOT EXISTS mod_action_observations (action_id TEXT PRIMARY KEY, "
            "session_uuid TEXT NOT NULL, action TEXT NOT NULL, timestamp TEXT NOT NULL, reason TEXT NOT NULL)")

_NAMES = ("c1", "c2", "c3", "c4", "c5", "c6", "c7", "c8")


def _local(epoch):
    """Savings and compression rows carry naive local ISO timestamps."""
    return datetime.fromtimestamp(epoch).isoformat()


def _sessions(home, now):
    project = f".claude/projects/{_lib.PROJECT}"
    for n, name in enumerate(_NAMES):
        sid = _lib.sid(name)
        start = now - (n + 1) * DAY - 3600
        turns = 4 + 2 * n
        text = _lib.transcript(sid, start, turns, _lib.SONNET if n % 2 else _lib.OPUS)
        if name == "c2":  # two sub-agent dispatches
            text = text.replace('"name": "Bash"', '"name": "Agent"')
        _lib.put(home, f"{project}/{sid}.jsonl", text, start + turns * 120)


def _ledger(home, now):
    ids = [_lib.sid(n) for n in _NAMES]
    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        for statement in (_SAVINGS, _COMPRESSION, _MOD_FRESH, _MOD_RECEIPTS, _MOD_OBS):
            conn.execute(statement)
        savings = [  # age (days), type, tokens, usd, session, detail, model
            (1, "checkpoint_restore", 0, 0.0, ids[0], "restored", _lib.OPUS),
            (2, "checkpoint_restore", 0, 0.0, ids[1], "restored", _lib.SONNET),
            (3, "tool_archive", 4000, 0.02, ids[2], "replaced Bash (16,000 chars)", _lib.OPUS),
            (4, "checkpoint_restore", 0, 0.0, ids[3], "restored", _lib.SONNET),
            (5, "setup_optimization", 9000, 0.045, ids[4], "trimmed CLAUDE.md", _lib.OPUS),
            (2, "hint_followed", 2000, 0.006, ids[1], "hint src/b.go", _lib.SONNET),
            (3, "verbosity_steer", 300, 0.0045, ids[2], "concise nudge", _lib.OPUS),
            (3, "verbosity_steer_measured", 450, 0.0068, ids[2], "measured steer", _lib.OPUS),
            (6, "autocompact_window_estimated", 1800, 0.009, ids[5], "earlier compact", _lib.SONNET),
            (4, "nudge_followed", 2500, 0.0125, ids[3], "nudge_id=7", _lib.SONNET),
        ]
        for age, kind, tokens, usd, session, detail, model in savings:
            conn.execute("INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, "
                         "session_id, session_uuid, detail, model) VALUES (?,?,?,?,?,?,?,?)",
                         (_local(now - age * DAY), kind, tokens, usd, session, session, detail, model))
        compression = [  # age, session, feature, original, compressed, verified, detail
            (1, ids[0], "loop_detection", 1500, 4, 0, "Bash loop count=4"),
            (2, ids[1], "loop_detection", 2600, 4, 0, "Read loop count=7 of src/a.go"),
            (3, ids[2], "loop_detection", 900, 4, 0, "no repetition count here"),
            (2, ids[0], "quality_nudge", 0, 0, 1, "nudge"),
            (3, ids[1], "quality_nudge", 0, 0, 1, "nudge"),
            (4, ids[2], "quality_nudge", 0, 0, 1, "nudge"),
            (5, ids[3], "quality_nudge", 0, 0, 0, "nudge"),
            (6, ids[4], "quality_nudge", 0, 0, 0, "nudge"),
            (7, ids[5], "quality_nudge", 0, 0, 0, "nudge"),
        ]
        for age, session, feature, original, compressed, verified, detail in compression:
            conn.execute("INSERT INTO compression_events (timestamp, session_id, session_uuid, feature, "
                         "command_pattern, original_tokens, compressed_tokens, compression_ratio, quality_preserved, "
                         "verified, detail, model, tier) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
                         (_local(now - age * DAY - 600), session, session, feature, "cmd", original, compressed,
                          round(1 - compressed / max(original, 1), 4), 1, verified, detail, _lib.OPUS, None))
        for n, (age, usd) in enumerate(((2, 0.031), (5, None), (40, 0.5))):
            conn.execute("INSERT INTO mod_fresh_receipts VALUES (?,?,?,?,?,?,?,?,?,?)",
                         (f"fresh-{n}", ids[n], _local(now - age * DAY), 90000, 12, 3.5, usd, 20, _lib.OPUS, "fresh"))
        for n, age in enumerate((1, 3, 50)):
            conn.execute("INSERT INTO mod_action_observations VALUES (?,?,?,?,?)",
                         (f"act-{n}", ids[n], "compact", _local(now - age * DAY), "observed"))
        conn.execute("INSERT INTO mod_action_receipts VALUES (?,?,?,?,?,?,?)",
                     ("act-0", ids[0], "cmp-0", 1, 2, "compact", "1h"))
        conn.commit()
    finally:
        conn.close()


def _keepwarm(home, now):
    a, b = _lib.sid("c1"), _lib.sid("c2")
    rows = [
        {"ts": now - 2 * DAY - 5, "status": "firing", "session_id": a, "action_id": "a1", "est_cost_usd": 0.004,
         "source": "keepwarm-headless", "action": "warm", "auto": True},
        {"ts": now - 2 * DAY, "status": "ok", "session_id": a, "action_id": "a1", "cost_usd": 0.0041,
         "source": "keepwarm-headless", "action": "warm", "auto": True, "proof": True, "pause_key": f"{a}|1"},
        {"ts": now - DAY, "status": "firing", "session_id": b, "action_id": "a2", "est_cost_usd": 0.003},
        {"ts": now - 3 * DAY, "status": "ok", "session_id": b, "prefix_proxy": 50000, "model": _lib.SONNET,
         "cost_usd": 0},
        {"ts": now - DAY, "status": "ok", "session_id": a, "action_id": "m1", "cost_usd": 0.002,
         "source": "claude-code-mod", "action": "warm", "auto": False},
        {"ts": now - DAY + 9, "status": "firing", "session_id": a, "action_id": "m2", "est_cost_usd": 0.002,
         "source": "claude-code-mod", "action": "warm"},
        {"ts": now - DAY + 10, "status": "cancelled", "session_id": a, "action_id": "m2",
         "source": "claude-code-mod", "action": "warm"},
        {"ts": now - 40 * DAY, "status": "ok", "session_id": a, "action_id": "old", "cost_usd": 0.5},
        {"ts": now - DAY, "status": "realized", "session_id": a, "pause_key": "never-booked|1", "realized_usd": 0.4},
    ]
    _lib.put(home, "snap/keepwarm_ledger.jsonl", "".join(json.dumps(r) + "\n" for r in rows), now - DAY)


def _cold_guard(home, now):
    def marker(session, **state):
        name = hashlib.sha256(session.encode("utf-8")).hexdigest() + ".json"
        _lib.put(home, f"snap/cold-guard/{name}", json.dumps(state, separators=(",", ":")), now - DAY)

    fingerprint = "0123456789abcdef" * 2 + ":" + "ab" * 32
    old, new, other = _lib.sid("c7"), _lib.sid("c8"), _lib.sid("c6")
    handover = {"model": _lib.SONNET, "context": 42000, "write_1h": 0, "write_5m": 38000, "write_unknown": 0}
    priced = {"gap_key": "g1", "told_at": now - 2 * DAY + 0.5, "kind": "block", "context": 420000,
              "model": _lib.OPUS, "ttl": "1h", "session_id": old, "project_id": "p" * 64,
              "prompt_fingerprint": fingerprint, "choice": "fresh", "fresh_session_id": new, "handover": handover}
    repeat = dict(priced, told_at=now - 3 * DAY, gap_key="g0")
    early = dict(priced, told_at=now - 45 * DAY, gap_key="g-1", fresh_session_id=other)
    marker(old, **dict(priced, previous_blocks=[repeat, early]))
    unpriced = {"gap_key": "g2", "told_at": now - DAY, "kind": "block", "context": 380000, "model": _lib.SONNET,
                "ttl": "5m", "session_id": other, "project_id": "p" * 64, "prompt_fingerprint": fingerprint,
                "choice": "fresh", "fresh_session_id": _lib.sid("c5")}
    marker(other, **unpriced)
    marker(_lib.sid("c4"), gap_key="g3", told_at=now - DAY, kind="warn", context=310000, model=_lib.OPUS,
           ttl="5m", session_id=_lib.sid("c4"), project_id="p" * 64)


def seed(home, now):
    _lib.setup(home, now)
    _sessions(home, now)
    _ledger(home, now)
    _keepwarm(home, now)
    _cold_guard(home, now)
    return {"collect": True, "events": []}


SCENARIO = {"seed": seed}

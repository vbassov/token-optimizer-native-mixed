"""savings-core: the merged savings view with real savings and compression rows.

Seeded in trends.db before collect: archive credits with a Bash re-expand (split out by
the detail) and a Read re-expand (netted against tool_archive), a delta read with its
re-read debit, an expand round trip, the relocated estimates (setup, MCP cap, hint, steer,
code-map lookup, a zero-token checkpoint restore), a structure map, a refetch block and a
custom event type (title-case label). Compression rows cover a known model, an "unknown"
stamp priced on its session's own mix, an unknown generation and a stampless expansion
(unpriced credit and debit), the delta-read re-read fold, a mod clean-up ($0), and rows the
summary or the merge leave out (quality nudge, opportunity tier, a non-v5 feature). Full
Bash fetches (one from a fixture session) sit next to a legacy Bash re-expand whose archive
file proves it was whole. One session rewrites files with Write (output waste) and one
idles past the cache TTL."""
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
# savings_story.record_full_bash_fetch's table.
_FETCHES = ("CREATE TABLE IF NOT EXISTS archive_full_fetches (timestamp TEXT NOT NULL, session_id TEXT NOT NULL, "
            "tool_use_id TEXT NOT NULL, tokens INTEGER NOT NULL)")
_BASH_KEY = "0123456789abcdef"


def _local(epoch):
    """Savings events carry naive local ISO timestamps."""
    return datetime.fromtimestamp(epoch).isoformat()


def _sessions(home, now):
    project = f".claude/projects/{_lib.PROJECT}"
    for name, age, turns, model in (("one", 1, 8, _lib.OPUS), ("two", 3, 5, _lib.SONNET), ("three", 9, 14, _lib.OPUS)):
        sid = _lib.sid(name)
        start = now - age * DAY - 3600
        text = _lib.transcript(sid, start, turns, model)
        if name == "three":  # four full-file rewrites: one avoidable Write
            text = text.replace('"name": "Edit"', '"name": "Write"')
        _lib.put(home, f"{project}/{sid}.jsonl", text, start + turns * 120)
    sid = _lib.sid("gap")
    start = now - 5 * DAY
    later = _lib.transcript(sid, start + 3 * 3600, 3).replace(f"toolu_{sid[:8]}_0_", f"toolu_{sid[:8]}_0_b")
    _lib.put(home, f"{project}/{sid}.jsonl", _lib.transcript(sid, start, 3) + later, start + 3 * 3600 + 360)


def _ledger(home, now):
    one, two, three = (_lib.sid(n) for n in ("one", "two", "three"))
    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        conn.execute(_SAVINGS)
        conn.execute(_COMPRESSION)
        conn.execute(_FETCHES)
        savings = [  # age (days), type, tokens, usd, session, detail, model
            (9, "tool_archive", 6000, 0.03, three, "replaced Bash (24,000 chars)", _lib.OPUS),
            (2, "tool_archive_reexpand", 800, 0.004, one, f"{_BASH_KEY} (Bash) re-expanded", _lib.OPUS),
            (2, "tool_archive_reexpand", 500, 0.0025, one, "toolu_read01 (Read) re-expanded", _lib.OPUS),
            (3, "delta_read", 3000, 0.009, two, "src/a.go", _lib.SONNET),
            (3, "delta_read_reread", 700, 0.0021, two, "reread src/a.go", _lib.SONNET),
            (1, "expand_round_trip", 400, 0.0002, one, f"toolu_x (tool_archive) model={_lib.OPUS}", _lib.OPUS),
            (1, "expand_round_trip", 0, 0.0, one, "toolu_y (tool_archive) round_trip_unknown", None),
            (8, "setup_optimization", 9000, 0.045, three, "trimmed CLAUDE.md", _lib.OPUS),
            (4, "mcp_cap", 1500, 0.0075, two, "mcp output at cap", _lib.SONNET),
            (4, "hint_followed", 2000, 0.006, two, "hint src/b.go", _lib.SONNET),
            (5, "verbosity_steer", 300, 0.0045, two, "concise nudge", _lib.SONNET),
            (6, "codemap_lookup", 1200, 0.006, three, "lookup Parse", _lib.OPUS),
            (6, "checkpoint_restore", 0, 0.0, three, "restored", _lib.OPUS),
            (1, "structure_map", 2500, 0.0125, one, "map of src/", _lib.OPUS),
            (1, "tool_archive_refetch_block", 700, 0.0035, one, "refetch answered", _lib.OPUS),
            (7, "my_custom_thing", 100, 0.0005, three, "custom", _lib.OPUS),
            (45, "tool_archive", 9999, 0.05, three, "outside the window", _lib.OPUS),
        ]
        for age, kind, tokens, usd, session, detail, model in savings:
            conn.execute("INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, "
                         "session_id, session_uuid, detail, model) VALUES (?,?,?,?,?,?,?,?)",
                         (_local(now - age * DAY), kind, tokens, usd, session, session, detail, model))
        compression = [  # age, session, feature, original, compressed, quality, verified, model, tier
            (1, one, "bash_compress_git", 5000, 1000, 1, 1, _lib.OPUS, None),
            (2, one, "bash_compress_git", 3000, 600, 0, 1, "unknown", "measured"),
            (3, two, "delta_read", 4000, 500, 1, 0, _lib.SONNET, "measured"),
            (3, two, "delta_read_reread", 100, 600, 1, 0, _lib.SONNET, None),
            (4, two, "mod_clean", 2000, 1500, 1, 1, _lib.SONNET, None),
            (5, None, "crossturn_dedup", 900, 100, 1, 1, "claude-opus-9-9", None),
            (5, None, "bash_compress_npm", 200, 700, 1, 0, None, None),
            (2, one, "quality_nudge", 0, 0, 1, 0, _lib.OPUS, None),
            (2, one, "bash_compress_pytest", 800, 100, 1, 1, _lib.OPUS, "opportunity"),
            (2, one, "loop_detection", 1500, 0, 1, 0, _lib.OPUS, None),
        ]
        for age, session, feature, original, compressed, quality, verified, model, tier in compression:
            conn.execute("INSERT INTO compression_events (timestamp, session_id, session_uuid, feature, "
                         "command_pattern, original_tokens, compressed_tokens, compression_ratio, quality_preserved, "
                         "verified, detail, model, tier) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
                         (_local(now - age * DAY - 600), session, session, feature, "cmd", original, compressed,
                          round(1 - compressed / max(original, 1), 4), quality, verified, "", model, tier))
        for age, session, key, tokens in ((1, one, _BASH_KEY, 2500), (1.5, one, "toolu_fetch2", 1800),
                                          (2, "test-session-fixture", "toolu_fx", 999)):
            conn.execute("INSERT INTO archive_full_fetches VALUES (?, ?, ?, ?)",
                         (_local(now - age * DAY), session, key, tokens))
        conn.commit()
    finally:
        conn.close()
    _lib.put(home, f"snap/tool-archive/{one}/{_BASH_KEY}.json",
             json.dumps({"tool_name": "Bash", "truncated": False, "content": "ok\n"}), now - 2 * DAY)


def seed(home, now):
    _lib.setup(home, now)
    _sessions(home, now)
    _ledger(home, now)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

"""A holdout with both arms past MIN_SESSIONS: the bootstrap and Wilson intervals
(random.Random(1729), NormalDist.inv_cdf) of holdout_report.collect."""
import sqlite3
from datetime import datetime

from . import _lib

ARMS = 32  # sessions per arm; MIN_SESSIONS is 30


def seed(home, now):
    _lib.setup(home, now)
    names = []
    for i in range(2 * ARMS):
        name = f"holdout-{i}"
        start = now - (1 + i % 20) * _lib.DAY - 3600 - i * 600
        turns = 10 + (i * 7) % 9  # 10..18 API calls, all past MIN_CALLS
        _lib.put(home, f".claude/projects/{_lib.PROJECT}/{_lib.sid(name)}.jsonl",
                 _lib.transcript(_lib.sid(name), start, turns, (_lib.OPUS, _lib.SONNET)[i % 2]), start + turns * 120)
        names.append(name)
    # One short session per arm stays below MIN_CALLS and must not count.
    for name in ("short-a", "short-b"):
        start = now - 2 * _lib.DAY
        _lib.put(home, f".claude/projects/{_lib.PROJECT}/{_lib.sid(name)}.jsonl",
                 _lib.transcript(_lib.sid(name), start, 4), start + 600)
    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))
    try:
        conn.execute("CREATE TABLE IF NOT EXISTS holdout_sessions (session_uuid TEXT PRIMARY KEY, arm TEXT NOT NULL, "
                     "share REAL NOT NULL, assigned_at TEXT NOT NULL)")
        at = datetime.fromtimestamp(now - 25 * _lib.DAY).isoformat()
        for i, name in enumerate(names + ["short-a", "short-b"]):
            conn.execute("INSERT INTO holdout_sessions VALUES (?,?,?,?)",
                         (_lib.sid(name), ("control", "treatment")[i % 2], 0.5, at))
        conn.commit()
    finally:
        conn.close()
    events = [{"kind": "savings", "ago": (1 + i % 20) * _lib.DAY, "args": {
        "event_type": "tool_archive_reexpand", "tokens_saved": 0, "session_id": _lib.sid(names[i]), "model": _lib.OPUS}}
        for i in range(0, 2 * ARMS, 5)]
    return {"collect": True, "events": events}


SCENARIO = {"seed": seed}

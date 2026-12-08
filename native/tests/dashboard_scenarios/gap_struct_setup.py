"""structural_report.compute with an observed skill-list budget drop (setup_budget_monitor.evaluate)
and an owner-confirmed connector disconnect (setup_connector_ledger.measured_values): both are
measured on transcripts (setup_attachment_counter.measure) with no trim in the ledger, so the
structural detail carries only budget_observed / connector_observed and their baseline date."""
import json
import sqlite3
from datetime import datetime, timezone

from . import _lib

DAY = _lib.DAY
_BUDGET = ("CREATE TABLE IF NOT EXISTS setup_budget_observations (event_id TEXT PRIMARY KEY, "
           "session_id TEXT NOT NULL, project TEXT NOT NULL, transcript_path TEXT NOT NULL, budget INTEGER, "
           "observed_at TEXT NOT NULL)")
_CONNECTOR = ("CREATE TABLE IF NOT EXISTS setup_connector_actions (action_id TEXT PRIMARY KEY, "
              "project TEXT NOT NULL, component TEXT NOT NULL, changed_at TEXT NOT NULL, "
              "before_transcript TEXT NOT NULL, targets_json TEXT NOT NULL, origin TEXT NOT NULL)")


def _utc(epoch):
    return datetime.fromtimestamp(epoch, timezone.utc).isoformat()


def _row(session, at, kind, **extra):
    return json.dumps(dict({"type": kind, "sessionId": session, "timestamp": _lib.iso(at),
                            "isSidechain": False}, **extra)) + "\n"


def _calls(session, start, n, tag):
    lines = []
    for i in range(n):
        at = start + i * 90
        lines.append(_row(session, at, "user", message={"role": "user", "content": f"step {i}"}))
        lines.append(_row(session, at + 30, "assistant", requestId=f"req_{tag}_{i}", message={
            "id": f"msg_{tag}_{i}", "role": "assistant", "model": _lib.OPUS,
            "usage": _lib.usage(800, 90, 30000 + 500 * i, w5m=300 if i == 0 else 0),
            "content": [{"type": "text", "text": "ok"}]}))
    return "".join(lines)


def _listing(session, at, chars):
    return _row(session, at, "attachment", attachment={"type": "skill_listing", "isInitial": True,
                                                       "content": ("- skill: does a thing well\n" * 200)[:chars]})


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    project = _lib.PROJECT
    # skill-list budget lowered four days ago
    before_s, after_s = _lib.sid("budget-before"), _lib.sid("budget-after")
    drop = now - 4 * DAY
    before = _lib.put(home, "setup/budget-before.jsonl",
                      _listing(before_s, drop - DAY, 4000) + _calls(before_s, drop - DAY + 60, 2, "bb"), drop - DAY + 400)
    after = _lib.put(home, "setup/budget-after.jsonl",
                     _calls(after_s, drop - 600, 1, "ba0") + _listing(after_s, drop + 60, 1200)
                     + _calls(after_s, drop + 120, 4, "ba"), drop + 600)
    # connector disconnected two days ago: the receiving session is collected under the project
    conn_before, conn_after = _lib.sid("conn-before"), _lib.sid("conn-after")
    changed = now - 2 * DAY
    delta = {"type": "deferred_tools_delta", "addedNames": ["mcp__docs__search", "mcp__docs__fetch"],
             "addedLines": ["mcp__docs__search: search the documentation index " * 6,
                            "mcp__docs__fetch: fetch one documentation page " * 5], "removedNames": []}
    cbefore = _lib.put(home, "setup/conn-before.jsonl",
                       _row(conn_before, changed - DAY, "attachment", attachment=delta)
                       + _calls(conn_before, changed - DAY + 60, 1, "cb"), changed - DAY + 200)
    later = {"type": "deferred_tools_delta", "addedNames": ["mcp__docs__fetch"],
             "addedLines": ["mcp__docs__fetch: fetch one documentation page " * 5],
             "removedNames": ["mcp__docs__search"]}
    _lib.put(home, f".claude/projects/{project}/{conn_after}.jsonl",
             _row(conn_after, changed + 60, "attachment", attachment=later) + _calls(conn_after, changed + 120, 5, "ca"),
             changed + 700)
    rows = [("bs1", str(before), 20000, _utc(drop - DAY)), ("bs2", str(after), 6000, _utc(drop)),
            ("bs3", str(after), 6000, _utc(drop + 300))]
    (home / "snap").mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(str(home / "snap" / "trends.db"))  # collect migrates the rest in
    try:
        conn.execute(_BUDGET)
        for i, (sid, path, budget, at) in enumerate(rows):
            conn.execute("INSERT INTO setup_budget_observations VALUES (?,?,?,?,?,?)",
                         (f"ev{i}", sid, project, path, budget, at))
        conn.execute(_CONNECTOR)
        conn.execute("INSERT INTO setup_connector_actions VALUES (?,?,?,?,?,?,?)",
                     ("act-1", project, "deferred_tools_delta", _utc(changed), str(cbefore),
                      json.dumps(["mcp__docs__search"], separators=(",", ":")), "owner_confirmed"))
        conn.commit()
    finally:
        conn.close()
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}

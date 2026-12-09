"""A/B check: `measure.py expand` against `toidx expand`.

Each scenario seeds a private home twice at the same path, runs the Python
command on one and the native command on the other, and compares stdout,
stderr, the exit code and the database rows the read leaves behind. A native
run that fell back to Python fails the scenario unless it allows that.

Usage: python native/tests/hook_equivalence_expand.py <path to toidx.exe>
"""

import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
SCRIPTS = ROOT / "skills" / "token-optimizer" / "scripts"
SID = "11111111-2222-3333-4444-555555555555"
KEY = "toolu_expand0001"

LINES = "".join(f"line {i}: {'needle' if i % 7 == 0 else 'hay'} value\n" for i in range(1, 121))
UNICODE = "héllo 🌍\r\nzweite Zeile — ünïcode\nthird\tline\n" * 40
LONG_LINE = "x" * 20000 + " needle " + "y" * 20000

ROWS = {
    "savings_events": "event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, detail, model, unjoinable, origin",
    "archive_full_fetches": "session_id, tool_use_id, tokens",
    "mcp_archive_expand_calls": "session, archive_id",
}


def base_env(home):
    env = {k: v for k, v in os.environ.items() if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}
    env.update(USERPROFILE=str(home), HOME=str(home), CLAUDE_MODEL="claude-sonnet-5-5",
               TOKEN_OPTIMIZER_NO_PROC_SCAN="1", TOKEN_OPTIMIZER_PYTHON=sys.executable)
    return env


def python_do(env, code):
    p = subprocess.run([sys.executable, "-c", "import sys; sys.path.insert(0, sys.argv[1]); " + code, str(SCRIPTS)],
                       env=env, capture_output=True, timeout=180)
    if p.returncode:
        raise RuntimeError("seeding failed:\n" + p.stderr.decode("utf-8", "replace")[-1500:])


# ---- seeding ---------------------------------------------------------------------------

def entry(response, tool="Bash", key=KEY, **extra):
    data = {"tool_name": tool, "tool_use_id": key, "args_hash": None, "chars": len(response),
            "original_chars": len(response), "tokens_est": len(response) // 4, "truncated": False,
            "timestamp": "2026-12-01T10:20:30.123456+00:00", "archived_from": "compress_with_preservation",
            "response": response}
    data.update(extra)
    return data


def write_archive(snap, entries, sid=SID):
    d = snap / "tool-archive" / sid
    d.mkdir(parents=True, exist_ok=True)
    manifest = []
    for e in entries:
        (d / (e["tool_use_id"] + ".json")).write_text(json.dumps(e), encoding="utf-8")
        manifest.append(json.dumps({k: v for k, v in e.items() if k != "response"}))
    manifest.append("not json")
    (d / "manifest.jsonl").write_text("\n".join(manifest) + "\n", encoding="utf-8")


def sql(snap, statements):
    conn = sqlite3.connect(snap / "trends.db")
    with conn:
        for statement in statements:
            conn.execute(*statement) if isinstance(statement, tuple) else conn.execute(statement)
    conn.close()


def one(response, **kw):
    def seed(home, snap, env):
        write_archive(snap, [entry(response, **kw)])
    return seed


def prior(*details):
    def seed(home, snap, env):
        write_archive(snap, [entry(LINES)])
        sql(snap, [("INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id,"
                    " detail) VALUES ('2026-12-01T00:00:00', 'tool_archive_reexpand', 5, 0, ?, ?)", (SID, d))
                   for d in details])
    return seed


def tripwire(home, snap, env):
    write_archive(snap, [entry(LINES, tool="mcp__srv__fetch")])
    python_do(env, "import measure; from _measure import mcp_archive_tripwire as m;"
                   f" m.record(measure.TRENDS_DB, 'mcp__srv__fetch', '{SID}', '{KEY}', 100)")


def transcript_model(home, snap, env):
    write_archive(snap, [entry(LINES)])
    proj = home / ".claude" / "projects" / "proj"
    proj.mkdir(parents=True)
    (proj / f"{SID}.jsonl").write_text(json.dumps({"type": "assistant", "timestamp": "2026-12-01T10:00:00Z",
        "message": {"id": "m", "model": "claude-opus-5-5", "content": [],
                    "usage": {"input_tokens": 10, "output_tokens": 5}}}) + "\n", encoding="utf-8")


def several(home, snap, env):
    write_archive(snap, [entry(LINES), entry("short", tool="Read", key="toolu_expand0002", chars=5)])
    write_archive(snap, [entry(UNICODE, key="toolu_expand0003")], sid="Another-session")


def broken(home, snap, env):
    write_archive(snap, [entry("")])


def nothing(home, snap, env):
    pass


def searchable(home, snap, env):
    rows = [("toolu_s1", "Bash", "bash", "grep -r needle src", "aaaaaaaaaaaaaaaabbbb", 500, 120, None, 1764584430.5,
             "src/app.py", "python", "compress_with_preservation", "alpha needle beta\ngamma delta", 0, 0),
            ("toolu_s2", "Read", "read", "C:\\repo\\notes.md", "cccc", 90000, 22000, "preview needle", 1764584000.0,
             None, None, None, "needle " * 40, 1, 1),
            ("toolu_s3", "mcp__srv__fetch", "mcp", "fetch 100% of_it", "", 10, 2, None, 1764580000.0,
             None, None, "tool_archive", "unrelated text", None, None)]
    (home / "rows.json").write_text(json.dumps(rows), encoding="utf-8")
    python_do(env, "import json; from session_store import SessionStore; s = SessionStore('" + SID + "'); c = s._connect();"
                   " c.executemany('INSERT INTO tool_outputs (tool_use_id, tool_name, tool_type, command_or_path,"
                   " output_hash, output_chars, output_tokens_est, compressed_preview, timestamp, source_file_path,"
                   " language, archived_from, output_text, truncated, index_truncated)"
                   " VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)', json.load(open(" + repr(str(home / "rows.json")) +
                   ", encoding='utf-8'))); c.commit(); s.close()")


# ---- scenarios -------------------------------------------------------------------------

def sc(name, args, seed=None, trends=True, env=None, handoff=False, default_dir=False, twice=False):
    return {"name": name, "args": args, "seed": seed or one(LINES), "trends": trends, "env": env or {},
            "handoff": handoff, "default_dir": default_dir, "twice": twice}


def scenarios():
    out = [
        sc("full", [KEY]),
        sc("full, read twice", [KEY], twice=True),
        sc("full, bracket", [KEY + "]"]),
        sc("full, unicode and CRLF", [KEY], one(UNICODE)),
        sc("full, not Bash", [KEY], one(LINES, tool="Read")),
        sc("full, truncated entry", [KEY], one(LINES, truncated=True)),
        sc("full, mcp tripwire", [KEY], tripwire),
        sc("full, model from the transcript", [KEY], transcript_model),
        sc("full, short session id", ["--session", SID, KEY]),
        sc("prior partial debit", [KEY], prior(f"{KEY} (Bash) chars 0-100,400-500")),
        sc("prior full debit", [KEY], prior(f"{KEY} (Bash)")),
        sc("prior debit past the end", ["--lines", "1:3", KEY], prior(f"{KEY} chars 99999-100000")),
        sc("prior overlapping window", [KEY, "--lines", "1:10"], prior(f"{KEY} (Bash) chars 0-50")),
        sc("context-size filtered", [KEY, "--context-size", "200000"]),
        sc("context-size bad", [KEY, "--context-size", "big"]),
        sc("no trends.db", [KEY], trends=False, handoff=True),
        sc("no trends.db, missing id", ["toolu_missing00"], trends=False),
        sc("default snapshot dir", [KEY], default_dir=True),
        sc("original chars differ", [KEY, "--lines", "1:2"],
           one(LINES, original_chars=999999, file_path="C:\\repo\\" + "long" * 40 + ".py")),
        sc("unicode window", [KEY, "--start", "3", "--chars", "30"], one(UNICODE)),
        sc("unicode match", [KEY, "--match", "ünï", "--context", "1"], one(UNICODE)),
        sc("clipped match", [KEY, "--match", "needle"], one(LONG_LINE)),
        sc("long default window", [KEY, "--start", "100"], one(LONG_LINE)),
        sc("empty response", [KEY], broken),
        sc("not found", ["toolu_missing00"]),
        sc("not found in session", ["toolu_missing00", "--session", SID]),
        sc("bad session", [KEY, "--session", "../x"]),
        sc("no archive at all", [KEY], nothing),
        sc("invalid id", ["a/b"]),
        sc("no arguments", []),
        sc("unknown option", [KEY, "--head", "3"]),
        sc("flag without value", [KEY, "--lines"]),
        sc("second positional", [KEY, "again"]),
        sc("list", ["--list"], several),
        sc("list one session", ["--list", "--session", SID], several),
        sc("list unknown session", ["--list", "--session", "nope"], several),
        sc("list, nothing", ["--list"], nothing),
        sc("search", ["--search", "needle", "--session", SID], searchable),
        sc("grep alias", ["--grep", "gamma", "--session", SID], searchable),
        sc("search, session from env", ["--search", "needle"], searchable, env={"CLAUDE_SESSION_ID": SID}),
        sc("search, bad FTS syntax", ["--search", "100% of_it", "--session", SID], searchable),
        sc("search, no hit", ["--search", "absent", "--session", SID], searchable),
        sc("search, empty store", ["--search", "needle", "--session", SID], nothing),
        sc("search, blank", ["--search", "  ", "--session", SID], searchable),
    ]
    windows = [
        ["--lines", "1:5"], ["--lines", "100:"], ["--lines", ":3"], ["--lines", "7"], ["--lines", "119:500"],
        ["--lines", "500:600"], ["--lines", "5:2"], ["--lines", "0:3"], ["--lines", "x"], ["--lines", ""],
        ["--start", "0"], ["--start", "10", "--chars", "20"], ["--chars", "5"], ["--start", "100000"],
        ["--start", "-1"], ["--chars", "0"], ["--chars", "999999999999999999999"], ["--start", " 1_0 "],
        ["--match", "line 3:"], ["--match", "needle"], ["--match", "needle", "--context", "0"],
        ["--match", "needle", "--context", "2", "--skip", "1"], ["--match", "needle", "--skip", "99"],
        ["--match", "absent"], ["--match", ""], ["--match", "needle", "--context", "-1"],
        ["--match", "needle", "--lines", "1:2"], ["--lines", "1:2", "--chars", "4"], ["--context", "2"],
        ["--skip", "1"],
    ]
    out += [sc("window " + " ".join(w), [KEY, *w]) for w in windows]
    return out


# ---- running ---------------------------------------------------------------------------

def rows_of(snap):
    out = {}
    db = snap / "trends.db"
    if not db.exists():
        return out
    conn = sqlite3.connect(db)
    for table, cols in ROWS.items():
        try:
            out[table] = conn.execute(f"SELECT {cols} FROM {table} ORDER BY rowid").fetchall()
        except sqlite3.OperationalError:
            out[table] = []
    conn.close()
    return out


POINTER = re.compile(rb"(?:python3? )?[A-Za-z]:[^\s\"']*?"
                     rb"(?:skills/token-optimizer/scripts/measure\.py|dist/tokopt\.exe)(?= expand )")


def same_pointer(data):
    """Follow-up commands name the program that printed them: a difference made on purpose."""
    return POINTER.sub(b"<expand>", data)


def run_side(scenario, home, template, cmd):
    shutil.rmtree(home, ignore_errors=True)
    home.mkdir(parents=True)
    env = base_env(home)
    if scenario["default_dir"]:
        snap = home / ".claude" / "_backups" / "token-optimizer"
    else:
        snap = home / "snap"
        env["TOKEN_OPTIMIZER_SNAPSHOT_DIR"] = str(snap)
    snap.mkdir(parents=True)
    if scenario["trends"]:
        shutil.copy(template, snap / "trends.db")
    env.update(scenario["env"])
    scenario["seed"](home, snap, env)
    trace = home / "trace.log"
    env["TOKEN_OPTIMIZER_EXPAND_TRACE"] = str(trace)
    results = []
    for _ in range(2 if scenario["twice"] else 1):
        p = subprocess.run([*cmd, *scenario["args"]], env=env, capture_output=True, cwd=home, timeout=120)
        results.append((p.returncode, p.stdout, p.stderr))
    why = trace.read_text(encoding="utf-8", errors="replace").strip() if trace.exists() else ""
    return results, rows_of(snap), why


def main():
    toidx = Path(sys.argv[1]).resolve()
    failures = []
    handoffs = 0
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as tmp:
        tmp = Path(tmp).resolve()
        seed_home = tmp / "template"
        seed_home.mkdir()
        env = base_env(seed_home)
        env["TOKEN_OPTIMIZER_SNAPSHOT_DIR"] = str(seed_home / "snap")
        python_do(env, "import measure; measure._init_trends_db().close(); c = measure._init_trends_db();"
                       " c.execute('PRAGMA wal_checkpoint(TRUNCATE)'); c.close()")
        template = seed_home / "snap" / "trends.db"
        all_scenarios = scenarios()
        for scenario in all_scenarios:
            home = tmp / "home"
            name = scenario["name"]
            try:
                py = run_side(scenario, home, template, [sys.executable, str(SCRIPTS / "measure.py"), "expand"])
                go = run_side(scenario, home, template, [str(toidx), "expand"])
            except Exception as exc:  # one broken scenario must not hide the others
                failures.append(name)
                print(f"ERROR {name}\n  {exc}")
                continue
            diffs = []
            for (pc, po, pe), (gc, go_out, ge) in zip(py[0], go[0]):
                if pc != gc:
                    diffs.append(f"exit code: python {pc}, toidx {gc}")
                if same_pointer(po) != same_pointer(go_out):
                    diffs.append(f"stdout:\n  python {po[:600]!r}\n  toidx  {go_out[:600]!r}")
                if pe != ge:
                    diffs.append(f"stderr:\n  python {pe[-600:]!r}\n  toidx  {ge[-600:]!r}")
            if py[1] != go[1]:
                diffs.append(f"rows:\n  python {py[1]}\n  toidx  {go[1]}")
            if go[2]:
                handoffs += 1
                if not scenario["handoff"]:
                    diffs.append("went to Python: " + go[2])
            if diffs:
                failures.append(name)
                print(f"DIFF {name}\n  " + "\n  ".join(diffs))
            else:
                print(f"same {name}" + (" (Python fallback)" if go[2] else ""))
    print(f"{len(all_scenarios) - len(failures)}/{len(all_scenarios)} scenarios match, {handoffs} used the fallback")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())

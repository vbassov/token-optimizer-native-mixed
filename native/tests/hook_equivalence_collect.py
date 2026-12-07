"""Check `toidx collect` against `measure.py collect` (Windows; run by CI).

Each scenario seeds a home (synthetic transcripts, optionally a trends.db that Python
collected first), then runs the command twice in a row through Python and, from an
identical copy at the same path (trends.db stores absolute paths), twice through toidx.
Compared after each run: exit code, stdout, trends.db (schema, user_version, every row),
the files in the snapshot directory, and which sessions the second run collected again.
The second native run must also be fast. A hand-off (exit 75) fails the scenario unless
it says otherwise. Compare only, no golden fixtures.

    python native/tests/hook_equivalence_collect.py path/to/toidx.exe [--only text]
    python native/tests/hook_equivalence_collect.py --self-check

Not compared: wall-clock values (collected_at, event timestamps, computed_at...),
transcript_mtime beyond 3 decimals, row ids (counted_reread keys that name an id are
rewritten to a digest of the row they name), config files, logs, locks, caches.
"""
import difflib
import hashlib
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
import uuid
from datetime import datetime, timedelta, timezone
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as he  # noqa: E402
import hook_equivalence_guard as hg  # noqa: E402

MEASURE = he.REPO / "skills" / "token-optimizer" / "scripts" / "measure.py"
HANDOFF = 75
FAST_SECONDS = {"hook": 5.0, "user": 15.0}

# ---- seed ------------------------------------------------------------------------------

# Five days back, so every session is inside the collect windows and in the past.
T0 = (datetime.now(timezone.utc) - timedelta(days=5)).replace(hour=0, minute=0, second=0, microsecond=0)
MTIME0 = int(T0.timestamp()) + 3 * 86400
OPUS, SONNET, HAIKU = "claude-opus-4-5-20251101", "claude-sonnet-4-5-20250929", "claude-haiku-4-5-20251001"
ALPHA = "C--Users-demo-proj-alpha"
WORKTREE = ALPHA + "--claude-worktrees-feat"
BETA = "-home-demo-beta"
GAMMA = "C--Users-demo-gamma"


def sid(name):
    return str(uuid.uuid5(uuid.NAMESPACE_URL, "collect-eq/" + name))


def at(minute):
    return (T0 + timedelta(minutes=minute)).strftime("%Y-%m-%dT%H:%M:%S.000Z")


def record(kind, session, minute, message, **extra):
    return dict({"type": kind, "sessionId": session, "timestamp": at(minute), "version": "2.1.0",
                 "slug": "eq-" + session[:8], "cwd": "C:\\Users\\demo\\proj", "isSidechain": False,
                 "message": message}, **extra)


def user(session, minute, content, **extra):
    return record("user", session, minute, {"role": "user", "content": content}, **extra)


def usage(inp, out, read=0, w1h=0, w5m=0):
    return {"input_tokens": inp, "output_tokens": out, "cache_read_input_tokens": read,
            "cache_creation_input_tokens": w1h + w5m,
            "cache_creation": {"ephemeral_1h_input_tokens": w1h, "ephemeral_5m_input_tokens": w5m}}


def reply(session, minute, req, used, model=OPUS, tools=(), text="Done.", **extra):
    content = [{"type": "text", "text": text}]
    content += [{"type": "tool_use", "id": f"toolu_{req}_{i}", "name": name, "input": args}
                for i, (name, args) in enumerate(tools)]
    return record("assistant", session, minute,
                  {"id": "msg_" + req, "role": "assistant", "model": model, "content": content, "usage": used},
                  requestId="req_" + req, **extra)


def path_of(home, project, stem):
    return home / ".claude" / "projects" / project / (stem + ".jsonl")


def write(path, lines, order, ascii_only=True, append=False):
    """A transcript; `order` fixes its mtime (collect walks newest first). None: now."""
    path.parent.mkdir(parents=True, exist_ok=True)
    data = "".join((ln if isinstance(ln, str) else json.dumps(ln, ensure_ascii=ascii_only)) + "\n" for ln in lines)
    with open(path, "ab" if append else "wb") as f:
        f.write(data.encode("utf-8"))
    stamp = int(time.time()) if order is None else MTIME0 + order * 60
    os.utime(path, (stamp, stamp))


def basic_lines(s):
    return [
        user(s, 600, "Port the collect command to Go, Z\u00fcrich \u2713. Keep the numbers identical."),
        reply(s, 601, "b1", usage(1200, 40, 8000, w5m=500),
              tools=[("Read", {"file_path": "C:/x/a.go"}), ("Bash", {"command": "go test ./..."})]),
        user(s, 602, [{"type": "tool_result", "tool_use_id": "toolu_b1_0", "content": "package main"}]),
        # one streamed request written twice, output growing
        reply(s, 603, "b2", usage(10, 12, 9000, w1h=300)),
        reply(s, 604, "b2", usage(10, 350, 9000, w1h=300)),
        reply(s, 610, "b3", usage(20, 90, 9900), tools=[
            ("Skill", {"skill": "caf\u00e9-\U0001F600"}), ("Agent", {"subagent_type": "Explore"}),
            ("Task", {"subagent_type": "general-purpose"}), ("TaskCreate", {"subject": "x"})]),
        user(s, 640, "thanks"),
    ]


def marathon_lines(s):
    """Twelve turns three hours apart: crosses local midnight in any time zone."""
    out = [user(s, 1440, "A long running refactor of the parser")]
    for i in range(12):
        minute = 1441 + i * 180
        used = usage(500 + i, 100 + 7 * i, 4000 * i, w1h=200 if i % 3 == 0 else 0, w5m=100 if i % 2 else 0)
        model = "mystery-model-1" if i == 7 else (SONNET if i % 4 else HAIKU)
        if i == 5:
            used = {"input_tokens": 50, "output_tokens": 60, "cache_creation_input_tokens": 700}
        out.append(reply(s, minute, f"m{i}", used, model=model, tools=[("Edit", {"file_path": f"C:/x/{i}.go"})]))
        out.append(user(s, minute + 1, [{"type": "tool_result", "tool_use_id": f"toolu_m{i}_0", "content":
                                         "Full result archived (12,345 chars)" if i == 2 else "ok"}]))
        if i == 6:
            out.append({"type": "system", "subtype": "compact_boundary", "uuid": "cb1", "sessionId": s,
                        "timestamp": at(minute + 2)})
    out.append(reply(s, 3500, "m-syn", usage(0, 0), model="<synthetic>"))
    return out


def standard(home):
    basic, marathon, resumed, subs = sid("basic"), sid("marathon"), sid("resumed"), sid("subs")
    write(path_of(home, ALPHA, basic), basic_lines(basic), 1, ascii_only=False)
    # the same session under a worktree dir, longer, with its own subagent
    write(path_of(home, WORKTREE, basic), basic_lines(basic) + [
        user(basic, 700, "one more"), reply(basic, 701, "b4", usage(30, 55, 10000))], 2)
    write(home / ".claude" / "projects" / WORKTREE / basic / "subagents" / "agent-wt1.jsonl",
          [user(basic, 702, "look", isSidechain=True),
           reply(basic, 703, "wt1", usage(90, 33, 100), model=HAIKU, isSidechain=True)], 3)
    write(path_of(home, BETA, marathon), marathon_lines(marathon), 4)
    # a resumed session: new id, repeats the parent's first requests (one with a longer reply)
    head = [dict(r, sessionId=resumed) for r in basic_lines(basic)[:3]]
    write(path_of(home, ALPHA, resumed), head + [
        reply(resumed, 604, "b2", usage(10, 500, 9000, w1h=300)), user(resumed, 800, "continue"),
        reply(resumed, 801, "r4", usage(40, 66, 11000, w5m=250), model=SONNET)], 5)
    write(path_of(home, ALPHA, subs), [
        user(subs, 900, "Review the diff with agents"),
        reply(subs, 901, "s1", usage(100, 20, 500, w5m=1000)),
        reply(subs, 902, "s2", usage(5, 80, 1500), tools=[("Agent", {"subagent_type": "Explore"})]),
    ], 6)
    folder = home / ".claude" / "projects" / ALPHA / subs / "subagents"
    write(folder / "agent-a1.jsonl", [
        user(subs, 903, "search the code", isSidechain=True),
        reply(subs, 904, "sa1", usage(700, 45, 300, w5m=90), model=HAIKU, isSidechain=True,
              tools=[("Skill", {"skill": "review"}), ("Task", {"subagent_type": "nested"})]),
        reply(subs, 905, "s2", usage(5, 80, 1500), isSidechain=True),  # also in the parent: billed once
        reply(subs, 1445, "sa2", usage(70, 450, 3000), model=HAIKU, isSidechain=True),
    ], 7)
    (folder / "agent-a1.meta.json").write_bytes(b'{"agentType": "Explore"}')
    side = sid("side")
    write(path_of(home, BETA, side), [user(side, 1000, "delegated work", isSidechain=True),
                                      reply(side, 1001, "sc1", usage(11, 22), isSidechain=True)], 8)
    write(path_of(home, BETA, "agent-feed01"), [user(side, 1005, "nested file"),
                                                reply(side, 1006, "ag1", usage(13, 17))], 9)
    osrc = sid("osrc")
    write(path_of(home, BETA, osrc), [user(osrc, 1010, "Delegate this. Print OSRC::PROGRESS lines."),
                                      reply(osrc, 1011, "o1", usage(15, 25))], 10)
    only = sid("useronly")
    write(path_of(home, GAMMA, only), [user(only, 1020, "hello"), user(only, 1021, "anyone there?")], 11)
    odd = sid("odd")
    bare = reply(odd, 1032, "x", usage(3, 4))
    del bare["requestId"], bare["message"]["id"]
    write(path_of(home, GAMMA, odd), ["not json", "[1, 2]", "42", '{"type": "assistant"',
                                      user(odd, 1030, "odd lines"), reply(odd, 1031, "od1", usage(1, 2)),
                                      bare, bare], 12)
    write(path_of(home, GAMMA, sid("empty")), [], 13)


def no_transcripts(home):
    (home / ".claude" / "projects").mkdir(parents=True)


def backlog(home):
    """More new sessions than one hook pass collects (150)."""
    for i in range(160):
        s = sid(f"many-{i}")
        write(path_of(home, GAMMA, s), [user(s, 100 + i, f"task {i}"),
                                        reply(s, 101 + i, f"n{i}", usage(10 + i, 5 + i, 100))], i)


def standard_with_old_state(home):
    standard(home)
    (home / "snap" / "workload_anchor.json").write_bytes(b'{"month": "2026-01", "metrics": {}}')
    (home / "snap" / "baseline_state.json").write_bytes(b'{"window": {}}')


# ---- changes after the first collection ------------------------------------------------

def sql(home, statements):
    conn = sqlite3.connect(home / "snap" / "trends.db")
    try:
        for statement in statements:
            conn.execute(*statement) if isinstance(statement, tuple) else conn.execute(statement)
        conn.commit()
    finally:
        conn.close()


def new_sessions(home):
    time.sleep(1.1)  # mtimes must be later than the first run's collected_at
    marathon, fresh, fork = sid("marathon"), sid("late"), sid("late-fork")
    write(path_of(home, WORKTREE, marathon),
          marathon_lines(marathon) + [reply(marathon, 3600, "m-late", usage(9, 99, 900))], None)
    write(path_of(home, ALPHA, fresh), [user(fresh, 2000, "a new session"),
                                        reply(fresh, 2001, "l1", usage(21, 31, 41))], None)
    write(path_of(home, BETA, fork), [dict(r, sessionId=fork) for r in marathon_lines(marathon)[:7]]
          + [reply(fork, 3700, "f1", usage(61, 71))], None)


def changed(home):
    time.sleep(1.1)
    basic, resumed, subs = sid("basic"), sid("resumed"), sid("subs")
    write(path_of(home, ALPHA, resumed), [reply(resumed, 2100, "r9", usage(8, 18, 28))], None, append=True)
    write(path_of(home, WORKTREE, basic), [user(basic, 2200, "again"),
                                           reply(basic, 2201, "b9", usage(7, 77, 700, w1h=70))], None, append=True)
    write(home / ".claude" / "projects" / ALPHA / subs / "subagents" / "agent-a1.jsonl",
          [reply(subs, 2300, "sa9", usage(6, 66), model=HAIKU, isSidechain=True)], None, append=True)
    now = int(time.time())
    os.utime(path_of(home, BETA, sid("marathon")), (now, now))  # touched, same content


def removed(home):
    path_of(home, BETA, sid("marathon")).unlink()


def events(home):
    def local(minute):
        return (T0 + timedelta(minutes=minute)).astimezone().replace(tzinfo=None).isoformat()

    se = ("INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid,"
          " detail, model) VALUES (?, ?, ?, ?, ?, ?, ?, ?)")
    ce = ("INSERT INTO compression_events (timestamp, session_id, session_uuid, feature, command_pattern,"
          " original_tokens, compressed_tokens, compression_ratio, verified, detail, model, tier)"
          " VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
    basic, marathon = sid("basic"), sid("marathon")
    rows = [(se, (local(minute), kind, tokens, 0.012, s, s, "seeded", OPUS)) for minute, kind, tokens, s in (
        (602, "tool_archive", 4000, basic), (605, "structure_map", 900, basic),
        (611, "tool_archive_reexpand", 300, basic), (1500, "delta_read", 2000, marathon),
        (2400, "builtin_grep", 650, marathon), (700, "tool_archive", 100, sid("no-transcript")))]
    rows += [(ce, (local(minute), marathon, marathon, feature, "git log", 5000, 1000, 0.8, 1, "seeded", SONNET,
                   "measured")) for minute, feature in ((1600, "bash_compress"), (1601, "quality_nudge"))]
    sql(home, rows)


def cleared_metrics(home):
    sql(home, ["UPDATE session_log SET cache_ttl_scanned=0, avg_call_gap_seconds=NULL, max_call_gap_seconds=NULL,"
               " p95_call_gap_seconds=NULL, quality_score=NULL, quality_grade=NULL, daily_usage_json=NULL"])


def legacy_markers(home):
    # Re-running the sidechain backfill raises AttributeError in Python on a line that is
    # JSON but not an object ("[1, 2]", "42"): drop those lines, keep the file's mtime.
    odd = path_of(home, GAMMA, sid("odd"))
    stat = odd.stat()
    odd.write_bytes(b"".join(ln for ln in odd.read_bytes().splitlines(True) if ln.strip() not in (b"[1, 2]", b"42")))
    os.utime(odd, ns=(stat.st_atime_ns, stat.st_mtime_ns))
    sql(home,["DELETE FROM schema_migrations WHERE name='unmeasured_quality_null_v1'",
               "DELETE FROM token_optimizer_meta WHERE key IN"
               " ('sidechain_classifier_v2_done', 'reported_token_backfill_done')",
               "UPDATE session_log SET session_uuid=NULL"])


# ---- scenarios -------------------------------------------------------------------------

def scenario(name, seed=standard, prime=False, mutate=None, args=(), mode="hook", env=None, handoff=False):
    """prime: Python collects the seed first. handoff: False (a hand-off fails), "allow"."""
    return {"name": name, "seed": seed, "prime": prime, "mutate": mutate, "args": list(args), "mode": mode,
            "env": env or {}, "handoff": handoff}


SCENARIOS = [
    scenario("fresh install"),
    scenario("fresh install, quiet", args=["--quiet"]),
    scenario("fresh install, no session logs", seed=no_transcripts),
    scenario("fresh install, user run", mode="user"),
    scenario("fresh install, --days 3", args=["--days", "3"]),
    scenario("fresh install, --rebuild", args=["--rebuild"]),
    scenario("fresh install, pre-activity state files", seed=standard_with_old_state),
    scenario("backlog over the per-pass cap", seed=backlog),
    scenario("steady state", prime=True),
    scenario("new sessions, a longer copy and a fork", prime=True, mutate=new_sessions),
    scenario("transcripts changed after collection", prime=True, mutate=changed),
    scenario("a transcript removed", prime=True, mutate=removed),
    scenario("--rebuild over collected data and events", prime=True, mutate=events, args=["--rebuild"]),
    scenario("savings events", prime=True, mutate=events),
    scenario("savings events, user run", prime=True, mutate=events, mode="user"),
    scenario("savings events, full drain", prime=True, mutate=events, env={"TOKEN_OPTIMIZER_UPGRADE_DRAIN": "1"},
             mode="user"),
    scenario("derived metrics to backfill", prime=True, mutate=cleared_metrics),
    scenario("legacy migration markers", prime=True, mutate=legacy_markers, handoff="allow"),
]

# ---- dump ------------------------------------------------------------------------------

ISO = re.compile(r"\d{4}-\d\d-\d\d[T ]\d\d:\d\d:\d\d(?:\.\d+)?(?:[+-]\d\d:?\d\d|Z)?")
EPOCH = re.compile(r"\b1\d{9}(?:\.\d+)?\b")
CLOCKS = {"collected_at", "timestamp", "computed_at", "applied_at", "created_at", "updated_at"}
FILE_CLOCKS = CLOCKS | {"captured_at", "generated_at", "built_at", "ts", "at"}
# tables whose text comes from the transcripts only: compared without any text masking
STRICT = {"session_log", "session_log_aliases", "usage_request_claims", "daily_stats", "model_daily",
          "skill_daily", "subagent_daily"}
SKIP_FILE = re.compile(r"^(?:toidx|config|verbosity-walk-cache)/|^config\.json$|(?:^|/)trends\.db|"
                       r"\.(?:log|lock|claim|running|guard|lease)$|-(?:wal|shm|journal)$|(?:^|/)\.upgrade-drain\.lock\.")


def mask_value(table, column, value):
    if value is None:
        return None
    if column in CLOCKS:
        return "<ts>"
    if column == "transcript_mtime" and isinstance(value, float):
        return round(value, 3)
    if isinstance(value, bytes):
        return value.hex()
    if isinstance(value, str) and table not in STRICT and column != "event_ts":
        return EPOCH.sub("<epoch>", ISO.sub("<iso>", value))
    return value


def db_sections(conn):
    """The database as {section: [lines]}: one line per column value, rows sorted by content."""
    out = {"user_version": [str(conn.execute("PRAGMA user_version").fetchone()[0])],
           "journal_mode": [conn.execute("PRAGMA journal_mode").fetchone()[0]]}
    master = conn.execute("SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY type, name").fetchall()
    out["schema"] = [f"{kind} {name} on {table}: {' '.join((text or '').split())}"
                     for kind, name, table, text in master if not name.startswith("sqlite_stat")]
    tables = {}
    for table in [name for kind, name, _t, _s in master if kind == "table" and not name.startswith("sqlite_")]:
        keys = [c for c in conn.execute(f'PRAGMA table_info("{table}")').fetchall() if c[5]]
        rowid = keys[0][1] if len(keys) == 1 and keys[0][2].upper() == "INTEGER" else None
        cursor = conn.execute(f'SELECT * FROM "{table}"')
        columns = [d[0] for d in cursor.description]
        rows = []
        for values in cursor.fetchall():
            row = dict(zip(columns, values))
            ident = row.pop(rowid) if rowid else None
            rows.append((ident, {c: mask_value(table, c, v) for c, v in row.items()}))
        tables[table] = rows

    def digests(table):
        return {i: hashlib.sha1(ascii(r).encode()).hexdigest()[:8] for i, r in tables.get(table, [])}

    refs = {"se": digests("savings_events"), "ce": digests("compression_events")}
    refs["md"] = refs["se"]
    for _ident, row in tables.get("counted_reread", []):
        m = re.fullmatch(r"(se|ce|md):(\d+)", str(row.get("event_key")))
        if m:
            row["event_key"] = f"{m.group(1)}:<row {refs[m.group(1)].get(int(m.group(2)), 'missing')}>"
    for table, rows in tables.items():
        blocks = sorted([f"  {c} = {ascii(v)}" for c, v in row.items()] for _i, row in rows)
        out[f"table {table}"] = [f"{len(blocks)} row(s)"] + [ln for block in blocks for ln in ["- row"] + block]
    return out


def mask_json(value):
    if isinstance(value, dict):
        return {k: "<ts>" if k in FILE_CLOCKS and v is not None else mask_json(v) for k, v in value.items()}
    if isinstance(value, list):
        return [mask_json(v) for v in value]
    if isinstance(value, str):
        return EPOCH.sub("<epoch>", ISO.sub("<iso>", value))
    if isinstance(value, float) and 1.5e9 < value < 3e9:
        return "<epoch>"
    return value


def file_lines(path):
    if path.suffix == ".db":
        return ["<another database>"]  # only its presence is compared
    text =path.read_bytes().decode("utf-8", "replace").replace("\r\n", "\n")
    try:
        docs = [json.loads(ln) for ln in text.splitlines() if ln.strip()] if path.suffix == ".jsonl" \
            else [json.loads(text)]
    except ValueError:
        return mask_json(text).splitlines()
    return [ln for doc in docs for ln in json.dumps(mask_json(doc), indent=1, sort_keys=True).splitlines()]


def snapshot(home, proc):
    out = {"exit": [str(proc.returncode)],
           "stdout": proc.stdout.decode("utf-8", "replace").replace("\r\n", "\n").splitlines()}
    snap = home / "snap"
    db = snap / "trends.db"
    if db.exists():
        conn, copy_dir = he._dump_connect(db)
        try:
            out.update(db_sections(conn))
        finally:
            conn.close()
            if copy_dir is not None:
                shutil.rmtree(copy_dir, ignore_errors=True)
    else:
        out["schema"] = ["<no trends.db>"]
    for path in sorted(snap.rglob("*")):
        rel = path.relative_to(snap).as_posix()
        if path.is_file() and not SKIP_FILE.search(rel):
            out[f"file {rel}"] = file_lines(path)
    forms = (json.dumps(str(home))[1:-1], str(home))
    for lines in out.values():
        for i, line in enumerate(lines):
            for form in forms:
                line = line.replace(form, "<home>")
            lines[i] = line
    return out


def stamps(home):
    """session_log's raw collected_at per transcript: shows what a second run collected again."""
    db = home / "snap" / "trends.db"
    if not db.exists():
        return {}
    conn, copy_dir = he._dump_connect(db)
    try:
        return dict(conn.execute("SELECT jsonl_path, collected_at FROM session_log").fetchall())
    except sqlite3.Error:
        return {}
    finally:
        conn.close()
        if copy_dir is not None:
            shutil.rmtree(copy_dir, ignore_errors=True)


# ---- driver ----------------------------------------------------------------------------

def env_for(home, python, extra=None):
    env = hg.clean_env()
    env.update(USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"))
    if python:
        # measure.py would otherwise hand the collect (and the parsing) to toidx itself
        env.update(TOKEN_OPTIMIZER_NATIVE_COLLECT="0", TOKEN_OPTIMIZER_NATIVE_INDEX="0", PYTHONUTF8="1",
                   PYTHONIOENCODING="utf-8")
    env.update(extra or {})
    return env


def run(cmd, env, home):
    started = time.monotonic()
    proc = subprocess.run(cmd, input=b"", capture_output=True, env=env, cwd=str(home), timeout=600)
    return proc, time.monotonic() - started


def remove(path):
    for _attempt in range(50):
        if not path.exists():
            return
        try:
            shutil.rmtree(path)
            return
        except OSError:
            time.sleep(0.1)  # Windows: a handle that is still closing
    shutil.rmtree(path)


def handoff_reasons(home):
    lines = []
    for log in sorted((home / "snap" / "toidx").glob("collect-handoffs-*.log")):
        lines += log.read_text(encoding="utf-8", errors="replace").splitlines()
    return " | ".join(ln[9:] for ln in lines) or "no reason logged"


def two_runs(cmd, env, home, native):
    """Two runs in a row: ({section: lines}, seconds per run, hand-off reason or None, stderr)."""
    sections, seconds, errors, before = {}, [], b"", {}
    for number in (1, 2):
        if number == 2:
            before = stamps(home)
        proc, took = run(cmd, env, home)
        seconds.append(took)
        errors += proc.stderr
        if native and proc.returncode == HANDOFF:
            reason = f"run {number}: {handoff_reasons(home)}"
            if proc.stdout:
                reason += " (and it printed to stdout, which a hand-off must not)"
            return sections, seconds, reason, errors
        for name, lines in snapshot(home, proc).items():
            sections[f"run {number}, {name}"] = lines
    after = stamps(home)
    sections["run 2, collected again"] = sorted(
        Path(k).parent.name + "/" + Path(k).name for k, v in after.items() if before.get(k) != v)
    return sections, seconds, None, errors


def run_scenario(sc, work, toidx):
    """(status, detail lines)."""
    home, tree = work / "home", work / "seed"
    remove(work)
    (home / "snap").mkdir(parents=True)
    # a live owner of the drain lock: neither side may start the detached upgrade drain
    (home / "snap" / "upgrade-drain.lock").write_text(str(os.getpid()), encoding="utf-8")
    sc["seed"](home)
    python = [sys.executable, str(MEASURE), "collect"]
    if sc["prime"]:
        proc, _took = run(python + ["--quiet", "--hook"], env_for(home, True), home)
        if proc.returncode or not (home / "snap" / "trends.db").exists():
            return "PYFAIL", ["priming run", proc.stderr.decode("utf-8", "replace")[-1500:]]
    if sc["mutate"]:
        sc["mutate"](home)
    shutil.copytree(home, tree)
    flags = sc["args"] + ["--user" if sc["mode"] == "user" else "--hook"]
    expected, py_seconds, _none, py_errors = two_runs(python + flags, env_for(home, True, sc["env"]), home, False)
    remove(home)
    shutil.copytree(tree, home)
    got, seconds, reason, errors = two_runs([str(toidx), "collect"] + flags, env_for(home, False, sc["env"]),
                                            home, True)
    timing = "python {} s, native {} s".format("/".join(f"{s:.1f}" for s in py_seconds),
                                               "/".join(f"{s:.2f}" for s in seconds))
    if expected.get("run 1, exit") != ["0"] or expected.get("run 2, exit") != ["0"]:
        return "PYFAIL", [timing, py_errors.decode("utf-8", "replace")[-1500:]]
    if reason is not None:
        allowed = sc["handoff"] == "allow" and "printed to stdout" not in reason
        return "HANDOFF (allowed)" if allowed else "HANDOFF", [reason]
    detail = [timing]
    differ = [k for k in sorted(set(expected) | set(got)) if expected.get(k) != got.get(k)]
    for key in differ:
        diff = difflib.unified_diff(expected.get(key, ["<absent>"]), got.get(key, ["<absent>"]),
                                    "python " + key, "native " + key, lineterm="")
        detail += list(diff)[:40]
    if differ:
        stderr = errors.decode("utf-8", "replace").strip()
        return "DIFF", detail + (["native stderr: " + stderr[-1500:]] if stderr else [])
    if seconds[1] > FAST_SECONDS[sc["mode"]]:
        return "SLOW", detail + [f"the second native run must take under {FAST_SECONDS[sc['mode']]} s"]
    return "PASS", detail


def compare(toidx, only=None):
    base = Path(tempfile.mkdtemp()).resolve()
    results = []
    for number, sc in enumerate(SCENARIOS):
        if only and only not in sc["name"]:
            continue
        work = base / f"s{number}"
        status, detail = run_scenario(sc, work, toidx)
        if status in ("DIFF", "SLOW"):  # a real difference shows again; a clock or load accident does not
            status, detail = run_scenario(sc, work, toidx)
        results.append((status, sc["name"]))
        print(f"{status:18} {sc['name']}  [{detail[0] if detail else ''}]")
        if status not in ("PASS", "HANDOFF (allowed)"):
            for line in detail[1:]:
                print("    " + line)
    print("\nsummary:")
    for status, name in results:
        print(f"  {status:18} {name}")
    failed = sum(status not in ("PASS", "HANDOFF (allowed)") for status, _name in results)
    print("OK" if results and not failed else f"FAILED ({failed} of {len(results)})")
    shutil.rmtree(base, ignore_errors=True)
    return 0 if results and not failed else 1


# ---- self-check (the seed and the normalizer, stdlib only) -----------------------------

def self_check():
    home = Path(tempfile.mkdtemp()).resolve()
    (home / "snap").mkdir()
    standard(home)
    transcripts = sorted((home / ".claude" / "projects").rglob("*.jsonl"))
    assert len(transcripts) == 13, len(transcripts)
    requests = []
    for path in transcripts:
        for line in path.read_text(encoding="utf-8").splitlines():
            if path.stem != sid("odd"):
                doc = json.loads(line)
                requests.append((path.parent.name, path.stem, doc.get("requestId")))
    assert requests.count((ALPHA, sid("basic"), "req_b2")) == 2, "streaming duplicate"
    assert path_of(home, WORKTREE, sid("basic")).exists(), "sibling copy"
    assert len({p.stat().st_mtime for p in transcripts}) == len(transcripts), "distinct mtimes"

    def database(first_id, stamp, tokens):
        conn = sqlite3.connect(":memory:")
        conn.executescript(
            "CREATE TABLE savings_events (id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp TEXT, tokens_saved INTEGER);"
            "CREATE TABLE counted_reread (event_key TEXT PRIMARY KEY, computed_at TEXT, transcript_mtime REAL);")
        conn.execute("INSERT INTO savings_events VALUES (?, ?, ?)", (first_id, stamp, tokens))
        conn.execute("INSERT INTO counted_reread VALUES (?, ?, ?)", (f"se:{first_id}", stamp, 1.0))
        return db_sections(conn)

    assert database(1, "2026-01-01T00:00:00", 5) == database(7, "2026-02-02T11:11:11", 5), "ids and clocks masked"
    assert database(1, "2026-01-01T00:00:00", 5) != database(1, "2026-01-01T00:00:00", 6), "values compared"
    a, b = home / "a.json", home / "b.json"
    a.write_bytes(b'{"captured_at": "2026-01-01T00:00:00", "v": 1}')
    b.write_bytes(b'{\r\n "v": 1,\r\n "captured_at": "2027-01-01T00:00:00.5"\r\n}')
    assert file_lines(a) == file_lines(b), "json files normalized"
    assert SKIP_FILE.search("trends.db-wal") and SKIP_FILE.search("upgrade-drain.lock")
    assert not SKIP_FILE.search("workload_anchor.json")
    shutil.rmtree(home, ignore_errors=True)
    print("self-check OK")
    return 0


def main():
    sys.stdout.reconfigure(line_buffering=True, errors="backslashreplace")
    args = sys.argv[1:]
    if args == ["--self-check"]:
        return self_check()
    only = None
    if "--only" in args:
        i = args.index("--only")
        only = args[i + 1]
        del args[i:i + 2]
    if len(args) != 1 or args[0].startswith("--"):
        raise SystemExit("usage: hook_equivalence_collect.py path/to/toidx.exe [--only text] | --self-check")
    return compare(Path(args[0]).resolve(), only)


if __name__ == "__main__":
    sys.exit(main())

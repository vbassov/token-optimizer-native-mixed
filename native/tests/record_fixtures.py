"""Freeze, once, what Python does where a wrong answer costs something (CI only).

    python native/tests/record_fixtures.py OUTDIR [--only redaction|writes|keepwarm]

Run on windows-latest while the Python files still ship; native/handoffs/delete-python.md
names the job. Nothing here needs tokopt, and nothing here compares: it records Python.

Three groups, each self-contained so it can be replayed after Python is gone:

  redaction/vectors.json  redact_credentials(text, command=...) for every string literal
                          of the redaction tests. Input and output are base64, so fake
                          secrets do not trip secret scanning when the file is committed.
  writes/*.json           the commands that delete or overwrite user files
                          (command_equivalence_writes.py cases): the seeded home, and per
                          step argv, stdin, exit code, stdout, deleted and written files.
  keepwarm/*.json         the same shape for `keepwarm-decide`, which decides whether to
                          spend money. `claude` is a stub: claude-calls.jsonl in the home
                          holds every argv it was started with.

Placeholders: <home>, <plugin> (with :json, :json2, :json3, :fwd forms), <measure> for a
`python .../measure.py` hint, <now> and <now-Nd> for clocks. In "written", a file is its
masked text (hex if not UTF-8), a folder "<dir>", a database its schema and rows. A seed
entry's "age" is its mtime in seconds before the recording; timestamps inside seeded
files are absolute, so a replay shifts them by now - recorded_at. A headless keep-warm
stdin carries the transcript's size and mtime: a replay recomputes both.

A case whose expected effect did not happen is an error: the script exits 1.
"""

import argparse
import ast
import base64
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
import traceback
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import command_equivalence_reports as cer
import command_equivalence_writes as we
import hook_equivalence as he
import hook_equivalence_dashboard as hd
from dashboard_scenarios import _lib

REPO = HERE.parents[1]
TESTS = REPO / "tests"

# Commands whose Python reference deletes, moves or rewrites files the user owns.
DESTRUCTIVE = frozenset(
    """purge cleanup archive-cleanup apply-safe inject-routing inject-coach
    setup-coach-injection setup-hook setup-quality-bar setup-smart-compact
    plugin-cleanup subagent-cache jsonl-trim jsonl-dedup attention-optimize
    read-cache-clear skill mcp""".split()  # noqa: SIM905
)
# Go writes the tokopt form (or nothing) since cut-over commit B: replay checks what is
# kept and removed, not the new lines.
GO_DIFFERS = frozenset(("setup-hook", "setup-quality-bar", "setup-smart-compact"))

REDACTION_TESTS = (
    "test_175gaunt_security",
    "test_archive_cap_redaction",
    "test_checkpoint_credential_redaction",
    "test_cli_password_redaction",
    "test_command_text_redaction",
    "test_compression_event_redaction",
    "test_credential_patterns",
    "test_credential_patterns_url_hardening",
    "test_credential_redaction_gating",
    "test_placeholder_interior_redaction",
    "test_read_cache_marker_key_redaction",
    "test_redaction_assignment_rule",
    "test_redaction_before_truncation",
    "test_redaction_boundary_guards",
    "test_redaction_speed",
    "test_redaction_vectors",
)
MAX_VECTOR = 20_000


def b64(data):
    return base64.b64encode(data).decode("ascii")


def save(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    text = json.dumps(value, indent=1, ensure_ascii=True, default=repr)
    path.write_bytes((text + "\n").encode("ascii"))


# ---- redaction ----------------------------------------------------------------------


def fold(node):
    """The value of a constant string expression ("a" + "b" * 36), else None."""
    if isinstance(node, ast.Constant):
        return node.value if isinstance(node.value, (str, int)) else None
    if isinstance(node, ast.BinOp):
        left, right = fold(node.left), fold(node.right)
        if isinstance(node.op, ast.Add) and isinstance(left, str) and isinstance(right, str):
            return left + right if len(left) + len(right) <= MAX_VECTOR else None
        if isinstance(node.op, ast.Mult):
            text, count = (left, right) if isinstance(left, str) else (right, left)
            if isinstance(text, str) and isinstance(count, int):
                return text * count if len(text) * count <= MAX_VECTOR else None
    return None


def strings(node):
    """Every outermost constant string expression below node."""
    value = fold(node)
    if isinstance(value, str):
        yield value
        return
    for child in ast.iter_child_nodes(node):
        yield from strings(child)


def record_redaction(out):
    sys.path.insert(0, str(REPO / "skills" / "token-optimizer" / "scripts"))
    from credential_patterns import redact_credentials

    inputs = {}
    shared = json.loads((TESTS / "fixtures" / "redaction_vectors.json").read_text(encoding="utf-8"))
    for vector in shared["vectors"]:
        inputs["".join(vector["input"])] = True
    for name in REDACTION_TESTS:
        source = (TESTS / f"{name}.py").read_text(encoding="utf-8")
        for text in strings(ast.parse(source)):
            if 6 <= len(text) <= MAX_VECTOR:
                inputs[text] = True
    vectors = []
    for text in inputs:
        for command in (False, True):
            try:
                raw = text.encode("utf-8")
                result = redact_credentials(text, command=command).encode("utf-8")
            except UnicodeError:  # lone surrogates: the Go port refuses them
                continue
            vectors.append({"input_b64": b64(raw), "command": command, "output_b64": b64(result)})
    changed = sum(v["input_b64"] != v["output_b64"] for v in vectors)
    if changed < 100:
        raise RuntimeError(f"only {changed} vectors were redacted: the harvest is broken")
    save(out / "redaction" / "vectors.json", {"vectors": vectors})
    print(f"redaction: {len(vectors)} vectors, {changed} redacted")


# ---- command cases ------------------------------------------------------------------


def masked_bytes(data, roots):
    """Bytes with the run's paths replaced; a replay puts its own paths back."""
    for name, path in roots.items():
        for variant, suffix in he.fx_variants(path):
            data = data.replace(variant.encode("utf-8"), f"<{name}{suffix}>".encode("ascii"))
    return data


def snapshot_seed(home, roots):
    """The seeded home as it is, before the first step. SQLite files are raw."""
    out, now = {}, time.time()
    folders = [home]
    while folders:
        with os.scandir(folders.pop()) as entries:
            for entry in entries:
                path = Path(entry.path)
                rel = path.relative_to(home).as_posix()
                if rel == ".cache/token-optimizer/native-hook" or entry.name == "__pycache__":
                    continue
                if rel.endswith(we.TRANSIENT):
                    continue
                info = entry.stat(follow_symlinks=False)
                if info.st_file_attributes & 0x400:  # a link or a junction
                    target = os.readlink(path).removeprefix("\\\\?\\")
                    out[rel] = {"link": masked_bytes(target.encode("utf-8"), roots).decode("utf-8"),
                                "dir": bool(info.st_file_attributes & 0x10)}
                elif entry.is_dir(follow_symlinks=False):
                    out[rel] = {"dir": True}
                    folders.append(path)
                else:
                    data = path.read_bytes()
                    if not data.startswith(b"SQLite format 3\0"):  # masking would corrupt it
                        data = masked_bytes(data, roots)
                    out[rel] = {"age": round(now - info.st_mtime), "b64": b64(data)}
    return dict(sorted(out.items()))


def record_case(out, group, number, case, root, base, stub_log):
    here = base / group / str(number)
    home, pristine = here / "home", here / "pristine"
    (home / "project").mkdir(parents=True)
    (home / ".claude").mkdir()
    if case.fresh_minute and time.localtime().tm_sec > 35:
        time.sleep(61 - time.localtime().tm_sec)
    started = time.time()
    env = we.environment(base, home, case.env)
    if stub_log:
        env["CLAUDE_STUB_LOG"] = str(home / "claude-calls.jsonl")
    we.guard_env(base, env)  # the seeds run measure.py too
    ctx = we.Ctx(root, base, home, int(started), env)
    for seed in case.seed:
        seed(ctx)
    he.record(home, env)
    hd.copy_home(home, pristine)
    sleeper = None
    if case.live_pid:  # a process of this script's own, never one of the user's
        sleeper = subprocess.Popen(["ping", "-n", "600", "127.0.0.1"], stdout=subprocess.DEVNULL)
        ctx.pid = sleeper.pid
    roots = {"home": home, "plugin": root}
    measure = root / "skills" / "token-optimizer" / "scripts" / "measure.py"
    try:
        cer.restore(home, pristine)
        if case.late is not None:
            case.late(ctx)
        seeded = snapshot_seed(home, roots)
        # Run one step at a time to keep each argv and stdin next to its result.
        sent = []

        def keep(step):
            def argv(outs):
                real = step.argv(outs) if callable(step.argv) else list(step.argv)
                stdin = step.stdin(home) if callable(step.stdin) else step.stdin
                sent.append((real, stdin))
                return real

            return we.Step(argv, stdin=lambda _home: sent[-1][1], changes=step.changes,
                           expect=step.expect, check=step.check, want=step.want,
                           py_crash=step.py_crash)

        wrapped = we.Case(case.command, case.name, [keep(s) for s in case.steps], env=case.env)
        results = we.run_side([sys.executable, measure], wrapped, ctx)
    finally:
        if sleeper is not None:
            sleeper.kill()
            sleeper.wait()
    masks = we.Masks(home, root, (started, time.time()))
    steps = []
    for index, (step, result, (argv, stdin)) in enumerate(zip(case.steps, results, sent)):
        where = f"{case.command}: {case.name}, step {index + 1}"
        if "Traceback (most recent call last)" in result.err and not step.py_crash:
            raise RuntimeError(f"{where}: Python raised\n{result.err[-1500:]}")
        if step.changes and result.after == result.before:
            raise RuntimeError(f"{where}: nothing changed\n{result.out}\n{result.err[-1500:]}")
        if step.want is not None and not step.want(result):
            raise RuntimeError(f"{where}: target not reached\n{result.out[-1500:]}\n{result.err[-1500:]}")
        before = we.masked_tree(result.before, masks)
        after = we.masked_tree(result.after, masks)
        steps.append({
            "argv": [masks.text(str(a)) for a in argv],
            "stdin_b64": b64(masked_bytes(stdin, roots)),
            "exit": result.code,
            "stdout": masks.text(result.out),
            "stderr": masks.text(result.err) if case.stderr else None,
            "deleted": sorted(rel for rel in before if rel not in after),
            "written": {rel: value for rel, value in after.items()
                        if rel not in before or before[rel] != value},
            "go_expect": step.expect,
            "go_differs": step.check is not None or case.command in GO_DIFFERS,
        })
    slug = "".join(c if c.isalnum() else "-" for c in f"{case.command}-{case.name}")[:80]
    save(out / group / f"{number:03d}-{slug}.json", {
        "command": case.command,
        "name": case.name,
        "env": case.env,
        "live_pid": case.live_pid,
        "recorded_home": str(home),  # SQLite rows and long ages refer to this run
        "recorded_plugin": str(root),
        "recorded_at": int(started),
        "seed": seeded,
        "steps": steps,
    })


# ---- keep-warm ----------------------------------------------------------------------

MODEL = _lib.OPUS
SID = _lib.sid("one")
TRANSCRIPT = f".claude/projects/{_lib.PROJECT}/{SID}.jsonl"
CONTEXT = 150_000
STUB = '''import json, os, sys
row = {"argv": sys.argv[1:], "cwd": os.getcwd(),
       "ping_env": os.environ.get("TOKEN_OPTIMIZER_KEEPWARM_PING"),
       "claudecode": os.environ.get("CLAUDECODE")}
with open(os.environ["CLAUDE_STUB_LOG"], "a", encoding="utf-8") as stream:
    stream.write(json.dumps(row) + "\\n")
read = 0 if os.environ.get("CLAUDE_STUB_MISS") else 150000
print(json.dumps({"total_cost_usd": 0.09, "is_error": False,
                  "usage": {"cache_read_input_tokens": read, "cache_creation_input_tokens": 10}}))
'''


def trends_db(ctx):
    """Without trends.db the decision stops with "error" before it looks at anything."""
    scripts = ctx.root / "skills" / "token-optimizer" / "scripts"
    code = "import sys; sys.path.insert(0, sys.argv[1]); import measure; measure._init_trends_db().close()"
    ctx.python(["-c", code, scripts])


def history(ctx, age=100, returned=90):
    counts = {"at_risk": 100, "returned": returned}
    ctx.js("snap/keepwarm_return_history.json",
           {"built_at": ctx.now - age, "buckets": {b: counts for b in ("3300", "6900", "10500")}})


def switched_on(ctx):
    ctx.js("snap/config/config.json", {"keepwarm_auto": True})


def config(**values):
    return lambda ctx: ctx.js("snap/config/config.json", values)


def ledger(count, session=SID, age=200, **extra):
    def seed(ctx):
        rows = [dict({"source": "claude-code-mod", "action": "warm", "auto": True, "status": "ok",
                      "proof": True, "session_id": session, "action_id": f"a{i}",
                      "ts": ctx.now - age - i}, **extra) for i in range(count)]
        ctx.put("snap/keepwarm_ledger.jsonl", "".join(json.dumps(r) + "\n" for r in rows))

    return seed


def paused_transcript(idle=3400, tokens=CONTEXT, rel=TRANSCRIPT):
    """One finished turn `idle` seconds ago whose cache was written for an hour."""
    def seed(ctx):
        line = {
            "type": "assistant", "sessionId": SID, "timestamp": _lib.iso(ctx.now - idle),
            "cwd": str(ctx.home / "project"), "requestId": "req_kw", "isSidechain": False,
            "message": {"id": "msg_kw", "role": "assistant", "model": MODEL,
                        "usage": _lib.usage(0, 50, 0, w1h=tokens),
                        "content": [{"type": "text", "text": "Done."}]},
        }
        ctx.put(rel, json.dumps(line) + "\n", idle)

    return seed


def event(rel=TRANSCRIPT):
    def stdin(home):
        info = (home / rel).stat()
        return json.dumps({"transcript_path": str(home / rel), "byte_size": info.st_size,
                           "transcript_mtime": info.st_mtime}).encode("utf-8")

    return stdin


def decide_argv(context=CONTEXT, idle=3400, model=MODEL, lifetime=3600, five=10, week=10):
    argv = ["--session", SID, "--context-tokens", str(context), "--idle-seconds", str(idle),
            "--model", model, "--lifetime", str(lifetime)]
    if five is not None:
        argv += ["--five-hour-pct", str(five), "--week-pct", str(week)]
    return argv


def says(action, reason):
    def want(result):
        answer = json.loads(result.out)
        return (answer["action"], answer["reason"]) == (action, reason)

    return want


def fired(reason, times):
    """The answer's reason, and how often `claude` was started."""
    def want(result):
        calls = len(result.after.get("claude-calls.jsonl", b"").splitlines())
        answer = json.loads(result.out)
        return (answer["reason"], answer["fired"], calls) == (reason, bool(times), times)

    return want


def keepwarm_cases():
    def decide(name, want, seed=(switched_on, history), env=None, **args):
        step = we.Step(["keepwarm-decide", *decide_argv(**args), "--json"], want=says(*want))
        return we.Case("keepwarm-decide", name, [step], seed=(trends_db, *seed), env=env or {})

    def headless(name, reason, times=0, seed=(), env=None, rel=TRANSCRIPT, idle=3400, **args):
        argv = ["keepwarm-decide", "headless", *decide_argv(idle=idle, **args)]
        step = we.Step(argv, stdin=event(rel), want=fired(reason, times))
        seeds = (trends_db, history, paused_transcript(idle, rel=rel), *seed)
        return we.Case("keepwarm-decide", f"headless {name}", [step], seed=seeds, env=env or {})

    on = (switched_on, history)
    return [
        decide("ping", ("ping", "due")),
        decide("off by default", ("stop", "off"), seed=(history,)),
        decide("kill switch", ("stop", "off"), env={"TOKEN_OPTIMIZER_KEEPWARM_DISABLE": "1"}),
        decide("short cache", ("stop", "lifetime"), lifetime=300),
        decide("small context", ("stop", "small"), context=99_999),
        decide("unpriced model", ("stop", "unpriced"), model="not-a-model"),
        decide("five hour limit", ("stop", "limits"), five=80),
        decide("week limit", ("stop", "limits"), week=90),
        decide("no meters", ("stop", "meters-unknown"), five=None),
        decide("pause cap", ("stop", "cap-pause"), seed=(*on, ledger(2))),
        decide("session cap", ("stop", "cap-session"), seed=(*on, ledger(4, age=7200))),
        decide("day cap", ("stop", "cap-day"), seed=(*on, ledger(8, session="other"))),
        decide("failed proof", ("stop", "failed-proof"), seed=(*on, ledger(1, age=7200, proof=False))),
        decide("broken ledger", ("stop", "accounting-unavailable"),
               seed=(*on, lambda ctx: ctx.put("snap/keepwarm_ledger.jsonl", "{not json\n"))),
        decide("future row", ("stop", "accounting-unavailable"), seed=(*on, ledger(1, age=-3600))),
        decide("no history", ("stop", "no-history"), seed=(switched_on,)),
        decide("stale history", ("stop", "no-history"),
               seed=(switched_on, lambda ctx: history(ctx, age=8 * we.DAY))),
        decide("not worth it", ("stop", "not-worth-it"),
               seed=(switched_on, lambda ctx: history(ctx, returned=1))),
        headless("fires once", "proved", 1),
        headless("cache miss latches", "unproved-cache-read", 1, env={"CLAUDE_STUB_MISS": "1"}),
        headless("switched off", "settings-disabled", seed=(config(keepwarm_auto=False),)),
        headless("kill switch", "kill-switch", env={"TOKEN_OPTIMIZER_KEEPWARM_DISABLE": "1"}),
        headless("inside a ping", "ping-process", env={"TOKEN_OPTIMIZER_KEEPWARM_PING": "1"}),
        headless("consent declined", "consent-declined", seed=(config(v5_keepwarm=False),)),
        headless("latched", "headless-proof",
                 seed=(lambda ctx: ctx.put("snap/keepwarm-headless-unproved", "failed x"),)),
        headless("limits", "limits", five=85),
        headless("day cap", "cap-day", seed=(ledger(8, session="other"),)),
        headless("not due yet", "not-due", idle=100),
        headless("cache expired", "cache-expired", idle=3599),
        headless("outside projects", "snapshot-unavailable", rel=f"project/{SID}.jsonl"),
    ]


# ---- main ---------------------------------------------------------------------------


def record_commands(out, group, cases, base, root, stub_log):
    failures = 0
    for number, case in enumerate(cases):
        try:
            record_case(out, group, number, case, root, base, stub_log)
        except Exception:  # noqa: BLE001 - one broken case must not hide the rest
            failures += 1
            print(f"FAIL {group}: {case.command}: {case.name}\n{traceback.format_exc()}")
    print(f"{group}: {len(cases) - failures} of {len(cases)} cases recorded")
    return failures


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("outdir")
    parser.add_argument("--only", choices=("redaction", "writes", "keepwarm"))
    args = parser.parse_args()
    if os.environ.get("GITHUB_ACTIONS") != "true":
        print("record_fixtures: refusing to run outside GitHub Actions")
        return 2
    out = Path(args.outdir).resolve()
    if out.exists():
        shutil.rmtree(out)

    failures = 0
    if args.only in (None, "redaction"):
        record_redaction(out)
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as tmp:
        base = Path(tmp).resolve()
        for name in ("tmp", "programdata", "stub"):
            (base / name).mkdir()
        version_stub = b"@echo off\r\necho 2.1.300 (Claude Code)\r\n"
        (base / "stub" / "claude.cmd").write_bytes(version_stub)
        root = hd.plugin_root(base)
        if args.only in (None, "writes"):
            cases = [c for c in we.all_cases() if c.command in DESTRUCTIVE]
            failures += record_commands(out, "writes", cases, base, root, False)
        if args.only in (None, "keepwarm"):
            (base / "stub" / "claude_stub.py").write_text(STUB, encoding="utf-8")
            launcher = f'@"{sys.executable}" "%~dp0claude_stub.py" %*\r\n'
            (base / "stub" / "claude.cmd").write_bytes(launcher.encode("utf-8"))
            if Path(shutil.which("claude", path=str(base / "stub")) or "").parent != base / "stub":
                raise RuntimeError("the claude stub is not the one that would run")
            we.SCOPE = we.SCOPE | {"keepwarm-decide"}
            failures += record_commands(out, "keepwarm", keepwarm_cases(), base, root, True)
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())

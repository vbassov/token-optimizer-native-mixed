"""Check the read-only and report commands of toidx against measure.py (Windows; run by CI).

    python native/tests/command_equivalence_reports.py path/to/toidx.exe
        [--only COMMAND] [--fixture NAME]

Each fixture is a fake home inside a temporary directory (the dashboard scenarios plus a few
below). For every command: Python runs in the home, the home is restored from a copy and toidx
runs at the same paths. Compared: exit code, stdout, and every file and SQLite row the command
created, changed or deleted. Masked: clocks of this run, random ids, the home and plugin paths.
Exit 75 (toidx handed off) is a failure.

Not compared by design: lock files (no data in them; of a lease file only that it exists),
toidx's own parse cache under <data>/toidx, what PowerShell writes about itself under AppData
when Python calls it, and the doctor row that names the interpreter (Python) or the binary (toidx).
"""
import argparse
import difflib
import importlib
import json
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
import traceback
from contextlib import nullcontext
from datetime import datetime, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import hook_equivalence as he  # noqa: E402
import hook_equivalence_dashboard as hd  # noqa: E402
from dashboard_scenarios import _lib  # noqa: E402

DAY = _lib.DAY
TIMEOUT = 300
HANDOFF = 75
# Under the home: toidx's own caches and PowerShell's profile data. Neither is the command's output.
SKIPPED = (".cache/", "snap/toidx/", "AppData/Local/Microsoft/")


# ---- fixtures beyond the dashboard scenarios ----------------------------------------

def _used(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    return {"collect": True, "events": _lib.events()}


def _checkpoints(home, now):
    spec = _used(home, now)
    base = ".claude/token-optimizer/checkpoints"
    one, two = _lib.sid("one"), _lib.sid("two")
    for name, age in ((f"{one}-20261201-101010-u0123456789abcdef-stop.md", 1200),
                      (f"{one}-20261130-090000-u00000000000000aa.md", 5 * 3600 + 600),
                      (f"{two}-20261125-080000-auto.md", 12 * DAY),
                      (".checkpoint-partial.md", 60)):
        _lib.put(home, f"{base}/{name}", "# Session checkpoint\n\n## Next step\nFinish the parser.\n", now - age)

    def aware(age):
        return datetime.fromtimestamp(now - age, timezone.utc).isoformat()

    events = [
        {"timestamp": aware(20 * DAY), "trigger": "stop", "session_id": two, "fill_pct": 40, "quality_score": 90},
        {"timestamp": aware(3 * DAY), "trigger": "auto", "session_id": two, "quality_unmeasured": True},
        {"timestamp": aware(DAY).replace("+00:00", "Z"), "trigger": "stop", "session_id": one,
         "fill_pct": 55.5, "quality_score": 81},
        {"timestamp": aware(3600), "trigger": "milestone-50", "session_id": one, "placeholder": True},
    ]
    _lib.put(home, ".claude/token-optimizer/checkpoint-events.jsonl",
             "".join(json.dumps(e) + "\n" for e in events), now - 3600)
    return spec


def _drift(home, now):
    spec = _used(home, now)
    _lib.put(home, "snap/auto-snapshots/snap_20260101_000000.json", json.dumps({
        "timestamp": "2026-01-01T00:00:00", "total_overhead": 2000, "skill_count": 0, "skill_tokens": 0,
        "mcp_server_count": 2, "mcp_tokens": 900, "claude_md_tokens": 50, "memory_md_tokens": 0}), now - 30 * DAY)
    return spec


def _cohorts(home, now):
    spec = _used(home, now)
    _lib.put(home, "snap/cohort_tripwire.json", json.dumps(
        {"demoted": [["python", "64-256KB"], ["go", "16-64KB"]], "promoted_at": {}}), now - DAY)
    return spec


def _stores(home, now):
    spec = _used(home, now)
    old = now - 2 * DAY
    for rel in ("snap/session-store/one.json", "snap/tool-archive/one/result.json", "snap/dashboard.html",
                "snap/daemon-token", "snap/logs/daemon.log", ".claude/token-optimizer/checkpoints/a.md"):
        _lib.put(home, rel, "x" * len(rel), old)
    _lib.put(home, "snap/config/config.json", json.dumps({"enterprise_consent_shown": True}), old)
    return spec


def _grow(home, now):
    _lib.put(home, ".claude/skills/deploy/SKILL.md",
             "---\nname: deploy\ndescription: Ship a release to production.\n---\n\nRun the script.\n", now - DAY)
    _lib.put(home, ".claude/rules/tests.md", "Write the test first.\n" * 30, now - DAY)


LOCAL = {
    "checkpoints": {"seed": _checkpoints},
    "drift": {"seed": _drift},
    "cohorts": {"seed": _cohorts},
    "stores": {"seed": _stores},
    # measure.py itself writes the two snapshots `compare` reads.
    "snapshots": {"seed": _used, "setup": [["snapshot", "before"], _grow, ["snapshot", "after"]]},
}


def fixture(name):
    if name in LOCAL:
        return LOCAL[name]
    return importlib.import_module(f"dashboard_scenarios.{name}").SCENARIO


# ---- what runs where ----------------------------------------------------------------

SAVINGS = ["empty_home", "base", "savings_core_ledger", "savings_counted_ledger", "savings_structural_ledger",
           "savings_routing_tracking", "savings_story_install"]
KEEPWARM = ["empty_home", "base", "cache_keepwarm", "gap_keepwarm_booking"]
SETUP = ["empty_home", "base", "manage_inventory", "coach_patterns"]
ONE = _lib.sid("one")
BOTH = [[], ["--json"]]

CASES = [
    ("savings", [*BOTH, ["--days", "7", "--json"]], SAVINGS),
    ("trends", [*BOTH, ["--days", "7", "--json"], ["--bogus"]], ["empty_home", "base", "savings_story_trend"]),
    ("pilot-report", BOTH, SAVINGS),
    ("report", [[]], [*SETUP, "plan_recommendations"]),
    ("snapshot", [["before"], ["bad label"]], ["empty_home", "manage_inventory"]),
    ("compare", [[]], ["empty_home", "snapshots"]),
    ("compression-stats", [*BOTH, ["--days", "7"]], ["empty_home", "base", "cohorts", "savings_counted_ledger"]),
    ("session-cost", [[], ["--json"], ["parser"], ["yesterday", "--json"], ["--id", ONE],
                      ["--days", "2", "--limit", "1"]], ["empty_home", "base"]),
    ("cache-report", [*BOTH, ["--fresh"], ["--verbose", "--json"]], ["empty_home", "base", "cache_rebuilds"]),
    ("keepwarm-report", BOTH, KEEPWARM),
    ("keepwarm-quota-value", BOTH, KEEPWARM),
    ("keepwarm-forecast", BOTH, KEEPWARM),
    ("keepwarm-backfill", [*BOTH, ["--no-fence"]], KEEPWARM),
    ("quick", BOTH, [*SETUP, "plan_recommendations"]),
    ("next", [*BOTH, ["--all"], ["--refresh-cache"]], ["empty_home", "base", "gap_refresh_writers",
                                                      "savings_core_ledger"]),
    ("coach", BOTH, [*SETUP, "plan_recommendations"]),
    ("deterministic-candidates",
     [["--budget", "60"], ["--budget", "60", "--json"], ["--budget", "60", "--no-cache", "--json"]],
     ["empty_home", "base", "coach_patterns"]),
    ("compact-advice", [*BOTH, ["--days", "7", "--json"]], ["empty_home", "base", "quality_compacted"]),
    ("quality", [[], ["--json"], [ONE], [ONE, "--json"], ["current"], ["no-such-session"]],
     ["empty_home", "base", "quality_compacted", "quality_no_messages"]),
    ("health", [[]], ["empty_home", "base", "health_local_bin"]),
    ("doctor", BOTH, ["empty_home", "base", "hooks_settings", "hooks_plugin_cache"]),
    ("drift", BOTH, ["empty_home", "drift"]),
    ("cohorts", [[], ["status", "--json"], ["evaluate", "--force"], ["promote", "go:16-64KB", "bad"]],
     ["empty_home", "cohorts"]),
    ("route", [[], ["--task", "fix a typo in the readme"], ["--task=migrate the auth database", "--json"],
               ["design", "the", "--sharding", "architecture"]], ["empty_home"]),
    ("v5", [[], ["status", "--json"], ["info", "quality_nudges"], ["info", "nothing"], ["bogus"]],
     ["empty_home", "manage_inventory"]),
    ("security-report", BOTH, ["empty_home", "stores"]),
    ("list-checkpoints", [[]], ["empty_home", "checkpoints"]),
    ("checkpoint-stats", [*BOTH, ["--days", "30", "--json"]], ["empty_home", "checkpoints"]),
]


# ---- masks --------------------------------------------------------------------------

ISO = re.compile(r"\d{4}-\d\d-\d\d[T ]\d\d:\d\d(?::\d\d(?:\.\d+)?)?(?:Z|[+-]\d\d:?\d\d)?")
STAMP = re.compile(r"(?<!\d)(\d{8})([-_])(\d{6})(?!\d)")
EPOCH = re.compile(r"(?<![\w.])\d{10}(?:\.\d+)?(?![\w.])")
UUID4 = re.compile(r"\b[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\b")


class Masks:
    """`window` holds the epoch seconds the two runs of one case took: only a clock reading
    inside it, or a whole number of days before it (a report's window start), is masked.
    The number of days stays visible, so a wrong window still differs."""

    def __init__(self, home, root, window):
        self.roots = (("home", home), ("plugin", root))
        self.low, self.high = window[0] - 2, window[1] + 2

    def recent(self, epoch):
        return self.low <= epoch <= self.high

    def clock(self, epoch):
        """The mask for an epoch taken from this run's clock, else None."""
        if self.recent(epoch):
            return "<now>"
        days = -int((epoch - self.low) // DAY)  # the fewest days that reach the window
        return f"<now-{days}d>" if 0 < days <= 4000 and self.recent(epoch + days * DAY) else None

    def _iso(self, match):
        try:
            when = datetime.fromisoformat(match.group(0).replace("Z", "+00:00"))
        except ValueError:
            return match.group(0)
        stamps = [when.timestamp()]  # a naive value is local time ...
        if when.tzinfo is None:
            stamps.append(when.replace(tzinfo=timezone.utc).timestamp())  # ... or naive UTC
        return next(filter(None, map(self.clock, stamps)), match.group(0))

    def _stamp(self, match):
        try:
            when = datetime.strptime(match.group(1) + match.group(3), "%Y%m%d%H%M%S")
        except ValueError:
            return match.group(0)
        near = self.recent(when.timestamp()) or self.recent(when.replace(tzinfo=timezone.utc).timestamp())
        return "<now>" if near else match.group(0)

    def text(self, value):
        value = he.MEASURE_RE.sub("<measure>", value)
        for name, path in self.roots:
            for variant, suffix in he.fx_variants(path):
                value = value.replace(variant, f"<{name}{suffix}>")
        value = ISO.sub(self._iso, value)
        value = STAMP.sub(self._stamp, value)
        value = EPOCH.sub(lambda m: self.clock(float(m.group(0))) or m.group(0), value)
        value = UUID4.sub("<uuid>", value)
        value = re.sub(r'("pid": )\d+', r"\g<1>0", value)
        value = re.sub(r'("(?:last_tick_age|elapsed_ms|elapsed_s|elapsed_seconds)": )[-+0-9.eE]+', r"\g<1>0", value)
        return re.sub(r"\b\d+m ago\b", "<n>m ago", value)

    def value(self, item):
        if isinstance(item, str):
            return self.text(item)
        if isinstance(item, (int, float)) and item > 1_000_000_000:
            return self.clock(item) or item
        if isinstance(item, bytes):
            try:
                return self.text(item.decode("utf-8"))
            except UnicodeDecodeError:
                return item.hex()
        if isinstance(item, dict):
            return {self.text(k): self.value(v) for k, v in item.items()}
        if isinstance(item, (list, tuple)):
            return [self.value(v) for v in item]
        return item


# ---- state --------------------------------------------------------------------------

def dump_db(path):
    conn, copy_dir = he._dump_connect(path)
    try:
        out = {"journal_mode": conn.execute("PRAGMA journal_mode").fetchone()[0]}
        objects = conn.execute("SELECT name, type, sql FROM sqlite_master ORDER BY name").fetchall()
        out["schema"] = [(name, sql) for name, _, sql in objects if "_fts_" not in name]
        for name, kind, _ in objects:
            if kind != "table" or "_fts_" in name:  # FTS5 internals vary by SQLite version
                continue
            try:
                rows = conn.execute(f'SELECT * FROM "{name}" ORDER BY rowid').fetchall()
            except sqlite3.OperationalError:  # WITHOUT ROWID: primary-key order
                rows = conn.execute(f'SELECT * FROM "{name}"').fetchall()
            out[f"table {name}"] = rows
        return out
    finally:
        conn.close()
        if copy_dir is not None:
            shutil.rmtree(copy_dir, ignore_errors=True)


def state(home):
    he._settle(home)
    out = {}
    for path in sorted(home.rglob("*")):
        rel = path.relative_to(home).as_posix()
        if rel.startswith(SKIPPED) or "__pycache__" in rel or rel.endswith(("-wal", "-shm", "-journal", ".lock",
                                                                            ".guard")):
            continue
        if path.is_symlink():  # the fixtures hold dangling ones, which cannot be read
            out[rel] = f"link to {path.readlink()}"
        elif path.is_dir():
            continue
        elif rel.endswith((".lease", ".qlease")):
            out[rel] = "<lease>"  # a pid, a nonce and deadlines
        else:
            out[rel] = dump_db(path) if rel.endswith(".db") else path.read_bytes()
    return out


def written(before, after):
    """{path: new content, or None when deleted} for everything the command touched."""
    changed = {rel: value for rel, value in after.items() if before.get(rel) != value}
    changed.update({rel: None for rel in before if rel not in after})
    return changed


def lines(value):
    if value is None:
        return ["(deleted or not written)"]
    if isinstance(value, str) and value.startswith("{") and "\n" not in value.rstrip():
        try:  # a one-line JSON document: one line per field, so the difference is visible
            value = json.loads(value)
        except ValueError:
            pass
    if isinstance(value, dict):
        return json.dumps(value, indent=1, default=repr).splitlines()
    return str(value).splitlines()


def diff(label, python, toidx):
    print(f"    {label}:")
    out = list(difflib.unified_diff(lines(python), lines(toidx), "python", "toidx", lineterm="", n=2))
    if not out:  # only line endings or a type differ
        out = [f"python {python!r}"[:600], f"toidx  {toidx!r}"[:600]]
    for line in out[:60]:
        print("      " + line[:400])


# ---- running ------------------------------------------------------------------------

def environment(root, home, base, now, extra):
    env = hd.scenario_env(root, home, now, extra)
    env.pop("TOIDX_DASHBOARD_NOW", None)  # these commands run on the real clock
    tmp = base / "tmp"
    tmp.mkdir(exist_ok=True)
    env.update(CLAUDE_CONFIG_DIR=str(home / ".claude"), TEMP=str(tmp), TMP=str(tmp),
               PYTHONDONTWRITEBYTECODE="1", TOKEN_OPTIMIZER_PYTHON=sys.executable)
    for key in ("HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "CLAUDE_CONFIG_DIR",
                "TOKEN_OPTIMIZER_SNAPSHOT_DIR", "TEMP"):
        if base not in Path(env[key]).parents:
            raise RuntimeError(f"{key}={env[key]} is outside the temporary directory")
    return env


def run(argv, env, cwd):
    return subprocess.run([str(a) for a in argv], env=env, cwd=cwd, input=b"", capture_output=True,
                          timeout=TIMEOUT, check=False)


def restore(home, pristine):
    for _ in range(50):
        # A file can vanish or stay open for a moment (FileNotFoundError does not mean the
        # whole tree is gone): retry until the folder no longer exists.
        shutil.rmtree(home, ignore_errors=True)
        if not home.exists():
            break
        time.sleep(0.2)
    hd.copy_home(pristine, home)


def interpreter_row(stdout):
    """doctor: the one row that differs by design (see uc_doctor_windows.go)."""
    stdout = re.sub(r"Python \d+\.\d+\.\d+:   >= 3\.12", "tokopt:   native binary", stdout)
    return re.sub(r'"Python \d+\.\d+\.\d+",(\s+"detail": )">= 3\.12"', r'"tokopt",\1"native binary"', stdout)


def intended(python, toidx):
    """Masked stdout without the differences made on purpose: toidx names itself in its
    hints and tells to install the plugin (there is no install.sh any more)."""
    python = python.replace("not detected (run install.sh)", "not detected (install the plugin)")
    return python, toidx.replace("<plugin:fwd>/native-bin/tokopt.exe", "<measure>")


def to_millis(stdout):
    """File times: Python rounds the float to a microsecond, Go cuts it from the filesystem
    value, so the last digits may differ by one."""
    return re.sub(r'("mtime": "[^"]*\.\d{3})\d{3}"', r'\1"', stdout)


class Fixture:
    def __init__(self, name, base, root, exe):
        scenario = fixture(name)
        self.root, self.exe = root, exe
        self.home, self.pristine = base / name / "home", base / name / "pristine"
        self.measure = root / "skills" / "token-optimizer" / "scripts" / "measure.py"
        now = int(time.time())
        self.work = self.home / "work"
        self.work.mkdir(parents=True)
        (self.home / ".claude").mkdir()
        spec = dict(scenario["seed"](self.home, now), now=now)
        self.env = environment(root, self.home, base, now, scenario.get("env", {}))
        spec_file = base / name / "spec.json"
        spec_file.write_text(json.dumps(spec), encoding="utf-8")
        self._must(run([sys.executable, hd.RUNNER, "prepare", root, spec_file], self.env, self.work), "seeding")
        for step in scenario.get("setup", []):
            if callable(step):
                step(self.home, now)
            else:
                self._must(run([sys.executable, self.measure, *step], self.env, self.work), f"setup {step}")
        he.record(self.home, self.env)
        (self.home / "snap").mkdir(exist_ok=True)
        (self.home / "snap" / "next_refresh.lock").touch()
        hd.copy_home(self.home, self.pristine)

    def _must(self, proc, what):
        if proc.returncode:
            raise RuntimeError(f"{what} failed: {hd.tail(proc)}")

    def hold(self, command, argv):
        """Holding next's refresh lock keeps both sides from starting the detached worker;
        the worker itself is compared by the --refresh-cache case.

        coach starts the detached recommendations refresh on both sides. That worker outlives
        its run and writes into the home restored for the other side, so its lock is held too."""
        if command == "coach":
            (self.home / "snap" / "usage_recommendations_refresh.lock").write_text("held", encoding="ascii")
        if command != "next" or "--refresh-cache" in argv:
            return nullcontext()
        # From the fake plugin's scripts, which main() puts on sys.path.
        provenance = importlib.import_module("hook_provenance")
        return provenance._exclusive(self.home / "snap" / "next_refresh.lock")

    def case(self, command, argv):
        results = []
        started = time.time()
        for head in ([sys.executable, self.measure], [self.exe]):
            restore(self.home, self.pristine)
            before = state(self.home)
            with self.hold(command, argv):
                proc = run([*head, command, *argv], self.env, self.work)
            results.append((proc, written(before, state(self.home))))
        masks = Masks(self.home, self.root, (started, time.time()))
        return compare(command, results, masks)


def compare(command, results, masks):
    """Returns the printable problems of one case as (label, python, toidx) triples."""
    (py, py_files), (go, go_files) = results
    problems = []
    if b"Traceback (most recent call last)" in py.stderr:
        problems.append(("Python raised", py.stderr.decode("utf-8", "replace")[-1500:], ""))
    if go.returncode == HANDOFF:
        problems.append(("toidx handed off (exit 75)", "", go.stderr.decode("utf-8", "replace")[-1500:]))
        return problems
    if py.returncode != go.returncode:
        problems.append(("exit code and stderr",
                         f"{py.returncode}\n{py.stderr.decode('utf-8', 'replace')[-1500:]}",
                         f"{go.returncode}\n{go.stderr.decode('utf-8', 'replace')[-1500:]}"))
    out = [p.stdout.decode("utf-8", "backslashreplace") for p in (py, go)]
    if command == "doctor":
        out[0] = interpreter_row(out[0])
    a, b = intended(*(to_millis(masks.text(text)) for text in out))
    if a != b:
        problems.append(("stdout", a, b))
    a, b = (masks.value(files) for files in (py_files, go_files))
    for rel in sorted(set(a) | set(b)):
        missing = object()
        left, right = a.get(rel, missing), b.get(rel, missing)
        if left != right:
            problems.append((f"file {rel}", "(untouched)" if left is missing else left,
                             "(untouched)" if right is missing else right))
    return problems


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("exe")
    parser.add_argument("--only", help="one command")
    parser.add_argument("--fixture", help="one fixture")
    args = parser.parse_args()
    source = Path(args.exe).resolve()

    plan = {}
    for command, variants, names in CASES:
        if args.only and command != args.only:
            continue
        for name in names:
            if args.fixture in (None, name):
                plan.setdefault(name, []).extend((command, argv) for argv in variants)
    if not plan:
        print("no case")
        return 2

    total = failures = 0
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as tmp:
        base = Path(tmp).resolve()
        root = hd.plugin_root(base)
        # toidx looks for its plugin root above its own folder first: run a copy inside the fake plugin.
        exe = root / "native-bin" / source.name
        exe.parent.mkdir()
        shutil.copy2(source, exe)
        sys.path.insert(0, str(root / "skills" / "token-optimizer" / "scripts"))
        for name, cases in plan.items():
            try:
                prepared = Fixture(name, base, root, exe)
            except Exception:  # noqa: BLE001 - one broken fixture must not hide the others' verdicts
                print(f"{name}: FAIL (harness) {traceback.format_exc()[-2000:]}")
                total += len(cases)
                failures += len(cases)
                continue
            for command, argv in cases:
                label = f"{name}: {' '.join([command, *argv])}"
                total += 1
                try:
                    problems = prepared.case(command, argv)
                except Exception:  # noqa: BLE001
                    problems = [("harness", traceback.format_exc()[-2000:], "")]
                print(f"{label}: {'DIFF' if problems else 'equal'}", flush=True)
                for problem in problems[:12]:
                    diff(*problem)
                failures += bool(problems)
    print(f"{total} cases, {failures} failures")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())

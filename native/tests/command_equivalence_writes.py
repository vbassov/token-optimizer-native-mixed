"""Check the toidx commands that write or delete against measure.py (Windows; CI).

    python native/tests/command_equivalence_writes.py path/to/toidx.exe
        [--only COMMAND] [--case TEXT]

Each case seeds a fake home inside a temporary directory. Python runs its steps there,
the home is restored from the seeded copy and toidx runs the same steps at the same
paths. Compared after every step: exit code, stdout, every file (bytes) and directory,
and the schema and rows of every SQLite file. Masked: clocks of this case, random ids,
interpreter and plugin paths. Exit 75 (toidx handed off) is a failure, except for the
forms native/commands-spec.md says hand off. Lock files hold no data and are skipped.

Safety: HOME, USERPROFILE, CLAUDE_CONFIG_DIR, APPDATA, LOCALAPPDATA, TEMP, PROGRAMDATA
and the snapshot directory are all inside the temporary directory (checked before every
run). TOKEN_OPTIMIZER_SNAPSHOT_DIR makes both implementations treat the run as
sandboxed (_daemon_snapshot_sandboxed / ssDmnSandboxed), so `cleanup` never touches
the scheduled task or the daemon. A stub claude.cmd is first on PATH, so the
`claude --version` probe of `subagent-cache enable` never starts a real Claude Code.

Left out on purpose:
- purge --force with a live PID: it terminates a process. --force only sees a dead PID;
  a live PID (the harness's own ping) is used only without --force.
- setup-daemon and anything else that registers or removes a scheduled task.
- apply-safe's interactive y/N question (it needs a console).
- applying the cold_guard, keepwarm_auto and autocompact_window lanes (they need long
  event histories); applies are limited with --only to skills and MCP servers, and the
  cold_guard lane is covered through --undo.
- OS error texts after a failed delete or move (Go only approximates them).
"""

import _winapi
import argparse
import io
import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import traceback
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import command_equivalence_reports as cer
import hook_equivalence as he
import hook_equivalence_dashboard as hd
import hook_equivalence_guard as hg
from dashboard_scenarios import _lib

DAY = _lib.DAY
HANDOFF = 75
TIMEOUT = 300
DEAD_PID = 999999996
PROJECT = f".claude/projects/{_lib.PROJECT}"
ONE = _lib.sid("one")
NEW = _lib.sid("new")
BIG = _lib.sid("big")
SCOPE = frozenset(
    """purge cleanup archive-cleanup consent apply-safe inject-routing inject-coach
    setup-coach-injection setup-hook setup-quality-bar setup-smart-compact
    plugin-cleanup subagent-cache compact-capture compact-restore compact-instructions
    memory-review jsonl-trim jsonl-dedup attention-optimize read-cache-clear
    set-baseline pricing-tier skill mcp""".split()  # noqa: SIM905
)


# ---- case model ---------------------------------------------------------------------


@dataclass
class Result:
    code: int
    out: str
    err: str
    before: dict
    after: dict


@dataclass
class Step:
    argv: object  # list of str, or callable(this side's earlier stdouts) -> list
    stdin: object = b""  # bytes, or callable(home) -> bytes
    changes: bool = False  # the fixture is only useful if Python changed the tree
    expect: str = "same"  # "same", "handoff" or "handoff-ok" (the spec allows 75)
    check: object = None  # callable(py, go) -> problems, for a documented difference
    want: object = None  # callable(py) -> bool: the fixture reached what it targets
    py_crash: bool = False  # measure.py itself raises on this input


@dataclass
class Case:
    command: str
    name: str
    steps: list
    seed: tuple = ()  # callables(ctx), run once; both sides get a copy of the result
    late: object = None  # callable(ctx), run after each restore (junctions, pid file)
    env: dict = field(default_factory=dict)
    live_pid: bool = False
    stderr: bool = False  # the command reports on stderr: compare it too
    fresh_minute: bool = False  # output depends on the minute: do not straddle one


@dataclass
class Ctx:
    root: Path
    base: Path
    home: Path
    now: int
    env: dict
    pid: int = 0

    def put(self, rel, text, age=10 * DAY):
        return _lib.put(self.home, rel, text, self.now - age)

    def js(self, rel, value, age=10 * DAY):
        return self.put(rel, json.dumps(value, indent=2) + "\n", age)

    def age(self, rel, age):
        os.utime(self.home / rel, (self.now - age, self.now - age))

    def python(self, argv, stdin=b""):
        proc = subprocess.run(
            [sys.executable, *map(str, argv)],
            env=self.env,
            cwd=self.home / "project",
            input=stdin,
            capture_output=True,
            timeout=TIMEOUT,
            check=False,
        )
        if proc.returncode:
            raise RuntimeError(f"seeding {argv} failed: {hd.tail(proc)}")


def steps(*argvs, **options):
    """Steps with the same options, one per argv."""
    return [Step(list(argv), **options) for argv in argvs]


def twice(*argv, **options):
    """A real run that must change something, then the idempotent second run."""
    return [Step(list(argv), changes=True, **options), Step(list(argv), **options)]


# ---- masks --------------------------------------------------------------------------

UPDATED = re.compile(r"<!-- updated (\d{4}-\d\d-\d\dT\d\d:\d\d) -->")
MICRO = re.compile(r"<now>-\d{6}(?!\d)")
CHECKPOINT_ID = re.compile(r"-u[0-9a-f]{16}(?![0-9a-f])")
UUID_HEX = re.compile(r"(?<![0-9a-f])[0-9a-f]{32}(?![0-9a-f])")
TRIM_ID = re.compile(r"(?<![0-9a-f])[0-9a-f]{20}(?![0-9a-f])")
FALLBACK_ID = re.compile(r"fallback-[0-9a-f]{12}(?![0-9a-f])")
MILLIS = re.compile(r'("ts": ?)(\d{13})(?!\d)')


class Masks(cer.Masks):
    """The report harness's masks plus the ids and clocks that writers generate."""

    def _updated(self, match):
        when = datetime.fromisoformat(match.group(1)).timestamp()
        if self.low - 60 <= when <= self.high:  # the block stamp drops the seconds
            return "<!-- updated <now> -->"
        return match.group(0)

    def _millis(self, match):
        if self.low <= int(match.group(2)) / 1000 <= self.high:
            return match.group(1) + "<now>"
        return match.group(0)

    def text(self, value):
        value = MILLIS.sub(self._millis, value)  # resume and once-mark stamps
        value = super().text(UPDATED.sub(self._updated, value))
        value = MICRO.sub("<now>", value)  # %Y%m%d-%H%M%S-%f backup folders
        value = CHECKPOINT_ID.sub("-u<id>", value)  # random checkpoint file suffix
        value = UUID_HEX.sub("<id>", value)  # apply-safe receipt_id (uuid4().hex)
        value = FALLBACK_ID.sub("fallback-<id>", value)  # SessionStore's random store
        return TRIM_ID.sub("<trim-id>", value)  # hash of the trim's timestamp


# ---- state --------------------------------------------------------------------------


# Journals and locks; a lease holds the writer's pid and expiry.
TRANSIENT = ("-wal", "-shm", "-journal", ".lock", ".guard", ".lease")


def tree(home):
    """Every directory, link and file under home; SQLite files as schema and rows."""
    he._settle(home)
    out = {}
    folders = [home]
    while folders:
        with os.scandir(folders.pop()) as entries:
            for entry in entries:
                path = Path(entry.path)
                rel = path.relative_to(home).as_posix()
                if rel == ".cache/token-optimizer/native-hook":  # the harness's own
                    continue
                if rel == "snap/toidx":  # toidx's own compute cache
                    continue
                if entry.name == "__pycache__":
                    continue
                attributes = entry.stat(follow_symlinks=False).st_file_attributes
                if attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT:
                    out[rel] = f"<link to {os.readlink(path)}>"
                elif entry.is_dir(follow_symlinks=False):
                    if rel != "snap":  # may exist only to hold that cache
                        out[rel + "/"] = "<dir>"
                    folders.append(path)
                elif not rel.endswith(TRANSIENT):
                    data = path.read_bytes()
                    is_db = data.startswith(b"SQLite format 3\0")
                    out[rel] = cer.dump_db(path) if is_db else data
    return out


def masked_tree(state, masks):
    out = {}
    for rel in sorted(state):  # raw order, so two stamped names keep their order
        name = key = masks.text(rel)
        number = 1
        while key in out:
            number += 1
            key = f"{name}#{number}"
        out[key] = masks.value(state[rel])
    return out


# ---- documented differences ---------------------------------------------------------


def normalise(command, python, toidx):
    if command == "purge":
        # Go drops the pointers to cleanup-duplicate-hooks (not ported) ...
        python = python.replace(
            " Run cleanup-duplicate-hooks after if uninstalling.", ""
        )
        python = re.sub(
            r"[^\n]*Tip: Run [^\n]*cleanup-duplicate-hooks[^\n]*\n", "", python
        )
        # ... and adds a NOTE under a candidate it will not delete through a link.
        toidx = re.sub(
            r" {4}NOTE: cannot confirm this path is inside [^\n]*\n", "", toidx
        )
    return python, toidx


# The setup-* commands write the running program's own command into settings.json.
SETUP = ("setup-hook", "setup-quality-bar", "setup-smart-compact")
SCRIPT = "<plugin:fwd>/skills/token-optimizer/scripts/measure.py"
PY_COMMAND = re.compile(r"[^\s\"';|]*python3?(?:\.exe)? " + re.escape(SCRIPT))
HASH = re.compile(r"(?<![0-9a-f])[0-9a-f]{64}(?![0-9a-f])")


def one_command(value, rel=""):
    """Masked output or tree of a setup-* step with each side's own command as <measure>.
    The provenance ledger hashes that command, so its hashes are masked too."""
    if isinstance(value, dict):
        return {k: one_command(v, k) for k, v in value.items()}
    if not isinstance(value, str):
        return value
    value = PY_COMMAND.sub("<measure>", value)
    value = value.replace("<plugin:fwd>/native-bin/tokopt.exe", "<measure>")
    value = value.replace(f"[ -r {SCRIPT} ]", "[ -r <measure> ]")
    return HASH.sub("<hash>", value) if rel.endswith("hook_provenance.json") else value


def go_refuses(*texts, same_code=True):
    """toidx refuses what Python goes through with: its message, nothing changed."""

    def check(py, go):
        problems = [
            (f"toidx should say {text!r}", py.out, go.out)
            for text in texts
            if text not in go.out
        ]
        if go.after != go.before:
            rels = sorted(set(go.before) | set(go.after))
            touched = [r for r in rels if go.before.get(r) != go.after.get(r)]
            problems.append(("toidx changed files", "(none)", touched))
        if same_code and py.code != go.code:
            problems.append(("exit code", py.code, go.code))
        return problems

    return check


def no_cache_hook(text):
    """setup-quality-bar with no cache hook yet: measure.py adds it with the status
    line, toidx writes only the status line (script installs are not supported)."""

    def check(py, go):
        rel, config = ".claude/settings.json", "snap/config/config.json"
        python, toidx = (json.loads(side.after[rel]) for side in (py, go))
        python.pop("hooks", None)  # the cache hook is all these cases have there
        problems = []
        if python != toidx:
            problems.append(("settings.json without the cache hook", python, toidx))
        if py.after.get(config) != go.after.get(config):
            problems.append((config, py.after.get(config), go.after.get(config)))
        if text not in go.out:
            problems.append((f"toidx should say {text!r}", py.out, go.out))
        if py.code != go.code:
            problems.append(("exit code", py.code, go.code))
        return problems

    return check


def short_usage(line):
    """A missing argument: measure.py prints its whole usage, toidx one line."""

    def check(py, go):
        problems = []
        if (py.code, go.code) != (0, 0):
            problems.append(("exit code", py.code, go.code))
        if go.out.strip() != line or not py.out.startswith("Usage:"):
            problems.append(("usage text", py.out[:300], go.out))
        if py.after != py.before or go.after != go.before:
            problems.append(("files changed", "", ""))
        return problems

    return check


def go_keeps(rel, *texts):
    """purge behind a junction: Python deletes through it, toidx leaves it alone."""

    def check(py, go):
        problems = [
            (f"toidx should say {text!r}", py.out, go.out)
            for text in texts
            if text not in go.out
        ]
        if rel not in go.after:
            problems.append(("toidx deleted through the junction", rel, ""))
        if py.code != go.code:
            problems.append(("exit code", py.code, go.code))
        return problems

    return check


# ---- seeds --------------------------------------------------------------------------


def skill(ctx, folder, name, description="Review a diff for bugs.", age=10 * DAY):
    ctx.put(
        f"{folder}/{name}/SKILL.md",
        f"---\nname: {name}\ndescription: {description}\n---\n\nDo the thing.\n",
        age,
    )
    ctx.age(f"{folder}/{name}", age)


FOREIGN_HOOKS = {
    "PostToolUse": [
        {"matcher": "Bash", "hooks": [{"type": "command", "command": "echo café"}]}
    ],
    "SessionEnd": [
        {"hooks": [{"type": "command", "command": "python C:\\t\\mine.py session-end"}]}
    ],
}


def foreign_settings(ctx, **extra):
    settings = {
        "model": "opus",
        "env": {"FOO": "bar"},
        "permissions": {"deny": ["Read(./node_modules/**)"]},
        "hooks": FOREIGN_HOOKS,
    }
    settings.update(extra)
    ctx.js(".claude/settings.json", settings)


def broken_settings(ctx):
    ctx.put(".claude/settings.json", '{"hooks": {,\n')


def cache_hook_settings(ctx, **extra):
    """foreign_settings that already hold the cache hook. toidx writes none, so with it
    both sides have the same status line work left."""
    command = "python3 C:/old/skills/token-optimizer/scripts/measure.py quality-cache"
    group = {"hooks": [{"type": "command", "command": command}]}
    hooks = dict(FOREIGN_HOOKS, UserPromptSubmit=[group])
    foreign_settings(ctx, hooks=hooks, **extra)


def custom_statusline(ctx):
    status = {"type": "command", "command": "my-status.cmd"}
    cache_hook_settings(ctx, statusLine=status)


def user_instructions(ctx):
    foreign_settings(ctx, compactInstructions="Keep the ticket number.\n")


def bad_instructions(ctx):
    foreign_settings(ctx, compactInstructions=["not", "a", "string"])


def collect_fossil(ctx):
    command = "python3 ~/.claude/skills/token-optimizer/scripts/measure.py collect -q"
    foreign_settings(
        ctx,
        hooks={"SessionEnd": [{"hooks": [{"type": "command", "command": command}]}]},
    )


def plugin_manifest(ctx):
    live = ctx.home / ".claude/plugins/cache/mkt/token-optimizer/1.0.0"
    ctx.put(".claude/plugins/cache/mkt/token-optimizer/1.0.0/plugin.json", "{}")
    ctx.js(
        ".claude/plugins/installed_plugins.json",
        {
            "version": 2,
            "plugins": {"token-optimizer@mkt": [{"installPath": str(live)}]},
        },
    )
    foreign_settings(ctx, enabledPlugins={"token-optimizer@mkt": True})


def installed(*commands):
    """Our hooks and settings, written by measure.py itself before the copy."""

    def seed(ctx):
        measure = ctx.root / "skills" / "token-optimizer" / "scripts" / "measure.py"
        for command in commands:
            ctx.python([measure, *command])

    return seed


ALL_SETUP = installed(
    ["setup-hook"],
    ["setup-quality-bar"],
    ["setup-smart-compact"],
    ["compact-instructions", "--install"],
)


def uninstall_manifests(ctx):
    gone = str(ctx.home / "gone")
    cache = ctx.home / ".claude/plugins/cache/live/token-optimizer/2.0.0"
    ctx.put(".claude/plugins/cache/live/token-optimizer/2.0.0/plugin.json", "{}")
    ctx.js(
        ".claude/plugins/installed_plugins.json",
        {
            "version": 2,
            "plugins": {
                "token-optimizer@gone": [{"installPath": gone + "\\a"}],
                "token-optimizer@empty": [],
                "token-optimizer@live": [{"installPath": str(cache)}],
                "other@gone": [{"installPath": gone + "\\b"}],
            },
        },
    )
    ctx.js(
        ".claude/plugins/known_marketplaces.json",
        {
            "gone": {"installLocation": gone + "\\gone"},
            "live": {"installLocation": str(ctx.home / ".claude/plugins")},
            "my-token-optimizer-tweaks": {"installLocation": gone + "\\tweaks"},
            "other": {"installLocation": gone + "\\other"},
        },
    )


def data_dirs(ctx):
    for number in range(10):
        ctx.put(f".claude/token-optimizer/file-{number}.json", "x" * 700 * number)
    ctx.put(".claude/token-optimizer/checkpoints/a.md", "# checkpoint\n")
    ctx.put(".claude/_backups/token-optimizer/20250101-000000/settings.json", "{}\n")
    data = ".claude/plugins/data/token-optimizer-mkt/data"
    ctx.put(f"{data}/tool-archive/s/manifest.jsonl", '{"chars": 5}\n')
    ctx.put(f"{data}/logs/daemon.log", "started\n" * 50)
    ctx.put(f"{PROJECT}/{ONE}.jsonl", "{}\n")
    foreign_settings(ctx)


def dead_daemon(ctx):
    ctx.put("snap/logs/daemon.pid", f"{DEAD_PID}\n")


def live_daemon(ctx):
    ctx.put("snap/logs/daemon.pid", f"{ctx.pid}\n")


def junction(ctx, link, target):
    (ctx.home / link).parent.mkdir(parents=True, exist_ok=True)
    _winapi.CreateJunction(str(ctx.home / target), str(ctx.home / link))


def purge_candidate_link(ctx):
    ctx.put("elsewhere/data/keep.txt", "keep\n")
    ctx.put(".claude/_backups/token-optimizer/b.json", "{}\n")


def purge_behind_link(ctx):
    ctx.put("elsewhere/backups/token-optimizer/keep.txt", "keep\n")
    ctx.put(".claude/token-optimizer/a.json", "{}\n")


def archive_session(ctx, name, entries, age, folder="snap/tool-archive"):
    lines = "".join(json.dumps({"chars": 1000 + n}) + "\n" for n in range(entries))
    ctx.put(f"{folder}/{name}/manifest.jsonl", lines + "not json\n\n", age)
    ctx.put(f"{folder}/{name}/toolu_1.json", '{"response": "x"}', age)
    ctx.age(f"{folder}/{name}", age)


def archives(ctx):
    archive_session(ctx, "old-one", 3, 3 * DAY)
    archive_session(ctx, "old-two", 2, 5 * DAY)
    archive_session(ctx, "fresh-one", 4, 600)  # ids under 6 characters are "unknown"
    ctx.put("snap/tool-archive/stray.txt", "stray", 5 * DAY)
    ctx.put("snap/tool-archive/no-manifest/r.json", "{}", 3 * DAY)
    ctx.age("snap/tool-archive/no-manifest", 3 * DAY)


def only_old_archives(ctx):
    archive_session(ctx, "old-one", 3, 3 * DAY)


def many_results(ctx):
    archive_session(ctx, "huge-session", 1200, 3 * DAY)


def junction_root_target(ctx):
    archive_session(ctx, "old-one", 3, 3 * DAY, folder="elsewhere/archive")
    (ctx.home / "snap").mkdir(exist_ok=True)


def junction_session_target(ctx):
    archive_session(ctx, "old-one", 3, 3 * DAY)
    ctx.put("elsewhere/session/keep.json", "{}", 3 * DAY)
    ctx.age("elsewhere/session", 3 * DAY)


def consented(ctx):
    ctx.js("snap/config/config.json", {"enterprise_consent_shown": True, "other": 1})


def baseline(ctx):
    ctx.put("snap/pretool_baseline.json", '{"opus_share": 0.5}\r\n')


def skills_home(ctx):
    skill(ctx, ".claude/skills", "review")
    skill(ctx, ".claude/skills", "deploy")
    ctx.put(".claude/skills/deploy/scripts/run.py", "print(1)\n")
    skill(ctx, ".claude/skills", "both")
    skill(ctx, ".claude/skills", "dup")
    skill(ctx, ".claude/_backups/skills-archived-20250101", "old-skill")
    skill(ctx, ".claude/_backups/skills-archived-20250101", "both")
    today = datetime.fromtimestamp(ctx.now).strftime("%Y%m%d")
    skill(ctx, f".claude/_backups/skills-archived-{today}", "dup")
    foreign_settings(ctx)


SERVERS = {
    "alpha": {"command": "node", "args": ["alpha.js"]},
    "beta": {"type": "http", "url": "https://example.invalid/mcp"},
}


def mcp_home(ctx):
    foreign_settings(
        ctx,
        mcpServers=SERVERS,
        _disabledMcpServers={"gamma": {"command": "gamma"}},
    )


def empty_settings(ctx):
    ctx.put(".claude/settings.json", "{}\n")


def receipts(ctx):
    snap = ctx.home / "snap"
    original = {"model": "opus", "mcpServers": SERVERS}
    current = {
        "model": "opus",
        "mcpServers": {},
        "_disabledMcpServers": SERVERS,
    }
    ctx.js(".claude/settings.json", current)
    ctx.js("snap/apply-safe-backups/settings.json", original)
    ctx.js("snap/config/config.json", {"cold_guard_mode": "ask"})
    skill(ctx, ".claude/_backups/skills-archived-20250101", "old-skill")
    archive = ctx.home / ".claude/_backups/skills-archived-20250101/old-skill"
    backup = str(snap / "apply-safe-backups" / "settings.json")

    def row(receipt, status, **more):
        return dict(
            receipt_id=receipt,
            status=status,
            ts="2025-01-01T00:00:00",
            backup_path=backup,
            **more,
        )

    def item(ident, action, **more):
        kind = ident.split(":")[0]
        return dict(id=ident, kind=kind, undo_action=action, ok=True, **more)

    lane = {"before": "warn", "after": "ask"}
    rows = [
        row("r-mcp", "complete", items=[item("unused_mcp:alpha", "enable")]),
        row(
            "r-guard",
            "complete",
            items=[item("cold_guard:ask", "lane", lane_result=lane)],
        ),
        row(
            "r-skill",
            "complete",
            items=[item("unused_skill:old-skill", "restore", archive=str(archive))],
        ),
        row("r-pending", "pending", selected_ids=["unused_mcp:beta"]),
        {
            "receipt_id": "r-pending",
            "status": "intent",
            "item": item("unused_mcp:beta", "enable"),
        },
        dict(
            row("r-nobackup", "complete", items=[]),
            backup_path=str(ctx.home / "outside.json"),
        ),
    ]
    ctx.put(
        "snap/apply_safe_receipts.jsonl",
        "".join(json.dumps(r, sort_keys=True) + "\n" for r in rows) + "garbage\n",
    )


def collect(ctx):
    """trends.db built by measure.py's own collector from the seeded transcripts."""
    spec = ctx.base / "spec.json"
    spec.write_text(json.dumps({"now": ctx.now, "collect": True}), encoding="utf-8")
    ctx.python([hd.RUNNER, "prepare", ctx.root, spec])


def attachment(session, at, value):
    record = {"type": "attachment", "sessionId": session, "timestamp": _lib.iso(at)}
    return json.dumps(dict(record, attachment=value)) + "\n"


def plan_home(ctx):
    """Unused skills, a duplicate of a plugin skill and an idle MCP server."""
    _lib.setup(ctx.home, ctx.now)
    _lib.sessions(ctx.home, ctx.now)
    start = ctx.now - DAY - 7200
    listing = {
        "type": "skill_listing",
        "isInitial": True,
        "content": "- review: Review a diff.\n- stale-skill: Old helper.\n",
        "skillCount": 2,
    }
    delta = {
        "type": "deferred_tools_delta",
        "addedNames": ["mcp__idle__search"],
        "addedLines": ["mcp__idle__search: search " + "many things " * 60],
    }
    ctx.put(
        f"{PROJECT}/{NEW}.jsonl",
        attachment(NEW, start, listing)
        + attachment(NEW, start, delta)
        + _lib.transcript(NEW, start, 6),
        DAY,
    )
    skill(ctx, ".claude/skills", "stale-skill", "An old helper " * 20, 60 * DAY)
    skill(ctx, ".claude/skills", "review", age=60 * DAY)
    skill(ctx, ".claude/skills", "dup", "Shared with a plugin " * 20, 60 * DAY)
    plugin = ".claude/plugins/cache/mkt/tools/1.0.0"
    skill(ctx, f"{plugin}/skills", "dup", "Shared with a plugin " * 20)
    ctx.js(
        ".claude/plugins/installed_plugins.json",
        {"plugins": {"tools@mkt": [{"installPath": str(ctx.home / plugin)}]}},
    )
    ctx.js(
        ".claude/settings.json",
        {
            "env": {"SLASH_COMMAND_TOOL_CHAR_BUDGET": "100000"},
            "enabledPlugins": {"tools@mkt": True},
            "mcpServers": {"idle": {"command": "node", "args": ["idle.js"]}},
        },
        60 * DAY,
    )
    collect(ctx)


def coach_home(ctx):
    """Long sessions and many never-used skills: coaching data exists."""
    _lib.setup(ctx.home, ctx.now)
    _lib.sessions(ctx.home, ctx.now)
    ctx.put(f"{PROJECT}/{BIG}.jsonl", _lib.transcript(BIG, ctx.now - DAY, 90), 3600)
    for number in range(8):
        skill(ctx, ".claude/skills", f"idle-{number}", age=60 * DAY)
    collect(ctx)


def block(section, body="old body"):
    return (
        f"<!-- TOKEN_OPTIMIZER:{section} -->\n<!-- updated 2020-01-02T03:04 -->\n"
        f"{body}\n<!-- /TOKEN_OPTIMIZER:{section} -->\n"
    )


def blocks(ctx):
    both = block("COACH") + "\n" + block("MODEL_ROUTING")
    ctx.put("project/CLAUDE.md", "# Project\n\n" + both + "\nAfter café.\n")
    ctx.put("project/.claude/CLAUDE.md", "# Local\r\n\r\n" + block("COACH"))
    ctx.put(".claude/CLAUDE.md", "# Global\n\n\n\n" + both)


def cleanup_blocks_free(ctx):
    ctx.put("project/CLAUDE.md", "# Project\n\nNo managed block.\n")


def plugins(ctx):
    root = ".claude/plugins/cache/mkt/tools"
    skill(ctx, f"{root}/1.0.0/skills", "dup")
    skill(ctx, f"{root}/1.0.0/skills", "extra")
    skill(ctx, f"{root}/0.9.0/skills", "dup")
    skill(ctx, ".claude/skills", "dup")
    skill(ctx, ".claude/skills", "extra")
    ctx.put(".claude/skills/extra/notes.md", "my notes\n")
    skill(ctx, ".claude/skills", "mine")
    ctx.js(
        ".claude/plugins/installed_plugins.json",
        {
            "plugins": {
                "tools@mkt": [{"installPath": str(ctx.home / root / "1.0.0")}],
                "gone@mkt": [{"installPath": str(ctx.home / "gone")}],
            }
        },
    )
    foreign_settings(ctx, enabledPlugins={"tools@mkt": True, "gone@mkt": True})


def sessions(ctx):
    _lib.setup(ctx.home, ctx.now)
    _lib.sessions(ctx.home, ctx.now)


def captured(ctx):
    """A checkpoint of session one, written by measure.py before the copy."""
    sessions(ctx)
    measure = ctx.root / "skills" / "token-optimizer" / "scripts" / "measure.py"
    ctx.python(
        [measure, "compact-capture", "--trigger", "stop", "--quiet"],
        payload(ONE)(ctx.home),
    )


def subagent_home(ctx):
    _lib.setup(ctx.home, ctx.now)
    _lib.sessions(ctx.home, ctx.now)
    for number in range(6):
        start = ctx.now - (number + 2) * 3600
        ctx.put(
            f"{PROJECT}/{ONE}/subagents/agent-b{number}.jsonl",
            _lib.transcript(ONE, start, 12, _lib.SONNET, sidechain=True),
            (number + 1) * 3600,
        )


def user_ttl(ctx):
    foreign_settings(ctx, subagentPromptCacheTtl="5m")


def big_transcripts(ctx):
    def record(kind, message, **extra):
        return json.dumps(dict(type=kind, message=message, **extra)) + "\n"

    def result(ident, content):
        part = {"type": "tool_result", "tool_use_id": ident, "content": content}
        return record("user", {"role": "user", "content": [part]})

    reminder = "<system-reminder>Remember the rules, café.</system-reminder>"
    other = "<system-reminder>" + "Another one. " * 40 + "</system-reminder>"
    text = (
        record("user", {"role": "user", "content": "start"})
        + record("system", reminder)
        + result("toolu_big_1", "line of output\n" * 400)
        + record("system", other)
        + record("system", reminder)
        + "this line is not JSON\n"
        + result("toolu_big_2", [{"type": "text", "text": "é" * 9000}])
        + result("toolu_small", "ok " * 50)
        + record("system", reminder)
        + record("system", other)
    )
    ctx.put(f"{PROJECT}/{BIG}.jsonl", text, 60)
    ctx.put(f"{PROJECT}/{ONE}.jsonl", _lib.transcript(ONE, ctx.now - DAY, 4), DAY)


def attention(ctx):
    filler = "Background notes about the project layout.\n" * 30
    rules = "- NEVER force push.\n- ALWAYS run the tests.\n- You MUST ask first.\n"
    text = (
        "Intro text before any heading.\n\n"
        f"# Overview\n{filler}\n## History\n{filler}\n## Safety\n{rules}\n"
        f"## Layout\n{filler}\n## Style\n{filler}"
    )
    ctx.put(".claude/CLAUDE.md", text)
    ctx.put("project/notes.md", text.replace("\n", "\r\n"))


def memory(ctx):
    folder = f"{PROJECT}/memory"
    rules = "- NEVER commit the secrets file to the repository\n"
    index = (
        "# Memory\n\n"
        "## Style\n- [Style](style.md) - short answers\n\n"
        "## Gone\n- [Gone](missing.md) - broken link\n\n"
        "## Old state (2020-01-05)\nRESOLVED long ago.\n\n"
        f"## Rules\n{rules}\n"
        f"## Rules again\n{rules}\n"
        "## Inline\none\ntwo\nthree\nfour\nfive\n\n"
        "## TODO\n- [ ] ship\n- [x] test\n\n"
        "## Checks\n- [ ] a\n- [ ] b\n\n"
        + "".join(f"## Filler {n}\n- fact {n}\n\n" for n in range(70))
        + "## Hidden\n- [Hidden](hidden.md) - past the limit\n"
    )
    ctx.put(f"{folder}/MEMORY.md", index)
    for name in ("style.md", "orphan.md", "hidden.md"):
        ctx.put(f"{folder}/{name}", "Set 2026-01-05. A fact.\n")
    ctx.put(".claude/CLAUDE.md", "# Rules\n\n" + rules)


def read_cache(ctx):
    for name in (f"{ONE}.json", "other.json", "partial.tmp", "keep.txt"):
        ctx.put(f"snap/read-cache/{name}", "{}")
    for name in (f"{ONE}.jsonl", "other.jsonl", "keep.txt"):
        ctx.put(f"snap/read-cache/decisions/{name}", '{"decision": "block"}\n')
    code = (
        "import sys, pathlib; sys.path.insert(0, sys.argv[1]); import session_store;"
        "s = session_store.SessionStore(sys.argv[3], pathlib.Path(sys.argv[2]));"
        "c = s._connect();"
        "c.execute('INSERT INTO file_reads (file_path, mtime_ns, size_bytes, "
        "last_access) VALUES (?, 1, 2, 3.0)', ('C:/p/a.go',)); c.commit(); s.close()"
    )
    scripts = ctx.root / "skills" / "token-optimizer" / "scripts"
    ctx.python(["-c", code, scripts, ctx.home / "snap", ONE])


# ---- payloads -----------------------------------------------------------------------


def payload(sid, transcript=True, **extra):
    def build(home):
        value = {"session_id": sid, "hook_event_name": "PreCompact"}
        if transcript is True:
            value["transcript_path"] = str(home / PROJECT / f"{sid}.jsonl")
        elif transcript:
            value["transcript_path"] = str(home / transcript)
        value.update(extra)
        return json.dumps(value).encode()

    return build


def start_payload(sid, source):
    return payload(sid, False, hook_event_name="SessionStart", source=source)


# ---- cases --------------------------------------------------------------------------


def purge_cases():
    def case(name, argvs, **options):
        return Case("purge", name, argvs, **options)

    data = (data_dirs,)
    confirm = ["purge", "--confirm"]
    return [
        case("preview", steps(["purge"], ["purge", "--bogus"]), seed=data),
        case(
            "confirm",
            [
                Step(confirm, stdin=b"PURGE\n", changes=True),
                Step(confirm, stdin=b"PURGE\n"),
            ],
            seed=data,
        ),
        case("wrong word", [Step(confirm, stdin=b"purge\n")], seed=data),
        case("end of input", [Step(confirm)], seed=data),
        case("empty home", steps(["purge"], confirm)),
        case(
            "dead daemon pid, force",
            [
                Step(["purge", "--force"]),
                Step([*confirm, "--force"], stdin=b"PURGE\n", changes=True),
            ],
            seed=(data_dirs, dead_daemon),
        ),
        case(
            "live pid, no force",
            [Step(["purge"]), Step(confirm, stdin=b"PURGE\n")],
            seed=data,
            late=live_daemon,
            live_pid=True,
        ),
        case(
            "candidate is a junction",
            [Step(["purge"]), Step(confirm, stdin=b"PURGE\n", changes=True)],
            seed=(purge_candidate_link,),
            late=lambda c: junction(c, ".claude/token-optimizer", "elsewhere/data"),
        ),
        case(
            "candidate behind a junction",
            [
                Step(["purge"]),
                Step(
                    confirm,
                    stdin=b"PURGE\n",
                    check=go_keeps(
                        "elsewhere/backups/token-optimizer/keep.txt",
                        "NOTE: cannot confirm",
                        "Not deleted (cannot confirm",
                    ),
                ),
            ],
            seed=(purge_behind_link,),
            late=lambda c: junction(c, ".claude/_backups", "elsewhere/backups"),
        ),
    ]


def cleanup_cases():
    full = (foreign_settings, ALL_SETUP, uninstall_manifests)
    refusals = steps(
        ["cleanup"], ["cleanup", "--bogus"], ["cleanup", "--confirm", "--yes"]
    )
    return [
        Case("cleanup", "refusals", refusals, seed=full),
        Case("cleanup", "dry run", steps(["cleanup", "--dry-run"]), seed=full),
        Case("cleanup", "dry run wins", steps(["cleanup", "--confirm", "--dry-run"]),
             seed=full),
        Case("cleanup", "confirm", twice("cleanup", "--confirm"), seed=full),
        Case("cleanup", "empty home",
             steps(["cleanup", "--dry-run"], ["cleanup", "--confirm"])),
        Case("cleanup", "only foreign entries",
             steps(["cleanup", "--confirm"], ["cleanup", "--confirm"]),
             seed=(custom_statusline,)),
        Case("cleanup", "unreadable settings", steps(["cleanup", "--confirm"]),
             seed=(broken_settings,)),
    ]  # fmt: skip


def archive_cases():
    run = ["archive-cleanup"]
    hours = "TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS"
    root_line = "is a junction or other reparse point; not following it."

    def case(name, argvs, **options):
        return Case("archive-cleanup", name, argvs, **options)

    return [
        case("stale sessions", twice(*run), seed=(archives,)),
        case("root removed", twice(*run), seed=(only_old_archives,)),
        case("one session", twice(*run, "fresh-one"), seed=(archives,)),
        case("unknown session", steps([*run, "nope"], [*run, "../.."], [*run, ""]),
             seed=(archives,)),
        case("flags are skipped", steps([*run, "--bogus"]), seed=(archives,)),
        case("no archive", steps(run, [*run, "fresh-one"])),
        case("long retention", steps(run), seed=(archives,), env={hours: "1000"}),
        case("zero retention", steps(run), seed=(archives,), env={hours: "0"}),
        case("bad retention", steps(run), seed=(archives,), env={hours: "soon"}),
        case("over a thousand results", twice(*run), seed=(many_results,)),
        case("over a thousand results, by id", twice(*run, "huge-session"),
             seed=(many_results,)),
        case(
            "junction root",
            [Step(run, check=go_refuses(root_line))],
            seed=(junction_root_target,),
            late=lambda c: junction(c, "snap/tool-archive", "elsewhere/archive"),
        ),
        case(
            "junction session folder",
            twice(*run),
            seed=(junction_session_target,),
            late=lambda c: junction(c, "snap/tool-archive/linked", "elsewhere/session"),
        ),
        case(
            "junction session by id",
            [Step([*run, "linked"], check=go_refuses("Skipping symlink: linked"))],
            seed=(junction_session_target,),
            late=lambda c: junction(c, "snap/tool-archive/linked", "elsewhere/session"),
        ),
    ]  # fmt: skip


def consent_cases():
    c = "consent"
    return [
        Case(c, "fresh home", [
            Step([c]),
            Step([c, "--show"]),
            Step([c, "--grant"], changes=True),
            Step([c, "--grant"]),
            Step([c, "--show"]),
            Step([c, "--reset"], changes=True),
            Step([c, "--reset"]),
        ]),
        Case(c, "already shown", steps([c, "--show"], [c, "--reset"], [c, "--show"]),
             seed=(consented,)),
        Case(c, "unknown flag", steps([c, "--bogus"], [c, "grant"]), seed=(consented,)),
    ]  # fmt: skip


def settings_value_cases():
    tier, base = "pricing-tier", "set-baseline"
    return [
        Case(tier, "set and list", [
            Step([tier]),
            Step([tier, "bedrock"], changes=True),
            Step([tier, "bedrock"]),
            Step([tier]),
            Step([tier, "vertex-regional"], changes=True),
        ], seed=(consented,)),
        Case(tier, "unknown tier", steps([tier, "azure"], [tier, "--bogus"])),
        Case(base, "set and show", [
            Step([base, "--opus", "0.95"], changes=True),
            Step([base, "--opus", "0.95"]),
            Step([base]),
            Step([base, "--opus", "0.333333"], changes=True),
        ]),
        Case(base, "refusals", steps(
            [base], [base, "--opus"], [base, "--opus", "2"], [base, "--opus", "0"],
            [base, "--opus", "abc"], [base, "--bogus", "1"],
        ), seed=(baseline,)),
    ]  # fmt: skip


def skill_mcp_cases():
    def skill_case(name, argvs):
        return Case("skill", name, argvs, seed=(skills_home,))

    def mcp_case(name, argvs, seed=mcp_home):
        return Case("mcp", name, argvs, seed=(seed,))

    invalid = go_refuses("Invalid skill name")
    return [
        skill_case("archive", twice("skill", "archive", "review")),
        skill_case("archive and restore", [
            Step(["skill", "archive", "deploy"], changes=True),
            Step(["skill", "restore", "deploy"], changes=True),
            Step(["skill", "restore", "deploy"]),
        ]),
        skill_case("restore an old archive", twice("skill", "restore", "old-skill")),
        skill_case("refusals", steps(
            ["skill", "archive", "nope"], ["skill", "restore", "nope"],
            ["skill", "restore", "both"], ["skill", "archive", "dup"],
            ["skill", "delete", "review"], ["skill", "archive", ".."],
            ["skill", "archive", "a/b"],
        )),
        skill_case("colon in name",
                   [Step(["skill", "archive", "a:b"], check=invalid)]),
        skill_case("trailing dot", [
            Step(["skill", "archive", "review."],
                 check=go_refuses("Invalid skill name", same_code=False)),
        ]),
        skill_case("missing argument", [
            Step(argv, check=short_usage(
                "Usage: measure.py skill archive|restore SKILL_NAME"))
            for argv in (["skill"], ["skill", "archive"])
        ]),
        mcp_case("disable", twice("mcp", "disable", "alpha")),
        mcp_case("enable the last disabled", twice("mcp", "enable", "gamma")),
        mcp_case("disable and enable", [
            Step(["mcp", "disable", "beta"], changes=True),
            Step(["mcp", "enable", "beta"], changes=True),
        ]),
        mcp_case("refusals", steps(
            ["mcp", "disable", "nope"], ["mcp", "enable", "alpha"],
            ["mcp", "remove", "alpha"],
        )),
        mcp_case("no settings", steps(["mcp", "disable", "alpha"]), consented),
        mcp_case("empty settings", steps(["mcp", "disable", "alpha"]), empty_settings),
        mcp_case("unreadable settings", steps(["mcp", "disable", "alpha"]),
                 broken_settings),
        mcp_case("missing argument", [
            Step(argv, check=short_usage(
                "Usage: measure.py mcp disable|enable SERVER_NAME"))
            for argv in (["mcp"], ["mcp", "enable"])
        ]),
    ]  # fmt: skip


APPLY_KINDS = ("unused_skill", "duplicate_skill", "unused_mcp")


def plan_ids(outs):
    items = json.loads(outs[0])["items"]
    # Never an empty --only: that would apply every lane.
    return ",".join(i["id"] for i in items if i["kind"] in APPLY_KINDS) or "none"


def apply_argv(outs):
    try:
        token = json.loads(outs[1])["token"]
    except ValueError:  # an empty plan: the step's `want` then names the fixture
        token = "none"
    return ["apply-safe", "--only", plan_ids(outs), "--yes", "--token", token]


def undo_argv(outs):
    found = re.search(r'"receipt_id": "([0-9a-f]{32})"', outs[-1])
    return ["apply-safe", "--undo", found.group(1) if found else "none"]


def apply_cases():
    a = "apply-safe"

    def undo(name):
        argv = [a, "--undo", name]
        return Case(
            a, f"undo {name}", [Step(argv, changes=True), Step(argv)], seed=(receipts,)
        )

    return [
        Case(a, "list", steps([a, "--list"]), seed=(receipts,)),
        Case(a, "list nothing", steps([a, "--list"])),
        undo("r-mcp"),
        undo("r-guard"),
        undo("r-skill"),
        undo("r-pending"),
        Case(a, "undo refusals", steps(
            [a, "--undo", "r-nobackup"], [a, "--undo", "nope"], [a, "--undo"],
        ), seed=(receipts,)),
        Case(a, "bad arguments", steps(
            [a, "--bogus"], [a, "extra"], [a, "--token"], [a, "--help"],
        ), seed=(receipts,)),
        Case(a, "empty home", steps([a], [a, "--json"], [a, "--yes"])),
        Case(a, "plan refusals", [
            Step([a, "--json"], want=lambda py: bool(json.loads(py.out)["items"])),
            Step([a]),
            Step([a, "--yes"]),
            Step([a, "--yes", "--token", "0" * 64]),
            Step([a, "--only", "unused_skill:nope"]),
        ], seed=(plan_home,)),
        Case(a, "apply and undo", [
            Step([a, "--json"]),
            Step(lambda outs: [a, "--only", plan_ids(outs), "--json"]),
            Step(apply_argv, changes=True,
                 want=lambda py: '"receipt_id"' in py.out),
            Step([a, "--list"]),
            Step(lambda outs: undo_argv(outs[:3]), changes=True),
            Step([a, "--json"]),
        ], seed=(plan_home,)),
    ]  # fmt: skip


def inject_cases():
    routing, coach, setup = "inject-routing", "inject-coach", "setup-coach-injection"
    custom = ["--file", "custom.md"]

    def case(command, name, argvs, *seed, **options):
        return Case(command, name, argvs, seed=seed, **options)

    return [
        case(routing, "dry run", steps([routing, "--dry-run"]), coach_home, blocks),
        case(routing, "replace twice", twice(routing), coach_home, blocks,
             fresh_minute=True),
        case(routing, "new file", twice(routing, *custom), coach_home,
             fresh_minute=True),
        case(routing, "no history", steps([routing, "--dry-run"], [routing])),
        case(routing, "uninstall", twice(routing, "--uninstall"), blocks),
        case(routing, "uninstall after inject", [
            Step([routing], changes=True),
            Step([routing, "--uninstall"], changes=True),
        ], coach_home),
        case(routing, "uninstall without blocks",
             steps([routing, "--uninstall"]), cleanup_blocks_free),
        case(coach, "dry run", steps([coach, "--dry-run"]), coach_home, blocks),
        case(coach, "replace twice", twice(coach), coach_home, blocks,
             fresh_minute=True),
        case(coach, "new file", twice(coach, *custom), coach_home,
             fresh_minute=True),
        case(coach, "no data", steps([coach], [coach, "--dry-run"]), blocks),
        case(setup, "install twice", twice(setup), coach_home, blocks,
             fresh_minute=True),
        case(setup, "dry run is ignored", steps([setup, "--dry-run"]), coach_home),
        case(setup, "no data", steps([setup]), blocks),
        case(setup, "uninstall", twice(setup, "--uninstall"), blocks),
        case(setup, "uninstall nothing", steps([setup, "--uninstall"])),
    ]  # fmt: skip


def hook_cases(hook="setup-hook"):
    """toidx installs no SessionEnd hook (script installs are not supported), so every
    install must change nothing; uninstalling what measure.py installed still matches."""
    refused = go_refuses("No hook written: script installs are not supported")
    ours = (foreign_settings, installed([hook]))
    return [
        Case(hook, "dry run", steps([hook, "--dry-run"], check=refused),
             seed=(foreign_settings,)),
        Case(hook, "install twice", twice(hook, check=refused),
             seed=(foreign_settings,)),
        Case(hook, "uninstall dry run", steps([hook, "--uninstall", "--dry-run"]),
             seed=ours),
        Case(hook, "uninstall installed", twice(hook, "--uninstall"),
             seed=(foreign_settings, ALL_SETUP)),
        Case(hook, "no settings", steps([hook], [hook], check=refused)),
        # The spec hands setup-hook off on a settings.json it cannot read.
        Case(hook, "unreadable settings", [Step([hook], expect="handoff-ok")],
             seed=(broken_settings,)),
        Case(hook, "unknown flag", steps([hook, "--bogus", "--dry-run"], check=refused),
             seed=(foreign_settings,)),
        Case(hook, "plugin install", steps([hook], [hook, "--uninstall"]),
             seed=(plugin_manifest,)),
        Case(hook, "old collect hook", twice(hook, check=refused),
             seed=(collect_fossil,)),
    ]  # fmt: skip


def setup_cases():
    out = hook_cases()
    bar, compact = "setup-quality-bar", "setup-smart-compact"
    for command, settings in ((bar, cache_hook_settings), (compact, foreign_settings)):

        def case(name, argvs, *seed, command=command):
            return Case(command, name, argvs, seed=seed)

        if command == bar:
            fresh = [
                Step([bar], check=no_cache_hook("Components: status line")),
                Step([bar], check=no_cache_hook("already fully installed")),
            ]
        else:
            fresh = [Step([command]), Step([command])]
        out += [
            case("dry run", steps([command, "--dry-run"]), settings),
            case("install twice", twice(command), settings),
            case("install and uninstall", [
                Step([command], changes=True),
                Step([command, "--uninstall", "--dry-run"]),
                Step([command, "--uninstall"], changes=True),
                Step([command, "--uninstall"]),
            ], settings),
            case("uninstall installed", twice(command, "--uninstall"),
                 foreign_settings, ALL_SETUP),
            case("no settings", fresh),
            case("unreadable settings", [Step([command])], broken_settings),
            case("unknown flag", steps([command, "--bogus", "--dry-run"]), settings),
            case("plugin install", steps([command], [command, "--uninstall"]),
                 plugin_manifest),
        ]  # fmt: skip
    out += [
        Case(bar, "status", steps([bar, "--status"]), seed=(foreign_settings,)),
        Case(bar, "status installed", steps([bar, "--status"]),
             seed=(foreign_settings, ALL_SETUP)),
        Case(bar, "custom status line",
             steps([bar], [bar], [bar, "--force"], [bar, "--uninstall"]),
             seed=(custom_statusline,)),
        Case(compact, "status", steps([compact, "--status"]), seed=(foreign_settings,)),
        Case(compact, "status installed", steps([compact, "--status"]),
             seed=(foreign_settings, ALL_SETUP)),
        Case(compact, "user instructions",
             steps([compact], [compact, "--uninstall"]), seed=(user_instructions,)),
        # Documented in mc_hooksetup_windows.go: Python writes the hooks and then
        # crashes on a non-string value; toidx exits 1 before writing.
        Case(compact, "instructions not a string",
             [Step([compact], check=go_refuses(), py_crash=True)],
             seed=(bad_instructions,)),
    ]  # fmt: skip
    return out


def instructions_cases():
    c = "compact-instructions"
    install = [c, "--install"]
    return [
        Case(c, "print", steps([c], [c, "--json"], [c, "--bogus"]),
             seed=(coach_home,)),
        Case(c, "dry run", steps([*install, "--dry-run"]), seed=(foreign_settings,)),
        Case(c, "install twice", [
            Step(install, changes=True), Step(install),
            Step([*install, "--dry-run"]),
        ], seed=(foreign_settings,)),
        Case(c, "install with history", twice(*install), seed=(coach_home,)),
        Case(c, "append to user text", [
            Step([*install, "--dry-run"]), Step(install, changes=True), Step(install),
        ], seed=(user_instructions,)),
        Case(c, "no settings", steps(install, install)),
        Case(c, "unreadable settings", steps(install), seed=(broken_settings,)),
        Case(c, "not a string",
             [Step(install, check=go_refuses(), py_crash=True)],
             seed=(bad_instructions,)),
    ]  # fmt: skip


def plugin_cases():
    c = "plugin-cleanup"
    return [
        Case(c, "dry run", steps([c, "--dry-run"]), seed=(plugins,)),
        Case(c, "apply twice", twice(c), seed=(plugins,)),
        Case(c, "nothing installed", steps([c, "--dry-run"], [c])),
    ]


def subagent_cases():
    c = "subagent-cache"
    on, off = [c, "enable"], [c, "disable"]
    optout = {"TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H": "0"}
    override = {"CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL": "5m"}

    def case(name, argvs, *seed, **options):
        return Case(c, name, argvs, seed=seed, **options)

    return [
        case("status", steps([c], [c, "status"], [c, "status", "--json"]),
             subagent_home),
        case("status empty", steps([c, "status"], [c, "status", "--json"])),
        case("scan", steps([c, "scan"], [c, "scan"], [c, "status", "--json"]),
             subagent_home),
        case("scan since", steps([c, "scan", "--since", "0"],
                                 [c, "scan", "--since", "x"]), subagent_home),
        case("enable and disable", [
            Step(on, changes=True), Step(on), Step([c, "status"]),
            Step(off, changes=True), Step(off), Step(on, changes=True),
        ], foreign_settings),
        case("json", [
            Step([*on, "--json"], changes=True), Step([*off, "--json"], changes=True),
        ], foreign_settings),
        case("enable without settings", steps(on, [c, "status"])),
        case("disable without marker", steps(off, [*off, "--json"]), foreign_settings),
        case("user value", steps(on, [c, "status"], off), user_ttl),
        case("opted out", steps(on, [c, "status"]), foreign_settings, env=optout),
        case("env override", steps(on), foreign_settings, env=override),
        case("unknown action", steps([c, "purge"], [c, "--json"])),
    ]  # fmt: skip


def checkpoint_cases():
    cap, res = "compact-capture", "compact-restore"
    one = payload(ONE)
    after = start_payload(ONE, "compact")
    fresh = start_payload(NEW, "startup")

    def case(command, name, argvs, *seed):
        return Case(command, name, argvs, seed=seed)

    return [
        case(cap, "capture twice", [
            Step([cap], one, changes=True), Step([cap], one, changes=True),
        ], sessions),
        case(cap, "flags", [
            Step([cap, "--trigger", "stop", "--quiet"], one, changes=True),
            Step([cap, "--trigger", "no good!", "--budget-seconds", "30"], one),
            Step([cap, "--budget-seconds", "abc", "--bogus"], one),
        ], sessions),
        case(cap, "no payload", [Step([cap], changes=True)], sessions),
        case(cap, "invalid payload", [Step([cap], b"{nope")], sessions),
        case(cap, "transcript outside projects",
             [Step([cap], payload(ONE, "project/x.jsonl"))], sessions),
        case(cap, "no transcript at all",
             [Step([cap], payload(NEW, False), expect="handoff-ok")]),
        case(res, "after compaction",
             [Step([res], after), Step([res], after)], captured),
        case(res, "compact flag",
             [Step([res, "--compact"], payload(ONE, False))], captured),
        case(res, "new session",
             [Step([res, "--new-session-only"], fresh)], captured),
        case(res, "once mark", [
            Step([res, "--new-session-only", "--once-mark"], fresh),
            Step([res, "--new-session-only", "--once-mark"], fresh),
        ], captured),
        case(res, "plain start",
             [Step([res], fresh), Step([res]), Step([res], b"[1]")], captured),
        case(res, "nothing captured",
             [Step([res], after), Step([res, "--new-session-only"], fresh)]),
        case(res, "once per session", [
            Step([res, "--new-session-only", "--once-per-session"], fresh,
                 changes=True),
            Step([res, "--new-session-only", "--once-per-session"], fresh),
        ], captured),
    ]  # fmt: skip


def jsonl_cases():
    trim, dedup = "jsonl-trim", "jsonl-dedup"
    path = f"<home>/{PROJECT}/{BIG}.jsonl".replace("/", "\\")

    def case(command, name, argvs, *seed):
        return Case(command, name, argvs, seed=seed or (big_transcripts,))

    out = []
    for c in (trim, dedup):
        out += [
            case(c, "dry run", steps([c], [c, BIG], [c, path], [c, ONE])),
            case(c, "refusals", steps([c, "nope"], [c, "nope", "--apply"],
                                      [c, "--bogus"])),
            case(c, "apply twice", twice(c, "--apply")),
            case(c, "apply by id", twice(c, BIG, "--apply")),
            case(c, "no transcripts", steps([c], [c, "--apply"]), consented),
        ]  # fmt: skip
    out += [
        case(trim, "threshold", steps(
            [trim, BIG, "--threshold", "100"], [trim, "--threshold", "100"],
            [trim, "--threshold", "abc"], [trim, BIG, "--threshold"],
            [trim, BIG, "--threshold", "1000000"],
        )),
        case(trim, "apply with threshold",
             twice(trim, BIG, "--apply", "--threshold", "100")),
    ]  # fmt: skip
    return out


def attention_cases():
    c = "attention-optimize"
    return [
        Case(c, "dry run", steps(
            [c], [c, "--dry-run"], [c, "notes.md"], [c, "~/.claude/CLAUDE.md"],
        ), seed=(attention,)),
        Case(c, "apply twice",
             [Step([c, "--apply"], changes=True), Step([c, "--apply"])],
             seed=(attention,)),
        Case(c, "apply to a CRLF file", [Step([c, "notes.md", "--apply"],
             changes=True)], seed=(attention,)),
        Case(c, "missing file", steps([c, "nope.md", "--apply"]), seed=(attention,)),
        Case(c, "empty home", steps([c], [c, "--apply"])),
    ]  # fmt: skip


def memory_cases():
    c = "memory-review"

    folder = f"<home>/{PROJECT}".replace("/", "\\")

    def case(name, argvs, *seed):
        return Case(c, name, argvs, seed=seed or (memory,))

    return [
        case("report", steps([c], [c, "--json"], [c, "--stale-days", "100000"],
                             [c, "--stale-days", "x"], [c, "--bogus"])),
        case("apply", steps([c, "--apply"], [c, "--apply"])),
        case("project dir", steps([c, "--project-dir", folder],
                                  [c, "--project-dir", "<home>"])),
        case("outside home", steps([c, "--project-dir", "C:\\Windows"],
                                   [c, "--project-dir", "C:\\Windows", "--json"])),
        case("no memory file", steps([c, "--apply"], [c, "--json"]), big_transcripts),
        case("no projects", steps([c], [c, "--json"]), consented),
    ]  # fmt: skip


def read_cache_cases():
    c = "read-cache-clear"

    def case(name, argvs, *seed):
        return Case(c, name, argvs, seed=seed or (read_cache,), stderr=True)

    return [
        case("all", twice(c)),
        case("all quiet", [Step([c, "--quiet"], changes=True)]),
        case("one session", twice(c, "--session", ONE)),
        case("one session quiet", [Step([c, "--session", ONE, "-q"], changes=True)]),
        case("session without store", steps([c, "--session", "other"])),
        case("odd arguments", steps([c, "--session"], [c, "--session", ""])),
        case("nothing cached", steps([c], [c, "--session", "x"]), consented),
        # SessionStore opens a random fallback-<12 hex> store for this id.
        case("unsafe session id", steps([c, "--session", "../x"])),
    ]  # fmt: skip


def all_cases():
    return [
        *purge_cases(),
        *cleanup_cases(),
        *archive_cases(),
        *consent_cases(),
        *settings_value_cases(),
        *skill_mcp_cases(),
        *apply_cases(),
        *inject_cases(),
        *setup_cases(),
        *instructions_cases(),
        *plugin_cases(),
        *subagent_cases(),
        *checkpoint_cases(),
        *jsonl_cases(),
        *attention_cases(),
        *memory_cases(),
        *read_cache_cases(),
    ]


# ---- running ------------------------------------------------------------------------


def environment(base, home, extra):
    env = hg.clean_env()
    drop = ("ANTHROPIC", "TOIDX", "FORCE_PROMPT")
    names = ("HOMEDRIVE", "HOMEPATH", "TZ", "SLASH_COMMAND_TOOL_CHAR_BUDGET")
    for key in list(env):
        if key.startswith(drop) or key in names:
            del env[key]
    env.update(
        HOME=str(home),
        USERPROFILE=str(home),
        APPDATA=str(home / "AppData" / "Roaming"),
        LOCALAPPDATA=str(home / "AppData" / "Local"),
        TEMP=str(base / "tmp"),
        TMP=str(base / "tmp"),
        PROGRAMDATA=str(base / "programdata"),
        CLAUDE_CONFIG_DIR=str(home / ".claude"),
        TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"),
        TOKEN_OPTIMIZER_NATIVE_INDEX="0",
        TOKEN_OPTIMIZER_NATIVE_DOWNLOAD="0",  # no release download from a test
        TOKEN_OPTIMIZER_PYTHON=sys.executable,
        PYTHONUTF8="1",
        PYTHONDONTWRITEBYTECODE="1",
        PYTHONHASHSEED="0",
        PATH=str(base / "stub") + os.pathsep + env["PATH"],
    )
    env.update(extra)
    return env


def guard_env(base, env):
    """Refuses to start anything that could reach outside the temporary directory."""
    keys = (
        "HOME USERPROFILE APPDATA LOCALAPPDATA TEMP TMP PROGRAMDATA "
        "CLAUDE_CONFIG_DIR TOKEN_OPTIMIZER_SNAPSHOT_DIR"
    )
    for key in keys.split():
        if base not in Path(env[key]).parents:
            raise RuntimeError(f"{key}={env[key]} is outside the temporary directory")
    if env.get("TOKEN_OPTIMIZER_NATIVE_DOWNLOAD") != "0":
        raise RuntimeError("the native download is not disabled")
    if "TOKEN_OPTIMIZER_ALLOW_FOREIGN_HOME_SCHEDULER" in env:
        raise RuntimeError("the scheduler sandbox is overridden")


def guard(base, home, env, argv):
    guard_env(base, env)
    if argv[0] not in SCOPE:
        raise RuntimeError(f"command {argv[0]} is not in scope")
    pid_file = home / "snap" / "logs" / "daemon.pid"
    forced = argv[0] == "purge" and "--force" in argv and pid_file.exists()
    if forced and pid_file.read_text(encoding="utf-8").strip() != str(DEAD_PID):
        raise RuntimeError("purge --force with a PID that may be alive")


def run_side(head, case, ctx):
    results, outs = [], []
    for number, step in enumerate(case.steps):
        if number:
            time.sleep(1.1)  # backups are named by the second
            # A released lease stays reserved for about 10 s, in which the next
            # command skips its write: run as if that time had passed.
            for lease in ctx.home.rglob("*.lease"):
                lease.unlink()
        argv = step.argv(outs) if callable(step.argv) else step.argv
        argv = [a.replace("<home>", str(ctx.home)) for a in argv]
        stdin = step.stdin(ctx.home) if callable(step.stdin) else step.stdin
        guard(ctx.base, ctx.home, ctx.env, argv)
        before = tree(ctx.home)
        proc = subprocess.run(
            [*map(str, head), *argv],
            env=ctx.env,
            cwd=ctx.home / "project",
            input=stdin,
            capture_output=True,
            timeout=TIMEOUT,
            check=False,
        )
        out = proc.stdout.decode("utf-8", "backslashreplace")
        err = proc.stderr.decode("utf-8", "backslashreplace")
        outs.append(out)
        results.append(Result(proc.returncode, out, err, before, tree(ctx.home)))
        if proc.returncode == HANDOFF:
            break
    return results


def compare(case, step, py, go, masks):
    """The problems of one step as (label, python, toidx) triples."""
    problems = []
    if "Traceback (most recent call last)" in py.err and not step.py_crash:
        problems.append(("Python raised", py.err[-1500:], ""))
    if step.changes and py.after == py.before:
        problems.append(("fixture: Python changed nothing", py.out, py.err[-1500:]))
    if step.want is not None and not step.want(py):
        problems.append(("fixture: target not reached", py.out[-1500:], py.err[-1500:]))
    if go.code == HANDOFF:
        if step.expect == "same":
            problems.append(("toidx handed off (exit 75)", "", go.err[-1500:]))
        elif go.out or go.after != go.before:
            problems.append(("a hand-off printed or wrote something", "", go.out))
        return problems
    if step.expect == "handoff":
        problems.append(("toidx should hand off", "75", f"{go.code}\n{go.out}"))
        return problems
    if step.check is not None:
        return problems + step.check(py, go)
    if py.code != go.code:
        problems.append(
            (
                "exit code and stderr",
                f"{py.code}\n{py.err[-1500:]}",
                f"{go.code}\n{go.err[-1500:]}",
            )
        )
    setup = case.command in SETUP
    left, right = normalise(case.command, py.out, go.out)
    left, right = masks.text(left), masks.text(right)
    if setup:
        left, right = one_command(left), one_command(right)
    if left != right:
        problems.append(("stdout", left, right))
    if case.stderr and masks.text(py.err) != masks.text(go.err):
        problems.append(("stderr", masks.text(py.err), masks.text(go.err)))
    a, b = masked_tree(py.after, masks), masked_tree(go.after, masks)
    if setup:
        a, b = one_command(a), one_command(b)
    missing = object()
    for rel in sorted(set(a) | set(b)):
        one, two = a.get(rel, missing), b.get(rel, missing)
        if one != two:
            problems.append(
                (
                    f"file {rel}",
                    "(absent)" if one is missing else one,
                    "(absent)" if two is missing else two,
                )
            )
    return problems


def run_case(number, case, exe, root, base):
    """[(step number, argv text, problems)] for the first step that differs."""
    here = base / str(number)
    home, pristine = here / "home", here / "pristine"
    (home / "project").mkdir(parents=True)
    (home / ".claude").mkdir()
    if case.fresh_minute and datetime.now().second > 35:
        time.sleep(61 - datetime.now().second)
    started = time.time()
    env = environment(base, home, case.env)
    guard_env(base, env)  # the seeds run measure.py too
    ctx = Ctx(root, base, home, int(started), env)
    for seed in case.seed:
        seed(ctx)
    he.record(home, env)
    hd.copy_home(home, pristine)
    sleeper = None
    if case.live_pid:  # a process of the harness's own, never one of the user's
        sleeper = subprocess.Popen(
            ["ping", "-n", "600", "127.0.0.1"], stdout=subprocess.DEVNULL
        )
        ctx.pid = sleeper.pid
    try:
        sides = []
        measure = root / "skills" / "token-optimizer" / "scripts" / "measure.py"
        for head in ([sys.executable, measure], [exe]):
            cer.restore(home, pristine)
            if case.late is not None:
                case.late(ctx)
            sides.append(run_side(head, case, ctx))
        if sleeper is not None and sleeper.poll() is not None:
            return [(0, "live pid", [("the process in daemon.pid was ended", "", "")])]
    finally:
        if sleeper is not None:
            sleeper.kill()
            sleeper.wait()
    masks = Masks(home, root, (started, time.time()))
    for index, (step, py, go) in enumerate(zip(case.steps, *sides)):
        problems = compare(case, step, py, go, masks)
        if problems:
            argv = step.argv if isinstance(step.argv, list) else ["(from output)"]
            return [(index + 1, " ".join(argv), problems)]
    if len(sides[0]) != len(sides[1]):
        return [(len(sides[1]), "", [("steps run", len(sides[0]), len(sides[1]))])]
    return []


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("exe")
    parser.add_argument("--only", help="one command")
    parser.add_argument("--case", help="cases whose name contains this")
    args = parser.parse_args()
    source = Path(args.exe).resolve()
    if isinstance(sys.stdout, io.TextIOWrapper):
        sys.stdout.reconfigure(line_buffering=True, errors="backslashreplace")

    selected = [
        case
        for case in all_cases()
        if args.only in (None, case.command) and (args.case or "") in case.name
    ]
    if not selected:
        print("no case")
        return 2

    failures = 0
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as tmp:
        base = Path(tmp).resolve()
        for name in ("tmp", "programdata", "stub"):
            (base / name).mkdir()
        (base / "stub" / "claude.cmd").write_bytes(
            b"@echo off\r\necho 2.1.300 (Claude Code)\r\n"
        )
        root = hd.plugin_root(base)
        # toidx looks for its plugin root above its own folder: run a copy in there.
        exe = root / "native-bin" / source.name
        exe.parent.mkdir()
        shutil.copy2(source, exe)
        for number, case in enumerate(selected):
            label = f"{case.command}: {case.name}"
            try:
                bad = run_case(number, case, exe, root, base)
            except Exception:  # noqa: BLE001 - one broken case must not hide the rest
                bad = [(0, "", [("harness", traceback.format_exc()[-2500:], "")])]
            print(f"{'DIFF' if bad else 'ok  '} {label}")
            for index, argv, problems in bad:
                print(f"  step {index}: {argv}")
                for problem in problems[:6]:
                    cer.diff(*problem)
            failures += bool(bad)
    print(f"{len(selected)} cases")
    print(f"FAILED ({failures})" if failures else "OK")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())

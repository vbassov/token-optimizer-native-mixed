"""Regression: hook commands must keep their identity and their fail-open
guard (exit 0, never 127, when the launcher path is missing).
"""
from helpers.measure_split import measure_source as _split_measure_source
import json
import sys
from pathlib import Path

REPO = Path(__file__).resolve().parents[1]


def test_resolver_keeps_per_handler_dedup_identity():
    """The resolver's $(...) once collapsed every command to the same dedup
    identity ("run.py:..."), so setup_all_hooks / duplicate cleanup would treat
    all of an event's hooks as one. Each root entry must keep its own handler
    identity, distinct across different handlers."""
    scripts = str(REPO / "skills" / "token-optimizer" / "scripts")
    if scripts not in sys.path:
        sys.path.insert(0, scripts)
    import measure
    data = json.loads((REPO / "hooks" / "hooks.json").read_text(encoding="utf-8"))
    seen = {}
    for event, groups in data["hooks"].items():
        for group in groups:
            for hook in group["hooks"]:
                cmd = hook["command"]
                ident = measure._hook_command_identity(cmd)
                handler_args = cmd.split('hook --root "$D"', 1)[1].split(";", 1)[0].strip()
                handler = handler_args.split()[0].rsplit("/", 1)[-1]
                assert handler in ident or ident.startswith("run.py:hooks/" + handler), (event, ident, handler)
                seen.setdefault((event, group.get("matcher")), set()).add(ident)
    assert all(len(v) == sum(1 for _ in v) for v in seen.values())
    pre_compact = seen[("PreCompact", None)]
    assert len(pre_compact) == 3, f"PreCompact's three handlers collapsed: {pre_compact}"


def test_setup_all_hooks_retrofits_guard_on_stable_root():
    """An existing unguarded baked command must be replaced with the guarded
    form even when its root is unchanged (stable-dir script install upgraded in
    place), otherwise that population never gains the fail-open guard.

    Source-guard (mirrors test_setup_all_hooks_containment_is_separator_normalized):
    the `guard_stale` predicate must exist and gate the skip condition.
    """
    src = _split_measure_source(REPO / "skills" / "token-optimizer" / "scripts" / "measure.py")
    assert 'guard_stale = (' in src, "guard-retrofit staleness predicate missing"
    assert '"[ -r " in resolved_cmd and "[ -r " not in existing_cmd' in src, (
        "guard_stale must fire when the new template is guarded and the existing command is not"
    )
    assert "and not guard_stale:" in src, (
        "the skip condition must not short-circuit past guard_stale (would keep the "
        "unguarded command forever on a stable root)"
    )


def test_smart_compact_commands_are_guarded():
    sys.path.insert(0, str(REPO / "skills" / "token-optimizer" / "scripts"))
    import measure

    import shlex

    cmds = measure._smart_compact_hook_commands()
    assert cmds
    # The path is shell-quoted only when it needs it: POSIX always writes
    # '<mp>', Windows writes shlex.quote(<mp with forward slashes>), which is
    # bare for a path with no spaces or quotes (D:/a/.../measure.py on CI).
    # Either way the guard must test exactly the script the command runs.
    for event, cmd in cmds.items():
        guard, sep, rest = cmd.partition(" || exit 0; ")
        assert sep and guard.startswith("[ -r ") and guard.endswith(" ]"), (
            f"{event} smart-compact command is unguarded: {cmd}")
        guarded = shlex.split(guard[len("[ -r "):-2])
        argv = shlex.split(rest)
        assert len(guarded) == 1 and guarded[0] == argv[1], (event, cmd)
        assert guarded[0].endswith("measure.py"), (event, cmd)

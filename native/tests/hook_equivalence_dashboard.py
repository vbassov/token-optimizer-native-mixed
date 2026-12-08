"""Check `toidx dashboard-build` against generate_standalone_dashboard (Windows; run by CI).

    python native/tests/hook_equivalence_dashboard.py path/to/toidx.exe
        [--scenario NAME] [--require-all] [--dump DIR]

Live A/B, no golden fixtures (native/dashboard-contract.md, section 8). Each scenario in
dashboard_scenarios/ seeds a home; Python builds in it, the home is restored from a copy and
toidx builds at the same paths with the same pinned clock. The data models are compared per
unit, strictly: key order, int vs float, float value. A scenario's "files" ({label: path under
the home}) are compared byte for byte as each build left them (None: absent).

Verdicts: equal, DIFF, FAIL (the Go unit handed off), pending (no Go unit yet: not an error
unless --require-all, which also compares the page and sidecar bytes).
"""
import argparse
import importlib
import json
import math
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import traceback
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import hook_equivalence as he  # noqa: E402

RUNNER = HERE / "dashboard_oracle_run.py"
SCENARIOS = HERE / "dashboard_scenarios"
TIMEOUT = 300
MISSING = object()


def plugin_root(base):
    """hook_equivalence.build_root plus what the dashboard reads: assets and prices."""
    root = he.build_root(base)
    skill, target = he.REPO / "skills" / "token-optimizer", root / "skills" / "token-optimizer"
    shutil.copytree(skill / "pricing", target / "pricing")
    (target / "assets" / "fonts").mkdir(parents=True)
    for source in [*(skill / "assets").glob("*.js"), skill / "assets" / "dashboard.html",
                   *(skill / "assets" / "fonts").iterdir()]:
        shutil.copy2(source, target / source.relative_to(skill))
    return root


def scenario_env(root, home, now, extra):
    drop = ("TOKEN_OPTIMIZER", "TOIDX", "CLAUDE", "ANTHROPIC", "PYTHON", "HOMEDRIVE", "HOMEPATH")
    env = {k: v for k, v in os.environ.items() if not k.upper().startswith(drop)}
    env.update(
        HOME=str(home), USERPROFILE=str(home), APPDATA=str(home / "AppData" / "Roaming"),
        LOCALAPPDATA=str(home / "AppData" / "Local"), PYTHONHASHSEED="0", PYTHONUTF8="1",
        TOKEN_OPTIMIZER_NATIVE_INDEX="0", TOKEN_OPTIMIZER_NO_PROC_SCAN="1",
        TOKEN_OPTIMIZER_TURN_PRELOAD_MAX="40", TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"),
        CLAUDE_PLUGIN_ROOT=str(root), TOIDX_DASHBOARD_NOW=str(now),
    )
    env.update(extra)
    return env


def run(args, env, cwd):
    return subprocess.run([str(a) for a in args], env=env, cwd=cwd, capture_output=True, timeout=TIMEOUT, check=False)


def tail(proc):
    return (proc.stdout + proc.stderr).decode("utf-8", "replace")[-2000:]


def differences(py, go, path, out):
    """Strict comparison of two parsed JSON values; `out` collects "path: why"."""
    if len(out) >= 20:
        return
    if type(py) is not type(go):
        out.append(f"{path}: python {short(py)} vs toidx {short(go)}")
    elif isinstance(py, dict):
        if list(py) != list(go):
            missing = [k for k in py if k not in go]
            extra = [k for k in go if k not in py]
            out.append(f"{path}: keys differ (missing {missing[:8]}, extra {extra[:8]})" if missing or extra
                       else f"{path}: key order differs: {list(py)[:8]} vs {list(go)[:8]}")
        for key in py:
            if key in go:
                differences(py[key], go[key], f"{path}.{key}", out)
    elif isinstance(py, list):
        if len(py) != len(go):
            out.append(f"{path}: {len(py)} items vs {len(go)}")
        for i, (a, b) in enumerate(zip(py, go)):
            differences(a, b, f"{path}[{i}]", out)
    elif py != go and not (isinstance(py, float) and math.isnan(py) and math.isnan(go)):
        out.append(f"{path}: python {short(py)} vs toidx {short(go)}")


def short(value):
    return "(absent)" if value is MISSING else repr(value)[:80]


def drop_masked(data, mask):
    head, _, rest = mask.partition(".")
    if isinstance(data, dict):
        keys = list(data) if head == "*" else [head] if head in data else []
    elif isinstance(data, list):
        keys = list(range(len(data))) if head == "*" else []
    else:
        return
    for key in reversed(keys):
        if rest:
            drop_masked(data[key], rest)
        else:
            del data[key]


def lookup(data, path):
    for part in path.split("."):
        if not isinstance(data, dict) or part not in data:
            return MISSING
        data = data[part]
    return data


def model_paths(data):
    for key, value in data.items():
        if key == "savings" and isinstance(value, dict):
            yield from (f"savings.{sub}" for sub in value)
        else:
            yield key


def compare(name, py, go, report, require_all):
    """Print one line per unit; returns the number of failures."""
    failures = 0
    claimed = set()
    for unit, why in sorted(report["failed"].items()):
        print(f"{name} {unit}: FAIL ({why})")
        failures += 1
    for unit, paths in sorted(report["units"].items()):
        out = []
        for path in paths:
            claimed.add(path)
            a, b = lookup(py, path), lookup(go, path)
            if a is not MISSING or b is not MISSING:
                differences(a, b, path, out)
        print(f"{name} {unit}: {'DIFF' if out else 'equal'}")
        for line in out:
            print("    " + line)
        failures += bool(out)
    for label, a, b in (("data", py, go), ("savings", py.get("savings", {}), go.get("savings", {}))):
        if [k for k in a if k in b] != [k for k in b if k in a]:
            print(f"{name} {label} key order: DIFF")
            failures += 1
    pending = [p for p in model_paths(py) if p not in claimed]
    if pending:
        print(f"{name}: pending {len(pending)}: {', '.join(pending)}")
        failures += require_all
    return failures


def check_page(name, exe, env, work, expected):
    """--require-all: the page and sidecar toidx writes are Python's, byte for byte."""
    proc = run([exe, "dashboard-build", "--quiet", "--force"], env, work)
    if proc.returncode:
        print(f"{name} page: FAIL (exit {proc.returncode}) {tail(proc)}")
        return 1
    import dashboard_oracle_run as oracle
    page = Path(env["TOKEN_OPTIMIZER_SNAPSHOT_DIR"]) / "dashboard.html"
    got = {"page": oracle.digest(page), "meta": oracle.digest(page.with_suffix(".meta.json"))}
    print(f"{name} page: {'equal' if got == expected else f'DIFF python {expected} vs toidx {got}'}")
    return got != expected


def written(home, files):
    """The files a scenario names ({label: home-relative path}) as a build left them: text or None."""
    return {label: (home / rel).read_bytes().decode("utf-8", "replace") if (home / rel).is_file() else None
            for label, rel in files.items()}


def copy_home(source, target):
    """copytree that keeps symlinks as symlinks, including a dangling directory one."""
    links = []

    def skip_links(folder, names):
        found = [n for n in names if os.path.islink(os.path.join(folder, n))]
        links.extend(Path(folder, n) for n in found)
        return found

    shutil.copytree(source, target, ignore=skip_links)
    for link in links:
        is_dir = bool(os.lstat(link).st_file_attributes & stat.FILE_ATTRIBUTE_DIRECTORY)
        os.symlink(os.readlink(link).removeprefix("\\\\?\\"), target / link.relative_to(source),
                   target_is_directory=is_dir)


def run_scenario(name, module, exe, root, base, args):
    scenario = module.SCENARIO
    now = int(time.time())
    home, pristine = base / name / "home", base / name / "pristine"
    work = home / "work"
    work.mkdir(parents=True)
    spec = dict(scenario["seed"](home, now), now=now)
    env = scenario_env(root, home, now, scenario.get("env", {}))
    spec_file = base / name / "spec.json"
    spec_file.write_text(json.dumps(spec), encoding="utf-8")
    proc = run([sys.executable, RUNNER, "prepare", root, spec_file], env, work)
    if proc.returncode:
        print(f"{name}: FAIL (seeding) {tail(proc)}")
        return 1
    copy_home(home, pristine)

    def restore():
        shutil.rmtree(home)
        copy_home(pristine, home)

    py_out, go_out = base / name / "python", base / name / "toidx"
    coverage = ["--coverage"] if args.dump else []
    proc = run([sys.executable, RUNNER, "build", root, now, py_out, *coverage], env, work)
    if proc.returncode or not (py_out / "data.json").exists():
        print(f"{name}: FAIL (Python build) {tail(proc)}")
        return 1
    files = scenario.get("files", {})
    py_files = written(home, files)
    restore()
    proc = run([exe, "dashboard-build", "--out", go_out], env, work)
    if proc.returncode:
        print(f"{name}: FAIL (toidx exit {proc.returncode}) {tail(proc)}")
        return 1
    go_files = written(home, files)
    py, go, report = (json.loads(p.read_text(encoding="utf-8"))
                      for p in (py_out / "data.json", go_out / "data.json", go_out / "units.json"))
    for mask in scenario.get("masks", []):
        drop_masked(py, mask)
        drop_masked(go, mask)
    failures = compare(name, py, go, report, args.require_all)
    if files:
        out = []
        differences(py_files, go_files, "files", out)
        print(f"{name} files: {'DIFF' if out else 'equal'}")
        for line in out:
            print("    " + line)
        failures += bool(out)
    if args.require_all:
        restore()
        result = json.loads((py_out / "result.json").read_text(encoding="utf-8"))
        failures += check_page(name, exe, env, work, result)
    if args.dump:
        shutil.copytree(py_out, Path(args.dump) / name / "python", dirs_exist_ok=True)
        shutil.copytree(go_out, Path(args.dump) / name / "toidx", dirs_exist_ok=True)
    return failures


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("exe")
    parser.add_argument("--scenario")
    parser.add_argument("--require-all", action="store_true")
    parser.add_argument("--dump")
    args = parser.parse_args()
    exe = Path(args.exe).resolve()
    names = sorted(p.stem for p in SCENARIOS.glob("*.py") if not p.stem.startswith("_"))
    if args.scenario:
        names = [n for n in names if n == args.scenario]
    if not names:
        print("no scenario")
        return 2
    failures = 0
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as tmp:
        base = Path(tmp).resolve()
        root = plugin_root(base)
        for name in names:
            try:
                module = importlib.import_module(f"dashboard_scenarios.{name}")
                failures += run_scenario(name, module, exe, root, base, args)
            except Exception:  # noqa: BLE001 - one broken scenario must not hide the others' verdicts
                print(f"{name}: FAIL (harness) {traceback.format_exc()[-2000:]}")
                failures += 1
    print(f"{len(names)} scenarios, {failures} failures")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())

"""Time PostToolUse through hooks/run.py and through `toidx hook` (Windows; run by CI).

Reuses hook_equivalence's throwaway plugin root and payloads. Each scenario
runs N times per path, each run in a fresh home (so the thrash guard and
archives start from the same state every time), after two warm-up runs. The
clock covers the whole hook process, spawn included, as Claude Code pays it.

    python native/tests/posttool_bench.py path/to/toidx.exe [runs]

Prints a Markdown table (median, p90, speedup of the medians and the path
toidx took) and appends it to $GITHUB_STEP_SUMMARY when set. Informational:
the exit code is 0 unless a run fails to start.
"""
import ctypes
import os
import statistics
import subprocess
import sys
import tempfile
import time
from ctypes import wintypes
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as eq


class _Accounting(ctypes.Structure):  # JOBOBJECT_BASIC_ACCOUNTING_INFORMATION
    _fields_ = [("user_time", ctypes.c_int64), ("kernel_time", ctypes.c_int64),
                ("period_user_time", ctypes.c_int64), ("period_kernel_time", ctypes.c_int64),
                ("page_faults", wintypes.DWORD), ("processes", wintypes.DWORD),
                ("active", wintypes.DWORD), ("terminated", wintypes.DWORD)]


class _BasicLimit(ctypes.Structure):  # JOBOBJECT_BASIC_LIMIT_INFORMATION
    _fields_ = [("process_time", ctypes.c_int64), ("job_time", ctypes.c_int64), ("flags", wintypes.DWORD),
                ("min_ws", ctypes.c_size_t), ("max_ws", ctypes.c_size_t), ("active_limit", wintypes.DWORD),
                ("affinity", ctypes.c_size_t), ("priority", wintypes.DWORD), ("scheduling", wintypes.DWORD)]


class _ExtendedLimit(ctypes.Structure):  # JOBOBJECT_EXTENDED_LIMIT_INFORMATION
    _fields_ = [("basic", _BasicLimit), ("io", ctypes.c_uint64 * 6), ("process_limit", ctypes.c_size_t),
                ("job_limit", ctypes.c_size_t), ("peak_process", ctypes.c_size_t), ("peak_job", ctypes.c_size_t)]


_kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
_kernel32.CreateJobObjectW.restype = wintypes.HANDLE
_kernel32.CreateJobObjectW.argtypes = [ctypes.c_void_p, wintypes.LPCWSTR]
_kernel32.AssignProcessToJobObject.argtypes = [wintypes.HANDLE, wintypes.HANDLE]
_kernel32.QueryInformationJobObject.argtypes = [wintypes.HANDLE, ctypes.c_int, ctypes.c_void_p,
                                                wintypes.DWORD, ctypes.c_void_p]
_kernel32.CloseHandle.argtypes = [wintypes.HANDLE]


def run_measured(cmd, stdin, env):
    """Run cmd in its own job object: (returncode, stderr, CPU ms, peak MB).

    CPU and peak committed memory cover the whole process tree of the hook. The
    child blocks on stdin until it is in the job, so it starts no child before.
    """
    job = _kernel32.CreateJobObjectW(None, None)
    if not job:
        raise ctypes.WinError(ctypes.get_last_error())
    try:
        with subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                              stderr=subprocess.PIPE, env=env) as proc:
            if not _kernel32.AssignProcessToJobObject(job, int(proc._handle)):
                raise ctypes.WinError(ctypes.get_last_error())
            _, stderr = proc.communicate(stdin, timeout=120)
        accounting, limits = _Accounting(), _ExtendedLimit()
        for info_class, info in ((1, accounting), (9, limits)):
            if not _kernel32.QueryInformationJobObject(job, info_class, ctypes.byref(info),
                                                       ctypes.sizeof(info), None):
                raise ctypes.WinError(ctypes.get_last_error())
        cpu_ms = (accounting.user_time + accounting.kernel_time) / 10_000
        return proc.returncode, stderr, cpu_ms, limits.peak_job / (1024 * 1024)
    finally:
        _kernel32.CloseHandle(job)


def scenarios(work):
    edited = work / "edited.py"
    edited.write_text("x = 1\n", encoding="utf-8")
    git = eq.git_compress_outputs()
    source = "".join(f"def handler_{i}(event, context):\n    \"\"\"Handle event {i}.\"\"\"\n"
                     f"    return {{'status': 200, 'id': {i}}}\n\n" for i in range(150))
    listing = "".join(f"-rw-r--r--  1 dev staff  {i * 97:5d} Nov 29 10:00 module_{i:03d}.py\n" for i in range(60))

    def read(text):
        return {"tool_name": "Read", "session_id": "bench", "tool_use_id": "toolu_bench",
                "tool_input": {"file_path": str(edited)},
                "tool_response": {"type": "text", "file": {"filePath": str(edited), "content": text,
                                                           "numLines": text.count("\n"), "startLine": 1,
                                                           "totalLines": text.count("\n")}}}

    def bash(cmd, out):
        return eq.bash_payload(cmd, out, sid="bench")

    edit = {"tool_name": "Edit", "session_id": "bench", "tool_use_id": "toolu_bench",
            "tool_input": {"file_path": str(edited), "old_string": "a", "new_string": "b"},
            "tool_response": {"filePath": str(edited)}}
    return [
        ("Edit", edit),
        ("Read, small file", read("x = 1\n")),
        ("Read, 20k file (archived)", read(source)),
        ("Bash ls, short output", bash("ls", "a\nb\n")),
        ("Bash git status (compressed)", bash("git status", git["git status"])),
        ("Bash git log -60 (compressed)", bash("git log -60", git["git log -60"])),
        ("Bash git diff (compressed)", bash("git diff", git["git diff"])),
        ("Bash ls -la (handed to Python)", bash("ls -la src", listing)),
    ]


def main():
    toidx = Path(sys.argv[1]).resolve()
    runs = int(sys.argv[2]) if len(sys.argv) > 2 else 12
    base = Path(tempfile.mkdtemp()).resolve()  # long form, see hook_equivalence.main
    root = eq.build_root(base)
    trace = base / "trace.txt"
    clean = {k: v for k, v in os.environ.items() if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}
    clean.update(CLAUDE_PLUGIN_ROOT=str(root), TOKEN_OPTIMIZER_NO_PROC_SCAN="1", TOIDX_HOOK_TRACE=str(trace))
    work = base / "work"
    work.mkdir()
    runner = str(root / "hooks" / "run.py")
    paths = {"python": [sys.executable, runner, eq.POSTTOOL], "toidx": [str(toidx), "hook", runner, eq.POSTTOOL]}
    counter = [0]

    def once(cmd, stdin):
        counter[0] += 1
        home = base / f"h{counter[0]}"
        (home / "snap").mkdir(parents=True)
        env = dict(clean, USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"))
        eq.record(home, env)
        if trace.exists():
            trace.unlink()
        t0 = time.perf_counter()
        code, stderr, cpu_ms, peak_mb = run_measured(cmd, stdin, env)
        elapsed = (time.perf_counter() - t0) * 1000
        if code not in (0, 2):
            raise SystemExit(f"exit {code}: {cmd}\n{stderr.decode(errors='replace')[-2000:]}")
        return elapsed, cpu_ms, peak_mb, (trace.read_text().strip() if trace.exists() else "?")

    rows = []
    usage_rows = []
    for name, payload in scenarios(work):
        stdin = eq.js(payload)
        times = {}
        usage = {}
        taken = "?"
        for label, cmd in paths.items():
            for _ in range(2):
                once(cmd, stdin)
            samples, cpus, peaks = [], [], []
            for _ in range(runs):
                ms, cpu_ms, peak_mb, t = once(cmd, stdin)
                samples.append(ms)
                cpus.append(cpu_ms)
                peaks.append(peak_mb)
                if label == "toidx":
                    taken = t
            samples.sort()
            times[label] = (statistics.median(samples), samples[min(len(samples) - 1, int(len(samples) * 0.9))])
            # CPU time ticks in 15.6 ms steps on Windows, so it is averaged.
            usage[label] = (statistics.mean(cpus), statistics.median(peaks))
        py, go = times["python"], times["toidx"]
        rows.append(f"| {name} | {py[0]:.0f} | {py[1]:.0f} | {go[0]:.0f} | {go[1]:.0f} | {py[0] / go[0]:.1f}x | {taken} |")
        print(rows[-1], flush=True)
        py, go = usage["python"], usage["toidx"]
        usage_rows.append(f"| {name} | {py[0]:.0f} | {go[0]:.0f} | {py[1]:.1f} | {go[1]:.1f} |")
        print("USAGE " + usage_rows[-1], flush=True)

    table = "\n".join([
        f"### PostToolUse: run.py vs toidx ({runs} runs each, ms, Python {sys.version.split()[0]})", "",
        "| Scenario | Python median | Python p90 | toidx median | toidx p90 | Speedup | toidx path |",
        "|---|---:|---:|---:|---:|---:|---|", *rows, "",
        "CPU time (mean) and peak committed memory (median) of the hook's whole process tree:", "",
        "| Scenario | Python CPU ms | toidx CPU ms | Python peak MB | toidx peak MB |",
        "|---|---:|---:|---:|---:|", *usage_rows, ""])
    print("\n" + table)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as f:
            f.write(table + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())

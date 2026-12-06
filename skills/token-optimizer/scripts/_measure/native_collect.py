"""Fork-only: run ``toidx collect`` (native sessions.collect_sessions).

``run(args)`` starts the native collect and returns True when it did the whole
job (exit 0), so the caller skips its Python ``collect_sessions``. Exit 75 (the
native port hands the run back: an input it does not reproduce exactly), a
missing binary, ``TOKEN_OPTIMIZER_NATIVE_COLLECT=0`` or any error return False
and the caller runs the Python code as before. Every native write is
idempotent, so a hand-off after partial native work is safe.
"""
import os
import subprocess

from . import native_index

_DISABLE_ENV = "TOKEN_OPTIMIZER_NATIVE_COLLECT"  # "0" disables only the native collect
_HANDOFF = 75  # col_main.go: colExitHandoff
_TIMEOUT_SECONDS = 1800


def enabled():
    try:
        return os.environ.get(_DISABLE_ENV, "1") != "0" and native_index.enabled()
    except Exception:
        return False


def run(args, under_hook=False, worker=False):
    """True when `toidx collect <args>` completed natively.

    `under_hook` passes the caller's hook-path verdict (``--hook`` / ``--user``)
    so the binary does not guess it from stdin. `worker` marks the detached
    session-end flush worker: no spool drain and no 20 s hook deadline.
    """
    try:
        if not enabled():
            return False
        cmd = [str(native_index.binary()), "collect", *args,
               "--hook" if under_hook else "--user"]
        if worker:
            cmd.append("--worker")
        try:
            proc = subprocess.run(
                cmd, stdin=subprocess.DEVNULL, check=False, timeout=_TIMEOUT_SECONDS,
                creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0))
        except subprocess.TimeoutExpired:
            return True  # killed: banked progress stays, like a swallowed _HookTimeout
        return proc.returncode == 0
    except Exception:
        return False

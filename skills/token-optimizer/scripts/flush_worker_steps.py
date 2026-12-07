"""Fork-only: the steps of the session-end flush worker that stay in Python.

``toidx flush-worker`` (native/toidx/fl_*_windows.go) runs
``lifecycle._run_session_end_flush_worker`` natively and starts this script
only for the steps it does not do itself, in the worker's order::

    flush_worker_steps.py [--end EPOCH] [--days N]
        [--status-key KEY --status-result TEXT] STEP... [-- WORKER_ARGS...]

Steps (each one is the worker's own code for it, with its error handling):

    collect-block  the worker's whole collect block: deep-backfill markers,
                   native_collect.run, collect_sessions
    collect        collect_sessions(days=N, quiet=True, rebuild=False): the
                   hand-off of a native collect (the caller sets
                   TOKEN_OPTIMIZER_NATIVE_COLLECT=0)
    dashboard      the dashboard rebuild with the worker's conditions
    checkpoint     _flush_capture_checkpoint(WORKER_ARGS)
    quality-cache, archives, orphans, events, trends
                   the retention cleanups
    post-flush     _run_post_flush_extensions with the remaining budget
    status         _record_hook_status(KEY, TEXT)

``--end`` is the wall-clock end (time.time()) of the worker's 20 s budget:
the steps run under one HookDeadline that ends there, as they would inside
the worker. One line per finished step goes to stdout:
``[toidx-flush-step] STEP ok|error|timeout``. A step that hits the deadline
ends the process (os._exit), exactly like the worker.

Nothing here starts a flush worker.
"""
import os
import sys
import time

_TAG = "[toidx-flush-step]"


def _emit(step, outcome):
    try:
        os.write(1, ("%s %s %s\n" % (_TAG, step, outcome)).encode("utf-8"))
    except Exception:
        pass


def _parse(argv):
    opts = {"end": None, "days": 90, "status_key": None, "status_result": None}
    steps = []
    worker_args = []
    i = 0
    while i < len(argv):
        a = argv[i]
        if a == "--":
            worker_args = list(argv[i + 1:])
            break
        if a in ("--end", "--days", "--status-key", "--status-result") and i + 1 < len(argv):
            value = argv[i + 1]
            if a == "--end":
                opts["end"] = float(value)
            elif a == "--days":
                opts["days"] = int(value)
            elif a == "--status-key":
                opts["status_key"] = value
            else:
                opts["status_result"] = value
            i += 2
            continue
        steps.append(a)
        i += 1
    return opts, steps, worker_args


def _collect_block(m):
    # lifecycle._run_session_end_flush_worker, the collect block, verbatim.
    from _measure import native_collect
    try:
        _backfill_marker = m.SNAPSHOT_DIR / ".initial-backfill-done"
        _attempts_marker = m.SNAPSHOT_DIR / ".initial-backfill-attempts"
        _deep = not _backfill_marker.exists()
        _collect_days = m._INITIAL_BACKFILL_DAYS if _deep else 90
        if _deep:
            try:
                _attempts = int(_attempts_marker.read_text().strip() or "0")
            except (OSError, ValueError):
                _attempts = 0
            try:
                m.SNAPSHOT_DIR.mkdir(parents=True, exist_ok=True)
                _attempts_marker.write_text(str(_attempts + 1))
            except OSError:
                pass
            if _attempts + 1 >= m._INITIAL_BACKFILL_MAX_ATTEMPTS:
                try:
                    _backfill_marker.touch()
                except OSError:
                    pass
        if not native_collect.run(["--days", str(_collect_days), "--quiet"], under_hook=True, worker=True):
            m.collect_sessions(days=_collect_days, quiet=True, rebuild=False)
        if _deep:
            try:
                m.SNAPSHOT_DIR.mkdir(parents=True, exist_ok=True)
                _backfill_marker.touch()
            except OSError:
                pass
    except Exception:
        return "error"
    return "ok"


def _dashboard(m):
    # The dashboard step of the worker, verbatim (``_lean`` is computed at the
    # worker's start there; the environment is the same here).
    _lean = m._remote_lean_profile()
    try:
        if not _lean and not (m._dashboard_hook_backoff_active() or m._dashboard_selfheal_inflight()):
            m.generate_standalone_dashboard(quiet=True)
    except m._HookTimeout:
        try:
            m._spawn_detached_dashboard_selfheal()
        except Exception:
            pass
        raise
    except Exception:
        pass
    return "ok"


def _swallow(fn):
    try:
        fn()
    except Exception:
        return "error"
    return "ok"


def _archives():
    from archive_result import cleanup_old_archives
    cleanup_old_archives()


def _run_step(m, step, opts, worker_args, budget):
    if step == "collect-block":
        return _collect_block(m)
    if step == "collect":
        return _swallow(lambda: m.collect_sessions(days=opts["days"], quiet=True, rebuild=False))
    if step == "dashboard":
        return _dashboard(m)
    if step == "checkpoint":
        return _swallow(lambda: m._flush_capture_checkpoint(worker_args))
    if step == "quality-cache":
        return _swallow(m._cleanup_quality_cache)
    if step == "archives":
        return _swallow(_archives)
    if step == "orphans":
        return _swallow(m.reclaim_orphaned_plugin_data_dirs)
    if step == "events":
        return _swallow(m._rotate_checkpoint_events)
    if step == "trends":
        return _swallow(m._prune_trends_db)
    if step == "post-flush":
        try:
            m._run_post_flush_extensions(
                time_left_fn=budget.remaining if budget is not None else None,
                version=m.TOKEN_OPTIMIZER_VERSION)
        except (Exception, SystemExit):
            return "error"
        return "ok"
    if step == "status":
        if opts["status_key"] is None or opts["status_result"] is None:
            return "error"
        m._record_hook_status(opts["status_key"], opts["status_result"])
        return "ok"
    return "error"


def main(argv):
    import measure  # sys.path[0] is this script's directory, next to measure.py

    # cli.main's prelude, which the worker ran before its steps.
    measure.reexec_in_utf8_mode()
    measure.enforce_utf8_io()
    opts, steps, worker_args = _parse(argv)
    budget = None
    if opts["end"] is not None:
        budget = measure._install_hook_budget(max(0.0, opts["end"] - time.time()))
    try:
        for step in steps:
            try:
                outcome = _run_step(measure, step, opts, worker_args, budget)
            except measure._HookTimeout:
                outcome = "timeout"
            _emit(step, outcome)
            if outcome == "timeout":
                break
    finally:
        measure._clear_hook_budget(budget)


if __name__ == "__main__":
    main(sys.argv[1:])

# `toidx collect`: native `collect_sessions`

Port of `_measure/sessions.py` `collect_sessions`, the trends.db schema and
migrations, the session-store spool drain, the transcript backfill and the tail
steps. trends.db and the snapshot files must stay byte-compatible with Python:
the dashboard, the quality hooks, the skills and the desktop mod read them.

**Status: compiled and vetted only. No native collect has been run yet.** The
first execution should be the A/B harness
(`native/tests/hook_equivalence_collect.py`, CI only).

## Commands

- `toidx collect [--days N] [--quiet|-q] [--rebuild] [--hook|--user] [--worker]`
  - exit 0: done natively; exit 75: hand-off, run `measure.py collect` instead.
  - `--worker`: the session-end flush worker (no spool drain, no 20 s deadline).
- `toidx upgrade-drain [--quiet]`: the detached full collect. On a hand-off it
  runs `measure.py upgrade-drain` itself.

Callers: the daemon (`dm_child.go`), and `measure.py collect` plus the flush
worker through `_measure/native_collect.py`
(`TOKEN_OPTIMIZER_NATIVE_COLLECT=0` turns the Python-side call off).

Other hooks call `ptQEnv.trendsReady()` where Python calls `_init_trends_db`;
it now creates or migrates the database natively.

## Files

| Files (`native/toidx`) | Covers |
|---|---|
| `col_api.go`, `col_run.go`, `col_main.go` | step contract, glue, CLI |
| `col_schema*.go` | `_init_trends_db`, migrations, activity views |
| `col_files.go`, `col_ctx*.go`, `col_parse.go` | discovery, prices, transcript parse |
| `col_loop*.go`, `col_claims*.go`, `col_agg.go` | per-file ingest, claims, aggregates |
| `col_bf*.go`, `col_upgrade.go` | backfills, upgrade drain |
| `col_counted*.go` | counted-savings ledger |
| `col_tail*.go` | spool drain, transcript backfill, anchors, study |

## Remaining hand-offs

Each is logged to `<snapshot>/toidx/collect-handoffs-<date>.log`. A hand-off
after partial native writes is safe: Python's writes are idempotent.

1. **Transcripts over 96 MB whose records must be read** (parse, counted walk,
   transcript backfill, study, pre-tool anchor). Python reads them through
   transcript-index.db; a faithful port needs that record reader and a
   `compute.go` entry for projected lines. While the pre-tool anchor is not
   pinned, one such file hands off every collect.
2. **Inputs normal data does not produce:** unexpected DB or JSON value types,
   non-ASCII text where Python's regex or `lower()` is Unicode-aware, ints
   beyond int64, a set `TZ` variable, unusual timestamp shapes, walker
   fallback reasons.

## Known differences

- `lean_receiver_candidates` rows are inserted in discovery order (Python's
  order is hash-randomized); the rows are identical.
- The verbosity study's nearest-control ranking uses Go's `log1p`; it can
  differ from the Windows C library only on near-ties.

## What the A/B run must check

- Fresh database: `sqlite_master.sql` text equals Python's.
- Legacy database migrations; no write on a migrated one; counted views.
- `session_log` columns for subagents, copies, claims and `--rebuild`.
- Backfills (50-row cap), `token_optimizer_meta` drain keys, lock marker.
- `counted_reread.pricing_detail` key order; marker cursor; pending count.
- A DST-change timestamp under a time zone that has DST.
- `workload_anchor.json`, the pre-tool anchor, `verbosity-study.json`.
- Spool events, MCP archive rows, `resume_lean` markers.
- Project-level `pricing_tier` (`e.pricingTier()` does not read it).

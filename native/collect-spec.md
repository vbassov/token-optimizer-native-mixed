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

## Transcripts over 96 MB

`col_tstream_windows.go` ports `transcript_stream.records` / `open_transcript`:
each read of such a transcript (session parse, sub-agent skills, counted walk
and media results, transcript backfill, verbosity study, pre-tool anchor)
first advances `<snapshot>/transcript-index.db` by one pass (64 MB / 1 s,
conversation records only, bulky fields dropped), then reads the indexed
records as Python's compact re-encoded lines. Like Python, a long session is
counted over several collects while the index catches up (`needs_resume`
keeps it uncollected). Rows are streamed; the session parse projects them into
a temporary file. Approximations: a line that is not UTF-8, or that
`json.detect_encoding` reads as UTF-16/32, counts as a skipped record.

## Remaining hand-offs

Each is logged to `<snapshot>/toidx/collect-handoffs-<date>.log`. A hand-off
after partial native writes is safe while Python is there: its writes are
idempotent. Collect cannot hand off before its first write (the spool drain,
the schema migration and each file's rows are written as the run goes), so
after the cut-over a hand-off leaves the writes of the steps before it.

1. **Inputs normal data does not produce:** unexpected DB or JSON value types,
   non-ASCII text where Python's regex or `lower()` is Unicode-aware, ints
   beyond int64, a set `TZ` variable, unusual timestamp shapes, walker
   fallback reasons, transcript JSON nested more than 200 levels.

## Known differences

- `lean_receiver_candidates` rows are inserted in discovery order (Python's
  order is hash-randomized); the rows are identical.
- The verbosity study's nearest-control ranking uses Go's `log1p`; it can
  differ from the Windows C library only on near-ties.
- The project-level `pricing_tier` (`$CLAUDE_PROJECT_DIR/.claude/token-optimizer.json`)
  is not read: Python reads that layer only inside a Claude Code cloud VM, and
  there `toidx collect` does not run natively (not a local host). Not a
  difference in practice.

## What the A/B run must check

- Fresh database: `sqlite_master.sql` text equals Python's.
- Legacy database migrations; no write on a migrated one; counted views.
- `session_log` columns for subagents, copies, claims and `--rebuild`.
- Backfills (50-row cap), `token_optimizer_meta` drain keys, lock marker.
- `counted_reread.pricing_detail` key order; marker cursor; pending count.
- A DST-change timestamp under a time zone that has DST.
- `workload_anchor.json`, the pre-tool anchor, `verbosity-study.json`.
- Spool events, MCP archive rows, `resume_lean` markers.
- A transcript over 96 MB: `transcript-index.db` rows (`files`, `records`)
  after one pass, the session row, and that the next pass resumes.

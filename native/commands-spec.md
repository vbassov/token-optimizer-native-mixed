# `measure.py` subcommands in Go

The commands that skills, `commands/*.md` and the desktop mod run by hand
(PYTHON-REMOVAL-INVENTORY.md 5.2, package F). Added only: the markdown, the mod's
TypeScript and the scheduled task still call Python until the cut-over. None of
them has been executed yet, and no A/B harness covers them.

Exit 75 means "run Python instead": nothing was printed and nothing written.

| Command | Code | Hands off when |
|---|---|---|
| `toidx compact-capture [--trigger T] [--budget-seconds N] [--quiet]` | `mc_checkpoint_windows.go` | custom redaction patterns; a transcript path that does not resolve; no transcript at all (the stub checkpoint) |
| `toidx resume-lean [<#\|id>] [--print] [--json] [--days N]` | same | `trends.db` older than the query (Python migrates it first); sidecar values it cannot render |
| `toidx list-checkpoints` | same | - |
| `toidx checkpoint-stats [--days N] [--json]` | same | a log line or timestamp it cannot read |
| `toidx health` | `mc_health_windows.go` | a session record or settings hook it cannot judge |
| `toidx kill-stale [--hours N] [--dry-run]` | same | same, before any termination |
| `toidx mod-action` (event on stdin) | `dk_mod_*_windows.go` | `--selftest`, `--context-size`; auto warm-prepare (needs `keepwarm-decide`); a missing or old `trends.db`; undecodable or odd input, paths, values or times; a transcript over 96 MB |

After a `mod-action` hand-off, lock and lease files and the idempotent
`CREATE TABLE IF NOT EXISTS` may remain. A ledger read error always reports
`accounting-unavailable` (never `ledger-locked`) and is not retried.

`compact-capture` and `mod-action` read stdin before they can hand off: a caller
that falls back to Python must keep the payload and feed it again.

## Differences from Python

- `health` and `kill-stale` read the process table directly, so the PowerShell
  fallback of the inventory and the "two queries disagree" case do not exist.
  `--include-orphans` is accepted and does nothing (Windows has no ORPHAN class).
- `compact-capture` without a payload on a terminal stdin is treated as `{}`.

## Not ported

See the list at the end of this file.

# `measure.py` subcommands in Go

The commands that skills, `commands/*.md` and the desktop mod run by hand
(PYTHON-REMOVAL-INVENTORY.md 5.2, package F). Added only: the markdown, the mod's
TypeScript and the scheduled task still call Python until the cut-over. None of
them has been executed yet, and no A/B harness covers them.

Exit 75 means "run Python instead": nothing was printed and nothing written. One
stderr line says why, `toidx <command>: cannot handle this (<reason>)` (not for
the internal `hook`, `procs` and `compute` entry points). The global
`--context-size N` of `measure.py` is honoured, so it no longer hands off.

| Command | Code | Hands off when |
|---|---|---|
| `toidx compact-capture [--trigger T] [--budget-seconds N] [--quiet]` | `mc_checkpoint_windows.go` | Cowork or remote; a snapshot directory that does not resolve; a `session_log` text column that is not a str |
| `toidx resume-lean [<#\|id>] [--print] [--json] [--days N]` | same | same |
| `toidx list-checkpoints` | same | - |
| `toidx checkpoint-stats [--days N] [--json]` | same | same |
| `toidx compact-restore [--compact] [--new-session-only] [--once-mark]` | `mc_restore_windows.go` | Cowork or remote; a `--milestone`, payload milestone or `session_id` that is not a plain string (lone surrogates included); a payload list or object where a string is expected |
| `toidx continue-last` | same | - |
| `toidx checkpoint-trigger [--milestone M] [--quiet]` | same | same as `compact-restore` |
| `toidx compact-instructions [--json] [--install] [--dry-run]` | same | same as `compact-restore` |
| `toidx pull-checkpoint --prompt TEXT [--cwd D] [--session-id S]` (`pull_checkpoint.py`) | `mc_pull_windows.go` | a relevance knob with non-ASCII digits; a sidecar field that is not a list; a modified-file path that is a container |
| `toidx jsonl-inspect`, `jsonl-trim`, `jsonl-dedup` | `mt_jsonl_windows.go` | a transcript line nested over 200 levels, or a lone surrogate escape in a file that also holds a raw U+F0000-U+F07FF character; a record `type` that is truthy but not a str, or that holds a lone surrogate; a trim `tool_use_id` holding one; a `--threshold` with non-ASCII digits; a read error other than missing or denied; UNC or device paths, `~user`, a name ending in a dot; `lower()` or a regex on characters Go may treat differently; a failed backup (before the rewrite) |
| `toidx attention-score`, `attention-optimize` | `mt_attention_windows.go` | the path, `lower()`, regex and backup cases of `jsonl-*`; a `TZ` value the C runtime reads in a way the port does not (backup name) |
| `toidx memory-review [--json] [--apply] [--stale-days N] [--project-dir P]` | `mt_memory_windows.go` | same; Cowork or remote, no Claude home, snapshot directory or plugin root; a drive-relative or UNC `--project-dir`; a MEMORY.md date or `--stale-days` with non-ASCII digits; components it cannot measure |
| `toidx git-context [--json]` | `mt_gitctx_windows.go` | a `git.exe` in the current directory or a Windows system directory (kept on purpose: the port will not run that file) |
| `toidx read-cache-clear`, `read-cache-stats` | `mt_readcache_windows.go` | no plugin root, Cowork or remote, no snapshot directory; a session id that is valid plus a trailing newline; a session store it cannot open or query, or that holds a non-str `file_path` or a `ranges_seen` blob |
| `toidx health-selfcheck` | `mt_selfcheck_windows.go` | no plugin root or snapshot directory |
| `toidx fleet detect\|scan\|audit\|report\|dashboard` (`fleet.py`) | `fa_*_windows.go` | scan: a session-log line nested over 200 levels, a lone surrogate in a model or next to a raw U+F0000-U+F07FF character, a usage count that is not a number or is beyond 2**53, a file name that is not valid UTF-16, a projects directory that does not list; audit: hook entries of an unusual shape; `pricing.json` that is not UTF-8 or holds rates that are not finite numbers; `fleet.db` values of an unusual type or a `date` that is not `YYYY-MM-DD`; a float where `format(n, ",")` is printed; arguments `int()` would read differently; a `TZ` value the C runtime reads in a way the port does not (dashboard) |
| `toidx subagent-cache status\|enable\|disable\|scan [--since X] [--json]` | `mc_sc_*_windows.go` | Cowork or remote; a home, snapshot directory or plugin root that does not resolve; `int` or `float` values beyond what the port reads exactly; record items that are not a list |
| `toidx recommendations [status\|refresh] [--json]` | `mc_recs_windows.go` | compact-advice or record values of an unusual type; `int()` of a float beyond int64 |
| `toidx keepwarm-tick [--dry-run] [--quiet]` | `mc_kwtick*_windows.go` | Cowork or remote; a dry-run session or `rate-limits.json` it cannot judge; a surrogate in the tick records; its gate. A real tick hands off only before the log rotation, its first write |
| `toidx compact-advice [--json] [--days N]` | `mc_advice_windows.go` | a transcript id that is not a str; a dollar amount beyond int64; JSON nested too deep; `--days` with non-ASCII digits |
| `toidx quality [id\|current] [--json]` | `mc_quality_windows.go` | Cowork or remote |
| `toidx health` | `mc_health_windows.go` | a snapshot directory that does not resolve; no plugin root; a session record nested too deep |
| `toidx kill-stale [--hours N] [--dry-run]` | same | same, plus `--hours` with non-ASCII digits; before any termination |
| `toidx mod-action` (event on stdin) | `dk_mod_*_windows.go` | Cowork or remote; a `trends.db` the native init cannot create or migrate; unreadable stdin; non-UTF-8 bytes inside a JSON string; very deep JSON; a lone surrogate that reaches output; a container diagnostic reason; the boundary scan that raises AttributeError |
| `toidx keepwarm-decide [watch\|headless\|set\|status\|reset-headless-proof] ...` | `dk_kw_*_windows.go` | argparse forms not parsed exactly; invalid UTF-8 on the headless stdin; `watch` with an fd above 2 |
| `toidx keepwarm-{enable,disable,consent-status,consent-asked}` | `dk_kw_consent_windows.go` | Cowork or remote |
| `toidx daemon-consent` | `mc_setup_windows.go` | - |
| `toidx setup-quality-bar [--dry-run] [--force] [--uninstall] [--status]` | same | a snapshot directory that does not resolve; settings hooks or `statusLine` of an unusual shape; a `config.json` that does not decode |
| `toidx check-hook` | `mc_hooksetup_windows.go` | a `settings.json` that does not read or decode, or is not an object; hook entries of an unusual shape |
| `toidx setup-hook [--dry-run] [--uninstall]` | same | same |
| `toidx setup-smart-compact [--dry-run] [--status] [--uninstall]` | same | same |
| `toidx plugin-cleanup [--dry-run]` | `mc_cleanup_windows.go` | `installed_plugins.json` or `settings.json` that does not decode or has an unusual shape |
| `toidx keepwarm-scheduler install\|uninstall\|status` | same | Cowork or remote; a home, plugin root or snapshot directory that does not resolve; marker or stamp JSON nested too deep |
| `toidx inject-routing --uninstall`, `setup-coach-injection --uninstall` | same | - |
| `toidx inject-routing [--dry-run] [--file P]`, `inject-coach [--dry-run] [--file P]`, `setup-coach-injection [--file P]` | `av_inject_windows.go` | Cowork or remote; trends data it cannot judge; an instruction file that does not read as UTF-8 or does not write |
| `toidx quick [--json]` | `av_quick_windows.go` | Cowork or remote; components, transcript checks, trends or recommendations it cannot judge; a measured count that is not an int |
| `toidx apply-safe [--list] [--json] [--yes] [--token T] [--only IDS] [--undo ID]` | `av_apply*_windows.go` | Cowork or remote; receipts, backups, components or plan inputs it cannot judge. Only before the first write |
| `toidx next [--json] [--all] [--refresh-cache]`, decline and restore | `av_next_windows.go` | Cowork or remote; a cached report, timestamp or pid record it cannot judge. The `--refresh-cache` worker (started as this binary) exits 1 instead |
| `toidx pilot-report [--json]` | `av_pilot_windows.go` | Cowork or remote; what the savings units refuse for the install window or the 7 days (the first window's upkeep writes may already have happened, as in Python); report values of an unusual type |
| `toidx coach [--json] [--focus F]` | `av_coach_windows.go` | Cowork or remote; components, trends, compact advice or recommendations it cannot judge; same as `deterministic-candidates` (which it runs with an 8 s, 60-session budget) |
| `toidx deterministic-candidates [--days N] [--json] [--budget S] [--max-sessions N] [--no-cache]` | `av_detc*_windows.go` | Cowork or remote; a transcript over 96 MB; text the redaction port refuses, or a custom redaction pattern state it cannot reproduce; a transcript line `json.loads` would read differently (very deep nesting, huge ints, some lone surrogates); a list or dict where Python takes `str()` or a hash; `lower()` of a name Go may fold differently; numbers or command-line values it does not judge; a cache file it cannot reproduce; a projects directory that does not read; pricing it refuses. The cache and redaction status are written last |
| `toidx report` | `rp_snapshot_windows.go` | a non-zero `--context-size` (all `rp_` commands); Cowork or remote; what the SessionStart measurement refuses or prints to stdout |
| `toidx snapshot <label>` | same | a valid label with a trailing newline; a snapshot directory it cannot create; same as `report` |
| `toidx compare` | same | a snapshot file that is not a regular UTF-8 JSON object, or a timestamp that is not plain `isoformat()`; same as `report` |
| `toidx keepwarm-arm` | same | - (a no-op, exit 0) |
| `toidx trends [--days N] [--json]` | `rp_trends_windows.go` | `--days` beyond 3,000,000; what the dashboard trends unit refuses (it may already have migrated `trends.db` or run upkeep, as Python does) |
| `toidx savings [--days N] [--json]` | `rp_savings*_windows.go`, `rp_autocompact_windows.go` | `--days` of 700,000 or more; before the auto-compact booking's first write (`autocompact_advice.refresh_bookings`, run when an apply-safe receipt applied the auto-compact window): a receipt line or timestamp it cannot judge (a naive receipt time more than a year away or near a DST change), a window applied 100,000+ days ago, a transcript the native turns parser or the transcript index reader refuses, a boundary timestamp that is a JSON number or a uuid that is a container; what the savings units refuse for the window (their upkeep writes may already have happened, as in Python); summary values of an unusual type. Writes `headline_history.json` last, after its text is built |
| `toidx compression-stats [--days N] [--json]` | same | `--days` beyond the date range; a coverage query error (Python prints its message); a tripwire sidecar that is not a regular file |
| `toidx cache-report [--days N] [--fresh] [--verbose] [--json]` | same | what the dashboard cache unit refuses (`--verbose` computes fresh through it, with the per-session detail): a transcript the turns parser cannot answer (corrupt data, or a transcript index it cannot read), a `cache_health.json` it cannot judge, values of an unusual type |
| `toidx session-cost [words...] [--id I] [--date D] [--days N] [--limit N] [--json]` | `rp_session_cost_windows.go` | text with a character newer than Go's Unicode tables or outside the blocks the port trusts for classification; non-ASCII digits in a date, an `--id` or session id with non-ASCII letters, a year before 1000; a `trends.db` no read-only mode opens, or a query error; a `collected_at` that is not plain `isoformat()`; a text answer for a session with no dated activity (Python raises) |
| `toidx keepwarm-quota-value [--json]` | `rp_keepwarm_windows.go` | what the summary would raise (Python prints the exception): a ledger value `float()` rejects, an unhashable session id, a meter sample that is not a JSON object |
| `toidx keepwarm-report [--json]` | `rp_kwreport_windows.go` | what the report would raise (Python prints the exception): a `trends.db` that exists but does not open or query, a ledger value `float()` rejects, an unhashable session id or pause key, a promotion or tripwire sidecar that is JSON but not an object; a tick stamp the scheduler status cannot read (Python falls back to `{"installed": false}`); a top session id that is not a str, a tripwire ratio that is not a number. A missing `trends.db` is ported (`unable to open database file`, exit 1) |
| `toidx keepwarm-forecast [--days N] [--json]` | `rp_kwreplay_windows.go` | a transcript the native "turns" compute cannot answer, a turn that is not a dict; a `--days` beyond +-1e14; what the replay would raise (Python reports the forecast as unavailable) |
| `toidx keepwarm-backfill [--days N] [--json] [--no-fence]` | same | same (Python prints the exception); writes `keepwarm_promotion.json` last, unless `--no-fence` |
| `toidx collect [--days N] [--quiet\|-q] [--rebuild] [--hook\|--user] [--worker]` | `col_*.go` ([collect-spec.md](collect-spec.md)) | not a local host (Cowork, remote), no Claude home or snapshot directory; a set `TZ`; a custom redaction pattern state it cannot reproduce or that fails to load (the topic is redacted); a lone `\uD800`-`\uDFFF` escape only where Python carries the surrogate on (a session topic, model, tool or agent name, request or tool id, command or timestamp holding one: corrupt data, not the cut-off tool output Claude Code writes), or in a transcript that also holds a raw U+F0000-U+F07FF character; a transcript line with bytes that are not UTF-8 (counted walk, sub-agent skill count, quality parser); transcript JSON nested over 200 levels; `trends.db`, state-file or transcript values of types normal data does not have. Unlike the other commands it hands off after writing: the spool drain, migrations and each file's rows are written as the run goes (Python's writes are idempotent) |
| `toidx upgrade-drain [--quiet]` | `col_upgrade.go` | same as `collect`; it then runs `measure.py upgrade-drain` itself |

A real `keepwarm-tick` never exits 75 after its first write: a Stop file or legacy
import it cannot judge waits for the next tick, such a pause books nothing this
tick (no ledger marker, no savings row), the sidecar is not compacted, and such a
session gets no ping (counted in `errors`); one the ping step cannot judge also
ends the loop. Its `fire_headless` reads the quota meters just before the call
and `live()` uses the time of each call, not the time taken under the writer
lock; on Windows that branch is unreachable (`owner_alive()` is always False, so
a terminal arm never classifies as `still_paused`). A legacy-import marker
written by Go and one written by Python can differ in `st_ctime`; the import is
idempotent, so this only repeats it.

`keepwarm-decide headless` never exits 75 once the latch is published (spending
may have started): what it cannot judge takes the safe branch (cancel, unproved,
or skip the re-arm). Approximations: the rate-limit check reads a hand-written
Python-style `repr`; `claude` is started with its absolute path as the
application name (Python passes none), which matters for a `.cmd` shim.

After a `mod-action` hand-off, lock and lease files and the idempotent
`CREATE TABLE IF NOT EXISTS` may remain. A ledger read error always reports
`accounting-unavailable` (never `ledger-locked`) and is not retried.

`compact-capture`, `compact-restore`, `checkpoint-trigger` and `mod-action` read
stdin before they can hand off: a caller that falls back to Python must keep the
payload and feed it again.

`compact-instructions` keeps a Python quirk: the generator looks up components
that do not exist, so the "architectural decisions" and "external service" lines
are never written.

After the first write `apply-safe` does not hand off: what it cannot judge inside
an item becomes that item's error (`RuntimeError`), outside one it prints
`Token Optimizer: apply-safe failed (X).` and exits 1.

## Differences from Python

- Checkpoint, keep-warm, health and setup commands: where Python would end in a
  traceback they print `[Token Optimizer] error: ...` and exit 1.
- `checkpoint-stats` skips lines that do not decode; `pull-checkpoint`'s argparse
  handling is approximate.
- `mod-action`: the native `trends.db` migration can run before a later hand-off
  (it is idempotent); a transcript over 96 MB is read through the transcript
  index.
- `apply-safe`: the OSError text in the `[!] Failed to ...` lines is rebuilt from
  the Go error; a settings backup in UTF-16 or UTF-32 counts as a ValueError.
- `next`: the microsecond digit of `as_of` can differ by one. The refresh worker
  reads only the parts of the merged savings view the report and the counted
  closes use.
- `apply-safe`: the y/N question is asked only on a console (Python also asks on
  `NUL`, then fails on end of input).
- `deterministic-candidates`: progress and other stderr text appear when the
  command ends, not live; NUL does not count as a terminal.
- `coach` writes the candidates cache and the compact-advice cache before its last
  possible hand-off; Python then reads the same caches.
- SessionStart starts `subagent-cache scan` and `recommendations refresh` as
  `toidx ... --python-fallback`: on a hand-off the job runs Python itself.
- `recommendations refresh` writes its provisional record after measuring, not
  before; the lock still prevents a second run.
- `fleet`: a database or file error after the first commit prints one line and
  exits 1; `--serve` is Go's `net/http` (same error bodies, standard status
  phrases, a busy port fails).
- `health-selfcheck` probes the Go parts (tokenizer, classifier, process
  snapshot, session list), not the Python ones; report shape and exit code match.
- `jsonl-trim`, `jsonl-dedup` and `attention-optimize` report a write error in
  Go's wording.
- `jsonl-*`, `attention-*`, `memory-review`, `git-context`: where Python raises
  (a record that is not an object, an int over 4300 digits, a text item that is
  not a str, a lone surrogate that reaches a hash, a git that does not start)
  they print `[Token Optimizer] error: ...` and exit 1; output already printed
  by `jsonl-trim`'s table stays. Transcripts are streamed, so size does not
  matter. Lone surrogate escapes are read through `json_surrogate.go` and come
  back out as Python writes them.
- `read-cache-clear` and `read-cache-stats` run as a child of `measure.py` in
  Python, so a crash there prints one `[Token Optimizer] error:` line and still
  exits 0. A session id outside `[A-Za-z0-9_-]` opens a new
  `fallback-<12 hex>` store, as `SessionStore` does (a random name, so Go and
  Python create different files). `measure.py` does nothing when
  `read_cache.py` is missing from the plugin root; toidx runs either way.
- `fleet scan` and `fleet audit`: where `fleet.py` raises (a session-log line,
  message or usage that is not an object, a timestamp that is not a str, NaN
  or infinite counts, an int over 4300 digits, mixed `tool_use` name types,
  naive and aware timestamps in one log, a `decision:block` hook, a
  `settings.json` that is not UTF-8 or not an object) `fleet.db` is set up as
  `_init_fleet_db` leaves it, then `[Token Optimizer] error: ...` and exit 1.
- Backup names, MEMORY.md ages and the fleet dashboard stamp read `TZ` the way
  the Windows C runtime does (a 3-letter name, an offset, US daylight rules for
  any trailing text), so an IANA name such as `Europe/Paris` gives the same
  time Python shows.
- `health` and `kill-stale` read the process table directly, so the PowerShell
  fallback of the inventory and the "two queries disagree" case do not exist.
  `--include-orphans` is accepted and does nothing (Windows has no ORPHAN class).
- `compact-capture` without a payload on a terminal stdin is treated as `{}`.
- `snapshot` (Cowork off): with more than one suspicious-path reason the reasons
  print sorted; Python prints them in its set's hash order.
- `keepwarm-report` reads the ledger and the verified pause keys of `trends.db`
  once (Python reads them for the gate and for each window), and the gate uses
  the report's clock.
- `keepwarm-forecast` and `keepwarm-backfill` replay each pause once: the three
  modes differ only in inputs `keepwarm_economics.decision` does not read (the
  predictor's features), so their numbers are equal in Python too and the Go
  replay copies them.
- `session-cost`: `\w` tokens are letters, numbers and `_` (Go's Unicode
  tables); a transcript's modification time is rounded to the microsecond from
  nanoseconds, not from Python's float. NFKC and casefold come from
  `golang.org/x/text` (its Unicode tables, not the running Python's).
- `parse_session_turns` of a transcript over 96 MB (`savings`' auto-compact
  booking, `cache-report`, `keepwarm-forecast`, `keepwarm-backfill`,
  `conversation`, `apply-safe`) reads it through the transcript index, as
  Python does: the turns are computed from the indexed records, without the
  result cache. The `savings` session-effect scan of such a file reads the
  stored index records (`binary_lines`).
- `trends` and `compression-stats` label `agent_result_skeleton` rows with the
  harm figure of `archive_result` (39%); Python drops the figure only when that
  module fails to import.
- `savings` builds its merged view from the dashboard's savings units: the
  structural card comes with the unit's skill-listing budget, and the setup
  measurement with session baselines and the context window (read-only extra
  work Python's CLI skips). The session-effect scan runs serially (Python's CLI
  may scan 256+ new transcripts in parallel; same results).
- `savings`: the auto-compact booking reads all receipts, transcripts and
  estimates first and then writes (Python interleaves them; its reads never
  depend on its writes), so a hand-off happens before any booking. A failure
  while writing stops the booking at the same point as Python's swallowed
  exception, and the command goes on.

- `collect`: a transcript over 96 MB is read through `transcript-index.db` as
  Python does (one 64 MB / 1 s pass per read); a line in it that is not UTF-8,
  or that `json.detect_encoding` reads as UTF-16/32, counts as a skipped
  record (Python decodes some of those). The project-level `pricing_tier` is
  not read (Python reads it only in a Claude Code cloud VM, where `collect`
  does not run natively).
- `collect` reads a lone surrogate escape as a private-use stand-in
  (`json_surrogate.go`): lengths, counts and keys match Python; the session
  topic candidates handed to Python's `native_compute` carry the escape again.

## Not ported

Waits for the dashboard and savings units: `dashboard` and `status-bar` (so the
desktop mod cannot be cut over yet).

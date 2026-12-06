# SessionStart native port (ss_*.go)

`toidx hook run.py hooks/sessionstart_runner.py` answers a SessionStart payload in Go. Order of the
runner, the hand-off model and the equivalence harness are described here; the Python is the
reference (`hooks/sessionstart_runner.py` and everything it calls).

## Runner order (ss_run.go)

1. Read the payload once (cap 1,000,000 bytes). A non-object payload hands off.
2. Consent gate (`checkConsent`): consent false -> only ensure-health runs.
3. One shared 18 s deadline; each step runs with stdout and stderr captured. Stdout feeds one JSON
   envelope (`ss_envelope.go`), stderr goes to `sessionstart_diagnostics.log` (capped at 256 KB).
4. Steps: ensure-health (`ss_eh*.go`), setup-budget observation, quality-cache --force,
   compact-restore --compact (compact starts), clear-compacted (compact and clear starts),
   compact-restore --new-session-only (marks every start), codemap cleanup, codemap hint,
   routing-default.

A step that meets something it cannot reproduce exactly calls `ptQFail("reason")`; the whole hook
then goes to the Python runner with the stdin bytes already read, logged in
`~/.cache/token-optimizer/native-hook/sessionstart-handoffs-<day>.log`. Nothing is printed before
the end, and every earlier write is idempotent in Python, so a late hand-off is safe.

## Hand-offs that remain (temporary fallbacks)

Goal: zero Python. Every row below is a temporary fallback that a later slice should port. The
common case (a healthy install, steady state) never reaches any of them.

| Reason code | Python function it falls into | Triggers when |
|---|---|---|
| `not_ready` | whole `sessionstart_runner.py` | `ssReady` is false and `TOKEN_OPTIMIZER_NATIVE_SESSIONSTART` is not `1` (production default until CI proves equivalence) |
| `payload`, `consent`, `not_local`, `env`, `snap_dir` | whole `sessionstart_runner.py` | payload is not a JSON object; Cowork/cloud homes; unexpected environment or snapshot dir |
| non-ASCII / unusual-type `source`, unusual-type `session_id` | runner + `_sub_compact_restore_new_session` | `source` or `session_id` has a type or spelling the port cannot judge |
| `eh_unported_<key>`, `step_unported_<name>` | `run_ensure_health` block / runner step | a registered block or step is missing (build guard) |
| `daemon_*_dashboard_missing`, `console_flash_dashboard_missing` | `_ensure_dashboard_file` / `generate_standalone_dashboard` | a daemon repair is due and `dashboard.html` does not exist (first run) |
| `_checkpoint_restore_credited_recently would run _init_trends_db…`, `trends.db that _init_trends_db would still migrate`, `_model_mix_shares` on an unmigrated db | `_init_trends_db` | trends.db is not migrated yet. A Go port exists (`colInitTrendsDB`); wiring it in is open |
| `no transcript_path…`, `transcript_path that is not a str` | `quality_cache` | the payload lacks a usable transcript path |
| `shipped_templates_*`, `hook_command_interp_unknown`, `qbar_unknown_interpreter`, `unknown interpreter for …` | `SHIPPED_HOOK_CONTEXTS`, `HOOK_COMMAND` | the templates file is unreadable, or no interpreter is recorded |
| `hook_heal_*`, `qbar_ledger_*`, `hook_provenance_*` | `setup_all_hooks`, `hook_provenance` | hook entries or ledger files of an unusual shape or over 8 MiB |
| `routing_target_dir`, `routing_trim_ledger` | `inject_managed_block`, `load_trims` | `~/.claude` is not a directory, or a ledger line the port cannot judge |
| `codemap_*` | `codemap_hint.py` | the index script path is unresolvable |
| `*_unicode`, `*_unsure`, `int_*`, `str_lower_*`, "JSON this port cannot judge" | Python string, int and JSON semantics the port cannot reproduce exactly | exotic non-ASCII, oversized or malformed values |
| `keepwarm_plist_present` | keepwarm plist repair | a macOS plist exists (never on this fork) |

Codes ending in `_posix` or `*_other.go` stubs belong to platforms this fork dropped.

## Ported Python quirks

| Behaviour | Python | Go | Why kept / fix |
|---|---|---|---|
| `--once-mark` writes the marker on every SessionStart without checking it (resume and compact keep the session id, so a check would suppress the second start) | `_mark_ran_this_session` | `ssCtx.markRan` | The UserPromptSubmit copies read these markers. |
| A `source` that is present but not `"startup"` (including `null`) skips the new-session pointer: the raw value is compared, not `str(...)` | `_sub_compact_restore_new_session` | `ssStepNewSession` | Same decision as Python. |
| `is_compact` is truthy in the Python sense (`"no"`, `[0]`, `2` are all true) | `_is_compact_start` | `ssCtx.isCompactStart` (`pyTruthy`) | Same decision as Python. |
| The envelope event is always `SessionStart`: `_envelope_event` returns the payload's event only when it already equals `SessionStart` | `_envelope_event` | `ssEvent` | A payload with another event name still gets the SessionStart envelope. |
| Text-mode writes on Windows: ledger and jsonl lines end in CRLF; `snapshot_before.json` ends lines in `\r\r\n` (`ssStructFdopenNL`, not yet confirmed against Python) | `os.open` without `O_BINARY` | `ssStruct*`, `ssHHeal*` | Same bytes as Python. |
| VS Code check: `code.cmd` on PATH is never started (Popen passes no application name) | `_ensure_vscode_extension` | `ssMisc2VSCodeDue` | Same decision as Python. |
| Forced quality-cache plans again when the cache changed while it waited for the lease | reads under the lease | `ssQForce.run` | Keeps PostCompact's bump; no second nudge credit. |

## Open

- The scheduled task still starts the Python dashboard server (`ssDmn2LaunchGoDaemon = false`). The
  daemon install package flips it to `toidx serve`.
- Not verified against Python: hook interpreter spelling (`c.interp` for `sys.executable`), the
  bytes written by the daemon, heal, status-line and baseline paths.

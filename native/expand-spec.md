# `toidx expand` (package E1)

Port of `measure.py expand`. A/B check: `native/tests/hook_equivalence_expand.py`
(CI). No stored fixtures.

## Files

| Go | Python it mirrors |
|---|---|
| `ex_run.go` | `_measure/cli.py` entry, the fallback to Python |
| `ex_expand.go` | `cli.py` `expand` branch, `quality_archive.expand_archived`, `_find_archive_entry`, `_expand_bounded`, `_expand_hit_header`, `_expand_window_command` |
| `ex_window.go` | `archive_window.py` |
| `ex_search.go` | `quality_archive.expand_search`, `session_store.search_tool_outputs` |
| `ex_debit.go` | `_log_reexpand_debit`, `mcp_archive_tripwire.record_expand`, `limit_units.log_expand_round_trip`, `savings_story.record_full_bash_fetch` |
| `ex_pointer.go` | `refetch_fingerprint.expand_command`, `recovery_output.is_expand_command` (toidx form) |

`archive_verify.py` is not part of `expand`; the hooks already run it natively.

## Which pointer is printed

- Hooks running from `<plugin>/native/bin/toidx.exe` print
  `<that path> expand <key>`.
- Anything else (Python hooks, test and CI builds) prints
  `python measure.py expand <key>`, unchanged.
- `TOKEN_OPTIMIZER_EXPAND_POINTER=python|toidx` forces a form.
- Both forms are recognised by the Go hooks and by `recovery_output.py`.

## Old pointers in transcripts

They keep working while the plugin ships `measure.py`. At cut-over, if old
pointers should survive, keep a stdlib-only `measure.py` stub that forwards
`expand` to `native/bin/toidx.exe expand`. Without Python on the machine they
fail in any case.

## Goes to Python (before anything is printed)

`TOKEN_OPTIMIZER_EXPAND_TRACE=<file>` records the reason.

- `--runtime`, or a host that is not local Claude Code;
- a read that must be debited when `trends.db` is missing or not migrated, or
  when the session's model or price cannot be resolved (no transcript and no
  `CLAUDE_MODEL`);
- a `rollout-` session id, or a `session_log` that has a `session_id` column;
- unreadable or malformed archive entries and manifest values whose Python
  error text is not reproduced;
- `--search` with a session id that makes Python open a random store.

At cut-over these need native answers or a plain error.

## Quirks kept

- `expand_round_trip` is never measured: the Python lookup selects a column
  `session_log` does not have, so every debit adds a 0-token
  `round_trip_unknown` row.
- A prior debit row whose ranges are empty after clamping counts as full
  coverage.
- A `--match` with no hit writes no debit.
- `--list` is on when the string appears anywhere in the arguments.
- Argument errors print to stdout, the rest to stderr; line ends are CRLF.

## Open for cut-over

- `toidx.exe` is built with `-H windowsgui`. Bash waits for it and captures its
  output; interactive PowerShell does not wait for such a program. A
  console-subsystem copy for the pointer would fix that.
- A plugin path with spaces is printed in double quotes, which PowerShell only
  runs with a leading `&`.

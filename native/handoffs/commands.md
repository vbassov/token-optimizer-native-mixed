# Hand-offs to Python: `toidx` commands

Every case where a command still hands work to Python, spawns it, or gives up.
Covers all commands except `dashboard`, `dashboard-build`, `status-bar`,
`collect`, `upgrade-drain` and the daemon (`serve`, `setup-daemon`,
`daemon-status`, `daemon-revive`). Checked against the code, 2026-12-08.

Once Python is gone, exit 75 means nothing runs: the user gets one stderr line,
`toidx <command>: cannot handle this (<reason>)`.

Left out: the blob pins and `TOKEN_OPTIMIZER_NATIVE_*` switches, and cases where
Python itself would raise and `toidx` already prints
`[Token Optimizer] error: ...` and exits 1.

Columns: type = missing feature / broken data / rare input. "PC" = can it happen
on a normal Windows PC.

## Cross-cutting

| file:line | trigger | type | PC | handling | size | Go files |
|---|---|---|---|---|---|---|
| rp_common_windows.go:107, :118; rp_kwreplay_windows.go:516; rp_kwreport_windows.go:303; ex_run.go:53; ex_debit.go:113; fl_main_windows.go:157; mt_readcache_windows.go:32; mt_memory_windows.go:435; dm_v5_windows.go:62; dm_manage_windows.go:55; dm_conversation_windows.go:78; av_common_windows.go:34; mc_checkpoint_windows.go:58 (also cleanup:397, health:866, advice:754, dk_kw:132, dk_kw_consent:36, dk_mod:95); mc_sc_core_windows.go:57 | Cowork or remote host | missing feature | unlikely | clear error ("not supported on this host") | S | pt_env.go and the listed wrappers |
| pt_quality_ckretention.go:80 (reached from pg_cleanup:293, fl_retention:176); dk_mod_windows.go:809; mc_kwtick_book_windows.go:479; mt_crttz_windows.go:147 | `TZ` is set (the last one only refuses values it cannot read) | rare input | unlikely | port (reuse the `mt_crttz` reader). **Partly** `7fb0caac`: shared helpers and the mod / keep-warm / mt sites done; `pt_quality_ckretention.go` left (`mtEnvLocalNaive`). **Closed** `2e547c5d` | S | pt_quality_ckretention.go, dk_mod_windows.go, mc_kwtick_book_windows.go, mt_crttz_windows.go |
| av_detc_norm_windows.go:598; uc_security_windows.go:32, :53; pc_capture.go:108 (`compact-capture`: mc_checkpoint:222, :234); fl_steps_windows.go:201 | Custom redaction patterns in use that the port cannot reproduce, or that fail to load | missing feature | unlikely | port; until then redact fail-closed. **Partly** `1001930e`, `75a899ae`: non-ASCII regexes run, the commands name the problem; (?x), \B and failed loads stay withheld. **Done** `23642b59` ((?x), \B run), `6b16f093`, `908228af` (a failed load is recorded in the status file and stays withheld by design); left: (?a), (?L), \N{...} | M | redact_custom.go and the listed files |
| Paths: av_common:38-50; mc_checkpoint:88, :502; mc_health:863; mc_setup:56; mc_cleanup:399, :426; mc_sc_core:61; mc_advice:752; dk_mod:93; dk_kw:130; dk_kw_consent:34; dk_kw_headless:449, :524; uc_manage:30; pg_purge:70, :97, :112, :188; pg_cleanup:285, :340; rp_common:118-140; rp_snapshot:420; ex_expand:146, :169; ex_search:109; fa_main:47; fl_main:161-165; mt_readcache:29-36; mt_memory:435; dm_manage:42-50 | Claude home, home directory, snapshot dir or plugin root does not resolve | rare input | unlikely | clear error naming the path | S | pt_env.go and the listed wrappers |
| mc_cleanup:65; rp_snapshot:42; mt_memory:489 | The current directory is unknown | rare input | never | clear error | S | the listed files |
| **done ed2b2c5f** (no lookup once measure.py is gone) `dmCLIContext` (`fdConsolePython`): av_common:38; mc_health:863; mc_sc_core:61; mc_cleanup:426; mc_selfjob:47; pg_cleanup:340; pg_purge:188 | Setting up a command looks for a Python interpreter; the result is written into hooks and job arguments (setup-quality-bar, setup-hook, setup-smart-compact, SessionStart jobs) | missing feature | likely | port (drop the lookup after those rows are fixed) | S | dm_cli_windows.go, fd_python.go |

## Session-end flush worker (`flush-worker`, runs after sessions end)

| file:line | trigger | type | PC | handling | size | Go files |
|---|---|---|---|---|---|---|
| fl_steps_windows.go:152 | The dashboard refresh step is always run by Python | missing feature | likely | port | M | fl_steps_windows.go |
| fl_main_windows.go:121, :174; fl_py_windows.go:73 | The worker refuses to start without `--python` and `--measure`, and runs every fallback step through them | missing feature | likely | port | M | fl_main_windows.go, fl_spawn_windows.go, fl_py_windows.go |
| fl_main_windows.go:229-230 | A user's `extensions/post_flush.py` exists | missing feature | unlikely | skip and log | S | fl_main_windows.go |
| fl_main_windows.go:157-165 | Remote host, or Claude home / snapshot dir does not resolve: the whole worker is Python | missing feature | unlikely | skip and log | S | fl_main_windows.go |
| fl_main_windows.go:197; fl_lock_windows.go:65, :82 | **done 82fc3ed6**. Lock owner file with a huge pid, or one that cannot be stat'ed | broken data | unlikely | port | S | fl_lock_windows.go |
| fl_steps_windows.go:69 | The native collect child fails: collect is redone in Python | missing feature | unlikely | skip and log | S | fl_steps_windows.go |
| fl_steps_windows.go:43, :97, :103 | Backfill marker cannot be stat'ed, or its attempt count does not parse | broken data | unlikely | skip and log | S | fl_steps_windows.go |
| fl_steps_windows.go:205 | The final checkpoint cannot be planned natively (remote, custom redaction, unusual transcript) | rare input | unlikely | skip and log | S | fl_steps_windows.go |
| fl_steps_windows.go:232, :245; fl_retention_windows.go:179 | Quality-cache cleanup, event rotation or trends pruning cannot be judged | broken data | unlikely | skip and log | S | fl_steps_windows.go, fl_retention_windows.go |
| fl_steps_windows.go:262-380 | Archive cleanup meets a junction, an odd session or entry name, or an unreadable / odd manifest: whole step goes to Python | broken data | unlikely | skip and log (skip that entry) | M | fl_steps_windows.go |
| fl_status_windows.go:28, :31 | **done 82fc3ed6**. `hook-status.json` holds JSON the port cannot judge | broken data | unlikely | port (overwrite) | S | fl_status_windows.go |

## `expand`

| file:line | trigger | type | PC | handling | size | Go files |
|---|---|---|---|---|---|---|
| ex_run.go:48 | `--runtime` is passed | missing feature | unlikely | clear error | S | ex_run.go |
| **done 3dc06e69** ex_run.go:53; ex_debit.go:113 | Remote or Cowork host | missing feature | unlikely | port (read, skip the debit) | S | ex_run.go, ex_debit.go |
| **done ae524569** (an `_init_trends_db` that raises, a database that does not open or a failed query end `_record_expand_debit` in its own except: the result prints, the debit is dropped; `record_full_bash_fetch` likewise) ex_debit.go:117, :153, :162 | `trends.db` is missing, still needs a migration, is locked or fails to query: the whole read is refused, only because of the savings entry | broken data | likely | skip and log (print the result, drop the entry) | S | ex_expand.go, ex_debit.go |
| ex_debit.go:140, :168, :205-227 | The debit cannot be priced (rollout id, odd prior row, no model or price, unexpected columns) | rare input | unlikely | skip and log | S | ex_expand.go, ex_debit.go |
| ex_expand.go:146-214 | Snapshot dirs or Claude home do not resolve, or an archive directory does not list | broken data | unlikely | clear error | S | ex_expand.go |
| ex_expand.go:303-413 | A manifest does not read or holds a line / field of an unusual type | broken data | unlikely | skip and log (that line) | S | ex_expand.go |
| ex_expand.go:489-608 | The archive entry does not read, is not a JSON object, or has fields of the wrong type | broken data | unlikely | clear error | S | ex_expand.go |
| **done d428826f** ex_expand.go:554 | No plugin root to print the follow-up command | rare input | unlikely | port (use the binary path) | S | ex_expand.go |
| ex_search.go:52-98 | Search hit with a blob, non-text column or bad timestamp | broken data | unlikely | skip and log (that row) | S | ex_search.go |
| ex_search.go:109-155 | Search: snapshot dir does not resolve, session store does not open or query, or a random fallback store is needed | broken data | unlikely | clear error | S | ex_search.go |
| ex_window.go:65, :277 | `--lines` or a number written with non-ASCII digits | rare input | never | clear error | S | ex_window.go |
| ex_run.go:80-124 | The fallback itself: any case above starts `measure.py expand`; without it, "cannot read this result without Python", exit 1 | missing feature | likely | clear error (delete `exPython`, `exFallback`) | S | ex_run.go |

## Report commands

| file:line | trigger | type | PC | handling | size | Go files |
|---|---|---|---|---|---|---|
| rp_common_windows.go:41-58, :90-93 | Any panic in a report command (a real bug included) becomes exit 75, so it would vanish silently | missing feature | unlikely | clear error (print the cause, exit 1) | S | rp_common_windows.go |
| **done 75a899ae** rp_common_windows.go:81-83 | Non-zero `--context-size` (dead code: `main` strips the flag first) | rare input | never | port (delete) | S | rp_common_windows.go |
| rp_common_windows.go:118; rp_savings_windows.go:84, :99; rp_kwreplay_windows.go:354; rp_trends_windows.go:295 | What the dashboard units refuse: trends (`trends`), savings view (`savings`), cache (`cache-report`), turns (`keepwarm-forecast`, `-backfill`) | broken data | unlikely | follows the dashboard inventory | M | rp_*_windows.go, db_*.go |
| rp_common_windows.go:149; rp_snapshot_windows.go:42-96 | `report` / `snapshot`: the component measurement raises, prints to stdout, or there is no cwd | broken data | unlikely | clear error | S | rp_snapshot_windows.go |
| rp_snapshot_windows.go:81 | `snapshot` label ending in a newline | rare input | never | clear error | S | rp_snapshot_windows.go |
| rp_snapshot_windows.go:89-118 | The snapshot directory or file cannot be created or written | broken data | unlikely | clear error | S | rp_snapshot_windows.go |
| rp_snapshot_windows.go:420-472 | `compare`: a snapshot file does not load, is not an object, or has an unusual timestamp or components | broken data | unlikely | clear error | S | rp_snapshot_windows.go |
| rp_snapshot_windows.go:149, :224, :385-398, :573, :626 | `report` / `compare`: a measured value has an unexpected type | broken data | unlikely | skip and log | S | rp_snapshot_windows.go |
| **done ae524569** (an `_init_trends_db` that raises in Python too writes no row, as `_log_savings_event`'s except; unsure still hands off) rp_snapshot_windows.go:645 | A savings credit is due but `trends.db` still needs a migration | rare input | unlikely | port (migrate first) | S | rp_snapshot_windows.go |
| rp_trends_windows.go:41, :67, :447; rp_savings_windows.go:56; rp_kwreplay_windows.go:332 | `--days` far outside the date range | rare input | never | clear error | S | rp_trends_windows.go, rp_savings_windows.go, rp_kwreplay_windows.go |
| rp_trends_windows.go:94-342, :572-591 | `trends` / `compression-stats`: a row or aggregate of the wrong type, or the coverage query fails | broken data | unlikely | skip and log | S | rp_trends_windows.go |
| rp_trends_windows.go:408 | The tripwire sidecar is not a regular file | broken data | never | skip and log | S | rp_trends_windows.go |
| rp_savings_windows.go:121-191, :303, :409, :437, :508, :550; rp_savings_text_windows.go:38-590 | `savings`: a summary value, history file or label of an unexpected type or shape | broken data | unlikely | skip and log (that line) | M | rp_savings_windows.go, rp_savings_text_windows.go |
| rp_autocompact_windows.go:132-547 | `savings` after an applied auto-compact window: odd receipt time, window applied absurdly long ago, or odd compaction boundary | broken data | unlikely | skip and log (skip the booking) | S | rp_autocompact_windows.go |
| rp_fmt.go:56-437 | Shared formatter: a value or format spec it does not reproduce (non-number where a number prints, tabs or very new characters in wrapped text) | rare input | unlikely | skip and log (print as is) | M | rp_fmt.go |
| **done 488a3f28** rp_session_cost_windows.go:81, :93, :120, :1033 | `session-cost`: non-ASCII search text, digits or transcript names the port does not fold like Python | rare input | unlikely | port | S | rp_session_cost_windows.go |
| rp_session_cost_windows.go:132, :186, :203 | `session-cost`: blank `--id`, year before 1000, window beyond range | rare input | never | clear error | S | rp_session_cost_windows.go |
| rp_session_cost_windows.go:300, :768, :815 | `session-cost`: `trends.db` does not open read-only or a query fails (also when no collect has run) | broken data | unlikely | clear error | S | rp_session_cost_windows.go |
| rp_session_cost_windows.go:314, :407, :561, :573, :828 | A `session_log` column of the wrong type | broken data | unlikely | skip and log (that session) | S | rp_session_cost_windows.go |
| rp_session_cost_windows.go:1085 | Text answer for a session with no dated activity (Python raises) | broken data | unlikely | clear error | S | rp_session_cost_windows.go |
| rp_keepwarm_windows.go:161, :207, :240 | `keepwarm-quota-value`: bad ledger number or meter sample | broken data | unlikely | skip and log | S | rp_keepwarm_windows.go |
| rp_kwreport_windows.go:37, :42 | `keepwarm-report`: `trends.db` exists but does not open or query | broken data | unlikely | clear error | S | rp_kwreport_windows.go |
| rp_kwreport_windows.go:172, :203, :339-391 | `keepwarm-report`: no home dir, sidecar not an object, odd ratio or session id | broken data | unlikely | skip and log | S | rp_kwreport_windows.go |
| rp_kwreplay_windows.go:62, :361, :367 | Forecast / backfill: price file without a Sonnet card, or turns of the wrong shape | broken data | never | clear error | S | rp_kwreplay_windows.go |

## `fleet`

| file:line | trigger | type | PC | handling | size | Go files |
|---|---|---|---|---|---|---|
| fa_main_windows.go:47 | Claude home does not resolve (`CLAUDE_CONFIG_DIR` oddities) | rare input | unlikely | clear error | S | fa_main_windows.go |
| fa_main_windows.go:172-216 | `--days` that does not parse like Python, or far out of range | rare input | never | clear error | S | fa_main_windows.go |
| fa_adapter_windows.go:67, :78 | `scan`: a file name that is not valid UTF-16, or a projects directory that does not list | broken data | unlikely | skip and log | S | fa_adapter_windows.go |
| fa_adapter_windows.go:200; fa_cmds_windows.go:26; fa_db_windows.go:103-133 | `fleet.db` does not open, query or write | broken data | unlikely | clear error | S | fa_cmds_windows.go, fa_db_windows.go |
| fa_adapter_windows.go:253-260, :420 | `scan`: a usage count that is not a number or absurdly large, or a model name with a lone surrogate | broken data | unlikely | skip and log (that line) | S | fa_adapter_windows.go |
| **done d428826f** fa_adapter_windows.go:681, :690 | The fix hint needs the plugin root to point at `measure.py` or `toidx` | rare input | unlikely | port (use the binary path) | S | fa_adapter_windows.go |
| **no change needed** (names toidx once measure.py is gone) fa_adapter_windows.go:695 | The fix hint tells the user to run `python measure.py` while the file exists | missing feature | likely | port (always name `toidx`) | S | fa_adapter_windows.go |
| fa_detect_windows.go:206-245, :388 | `audit`: hook entries in settings of an unusual shape | broken data | unlikely | skip and log (that entry) | S | fa_detect_windows.go |
| fa_price_windows.go:84-172 | `pricing.json` or `prices.json` unreadable, no plugin root, or a rate that is not a finite number | broken data | unlikely | clear error | S | fa_price_windows.go |
| fa_price_windows.go:285, :369 | Model id that is not UTF-8 or has characters newer than Go's tables | rare input | never | skip and log | S | fa_price_windows.go |
| fa_cmds_windows.go:180-234; fa_dash_windows.go:202, :280; fa_main_windows.go:278-334 | `report` / `dashboard`: a `fleet.db` value of an unexpected type or date format | broken data | unlikely | skip and log (that row) | S | fa_cmds_windows.go, fa_dash_windows.go, fa_main_windows.go |

## Maintenance commands

| file:line | trigger | type | PC | handling | size | Go files |
|---|---|---|---|---|---|---|
| **done d428826f** (characters newer than Unicode 13.0 still hand off) mt_common_windows.go:54-105 | `jsonl-*`, `attention-*`, `memory-review`: text with characters newer than Go's Unicode tables, or `lower()` that differs | rare input | unlikely | port (drop the guard, use Go's result) | S | mt_common_windows.go |
| mt_common_windows.go:164-179 | A number outside int64 or of an unexpected type | rare input | never | clear error | S | mt_common_windows.go |
| **done d428826f** (UNC; device paths still hand off) mt_common_windows.go:209-219, :267 | A path argument that is UNC (network share), device, odd drive or holds a `:` | rare input | unlikely | port (UNC), else clear error | M | mt_common_windows.go |
| mt_common_windows.go:276, :294, :306 | A name ending in a dot, `~user`, or no `USERPROFILE` | rare input | never | clear error | S | mt_common_windows.go |
| mt_common_windows.go:643 | The backup copy before a rewrite fails | broken data | unlikely | clear error | S | mt_common_windows.go |
| **done d428826f** mt_common_windows.go:714-721; mt_attention_windows.go:351 | The "to apply" hint cannot be built (no plugin root) | rare input | unlikely | port (use the binary path) | S | mt_common_windows.go |
| mt_jsonl_windows.go:103, :125 | `jsonl-*`: transcript read error other than missing / denied, or a line nested over 200 levels or with mixed surrogate characters | broken data | unlikely | skip and log (that line) | S | mt_jsonl_windows.go |
| mt_jsonl_windows.go:181, :371, :598 | Record `type` not a string, or a lone surrogate that would be printed | broken data | unlikely | skip and log | S | mt_jsonl_windows.go |
| mt_jsonl_windows.go:547 | `--threshold` that does not parse like Python | rare input | never | clear error | S | mt_jsonl_windows.go |
| mt_crttz_windows.go:147 | `TZ` set to a value the port does not read like Windows (backup names, memory ages, fleet dashboard stamp) | rare input | unlikely | skip and log (use system local time) | S | mt_crttz_windows.go |
| mt_memory_windows.go:103, :453 | Non-ASCII digits in a MEMORY.md date or `--stale-days` | rare input | never | clear error | S | mt_memory_windows.go |
| **done d428826f** mt_memory_windows.go:471-489 | `--project-dir` that is drive-relative or on a network share, or home / cwd does not resolve | rare input | unlikely | port | S | mt_memory_windows.go |
| mt_memory_windows.go:521 | `memory-review`: the component measurement raises | broken data | unlikely | clear error | S | mt_memory_windows.go |
| mt_gitctx_windows.go:31, :36 | `git-context`: a `git.exe` sits in the current or a Windows system directory (the port refuses to run it) | rare input | unlikely | clear error | S | mt_gitctx_windows.go |
| **done d428826f** mt_readcache_windows.go:29, :36 | `read-cache-*`: no plugin root or snapshot dir | rare input | unlikely | port (do not need the root) | S | mt_readcache_windows.go |
| mt_readcache_windows.go:96, :100 | Session id with a trailing newline, or no random source | rare input | never | clear error | S | mt_readcache_windows.go |
| mt_readcache_windows.go:191-205 | `read-cache-stats`: session store does not open or query, or holds odd values | broken data | unlikely | skip and log (that store / row) | S | mt_readcache_windows.go |

## `v5`, `api-manage`, `conversation` (the dashboard daemon calls these)

| file:line | trigger | type | PC | handling | size | Go files |
|---|---|---|---|---|---|---|
| dm_v5_windows.go:62, :70 | `v5`: no live environment, or a setting it cannot judge | broken data | unlikely | clear error | S | dm_v5_windows.go |
| dm_manage_windows.go:55, :67 | `api-manage` with missing arguments or an endpoint / state it does not handle (no environment, snapshot dir or plugin root) | rare input | unlikely | clear error | S | dm_manage_windows.go |
| **done** (dmMove is avMove) dm_manage_windows.go:146 | Archiving or restoring a skill across two disks | missing feature | unlikely | port (copy, then delete) | S | dm_manage_windows.go |
| dm_manage_windows.go:285 | The MCP server map in settings is not an object | broken data | unlikely | clear error | S | dm_manage_windows.go |
| dm_conversation_windows.go:64 | `conversation` without a session id or without `--json` (the human table) | missing feature | likely | port | M | dm_conversation_windows.go |
| dm_conversation_windows.go:70-89 | `conversation`: no environment or cache root, or a transcript the turns parser refuses | broken data | unlikely | clear error | S | dm_conversation_windows.go |

## Advice, setup, desktop and cleanup commands

In [commands-advice-setup.md](commands-advice-setup.md): `quick`, `coach`,
`apply-safe`, `next`, `pilot-report`, `deterministic-candidates`, `inject-*`,
setup, checkpoint, keep-warm, `mod-action`, user and cleanup commands.

## Not hand-offs, but needed before Python is deleted

| file:line | trigger | type | PC | handling | size | Go files |
|---|---|---|---|---|---|---|
| commands/*.md; skills/**/*.md; desktop/token-optimizer-desktop (hooks/data.ts, src/) | Slash commands, skills and the desktop mod still run `measure.py` themselves | missing feature | likely | port (call `toidx`) | M | none (markdown and TypeScript) |
| _measure/cli.py:40-65, :149, :439-476, :591, :607, :1456, :1646-1671, :1802, :1911, :2157 | `measure.py` commands with no `toidx` command: `cloud-setup-script`, `cloud-doctor`, `coverage-replay`, `file-refetch`, `runway-json`, `dashboard-diagnose`, `setup-all-hooks`, `cleanup-duplicate-hooks`, `check-staleness`, `validate-impact`, `counted-backfill`, `benchmark`, `structure-map`, `setup-vscode-extension`, `pin-baseline`, `structure-proof` | missing feature | unlikely | decide per command: port or drop | L | main.go, new files |

# Python hand-offs: SessionStart, UserPromptSubmit, Stop/SessionEnd, flush worker

- Date: 2026-12-08
- Commit: df47f6256e2a0db6fb4a7a7b2f2fc4794343e64c (HEAD of main when checked)
- Scope: every place where toidx hands work to Python, spawns Python, looks up
  an interpreter only to start Python, or gives up so that Python's behaviour
  is needed or lost. Followed from `native/toidx/main.go`, `hooks/hooks.json`
  and the hook dispatch (`fd_front.go`, `hook.go`, `rg_handoff.go`) into the
  shared helpers.
- Excluded: the blob pins and every `TOKEN_OPTIMIZER_NATIVE_*` switch
  (for example `ss_run.go:56`, `ss_run.go:68-69`, `ups_run.go:47-54` switch
  part, `ups_run.go:160-163`, `st_run.go:110`, `st_run.go:122-123`,
  `fd_front.go:127-133`, the switch and pin parts of `fl_main_windows.go:150-168`).
- Conventions: column 1 paths are relative to the repo root, line numbers as
  checked at the commit above. The "Go files" column names files in
  `native/toidx/`. Long-tail `ptQFail` / `colFail` sites are grouped only when
  the trigger class and the handling are the same; every line is listed.
- How a hand-off ends today: `rgPython` (`native/toidx/rg_handoff.go:118-130`)
  logs `<kind>-handoffs-<day>.log`, then runs `module_runner.py`; an error
  returns 75, which the front door maps to exit 0. With no Python found,
  `interp == ""` and the hand-off silently does nothing.

## Counts

| area | rows | missing feature | broken data | rare input | likely | unlikely | never |
|---|---|---|---|---|---|---|---|
| Front door (shared by the three hooks) | 2 | 2 | 0 | 0 | 2 | 0 | 0 |
| SessionStart | 36 | 13 | 11 | 12 | 7 | 24 | 5 |
| UserPromptSubmit | 25 | 6 | 11 | 8 | 3 | 21 | 1 |
| Stop / SessionEnd | 17 | 4 | 7 | 6 | 5 | 12 | 0 |
| Flush worker (incl. `toidx collect`) | 27 | 8 | 10 | 9 | 5 | 21 | 1 |
| **Total** | **107** | **33** | **39** | **35** | **22** | **78** | **7** |

Wave 1 (2026-12-08), "port" rows with PC likely or unlikely only:

| area | port rows | closed | partly closed | left (Wave 2) |
|---|---|---|---|---|
| Front door | 1 (1 likely) | 0 | 0 | 1 |
| SessionStart | 15 (7 likely) | 2 likely | 1 (tuning knobs) | 12 (5 likely: `ssReady`, daemon update, task flip, `dashboard.html`, self-heal) |
| UserPromptSubmit | 9 (2 likely) | 2 likely + 2 | 0 | 5 |
| Stop / SessionEnd | 7 (4 likely) | 2 likely | 0 | 5 (2 likely: 96 MiB tail, bare slash command) |
| Flush worker | 11 (4 likely) | 1 likely | 0 | 10 (3 likely: dashboard step, collect fallback, checkpoint) |
| **Total** | **43 (18 likely)** | **9 (7 likely)** | **1** | **33 (11 likely)** |

The fl_retention_windows.go row is counted as left (TZ). Commits: 7292aa62,
fede9548, 12c166c0, 2e10b3ab, ec967824.

"Likely" assumes the target state: a normal Windows PC with no Python
installed, where the default Store aliases `python.exe` / `python3.exe` exist
in `%LOCALAPPDATA%\Microsoft\WindowsApps`.

## Front door (SessionStart, UserPromptSubmit, Stop, SessionEnd)

| file:line | trigger in plain words | type | can it happen on a normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| native/toidx/fd_front.go:126 (via fd_python.go:144-202, fd_python_windows.go:15-36) | **closed ed2b2c5f** for the zero-Python state (no lookup once measure.py is gone; while it ships the lookup stays, native paths record the interpreter). Every hook looks up a Python interpreter before it knows whether it needs one. With no Python, no record is written (fd_python.go:198-200), so every hook probes the Store aliases again: one or two process spawns per hook, each capped at 3 s. | missing feature | likely | port (look up only on a real hand-off; delete with the last one) | S | fd_front.go, fd_python.go, fd_python_windows.go |
| native/toidx/fd_front.go:147-152 | A hook that no native handler claims is spawned as `module_runner.py` through `spawnWait` (hook_windows.go:51-101). For these four areas the sink is reached only through the rows below. | missing feature | likely | skip and log (CUTOVER-PLAN target: exit 0 plus a log line) | S | fd_front.go, hook.go |

## 1. SessionStart

| file:line | trigger in plain words | type | can it happen on a normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| native/toidx/ss_run.go:305 (hand-off at 215-217) | `ssReady = false`: every SessionStart runs in Python unless the opt-in switch is set. See the `ssReady` section. | missing feature | likely | port (flip after the prerequisites) | L | ss_run.go |
| native/toidx/ss_run.go:60 | Hook started with no stdin. | rare input | unlikely | skip and log | S | ss_run.go |
| native/toidx/ss_run.go:66-67 | Payload over 1 MB, or stdin not at EOF in time. | rare input | unlikely | skip and log | S | ss_run.go |
| native/toidx/ss_run.go:82, 159, 163, 352 | Payload not a JSON object; `source` non-ASCII or of an unusual type; `session_id` of an unusual type. | broken data | unlikely | skip and log | S | ss_run.go |
| native/toidx/ss_run.go:220-222 | Consent unsure; `checkConsent` always answers sure (hook.go:346-348). | missing feature | never | skip and log (delete the branch) | S | ss_run.go |
| native/toidx/ss_run.go:224-226; ss_daemon_windows.go:70 | **partly 33efc6e2** (`ptLocalHost` follows `remote_host()` exactly: a pinned local host, an unknown pin and a bare `CLAUDE_CODE_REMOTE` run natively, rows carry `run_origin()`. Left: cloud (lean profile is wired through `c.lean`, but `project_config` is not ported) and Cowork (`_STATE_BASE` on plugin data: quality cache and checkpoint dirs in the shared quality engine)). Not a local host (remote/cloud environment variables, `ptLocalHost`, pt_env.go:42-64). | rare input | unlikely | port | M | ss_run.go, pt_env.go, ss_daemon_windows.go |
| native/toidx/ss_run.go:228-236 | Claude home or snapshot dir cannot be resolved for sure. | broken data | unlikely | clear error | S | ss_run.go, pt_env.go |
| native/toidx/ss_eh.go:96; ss_run.go:290 | `eh_unported` / `step_unported`: build guards. All steps are wired (ss_budget.go:28, ss_codemap.go:43-44, ss_compact.go:35-37, ss_eh.go:69, ss_quality.go:48, ss_routing.go:71) and all 27 ensure-health blocks plus `daemon_revive_first` are registered (ss_eh_daemon_windows.go:30-36, ss_eh_misc_windows.go:42-54, ss_eh_settings.go:17-24). | missing feature | never | clear error (keep as a guard) | S | ss_eh.go, ss_run.go |
| native/toidx/ss_eh_daemon_windows.go:46-47 (spawn 49-56) | **closed 7292aa62** (`--python ""` when none is known). `daemon_revive_first` runs first on every non-sandboxed start and ptQFails when no interpreter is known; the revive passes `--python interp` (dm_cli_windows.go:136-141). With no Python, every native SessionStart hands off. | missing feature | likely | port | M | ss_eh_daemon_windows.go, dm_cli_windows.go |
| native/toidx/ss_eh_daemon_windows.go:63-94 (ss_dmn2_windows.go:1106-1156) | `daemon_update` regenerates the Python `dashboard-server.py` through `ssDmn2Refresh`. | missing feature | likely | port | M | ss_eh_daemon_windows.go, ss_dmn2_windows.go |
| native/toidx/ss_dmn2_windows.go:90 (96-105, 672; ss_daemon_windows.go:222-260) | `ssDmn2LaunchGoDaemon = false`: the Scheduled Task runs `pythonw dashboard-server.py` or the `.cmd` launcher, which searches for pythonw/pyw/python; 672 checks for a Store alias. | missing feature | likely | port (flip to `toidx serve`, CUTOVER-PLAN.md:70-77) | L | ss_dmn2_windows.go, ss_daemon_windows.go |
| native/toidx/ss_dmn2_windows.go:670, 966, 1046, 1057, 1112 | **closed d885955f** (generated in-process). `dashboard.html` does not exist yet (first run, or after a cleanup): ptQFail. | missing feature | likely | port (needs a native dashboard generator) | L | ss_dmn2_windows.go, new dashboard generator |
| native/toidx/ss_eh_misc_dashboard_windows.go:130-154 (132) | **closed d885955f** (spawns `toidx dashboard`). Dashboard self-heal always spawns `interp measure.py dashboard --force`; ptQFails at 132 when no interpreter. | missing feature | likely | port (same generator) | L | ss_eh_misc_dashboard_windows.go |
| native/toidx/ss_eh_misc_subagent_windows.go:344, 350, 380, 386 (mc_selfjob_windows.go:20-53) | Spawns `toidx subagent-cache` / `recommendations refresh` with `--python interp --python-fallback`; `mcOrPython` runs the Python CLI when the command exits 75. | missing feature | unlikely | skip and log (drop `--python-fallback`) | S | mc_selfjob_windows.go, ss_eh_misc_subagent_windows.go |
| native/toidx/ss_eh_misc_windows.go:422-428 | `update_check` spawns `bash install.sh` (not Python; script installs dropped by decision 4). | missing feature | unlikely | skip and log (delete) | S | ss_eh_misc_windows.go |
| native/toidx/ss_hheal_fossil.go:53-60 | Hook heal writes a `<python> measure.py session-end-flush` command; ptQFail `hook_command_interp_unknown` when no interpreter. | missing feature | unlikely | port (write the toidx command) | M | ss_hheal_fossil.go |
| native/toidx/ss_qbar.go:321-328, 208 | Quality-bar line for a script install with an unknown interpreter; glob magic characters in the Claude dir path. | rare input | unlikely | skip and log (decision 4) | S | ss_qbar.go |
| native/toidx/ss_daemon_windows.go:352 (330-355) | **closed d885955f**. `schtasks /Query /XML` output is not ASCII (non-ASCII user or domain name in the task XML). | rare input | unlikely | port (decode the output) | M | ss_daemon_windows.go |
| native/toidx/ss_quality.go:73 (pt_quality_daemon_windows.go:119-120) | **closed 7292aa62** (ss_pulse_windows.go; the shared check stays for PostToolUse/PreCompact, see Wave 2). Quality step's daemon pulse ptQFails when no interpreter is known. | missing feature | likely | port | M | pt_quality_daemon_windows.go |
| native/toidx/ss_codemap.go:69-70, 50, 169 | Codemap plan gives up (flags, payload, cwd, snap_dir, index, index_after_warm, hint_text; a probe for a large tree with no code at its root when the hint is on, default off); 50 is POSIX only; 169 self path. | rare input | unlikely | skip and log | M | ss_codemap.go, ch_hint.go |
| native/toidx/ss_plugin.go:28, 38; ss_daemon_windows.go:88, 98 | `measure.py` location cannot be resolved (`rpPluginScript` / `rpMeasureCLI` already cover a deleted `.py`; this fires only when the plugin root is unresolvable). | broken data | unlikely | clear error | S | ss_plugin.go, rp_pyfree.go |
| native/toidx/ss_eh_daemon_windows.go:153-159 | keepwarm plist (macOS only). | missing feature | never | skip and log (delete) | S | ss_eh_daemon_windows.go |
| native/toidx/ss_compact_restore.go:540; ss_quality.go:289, 295; ss_struct_capture_windows.go:351; ss_budget.go:46; ss_misc2_dashboard_windows.go:62 | **closed ae524569** (`trendsReadyOr`: an `_init_trends_db` that raises in Python too runs the caller's except: no checkpoint_restore row, credited-recently False, model mix empty; unsure still hands off. ss_budget.go:46 and ss_misc2_dashboard_windows.go:62 are a trends path check that cannot fail after ssRun's `ptSnapshotDir`). **col_schema_ready.go side done** (see the Wave 2 `trendsReady` row). `trends.db` path unsure or schema not migrated (`trendsReady`, col_schema_ready.go:16-60, is false after any migrate hand-off). | broken data | unlikely | port | M | col_schema_ready.go |
| native/toidx/ss_compact_restore.go:148, 236; ss_config.go:48; ss_daemon_windows.go:150; ss_dmn2_windows.go:320; ss_dmn2_gen.go:33; ss_hheal_fossil.go:29, 221; ss_hheal_restore.go:160; ss_quality.go:366; ss_plugin.go:99; ss_struct_measure_windows.go:1041; ss_misc2_subagent_windows.go:57; ss_compact_pointer.go:336; ss_compact_clear.go:170; ss_hheal.go:47, 55; ss_eh_misc_windows.go:480 | Text that is not UTF-8, or Unicode where Python's case/regex rules differ (lone surrogates, dotted capital I, risky @-imports, non-ASCII digits or versions). | rare input | unlikely | port | M | the files listed, pyre.go |
| native/toidx/ss_settings_hooks.go:46; ss_struct_io_windows.go:422; ss_struct_measure_windows.go:56; ss_compact_pointer.go:105, 291; ss_compact.go:73; ss_budget.go:76 | **UNC and MSIX closed 512ab53a**, rooted paths d885955f. UNC, MSIX-virtualised or otherwise unusual cwd / paths; checkpoint dir realpath. | rare input | unlikely | port | M | the files listed |
| native/toidx/ss_misc2_sys_windows.go:143; ss_compact_pointer.go:125, 295 | Home directory cannot be resolved (no USERPROFILE). | rare input | never | clear error | S | ss_misc2_sys_windows.go, ss_compact_pointer.go |
| native/toidx/ss_budget.go:106; ss_dmn2_windows.go:228; ss_quality.go:181, 187; ss_eh_settings.go:69, 78, 86; ss_compact_pointer.go:144 | **ss_compact_pointer.go:144 closed ec967824** (relevance knobs through mcPullKnobs). The other sites are not "a variable is set" checks but non-ASCII digits, ints past int64 or non-finite floats (and a daemon file): **closed d885955f** (the default is used). A tuning environment variable is set (SLASH_COMMAND_TOOL_CHAR_BUDGET, DASHBOARD_TIMEOUT, float knobs, int flags, relevance knob). | rare input | unlikely | port (parse like Python) | S | the files listed |
| native/toidx/ss_compact_clear.go:134, 141, 144 | Session store busy past its timeout, or a session id the store would replace. | rare input | unlikely | skip and log | S | ss_compact_clear.go |
| native/toidx/ss_hheal.go:626, 632 | **closed bc418039** ("(command not shown)", as Python). Redaction unsure (custom patterns file in play). | rare input | unlikely | port | M | ss_hheal.go, redact_custom.go |
| native/toidx/ss_hheal.go:264, 325, 412, 662, 666; ss_hset.go:137, 306, 395, 495, 499, 519, 523; ss_hset_ledger.go:127; ss_settings.go:50, 72, 115, 180, 186; ss_settings_heal.go:46, 66, 155, 314, 322, 334, 338, 353, 826; ss_settings_hooks.go:72, 183, 300, 455, 524, 580, 614, 632, 857 | `settings.json`, hook provenance ledger or shipped hook templates of an unexpected size/shape (gone `.py` templates are covered by rp_shipped_hooks.go). | broken data | unlikely | skip and log | M | the files listed |
| native/toidx/ss_struct_capture_windows.go:108, 115, 248, 314, 320, 344, 355, 379, 394; ss_struct_io_windows.go:168, 275, 402, 502, 525, 577, 585, 633, 639; ss_struct_mcp_windows.go:194; ss_struct_measure_windows.go:60, 174, 483, 794, 835, 1051 | Structural capture / measure inputs of an unexpected shape (config files, MCP lists, history). | broken data | unlikely | skip and log | M | the files listed |
| native/toidx/ss_compact.go:53; ss_compact_clear.go:74, 123, 176; ss_compact_pointer.go:265, 274, 458; ss_compact_restore.go:51, 276, 407, 459, 508, 518 | Compaction restore inputs of an unexpected shape (marker is a link, agent_id type, reset marker float, descriptor paths, opening-text regex, sidecar field, quality cache JSON, intel blob, tokens_est). | broken data | unlikely | skip and log | M | the files listed |
| native/toidx/ss_dmn2_windows.go:569, 836, 857, 872, 884; ss_eh_misc_dashboard_windows.go:64, 98, 108, 200; ss_eh_misc_windows.go:280 | Daemon version / health JSON, dashboard backoff state or plugin data dir of an unexpected shape. | broken data | unlikely | skip and log | S | the files listed |
| native/toidx/ss_eh_misc_sweep_windows.go:103, 107, 113, 189, 207, 230, 240, 255; ss_eh_misc_sys_windows.go:190 | Lease files with unexpected content; a pid beyond DWORD. | broken data | unlikely | skip and log | S | the files listed |
| native/toidx/ss_quality.go:60, 92, 95, 100, 103, 154, 247, 251; ss_routing.go:157, 337; ss_misc2_routing.go:29; ss_misc2_dashboard_windows.go:31, 193; ss_misc2_subagent_windows.go:67; ss_misc2_vscode_windows.go:32; ss_eh_misc_subagent_windows.go:426, 438, 503, 510; ss_eh_misc_windows.go:157, 554, 585, 602, 625; ss_daemon_windows.go:121; ss_plugin.go:153; ss_qbar_prov.go:238, 255; ss_envelope.go:56, 81 | Other type/shape checks: no or non-string `transcript_path`, cache stat error, follow-through estimate, routing ledger numbers, daily usage JSON, `claude --version` beyond int64, plugin.json not an object, plugin-installed check raising, ledgers, stdout JSON. | broken data | unlikely | skip and log | M | the files listed |
| native/toidx/ss_dmn2_template.go:1021, 1030, 1034, 1044 | Embedded dashboard template fails to parse (fixed at build time). | broken data | never | clear error | S | ss_dmn2_template.go |

## 2. UserPromptSubmit

| file:line | trigger in plain words | type | can it happen on a normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| native/toidx/ups_run.go:47-54 | Hook started with no stdin: spawnWait Python. | rare input | unlikely | skip and log | S | ups_run.go |
| native/toidx/ups_run.go:61-62 | **closed 2e10b3ab** (`{}` like Python; the "stdin" reason is gone). Prompt payload over 1 MB, or stdin not at EOF in time. | rare input | unlikely | port (raise the limit or stream) | S | ups_run.go |
| native/toidx/ups_run.go:71 | Every UPS hand-off spawns Python; with no Python it is silently dropped (no context injected). Hit by every row below. | missing feature | likely | skip and log | S | ups_run.go, rg_handoff.go |
| native/toidx/ups_run.go:155-158 | Panic inside the native path. | broken data | unlikely | skip and log | S | ups_run.go |
| native/toidx/ups_run.go:165-168 | Payload not a JSON object. | broken data | unlikely | skip and log | S | ups_run.go |
| native/toidx/ups_run.go:191-193 | Consent unsure (never: hook.go:346-348). | missing feature | never | skip and log (delete) | S | ups_run.go |
| native/toidx/ups_run.go:195-197 | **partly 33efc6e2** (an unknown or local pin with no raw marker runs natively; any container id, truthy `CLAUDE_CODE_REMOTE` or synced plugin path is the runner's `_harness_only_context`, which runs ensure-health, quality-cache --force and compact-restore in the runner: hand-off `harness`, as are cloud and Cowork). Not a local host. | rare input | unlikely | port | M | ups_run.go, pt_env.go |
| native/toidx/ups_run.go:203-210 | Environment or snapshot dir unsure. | broken data | unlikely | clear error | S | ups_run.go, pt_env.go |
| native/toidx/ups_quality.go:60 (pt_quality_daemon_windows.go:119-120) | **closed 7292aa62**. Daemon pulse ptQFails when no interpreter is known; the probe stamp is not written before the hand-off, so with no Python every prompt hands off. | missing feature | likely | port | M | pt_quality_daemon_windows.go, ups_quality.go |
| native/toidx/pt_quality_daemon_windows.go:67, 100, 124 | Daemon pulse: measure.py path or snapshot dir unsure. | broken data | unlikely | clear error | S | pt_quality_daemon_windows.go |
| native/toidx/ups_cold.go:66 (51-69, retention at 28) | **closed fede9548** (pruned under the markers lease, test ups_cold_prune_test.go). Any cold-guard marker (`snap/cold-guard/<hex>.json`) older than 14 days: Python prunes it; native ptQFails. Without Python the marker never goes away, so every prompt hands off forever. Markers appear after a >300K-token session sat idle >1 h. | missing feature | likely | port (prune natively) | S | ups_cold.go |
| native/toidx/ups_quality.go:184, 187 (136-192) | Self-heal on a script install with settings.json hooks: glob magic in path, or unknown interpreter. Plugin installs return early. | missing feature | unlikely | skip and log (decision 4) | S | ups_quality.go, ss_plugin.go |
| native/toidx/ups_quality.go:110 | Transcript written while the hook runs (only with `TOKEN_OPTIMIZER_VERBOSITY_STEER=1`). | rare input | unlikely | skip and log | S | ups_quality.go |
| native/toidx/ups_quality.go:308, 312 | **closed ae524569** (the model's trends tier falls back to sonnet; record's raise becomes a `nudge-resolve.log` diagnostic, as `nudge_followthrough.record`'s except). **col_schema_ready.go side done** (see the Wave 2 `trendsReady` row). `trends.db` not migrated (`trendsReady` false). | broken data | unlikely | port | M | col_schema_ready.go |
| native/toidx/ups_continuity.go:116, 125; ups_casefold.go:54, 72; ups_quality.go:266 | **closed 512ab53a, bc418039** (with f7e14655: only letters newer than CPython 3.12 are left). Prompt text whose case folding or regex classes differ in Python (`pyCaseRisky` / `pyUnicodeRisky`, pyre.go:366-410; Cyrillic is in the stable ranges); regex build. | rare input | unlikely | port | M | pyre.go, ups_continuity.go, ups_casefold.go |
| native/toidx/ups_continuity.go:225 | **closed ec967824**. Relevance threshold environment variable is set. | rare input | unlikely | port | S | ups_continuity.go |
| native/toidx/ups_hint.go:78 | Session store busy for more than 25 ms (read-only open). | rare input | unlikely | skip and log | S | ups_hint.go |
| native/toidx/ups_resume_book.go:31-61 | **closed 512ab53a** (collect's price loader). `prices.json` or a pricing environment variable not as expected (decision 5: price refresh in Go). | broken data | unlikely | port | M | ups_resume_book.go, col_ctx_price.go |
| native/toidx/ups_cold_warn.go:175 | **closed bc418039** (the warning is told, no event row). Custom redaction patterns file in play. | rare input | unlikely | port | M | ups_cold_warn.go, redact_custom.go |
| native/toidx/ups_verbosity.go:72, 111, 133, 146, 188, 207, 266, 270, 274, 291, 306, 324, 328, 384 | Verbosity steer inputs (only with `TOKEN_OPTIMIZER_VERBOSITY_STEER=1`). | missing feature | unlikely | skip and log | M | ups_verbosity.go |
| native/toidx/ups_cold.go:100, 105, 137, 173, 184, 200, 207, 225, 231; ups_cold_path.go:41, 52, 57; ups_cold_warn.go:94, 100, 106 | **ups_cold_path.go:41 ("~") closed c7894e59.** Cold-guard inputs of an unexpected shape (transcript lines, marker JSON, paths). | broken data | unlikely | skip and log | S | the files listed |
| native/toidx/ups_continuity.go:162, 170, 178, 184, 355, 380, 398, 409, 477, 627, 632, 640, 644, 662, 669, 674, 827, 864, 874, 894, 898, 903, 931, 957, 973 | Continuity inputs of an unexpected type/shape. | broken data | unlikely | skip and log | M | ups_continuity.go |
| native/toidx/ups_resume.go:50, 81, 198, 213, 237, 258, 291, 298, 314, 378, 563, 567, 587, 591, 595; ups_resume_book.go:225, 229, 253, 316; ups_resume_credit.go:33, 39, 43, 135, 139, 171, 178, 183, 191, 241, 246, 252 | Resume / credit inputs of an unexpected shape, trends rows. | broken data | unlikely | skip and log | M | the files listed |
| native/toidx/ups_text.go:31, 190, 215, 259, 279; ups_envelope.go:52, 77; ups_hint.go:34, 42, 83, 88; ups_boot.go:53; ups_quality.go:67, 80, 103, 139, 237 | Other type/shape checks (stdout JSON, hint path, stat error, measure.py path, non-finite band). | broken data | unlikely | skip and log | S | the files listed |
| native/toidx/pt_quality_*.go (tick reuses `planQualityCacheBody`, `planTickMessages`, `tickCheckpoints` dry run) | Shared quality engine shape checks reached by the per-prompt tick; see "Shared helpers". | broken data | unlikely | skip and log | M | pt_quality_*.go |

## 3. Stop and SessionEnd

| file:line | trigger in plain words | type | can it happen on a normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| native/toidx/st_run.go:222-226 | **closed 12c166c0**. `measure_path`: `measure.py` missing or no interpreter. With no Python, Stop and SessionEnd do nothing: no hook-status, no capture, no mark-ended, no flush. | missing feature | likely | port | M | st_run.go, fl_spawn_windows.go |
| native/toidx/st_run.go:227 (st_spawn_windows.go:24-35, fl_spawn_windows.go:15-26) | **closed 12c166c0** (both arguments only when known; st_spawn_windows.go unchanged). The detached flush worker is started with `--python pythonw --measure measure.py`; `stDetachedPython` picks pythonw.exe. | missing feature | likely | port (drop both arguments) | S | st_run.go, st_spawn_windows.go, fl_spawn_windows.go |
| native/toidx/st_run.go:114, 120-121 | No stdin; payload over the limit or not at EOF. | rare input | unlikely | skip and log | S | st_run.go |
| native/toidx/st_run.go:134-137, 177-181, 197-201, 207-209, 251-253 | Payload not an object; event not a string; session_id; stop identity; hook-status JSON unsure. | broken data | unlikely | skip and log | S | st_run.go |
| native/toidx/st_run.go:173-176 | **partly 33efc6e2** (as SessionStart: pinned local and bare `CLAUDE_CODE_REMOTE` run natively; cloud, where the lean profile runs the flush inline, and Cowork still hand off). Not a local host. | rare input | unlikely | port | M | st_run.go, pt_env.go |
| native/toidx/st_run.go:183-191 | Claude home or snapshot dir unsure. | broken data | unlikely | clear error | S | st_run.go |
| native/toidx/st_capture.go:41, 45, 54 | Transcript path is a dangling link, has no existing ancestor, or does not resolve. | rare input | unlikely | skip and log | S | st_capture.go |
| native/toidx/st_capture.go:63-71 | Any capture ptQFail is recovered as `capture_<why>` and the whole Stop hands off (rows below). | broken data | unlikely | skip and log | S | st_capture.go |
| native/toidx/st_capture.go:74-76 | Capture environment unsure. | broken data | unlikely | clear error | S | st_capture.go |
| native/toidx/pt_quality_ckextract.go:94-95 | **closed 50ac7a97**. Transcript over 96 MiB: every Stop capture hands off. Long sessions reach this. | rare input | likely | port (stream the transcript) | M | pt_quality_ckextract.go |
| native/toidx/pt_quality_ckdirection.go:109-112 | **closed 50ac7a97**. A bare built-in slash command with no arguments in the transcript (`/model`, `/context`, `/cost`, `/usage`, `/help`...; list at 40-48): Python checks installed skills of that name, which is not ported. | missing feature | likely | port (skill scan) | M | pt_quality_ckdirection.go, ss_struct_measure_windows.go |
| native/toidx/pt_quality_capture.go:280-281 | **partly 1001930e** (non-ASCII patterns run; failed loads, (?x) and \B stay withheld, rest is redact_custom.go). **Closed 23642b59, 6b16f093** ((?x), \B run; a failed load is recorded and stays withheld). Custom redaction patterns, or redaction status not writable (redact_custom.go:125-232). | rare input | unlikely | port | M | pt_quality_capture.go, redact_custom.go |
| native/toidx/pt_quality_capture.go:318 | Cold cache unreadable (`parseCold` is on for Stop and the flush worker). | broken data | unlikely | skip and log | S | pt_quality_capture.go |
| native/toidx/pt_quality_capture.go:72-91, 125, 161, 170, 195, 206, 404, 414 | Path resolution and manifest shape checks. | broken data | unlikely | skip and log | S | pt_quality_capture.go |
| native/toidx/pt_quality_capture.go:231 | **closed 2e547c5d**. `TZ` environment variable is set. | rare input | unlikely | port | S | pt_quality_capture.go |
| native/toidx/pt_quality_ckextract.go:68, 73, 121, 215, 222, 256, 400, 421; pt_quality_ckdirection.go:193, 204, 211, 219, 273, 416 | Transcript records of an unexpected shape. | broken data | unlikely | skip and log | M | pt_quality_ckextract.go, pt_quality_ckdirection.go |
| native/toidx/rg_handoff.go:118-130 | Every Stop/SessionEnd hand-off runs `module_runner.py`; with no Python it is silently dropped (no flush, no checkpoint). | missing feature | likely | skip and log | S | rg_handoff.go |

## 4. Flush worker (`toidx flush-worker`, and `toidx collect` it runs)

| file:line | trigger in plain words | type | can it happen on a normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| native/toidx/fl_spawn_windows.go:15-26 | Falls back to the Python `session-end-flush-worker` argv when `os.Executable` fails or the marker env is set. | rare input | unlikely | clear error | S | fl_spawn_windows.go |
| native/toidx/fl_main_windows.go:135-138 (flParseArgs 98-126, check at 121) | **closed 12c166c0** (only `--root` is required; without an interpreter the Python worker and flush_worker_steps.py are skipped and logged). The worker refuses to start without non-empty `--python`, `--measure`, `--root`. | missing feature | likely | port | S | fl_main_windows.go, fl_spawn_windows.go |
| native/toidx/fl_main_windows.go:131-134 | Respawn refused: runs the Python worker (172-182). | rare input | unlikely | skip and log | S | fl_main_windows.go |
| native/toidx/fl_main_windows.go:140-143, 150-168 (172-182) | Blocker: not a local host, Claude home or snapshot dir unsure: the whole flush goes to `python measure.py session-end-flush-worker`. | rare input | unlikely | skip and log | S | fl_main_windows.go |
| native/toidx/fl_main_windows.go:195-199; fl_lock_windows.go:65, 82 | **closed 82fc3ed6**. Flush lock unsure (owner pid beyond DWORD, owner file stat error): Python worker. | broken data | unlikely | skip and log | S | fl_main_windows.go, fl_lock_windows.go |
| native/toidx/fl_main_windows.go:229-231 (postFlushMayExist 341-354) | `post_flush.py` may exist (true on any Lstat error other than not-exist): runs Python `post-flush`. Decision 1: dropped. | missing feature | unlikely | skip and log (delete) | S | fl_main_windows.go |
| native/toidx/fl_main_windows.go:331 | Quality environment unsure (`flEnv`). | broken data | unlikely | clear error | S | fl_main_windows.go |
| native/toidx/fl_steps_windows.go:151-154 | The dashboard step is always Python, on every due flush (2-minute throttle). | missing feature | likely | port (native dashboard generator) | L | fl_steps_windows.go, new dashboard generator |
| native/toidx/fl_steps_windows.go:67-75 (flNativeCollect 113-145) | `toidx collect --hook --worker` exits non-zero: the Python collect runs with `NATIVE_COLLECT=0`. Native collect has never run (collect-spec.md:8-9), so its hand-off rate is unknown. | missing feature | likely | port (clear error after cut-over) | L | fl_steps_windows.go, col_*.go |
| native/toidx/fl_steps_windows.go:36-53 (43), 97, 103 | Collect block unsure (marker stat, attempts file parse): Python now. | broken data | unlikely | skip and log | S | fl_steps_windows.go |
| native/toidx/fl_steps_windows.go:180-206 | **closed 50ac7a97** (the two likely causes). Any checkpoint capture ptQFail queues the checkpoint to Python. Inherits the likely Stop rows (96 MiB transcript, bare slash command). | missing feature | likely | port | M | fl_steps_windows.go, pt_quality_*.go |
| native/toidx/fl_steps_windows.go:231-234, 244-247 | Quality-cache or events retention unsure. | broken data | unlikely | skip and log | S | fl_steps_windows.go |
| native/toidx/fl_steps_windows.go:259-266 (flArchivesSure 262, 285, 295, 312, 318, 321, 340, 350, 353, 358, 363, 370, 380) | Archive retention inputs unsure. | broken data | unlikely | skip and log | S | fl_steps_windows.go |
| native/toidx/fl_retention_windows.go:172-179 | **closed 82fc3ed6, bc418039** (TZ read natively; unreadable digits prune nothing). **Row partly wrong**: `flEnv` fails only for a non-local host or an unresolvable Claude home, which the worker's blocker already sends away, so "environment unsure" cannot fire here. Left: `TZ` (Wave 2) and non-ASCII digits; another session was editing this file. Trends retention (only when `TOKEN_OPTIMIZER_TRENDS_RETENTION_DAYS` is set) with the quality environment unsure. Orphan reclaim (22-125) is native and swallows errors. | rare input | unlikely | port | S | fl_retention_windows.go |
| native/toidx/fl_status_windows.go:21-32 | **closed 82fc3ed6** (unreadable file replaced and logged). Hook-status JSON unsure: Python `status` step. | broken data | unlikely | skip and log | S | fl_status_windows.go |
| native/toidx/fl_py_windows.go:65-110 (87-88), 113-120 | Every queued step runs `python flush_worker_steps.py`; a failure is logged and the step becomes "error", so without Python the work is lost silently. | missing feature | likely | skip and log | S | fl_py_windows.go |
| native/toidx/col_main.go:76-80, 108-112 | Collect environment cannot be built: exit 75. | broken data | unlikely | clear error | S | col_main.go |
| native/toidx/col_run.go:144-188 | `colDispatchRun`: `colHandoff`, `ptQUnsure`, a non-busy DB error or `pyDBError` becomes exit 75 (busy/locked is ok). | broken data | unlikely | clear error | S | col_run.go |
| native/toidx/col_ctx.go:50, 127; col_counted_score.go:281; col_tail_util.go:140 | **closed 5e5288e9** (colTZWall over mtWall). `TZ` environment variable is set. | rare input | unlikely | port | S | the files listed |
| native/toidx/col_agg.go:153, 157 | **closed 702a1476** (the hint names the toidx binary when measure.py cannot be located or resolved). The `measure_cli` hint text cannot be built. | missing feature | unlikely | port | S | col_agg.go, rp_pyfree.go |
| native/toidx/col_ctx_price.go:135, 139, 158, 255, 414 | **135 and 255 closed 702a1476** (`~` in TOKEN_OPTIMIZER_PRICES_FILE expanded as Path.expanduser(); model ids lowered with pyLower). Left: 135 only where pathlib raises RuntimeError (no home), 139 no plugin root (Python always knows measure.__file__: clear error), 158 prices.json that pyJSONLoads is unsure of (pyn.go), 414 a card missing a rate (Python raises KeyError too). Price data not as expected (decision 5). | broken data | unlikely | port | M | col_ctx_price.go |
| native/toidx/col_files.go:79 | Projects dir unreadable. | rare input | unlikely | skip and log | S | col_files.go |
| native/toidx/col_parse.go:75, 97, 104, 116, 122, 128, 166-226 (compute.go:476-568) | **closed a7cb2038** (with 76ee641f for a live transcript): no cache root, an unusable cache ("cache dir", "projection open") and a topic step whose cached projection is gone now project the file into a temporary file. Left: need_models after 3 rounds, an unparsable engine header or result (bugs only) and computeSession's own fb reasons (a rate card without a key, an unparsable projection line), where Python raises or reads differently. Projection compute falls back (stat, cache dir, projection, open, changed, panic reasons). A live transcript gets two re-parses first (col_parse.go:108-115); transcripts over 96 MiB take `colParseLarge` (147). | rare input | unlikely | port | M | col_parse.go, compute.go |
| native/toidx/col_parse.go:453, 458 | **closed 0ab3f0ea** (no topic when custom patterns cannot be applied, as Python's `except Exception: return None`; fail closed). Topic redaction unsure (custom patterns). | rare input | unlikely | port | M | col_parse.go, redact_custom.go |
| native/toidx/col_tstream_windows.go:83-667 | Transcript index (files over 96 MiB) meets an unusual record. | rare input | unlikely | port | M | col_tstream_windows.go |
| native/toidx/col_claims*.go, col_counted*.go, col_tail*.go, col_schema*.go, col_loop.go (about 290 `colFail` sites) | DB, JSON and timestamp values of an unexpected type or shape; ledger item 1 of collect-spec.md:60-63. | broken data | unlikely | skip and log | M | the files listed |
| native/toidx/col_schema_backfill.go:31 (overrides: col_bf.go:20-21, col_loop.go:18-19, col_schema.go:24, col_tail_anchor.go:24-25, col_tail_counted.go:9, col_tail_spool.go:19, col_tail_study.go:17, col_bf_drain.go:46, col_run.go:26) | Default `colStep` hand-offs; every default is overridden, so they never fire. | missing feature | never | clear error (keep as a guard) | S | col_*.go |

Collect ledger check: collect-spec.md:52-63 lists one generic class. The code
matches it, but the ledger does not name four classes that are not "inputs
normal data does not produce": the flush-side Python fallback
(fl_steps_windows.go:67-75), prices (col_ctx_price.go), the `measure_cli` hint
(col_agg.go:153, 157) and an unreadable projects dir (col_files.go:79).
collect-spec.md:8-9 still says no native collect has run.

## What must be true before `ssReady` can be true

`ssReady` is `false` at native/toidx/ss_run.go:305. `ssEnabled`
(ss_run.go:281-283) is `ssReady || TOKEN_OPTIMIZER_NATIVE_SESSIONSTART=="1"`.
The flip is one line; the gate is in CUTOVER-PLAN.md:25, 136 ("a few days of
hand-off logs with nothing common").

1. No hand-off on a normal start without Python. Today three fire on every
   start or every first start:
   - ss_eh_daemon_windows.go:46-47 (`daemon_revive_first` needs an interpreter);
   - pt_quality_daemon_windows.go:119-120, reached from ss_quality.go:73;
   - ss_dmn2_windows.go:670, 966, 1046, 1057, 1112 (no `dashboard.html` on first run).
2. No Python spawn on the native path:
   - ss_eh_misc_dashboard_windows.go:130-154 (dashboard self-heal);
   - ss_eh_daemon_windows.go:63-94 (`dashboard-server.py` refresh);
   - ss_dmn2_windows.go:90-105 (the Scheduled Task runs Python);
   - mc_selfjob_windows.go:20-53 (`--python-fallback`).
   This needs a native `toidx dashboard` and the daemon flip to `toidx serve`
   (the four pre-flip items in CUTOVER-PLAN.md:70-77).
3. All steps wired: true now (see the build-guard row). `eh_unported`
   (ss_eh.go:96) and `step_unported` (ss_run.go:290) cannot fire.
4. Proven against Python. Open now:
   - sessionstart-spec.md:58-63 lists unverified outputs: hook interpreter
     spelling (`c.interp` for `sys.executable`), bytes written by the daemon,
     heal, status-line and baseline paths.
   - CI runs native/tests/hook_equivalence_session_start.py
     (.github/workflows/native.yml:97), 25 scenarios (lines 119-160). It sets
     `TOKEN_OPTIMIZER_SNAPSHOT_DIR`, so the daemon steps are no-ops there
     (docstring lines 16-17) and only Go unit tests cover them; the local test
     policy forbids `go test`.
   - The harness runs Python once first (lines 212-216), so the first start in
     a new home, where the dashboard hand-off lives, is never compared. Its
     comment at lines 60-62 about `measure_components` is stale
     (ss_struct_measure_windows.go ports it).
   - No golden fixtures: native/toidx/testdata/session-start does not exist.
   - Last change to ss_run.go: 9377bd4e (2026-12-04), "native path is opt-in
     until CI proves...".
5. Hook-heal output without Python: ss_hheal_fossil.go:53-60 still writes a
   `<python> measure.py` command and ptQFails without an interpreter.

## Shared helpers other areas also depend on

| helper | file | reached from my areas | other areas that use it |
|---|---|---|---|
| `fdPython`, `fdSearchPython`, `fdProbePython` | native/toidx/fd_python.go:144-202; fd_python_windows.go:15-36 | front door of SessionStart, UPS, Stop, SessionEnd | every other hook through `fdRunHook`; `fdConsolePython` for commands |
| `planHook`, `checkConsent` | native/toidx/hook.go:439-528, 346-348 | all four hooks | every hook |
| `spawnWait`, `spawnWaitFed` | native/toidx/hook_windows.go:51-101 | all hand-offs | every hook hand-off |
| `nativeHookFor`, `rgSafe`, `rgPython` | native/toidx/rg_handoff.go:30-46, 97-105, 118-130 | SessionStart, Stop | refetch guard (rg), codemap hint (ch), pf, pc |
| quality engine `ptQFail` / `ptQUnsure` sites | native/toidx/pt_quality_*.go (capture, ckextract, ckdirection, ckrender, ckretention, ckstate, ckticks, daemon_windows, flags, fresh, messages, parse, recovery, score, selfheal, size, telemetry, trends, window) | SessionStart quality, UPS tick, Stop capture, flush checkpoint | not traced outside my areas |
| `planDaemonPulse` | native/toidx/pt_quality_daemon_windows.go:119-124 | SessionStart, UPS | daemon area |
| `trendsReady`, `colEnsureTrendsReady` | native/toidx/col_schema_ready.go:16-60 | SessionStart, UPS, flush | `toidx collect`, commands |
| `ptHome`, `ptClaudeHome`, `ptLocalHost`, `ptPluginDataDir`, `ptSnapshotDir` | native/toidx/pt_env.go:42-64, 130-178, 181-197 (`claudeConfigDir`, hook.go:208-221) | all | every hook and command |
| `pyCaseRisky`, `pyUnicodeRisky` | native/toidx/pyre.go:366-410 | UPS, SessionStart | collect, other ports |
| `redactCredentials`, `rdCustomLoad` | native/toidx/redact.go:263; redact_custom.go:125-232 | SessionStart heal, UPS cold warning, Stop capture, collect topics | not traced outside my areas |
| `mcSelfJob`, `mcOrPython` | native/toidx/mc_selfjob_windows.go:20-53 | SessionStart | `subagent-cache`, `recommendations` commands (main.go:568, 570) |
| `dmReviveArgv` | native/toidx/dm_cli_windows.go:136-141 | SessionStart | daemon commands |
| `rpScriptGone`, `rpPluginScript`, `rpMeasureCLI`, `rpHookScriptPath` | native/toidx/rp_pyfree.go | SessionStart, flush (collect hint) | commands, repair |
| `chHintEnabled`, `chProjectRoot`, `chHintText` | native/toidx/ch_hint.go:226, 236-295, 420-447 | SessionStart codemap | codemap hint hook (ch) |
| `ssQualitySelfHeal` | native/toidx/ss_plugin.go:225 | SessionStart, UPS | none found |
| `flWorkerArgv`, `stDetachedPython` | native/toidx/fl_spawn_windows.go:15-26; st_spawn_windows.go:24-35 | Stop, flush | none found |
| collect (`col_*.go`, `compute.go`) | native/toidx/col_main.go, col_run.go and others | flush | `toidx collect` command |

## Wave 2 (port rows left by wave 1, with the shared files each must edit)

Wave 1 (2026-12-08) closed the "port" rows it could close without editing a
file another area uses or a cross-cutting case. The rest, by row:

| row | why it waits | files it must edit |
|---|---|---|
| fd_front.go:126 interpreter lookup on every hook | the front door serves every hook; a lazy lookup changes the `interp` parameter of the tool-hook entries too | fd_front.go, fd_python.go, fd_python_windows.go, posttool.go, prr_hook.go, rg_handoff.go |
| ss_run.go:305 `ssReady` | not to be flipped in this wave (CUTOVER-PLAN step 1 gate) | ss_run.go |
| ss_run.go:224-226, ups_run.go:195-197, st_run.go:173-176 not a local host | cross-cutting (Cowork / remote hosts) | pt_env.go, ss_run.go, ups_run.go, st_run.go, ss_daemon_windows.go |
| ss_eh_daemon_windows.go:63-94 `daemon_update`; ss_dmn2_windows.go:90 `ssDmn2LaunchGoDaemon` | daemon group (wiring.md D1-D5); the daemon session was editing both files (commit 4803a8fa moves the task once the flag is on) | ss_eh_daemon_windows.go, ss_dmn2_windows.go, ss_daemon_windows.go, dm_serve.go |
| ss_dmn2_windows.go:670... missing `dashboard.html`; ss_eh_misc_dashboard_windows.go:130-154 self-heal; fl_steps_windows.go:151-154 flush dashboard step | need the native `toidx dashboard` (wiring.md J1, J2, J8); another session was editing fl_steps_windows.go for J8 | dsh_cli_windows.go, dm_child.go, db_*.go, ss_dmn2_windows.go, ss_eh_misc_dashboard_windows.go, fl_steps_windows.go |
| ss_hheal_fossil.go:53-60 hook command | `ssHHealHookCommand` is also `setup-hook`'s (mc_hooksetup_windows.go:286); decision 4 / wiring.md S3 says stop writing the line rather than write a toidx form | ss_hheal_fossil.go, mc_hooksetup_windows.go |
| ss_daemon_windows.go:352 non-ASCII `schtasks` XML | daemon group file, being edited by the daemon session | ss_daemon_windows.go |
| `trendsReady` rows (SessionStart, ups_quality.go:308, 312) | collect schema. **col_schema_ready.go side done** (d0c821c5, e166a96e: trendsReady creates or migrates natively; a7cb2038 removes the cache hand-offs of the reported-usage backfill's parse). It is still false only where `_init_trends_db` raises in Python too (the "uncaught in Python" colFail sites of col_schema*.go, a database error), where pyJSONLoads is unsure (col_schema_activity.go:283, col_schema_backfill.go:214: pyn.go), or on computeSession's own fb reasons; what is left is each caller degrading the way Python's caller does on that exception | col_schema_ready.go, then the callers |
| non-UTF-8 / Unicode text rows (SessionStart list, ups_continuity.go:116, 125, ups_casefold.go) | Python's case and regex classes | pyre.go, then the files listed |
| UNC / MSIX / realpath rows | Path.resolve() port; pt_resolve_windows.go was being edited by another session | pt_resolve_windows.go, then the files listed |
| tuning knobs other than the relevance knobs: ss_budget.go:106, ss_quality.go:181, 187, ss_eh_settings.go:69-86 (non-ASCII digits, ints past int64, non-finite floats); ss_dmn2_windows.go:228 `DASHBOARD_TIMEOUT` | int()/float() of unusual text; daemon file | pyn.go, ss_dmn2_windows.go |
| custom redaction rows (ss_hheal.go:626, 632; ups_cold_warn.go:175; pt_quality_capture.go:280-281; col_parse.go:453, 458) | cross-cutting. col_parse.go closed 0ab3f0ea | redact_custom.go and each caller |
| `TZ` rows (pt_quality_capture.go:231; col_ctx.go:50, 127; col_counted_score.go:281; col_tail_util.go:140; the TZ part of fl_retention_windows.go:172-179) | cross-cutting. The col_* sites closed 5e5288e9 | the files listed, pt_quality_ckretention.go (`localNaive`) |
| ups_resume_book.go:31-61 prices | price table is collect's | col_ctx_price.go, ups_resume_book.go |
| pt_quality_ckextract.go:94-95 transcript over 96 MiB (and fl_steps_windows.go:180-206, which inherits it) | the quality engine is shared with the PostToolUse tick. Python reads the tail through transcript_stream.tail_lines (the SQLite index: one `records()` pass, then the last 500 projected lines, filtered by length and json.loads); `colTSOpenIndexed` is that pass. The dry run and the real run of compactCapture must share one pass, or the index advances twice | pt_quality_ckextract.go (calls col_tstream_windows.go) |
| pt_quality_ckdirection.go:109-112 bare built-in slash command (and fl_steps_windows.go:180-206) | shared quality engine; needs the installed-skill scan (`_resolve_installed_skill`) | pt_quality_ckdirection.go, ss_struct_measure_windows.go |
| planDaemonPulse refusing an empty interpreter for PostToolUse / PreCompact (wiring.md D10) | wave 1 routes SessionStart and UPS around it (ss_pulse_windows.go); the shared check stays | pt_quality_daemon_windows.go, dm_cli_windows.go (`--python` flag) |
| fl_steps_windows.go:67-75 Python collect fallback | proposed "clear error after cut-over": part of the shared hand-off rule; native collect has not run for real | fl_steps_windows.go, col_*.go |
| col_agg.go:153, 157; col_ctx_price.go; col_parse.go projection; col_tstream_windows.go | `toidx collect` files. col_agg and the col_parse projection rows closed (702a1476, a7cb2038); col_ctx_price partly (702a1476, see its row). col_tstream_windows.go: not ported. 213, 219, 552 and 563 mirror errors Python raises too (TypeError on an index row type, read(-n), sqlite3.Error in the reader loop, a column sqlite3 cannot decode); 401 needs pyJSONLoads for nesting it is unsure of (pyn.go); 231, 558 and 630-667 are index rows of a type or shape the index writer never stores (broken data); 83 and 127 an unresolvable snapshot dir (clear error) | the col_*.go files listed |

## Wave 2 status (2026-12-08, session-hook files)

Closed: 82fc3ed6, 512ab53a, d885955f, bc418039 (see the rows above).

Left:

| row | why |
|---|---|
| `ssReady` | not to be flipped yet |
| `daemon_update`, `ssDmn2LaunchGoDaemon` | part of the final switch (wiring.md step 2) |
| not a local host (ss_run.go, ups_run.go, st_run.go, ss_daemon_windows.go, fl_main_windows.go) | **partly 33efc6e2**: only cloud and Cowork hand off now (and the UPS harness guard). Cloud needs `project_config` (runtime_env.project_config: the repo's `.claude/token-optimizer.json` layer under every config reader); Cowork needs `_STATE_BASE` on plugin data in the shared quality engine (pt_quality_window.go). Cloud and Cowork VMs are Linux, so the Windows binary meets them only through an environment override |
| `trendsReady` callers | **closed ae524569** except db_counted.go:283-297 (dashboard units, each with its own except; most callers are dsh_*.go) and ups_resume_book.go:262 (another session's file) |
| hook heal command, quality-bar script install | two owners (ss_ and mc_ files); decision 4 says stop writing these hooks |
| `--python-fallback` jobs | two owners (ss_eh_misc_subagent, mc_selfjob, main.go) |
| flush archives, checkpoint, quality-cache, events; Python collect fallback | pt_cleanup.go and pt_quality_* (tool hooks'); the shared hand-off rule |

## Not determined

- Real hand-off frequencies: no hand-off logs were read (that would touch the
  real profile).
- Whether the installed copy lives under `plugins/cache/` (decides whether the
  script-install self-heal rows can fire).
- Whether `daemon-revive` itself still runs Python (daemon area, not traced).
- Whether emoji and CJK prompt text trips `pyCaseRisky` / `pyUnicodeRisky`.
- How often native collect would hand off: it has never run.

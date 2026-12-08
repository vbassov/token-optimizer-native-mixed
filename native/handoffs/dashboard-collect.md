# Python hand-offs: dashboard, collect, trends.db, reports

Every place where toidx (native/toidx) still hands work to Python in four areas: dashboard build and serve, `collect`, trends.db ingest, and the savings/report data they compute. Once Python is deleted, each row below means the feature simply fails.

Scope:
- Out of scope: blob pins (`pinsMatch`, `*Pins` lists) and the `TOKEN_OPTIMIZER_NATIVE_*` switches.
- All paths are under `native/toidx/` unless they say otherwise.
- "(nv)" = not verified: I did not read enough of the code to judge that site. Those rows are marked "unlikely (not verified)" as the brief asks.
- The work was research only. No code was built, run or tested.

## Summary

**Rows:** 189

**By likelihood:**

| likelihood | rows |
|---|---|
| likely | 18 |
| unlikely | 166 (most per-file "broken data" rows are not verified) |
| never | 5 |

**By proposed handling:**

| handling | rows |
|---|---|
| port | 29 |
| clear error | 45 |
| skip and log | 115 |

**The 18 likely rows come from three root causes.**

A. Steps that always run Python (5 rows, port):
1. The daemon's background dashboard refresh: `dm_child.go:38-43` has no "dashboard" entry in `dmNativeChildren`; spawned from `dm_regen.go:151-154`.
2. The daemon's manual "Regenerate" (`/api/regenerate`): `dm_post.go:351-371`.
3. The flush worker's dashboard step: `fl_steps_windows.go:151-154`.
4. The Stop hook cannot start the flush worker without measure.py and an interpreter: `st_run.go:222-227` and `fl_main_windows.go:121`.
5. The dashboard self-heal after a plugin update spawns `python measure.py dashboard`: `ss_eh_misc_dashboard_windows.go:44, 130-135`. This file is in the hooks area.

B. A live transcript changes under the projection (7 rows, port). One fix in `compute.go`/`main.go` covers them all:
1. collect: `col_parse.go:109-116`.
2. First-run trends from JSONL: `db_trends_windows.go:129, 140, 220`.
3. Dashboard coach on the newest transcript: `db_coach_windows.go:691`.
4. Other dashboard transcript readers: `db_turns_windows.go:104`, `db_cache_ttl_windows.go:101`, `db_detect_sessions_windows.go:72`, plus coach_costs, sv_route_ba and sv_route_wact.
5. Per-turn breakdown in the dashboard server: `dsh_serve_windows.go:597-613`.
6. Keep-warm replay report: `rp_kwreplay_windows.go:354`.
7. The daemon's `conversation` command: `dm_conversation_windows.go:89, 124-127`.

C. Exit paths that retry with Python (6 rows, clear error). Each is likely because a row in B feeds it:
1. `toidx dashboard` → `dmPythonCLI`: `dm_cli_windows.go:86-103`.
2. The `db_cli.go` exit 75.
3. collect exit 75 → the daemon or flush worker retries Python collect.
4. The dashboard server's regenerate → `dshPythonChild`.
5. The daemon's `runChild` Python retry for `conversation`.
6. Report commands exit 75 with nothing printed: `rp_common_windows.go:43, 92`.

**Largest wins:**
- Port root cause A: five small changes (S).
- Fix root cause B once in the compute engine (M). The fix: project up to the size taken at stat time and ignore bytes appended while reading, which is effectively what Python does when it reads a growing file.
- After A and B, the likely rows are only the exit paths. They then need one decision: print a clear error and exit non-zero instead of retrying Python.

## How hand-offs travel (read this before the tables)

### collect (`toidx collect`, `col_main.go`)

- `colDispatchRun` (`col_run.go:155-188`) recovers these:
  - `colHandoff` (raised by `colFail`, `col_api.go:37-43`) and `ptQUnsure` (raised by `ptQFail`, `pyn.go:33-39`): the reason is logged to `<snapshot>/toidx/collect-handoffs-<date>.log`, then exit 75 (`colExitHandoff`, `col_main.go:20`; returned at 108-112).
  - `colDBError` (raised by `colDBFail`, `col_api.go:48-50`):
    - locked/busy: a quiet defer with ok=true. This matches Python. **Not a hand-off.**
    - any other error, and a raw `*pyDBError`: exit 75.
  - Anything else (`fallbackErr` from `fb`, `pyval.go:23-25`; Go runtime panics; the raw `panic(err)` sites) is re-panicked and crashes with exit 2.
- Who calls `toidx collect`:
  - The daemon: `dm_child.go:165-175` `runChild` retries Python on 75.
  - `native_collect.py`.
  - The flush worker: `flNativeCollect` returns false on any non-zero exit, then `pyNow("collect")` runs Python collect (`fl_steps_windows.go:67-75`).
- collect writes before it can hand off (spool drain, migrations, per-file rows). That is safe only because Python's rerun is idempotent. Once there is no Python rerun, those writes stay and the run simply ends early.

### dashboard build (`db_*.go`)

- `dbCtx.run` (`db_ctx.go:138-176`) recovers every panic in a unit into that unit's error.
- `dbBuild` records it in `built.Failed`. `dbGeneratePage` and `dshGeneratePage` turn any failed unit into `errDbFallback` (`dsh_cli_windows.go:303-304`).
- `dbRecover` (`db_build.go:87-98`) also turns a stray `ptQUnsure` or panic into `errDbFallback`.
- `dshFallback` (`dsh_cli_windows.go:274-279`) wraps the other build errors at 291, 301 and 308.
- Unit guards turn `colHandoff`, `colDBError` (**locked/busy included**), `fallbackErr` and the "uncaught Python exception" emulations into `ptQFail("db_<unit>_...")`. These are conversion points, not triggers:
  - `db_cache_windows.go:61, 63, 65`
  - `db_coach_windows.go:78, 80, 82, 84, 86`
  - `db_counted.go:83, 85, 87`
  - `db_detect_run.go:54, 56, 58`
  - `db_effect_windows.go:72, 74, 76`
  - `db_pricing_core.go:46, 48, 50`
  - `db_runway_windows.go:132-150`
  - `db_sbar_savings_windows.go:101-117`
  - `db_sv_core_windows.go:134-140`
  - `db_sv_est_windows.go:98-106`
  - `db_sv_route_windows.go:125-137`
  - `db_sv_story_windows.go:81-91`
  - `db_trends_windows.go:58, 60, 62`
  - Probably `db_gap_keepwarm_windows.go:67, 69, 71` (nv)
- These matched lines are comments, not sites: `db_coach_windows.go:36`, `db_detect_run.go:22`, `db_pricing_core.go:31`, `db_sbar_payload_windows.go:938`.
- **Not a hand-off:**
  - `dbCountedGuard` maps `colCtdAbort` to `{"available": false}`, as Python does.
  - Units that degrade on a `c.DB()` error the way Python does: db_pricing_db, db_small*, db_sv_est*, db_plan_audits, db_sv_story_trend, and `dsh_audit_windows.go:285-287`.
  - `db_counted.go:97-98`: a missing trends.db gives `{"available": false}`.
- Exit codes:
  - `toidx dashboard` (`dsh_cli_windows.go`): every hand-off → `r.handOff` → `dmPythonCLI(c, ["dashboard", ...])` (`dm_cli_windows.go:86-103`). It returns 75 when there is no interpreter. `main()` re-panics anything that is not `ptQUnsure`.
  - `db_cli.go` exits 75 (`dbExitFallback`, line 20) at 42 and 57.
  - The status bar (`db_sbar_payload_windows.go`) exits 75 at 969 and 1009.

### reports (`rp_*.go`)

- `rpMain` and `rpRun` (`rp_common_windows.go:38-103`) recover every panic and exit 75 (`rpHandoff`, line 21) with nothing printed.
- Before deletion the Python wrapper reran the command. After deletion the user gets empty output.

### daemon and flush

- `dmNativeChildren` (`dm_child.go:38-43`) lists only collect, v5, api-manage and conversation. Every other child, including "dashboard", always runs Python.
- `runChild` (`dm_child.go:165-175`) retries Python when a native child exits 75.
- Flush worker:
  - Steps it cannot judge are queued to Python `flush_worker_steps.py` (`fl_py_windows.go`).
  - Blockers run the whole worker in Python (`fl_main_windows.go:150-182`).

---

## 1. Spawns and exit paths

| file:line | trigger in plain words | type (missing feature / broken data / rare input) | can it happen on a normal Windows PC (likely / unlikely / never) | proposed handling (port / skip and log / clear error) | size (S/M/L) | Go files a fix would edit |
|---|---|---|---|---|---|---|
| dm_child.go:38-43; dm_regen.go:151-154 | The daemon's background dashboard refresh (on a stale page view) always runs `python measure.py dashboard`: "dashboard" is not in `dmNativeChildren`. With measure.py gone it logs "SKIP regen: measure.py not found" and the page never refreshes. | missing feature | likely | port (register "dashboard" → `toidx dashboard`) | S | dm_child.go, dm_regen.go |
| dm_post.go:351-371 (367-369) | Manual `/api/regenerate` in the daemon runs collect, then the dashboard child, which is always Python. It fails with "measure.py missing" after deletion. | missing feature | likely | port | S | dm_post.go, dm_child.go |
| fl_steps_windows.go:151-154 | The flush worker's dashboard step is always a Python step. | missing feature | likely | port (call `toidx dashboard --quiet` or dshGenerate in-process). **Done 9b9e48e4** (child `toidx dashboard --quiet` as a hook with the budget left; back-off and in-flight checks ported) | S | fl_steps_windows.go |
| st_run.go:222-227; fl_main_windows.go:121; fl_spawn_windows.go:15-26 | The Stop hook hands off (`ptHandOff("measure_path")`) when measure.py or the interpreter is missing, and the worker refuses to start without `--python` and `--measure`. After deletion, no session-end flush ever runs (no collect, checkpoint, archives or dashboard). | missing feature | likely | port (drop the Python args; flWorkerArgv already builds a toidx argv) | S | st_run.go, fl_spawn_windows.go, fl_main_windows.go |
| ss_eh_misc_dashboard_windows.go:44, 130-135 | Dashboard self-heal, which fires when dashboard.html was written by another build (after every plugin update), spawns `python measure.py dashboard --quiet --days N --force`. Line 132 calls ptQFail when there is no interpreter. This is in the hooks area. | missing feature | likely | port (spawn `toidx dashboard`). **Done d885955f** | S | ss_eh_misc_dashboard_windows.go |
| dsh_cli_windows.go (r.handOff); dm_cli_windows.go:86-103 (88, 102) | `toidx dashboard` retries every hand-off as `python measure.py dashboard`. With no interpreter it returns 75 and nothing is built. Fed by the likely dashboard-build rows. | missing feature | likely | clear error (print the reason, keep the last page, exit non-zero) | S | dsh_cli_windows.go, dm_cli_windows.go |
| db_cli.go:20, 42, 57 | The dashboard build command exits 75 when dbNewCtx fails (42) or any unit failed (57). The caller reruns Python. Fed by the dashboard-build rows. | missing feature | likely | clear error | S | db_cli.go |
| col_main.go:20, 108-112; dm_child.go:45-46, 165-175; fl_steps_windows.go:67-75, 114-121, 124-125, 132-133, 139 | collect exits 75. The daemon's runChild, native_collect.py and the flush worker (flNativeCollect false → `pyNow("collect")` with NATIVE_COLLECT=0) rerun Python collect. Fed by the live-transcript row. | missing feature | likely | clear error (log the reason; next run resumes) | S | col_main.go, dm_child.go, fl_steps_windows.go |
| dsh_serve_windows.go:415-451, 476-501, 515-529 | The dashboard server's Regenerate: on a native hand-off (dshRegenNative) it runs dshPythonChild `python measure.py dashboard --quiet --force`. It fails to start with no interpreter or plugin root. Fed by the dashboard-build rows. | missing feature | likely | clear error | S | dsh_serve_windows.go |
| dm_post.go:157, 220, 437; dm_child.go:169 | The daemon's v5, api-manage and conversation children rerun Python on exit 75. Conversation is fed by the likely per-turn row in section 7. | missing feature | likely | clear error | S | dm_post.go, dm_child.go |
| col_upgrade.go:20-54; col_bf_drain.go:428-452 | Any hand-off during `upgrade-drain` runs colUpgradeDrainPython (`python measure.py upgrade-drain`). With no interpreter or measure.py it returns 1 and logs to spawn-failures.log. | missing feature | unlikely | clear error | S | col_upgrade.go, col_bf_drain.go |
| dsh_serve_windows.go:504-512 (507), 713, 844, 883 | The dashboard server's api-manage and v5 endpoints run toidx, then Python on exit 75 (dshChild). | missing feature | unlikely | clear error | S | dsh_serve_windows.go |
| fl_main_windows.go:150-168, 172-182 | Flush blockers not_local, claude_home or snap_dir (the plugin is not local, or the Claude home or snapshot dir cannot be resolved) make the whole worker run in Python (pythonWorker). | rare input | unlikely | clear error | S | fl_main_windows.go |
| fl_main_windows.go:195-198; fl_lock_windows.go:65, 82 | The flush lock owner is unsure: a pid beyond a DWORD (65), or an owner file that cannot be stat'ed, e.g. held by antivirus (82). The whole worker then runs in Python. | rare input | unlikely | skip and log (skip this flush) | S | fl_main_windows.go, fl_lock_windows.go |
| fl_main_windows.go:229-231, 341-354 | The user's own `post_flush.py` extension runs through Python (`c.py(["post-flush"])`). It needs Python by nature. | missing feature | unlikely | skip and log | S | fl_main_windows.go |
| fl_main_windows.go:131-134, 135-138 | Worker respawn refused, or argument failure, hands off (nv). | rare input | unlikely (not verified) | clear error | S | fl_main_windows.go |
| fl_py_windows.go (py, queue, flush, pyNow) | The queue that runs `<pythonw> flush_worker_steps.py` for every step the port cannot judge. It is the exit path for the flush rows in section 7. | missing feature | unlikely | clear error | S | fl_py_windows.go |
| dsh_cli_windows.go:103-106 | dmCLIContext finds no plugin root or snapshot dir, and `toidx dashboard` returns 75. | rare input | unlikely | clear error | S | dsh_cli_windows.go, dm_cli_windows.go |
| dsh_cli_windows.go:511-512; dm_cli_windows.go:140; fl_spawn_windows.go:15-26 | A Python argv is built only when `os.Executable` fails (GetModuleFileName), when respawning the self-heal, the daemon revive or the flush worker. | rare input | unlikely | clear error | S | dsh_cli_windows.go, dm_cli_windows.go, fl_spawn_windows.go |
| dm_cli_windows.go:111, 297 | dmCLICommand (setup-daemon, daemon-revive) hands off. ptQFail at 297 (nv; shared helper, mostly outside these areas). | rare input | unlikely (not verified) | clear error | S | dm_cli_windows.go |

## 2. collect

| file:line | trigger in plain words | type (missing feature / broken data / rare input) | can it happen on a normal Windows PC (likely / unlikely / never) | proposed handling (port / skip and log / clear error) | size (S/M/L) | Go files a fix would edit |
|---|---|---|---|---|---|---|
| col_parse.go:109-116 | A live transcript (another active session, a streaming subagent) changes size or mtime during projection three times in a row. The compute engine (buildOne "changed", main.go:446-447) returns projection/stat and collect hands off with `parse_fallback_projection`. Python just reads what is there. | rare input | likely | port (project up to the size seen at stat; ignore appended bytes). **Done 76ee641f** (colParseSnapshot in col_parse.go; compute.go/main.go untouched) | M | compute.go, main.go, col_parse.go |
| col_parse.go:104, 116, 173, 177; compute.go:141, 192, 529, 624 | **"projection open" and cache dir closed a7cb2038** (the file is projected into a temporary file, as for a live transcript). Other compute-engine fallback reasons: still `need_models` after 3 rounds (104, 173); "projection open" (the projection file is locked by antivirus), cache dir unusable, rate or price card missing a key (compute.go:141, 192), a lone surrogate in a name (529), an unparsable projection line (624). | rare input | unlikely | skip and log (skip this file this run) | S | col_parse.go, compute.go |
| col_parse.go:75 | **Closed a7cb2038** (parsed from a temporary projection; colTurns too). No compute cache root (the plugin data dir cannot be resolved). | rare input | unlikely | clear error | S | col_parse.go, col_ctx.go |
| col_parse.go:97, 122, 128, 166, 183, 190 | The engine's own output header or body does not parse, or has the wrong shape. Only a bug would cause this. | broken data | unlikely | clear error | S | col_parse.go |
| col_parse.go:195, 208, 226 | For a transcript over 96 MB, the temporary projection file cannot be created, written or reopened (temp dir full, antivirus). | rare input | unlikely | clear error | S | col_parse.go |
| col_parse.go:296, 300, 328, 331, 335, 351, 356 | Topic extraction meets a value or text it cannot reproduce exactly (nv per site). | broken data | unlikely (not verified) | skip and log (empty topic) | S | col_parse.go |
| col_parse.go:453, 458 | **Custom patterns closed 0ab3f0ea** (a custom setup that failed to load or cannot be run gives no topic, as Python's `except Exception: return None`; fail closed, reason on stderr via rdCustomProblem; test col_parse_redact_test.go). Left: redactCredentials unsure of the text (pyUnicodeRisky prompt). Topic redaction: custom redaction patterns are in play, or the redaction result is unsure (invalid UTF-8, U+0130 Turkish dotted I, or another pyUnicodeRisky character in a prompt). Latin-1, Cyrillic, CJK and Hangul are stable. | rare input | unlikely | port. **Partly** `f7e14655`, `1001930e`: the Unicode guard and non-ASCII custom patterns are done in `redact*.go`; callers not changed. **Done** `6b16f093` (failed load recorded), `c1e01313` (text redaction cannot judge: no topic once measure.py is gone) | M | col_parse.go, redact.go, pt_run.go |
| col_parse.go:600, 607, 613, 627, 674, 696, 717, 723, 754, 793, 802, 810, 840 | A usage or request field in a transcript line has an unexpected type (model not a str, tokens not a number, and similar). | broken data | unlikely | skip and log | S | col_parse.go |
| col_ctx.go:50, 127; col_tail_util.go:140; col_counted_score.go:281; col_loop.go:43; col_counted_marker.go:170 | **Closed 5e5288e9** (colTZWall: the C runtime's reading of a non-empty TZ through mtWall, 7fb0caac; an empty TZ is the Windows zone as before). The TZ environment variable is set (any value). Local-time conversions hand off. On Windows TZ is unset unless a tool sets it. | rare input | unlikely | port (honour TZ like Python's time module, or ignore it as Windows CPython mostly does) | M | col_ctx.go, col_tail_util.go, col_counted_score.go, col_loop.go, col_counted_marker.go |
| col_files.go:79 | `~/.claude/projects` exists but cannot be listed (permissions, antivirus). | rare input | unlikely | clear error | S | col_files.go |
| col_files.go:354, 361, 389, 392, 398, 401 | Subagent or skill counting meets an unexpected value or listing error (nv per site). | broken data | unlikely (not verified) | skip and log | S | col_files.go |
| col_ctx_price.go:139 | No plugin root, so prices.json cannot be found. exFindPluginRoot looks for skills/token-optimizer/pricing/prices.json, so the Python deletion must keep that file. | rare input | unlikely | clear error | S | col_ctx_price.go, ex_run.go |
| col_ctx_price.go:135, 158, 255, 414 | **135 and 255 closed 702a1476** (Path.expanduser(); pyLower). The prices-file override needs `~` expanded (135); prices.json parse is unsure (158); a model id whose lowercase differs between Python and Go (255); a pricing error reason (414). | rare input | unlikely | skip and log | S | col_ctx_price.go |
| col_loop.go:53, 88, 171, 178, 184, 189, 202, 232, 244, 390, 426, 437, 499 | Per-session loop: a stored or parsed value of an unexpected type (quality model not a str, model_usage not a dict, request model not a str, and so on). | broken data | unlikely (not verified) | skip and log | S | col_loop.go |
| col_agg.go:23, 32, 153, 157, 247, 254, 260 | **153 and 157 closed 702a1476** (the hint names the toidx binary). Aggregation values of an unexpected type. 153 and 157 are the measure_cli hint path (only printed on an old schema when not quiet; rpMeasureCLI already handles a deleted measure.py). | broken data | unlikely (not verified) | skip and log | S | col_agg.go |
| col_bf.go:108; col_bf_drain.go:662, 682, 686 | Backfill or drain meets an unexpected value (nv). | broken data | unlikely (not verified) | skip and log | S | col_bf.go, col_bf_drain.go |
| col_claims.go:68, 74, 130, 201, 422, 434, 498, 513, 552, 556, 580, 584, 679, 687, 696, 705, 854 | Claims (daily usage, requests): a value of an unexpected type, e.g. daily_usage model not a dict or request model not a str. | broken data | unlikely (not verified) | skip and log | S | col_claims.go |
| col_claims_py.go:41, 74, 86, 115, 123, 141 | Claims helper: unexpected value or text (nv). | broken data | unlikely (not verified) | skip and log | S | col_claims_py.go |
| col_counted.go:196, 203, 211, 220, 252, 291, 313, 325, 430, 435, 451, 464, 467, 707, 891, 1009 | Counted savings: pricing_detail JSON or blob unsure (313, 325); the configured pricing tier is missing from prices.json (707; Python falls back to "anthropic"); other wrong-type values. | broken data | unlikely (not verified) | skip and log | S | col_counted.go |
| col_counted_marker.go:65, 77, 117, 158, 251, 318 | Counted markers: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | col_counted_marker.go |
| col_counted_revive.go:41, 76, 96, 122, 177, 182, 350 | Counted revive: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | col_counted_revive.go |
| col_counted_scan.go:114, 123, 221, 343, 411, 516, 544, 702, 766 | Counted scan: a directory walk decode problem (123), a command that needs redaction (221), other unexpected values. | broken data | unlikely (not verified) | skip and log | S | col_counted_scan.go |
| col_counted_score.go:83, 95, 123, 129, 135, 141, 145, 151, 161, 177, 185, 190, 198, 213, 508, 615, 650, 714, 750 | Counted scoring: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | col_counted_score.go |
| col_tail_anchor.go:50, 68, 106, 195, 231, 236, 275, 341, 376 | Tail anchor: unexpected values (50 and 68 pass a computed reason). | broken data | unlikely (not verified) | skip and log | S | col_tail_anchor.go |
| col_tail_backfill.go:329, 335, 346, 389, 400, 572, 628, 633, 695 | Tail backfill: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | col_tail_backfill.go |
| col_tail_evidence.go:62, 80, 121, 209, 213, 236, 458, 482, 488, 544, 609, 705, 734, 742, 805, 811, 815 | Tail evidence: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | col_tail_evidence.go |
| col_tail_fixture.go:61, 204, 264, 430, 435, 441, 447, 452, 459 | Tail fixture: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | col_tail_fixture.go |
| col_tail_index_windows.go:51, 90 | Transcript tail index cannot be read the way Python reads it (nv). | rare input | unlikely (not verified) | skip and log | S | col_tail_index_windows.go |
| col_tail_pretool.go:40, 45, 51, 57, 113, 143, 148, 156, 167, 196, 202, 208, 215, 243, 274, 289, 295, 301, 308 | Pre-tool metrics: unexpected values, e.g. model classes (215). | broken data | unlikely (not verified) | skip and log | S | col_tail_pretool.go |
| col_tail_price.go:59, 63, 67, 87, 130, 145, 158, 169, 192, 199, 204, 368, 416 | Tail pricing: str.lower() of a non-ASCII model key (87); int() of a str in price rows (368); other unexpected values. | broken data | unlikely (not verified) | skip and log | S | col_tail_price.go |
| col_tail_spool.go:93 | Spool entry Python would read differently (nv). | broken data | unlikely (not verified) | skip and log | S | col_tail_spool.go |
| col_tail_util.go:34, 40, 46, 52, 56, 62, 72, 91, 99, 104, 112, 129, 144, 155, 167, 294 | Tail helpers: number or time conversions Python would do differently; an unusual integer env value (294). | broken data | unlikely (not verified) | skip and log | S | col_tail_util.go |
| col_tail_verbosity.go:176, 210, 700, 765, 779, 806, 914, 996 | Verbosity scoring: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | col_tail_verbosity.go |
| col_tstream_windows.go:83, 127, 213, 219, 231, 401, 552, 558, 563, 630, 634, 667 | Indexed transcript stream (transcripts over 96 MB): JSON nested too deep (401), index read problems (552-563), other refusals. | rare input | unlikely (not verified) | skip and log | S | col_tstream_windows.go |
| col_api.go:193-228 | Unported-step defaults (`colFail("unported_*")`). Every one is replaced by the ported step at init. | missing feature | never (all defaults are overwritten at init, independent of user data) | clear error | S | col_api.go |
| col_run.go:155-188 | A fallbackErr, a Go runtime panic or a raw `panic(err)` (39 sites, e.g. col_agg 11, col_loop 17) is re-panicked: exit 2. This is a crash, not exit 75. | rare input | unlikely | clear error (recover, log, exit non-zero) | S | col_run.go |
| col_main.go:77-80 | newColEnvLive fails (plugin root, Claude home or snapshot dir unresolved): exit 75. | rare input | unlikely | clear error | S | col_main.go, col_ctx.go |

## 3. trends.db

| file:line | trigger in plain words | type (missing feature / broken data / rare input) | can it happen on a normal Windows PC (likely / unlikely / never) | proposed handling (port / skip and log / clear error) | size (S/M/L) | Go files a fix would edit |
|---|---|---|---|---|---|---|
| db_trends_windows.go:129, 140, 220 | First run, or trends.db has no rows in the window: the trends unit parses every transcript itself (dbTrendsFromJSONL → colParseSession). Any live transcript hits the projection hand-off (col_parse.go:116) and the whole dashboard build hands off. | rare input | likely | port (same compute fix as the collect row). **Done 76ee641f** | M | compute.go, main.go, col_parse.go |
| col_loop.go:547, 627, 650, 678; col_run.go:93, 99, 102; col_bf.go:59, 157, 246; col_claims_py.go:158; col_schema.go:222, 291, 297, 334, 562; col_schema_exec.go:140; col_schema_views.go:162 (and the colMust sites) | trends.db returns an error other than locked/busy: disk I/O error or cannot open (an antivirus holding the -wal or -journal file), disk full, a corrupt file, read-only. Locked/busy is a quiet defer and **not** a hand-off. | rare input | unlikely | skip and log (treat I/O errors like busy: retry next run) | S | col_run.go, col_api.go |
| db_counted.go:283-297 (295) | **left after ae524569** (`trendsInitClass` now tells "Python raises too" from "unsure"; the callers, mostly dsh_*.go, each sit in a different except of their own and were being edited by another session). The dashboard's `_init_trends_db()`: trendsReady (native create or migrate, col_schema_ready.go) fails, `c.Env` is nil, or the env's trends path differs from the build's. | rare input | unlikely (not verified) | clear error | S | db_counted.go, col_schema_ready.go |
| db_ctx.go:115 → db_coach_history_windows.go:298; db_counted.go:115; db_sv_core_windows.go:172; rp_trends_windows.go:295 | trends.db exists but cannot be opened read-only (antivirus lock, permissions), or does not exist yet for a unit that does not check first (unit order on a first run not verified). | rare input | unlikely (not verified) | skip and log (render the section empty, as Python does without data) | S | db_ctx.go, db_coach_history_windows.go, db_sv_core_windows.go, rp_trends_windows.go |
| db_counted.go:100 | The trends.db path exists but is not a regular file. | rare input | unlikely | clear error | S | db_counted.go |
| db_trends_windows.go:199, 208, 225, 229, 232, 319 | Trends upkeep write during a dashboard build fails. Inside the build even locked/busy hands off, because dbTrendsGuard converts any colDBError. Collect defers the same error quietly. | rare input | unlikely | skip and log (match collect's quiet defer) | S | db_trends_windows.go |
| db_trends_windows.go:440 | `git log` output for the dashboard's commit list contains non-ASCII bytes, e.g. a skill under `~/.claude/skills` that is a git clone with an accented or Cyrillic commit message in the window. Repos under projects are never found on Windows, because the decoded folder name is not a real path. | rare input | unlikely | port (decode as Python would with the ANSI code page, or UTF-8). **Done 7029b576** (strict UTF-8, as Python's UTF-8 mode; invalid bytes raise UnicodeDecodeError into the unit's `except Exception`) | S | db_trends_windows.go |
| db_trends_windows.go:458 | dbTrendsPathStr gets a UNC path (a project on a network share). Callers: db_trends_fcc_windows.go:487, db_trends_query_windows.go:677, db_trends_setup_windows.go:549. | rare input | unlikely | port. **Done 7029b576** (\\server\share\...; device paths and a UNC path without server or share still hand off) | S | db_trends_windows.go |
| db_trends_windows.go:44, 489, 506, 540, 559, 570 | A stored value of an unexpected type: a blob column, a non-str session key, arithmetic on text, a JSON blob, unsure JSON. | broken data | unlikely | skip and log | S | db_trends_windows.go |
| db_trends_fcc_windows.go:41, 128, 358, 483 | First-call context: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | db_trends_fcc_windows.go |
| db_trends_query_windows.go:91, 195, 202, 593, 598, 608, 623, 628, 637, 666, 679, 784, 790, 901, 1056 | Trends query: unexpected values, e.g. model_usage not a number (901). | broken data | unlikely (not verified) | skip and log | S | db_trends_query_windows.go |
| db_trends_setup_windows.go:119, 434, 545, 750 | Setup steps: unexpected values (nv). The caller at db_trends_windows.go:122 already swallows its errors the way Python does, so these may not escape. | broken data | unlikely (not verified) | skip and log | S | db_trends_setup_windows.go |
| col_schema.go:276 | The snapshot dir cannot be created before trends.db. | rare input | unlikely | clear error | S | col_schema.go |
| col_schema.go:500, 634, 699 | Schema migration meets an unexpected value (nv). | broken data | unlikely (not verified) | skip and log | S | col_schema.go |
| col_schema_activity.go:274, 283, 405, 411 | Activity-basis migration: our own archive state file has non-ASCII bytes (405; our JSON is ASCII-escaped) or unsure JSON (411); other unexpected values. | broken data | unlikely | skip and log | S | col_schema_activity.go |
| col_schema_backfill.go:31, 48, 96, 149, 214, 222, 294, 370, 420, 429, 437 | Schema backfill: unexpected values. 31 is the "reported backfill parse" hook, which may be unwired (nv). | broken data | unlikely (not verified) | skip and log | S | col_schema_backfill.go |
| fl_retention_windows.go:172-180 | Opt-in trends pruning (TOKEN_OPTIMIZER_TRENDS_RETENTION_DAYS set) is queued to Python when the env value or local time is unsure. A failed prune (196, 202-225) is swallowed like Python, so it is **not** a hand-off. | rare input | unlikely | port. **Done 82fc3ed6, bc418039** | S | fl_retention_windows.go |

## 4. Dashboard build

| file:line | trigger in plain words | type (missing feature / broken data / rare input) | can it happen on a normal Windows PC (likely / unlikely / never) | proposed handling (port / skip and log / clear error) | size (S/M/L) | Go files a fix would edit |
|---|---|---|---|---|---|---|
| db_coach_windows.go:691 | The coach parses RecentFiles[0], the newest transcript, which is usually the running session. A projection hand-off (col_parse.go:116) goes through dbCoachGuard to ptQFail, and the whole build hands off. | rare input | likely | port (same compute fix). **Done 76ee641f** | M | compute.go, main.go, col_parse.go |
| db_turns_windows.go:104; db_cache_ttl_windows.go:101; db_detect_sessions_windows.go:72; db_coach_costs_windows.go, db_sv_route_ba_windows.go, db_sv_route_wact_windows.go (through colParseSession) | Other units that read recent transcripts (per-turn preload ≤8 MB in the last 7 days, cache TTL, session detection, coach costs, route analysis) hit the same projection hand-off when another session is writing. | rare input | likely | port (same compute fix). **Done 76ee641f** (the dmTurns callers in db_turns, db_cache_ttl and db_detect_sessions now call col_parse.go's colTurns) | M | compute.go, main.go, col_parse.go, dm_conversation_windows.go |
| db_build.go:128; db_model.go:64-76; dsh_cli_windows.go:289-291 | dbVersion fails: the plugin root is unknown or plugin.json has no version. The Python deletion must keep `.claude-plugin/plugin.json` and `skills/token-optimizer/pricing/prices.json`. | rare input | unlikely | clear error | S | db_model.go |
| db_build.go:103-104; dsh_cli_windows.go:263-264; db_ctx.go:148, 150 | A unit or model key is not registered, or there is a dependency cycle. | missing feature | never (static registry: the same result on every run of a given build, not driven by user data) | clear error | S | db_core.go, db_ctx.go |
| db_ctx.go:58, 62, 66, 70; db_cli.go:42; dsh_cli_windows.go:184, 187 | dbNewCtx fails: the plugin root, Claude dir or snapshot dir cannot be resolved. | rare input | unlikely | clear error | S | db_ctx.go, dsh_cli_windows.go |
| db_ctx.go:160, 162, 182, 188 | A unit's output check fails (nv). | broken data | unlikely (not verified) | clear error | S | db_ctx.go |
| db_ctx.go:165-167; db_build.go:152-153 | "Hook budget spent". | rare input | never (`c.Deadline` is never set by any caller) | clear error | S | db_ctx.go, db_build.go |
| db_render.go:78, 82 | The template cannot be loaded or split. | broken data | never (the template is embedded in the binary) | clear error | S | db_render.go |
| db_clock.go:24; dsh_cli_windows.go:177 | The test clock env var (dbNowEnv) is set to a bad value. | rare input | unlikely | clear error | S | db_clock.go |
| db_coach_windows.go:175, 504; db_sv_core_summary_windows.go:387; db_detect_run.go:399; db_small_memory.go:219; db_plan_windows.go:564 | Case mapping (lower, upper, title) of non-ASCII text where Python and Go differ. Some sites only refuse U+0130 or similar; others not checked. | rare input | unlikely (not verified) | port | M | db_coach_windows.go, db_sv_core_summary_windows.go, db_detect_run.go, db_small_memory.go, db_plan_windows.go, pyre.go. **Partly done 7029b576** (db_coach:504 only; see Wave 2). **db_detect_run:399, db_small_memory:219, db_plan:564 done 2294c3f0** (pyLower) |
| db_sbar_payload_windows.go:969, 1009 | `toidx status-bar` exits 75 when dbNewCtx fails (969) or a unit panics (1009). The background refresh goroutine recovers silently (1038), so that path is **not** a hand-off. | missing feature | unlikely | clear error | S | db_sbar_payload_windows.go |
| db_counted.go:108 | The window is over 700000 days (an absurd `--days`). | rare input | unlikely | clear error | S | db_counted.go |
| db_pricing_core.go:727 | The model-routing block gets nil trends: no trends data at all (fresh install with no transcript in the window). Python would collect the trends itself. | rare input | unlikely | port. **Done 7029b576** (the only caller passes the collected trends; nil means none) | S | db_pricing_core.go |
| db_cache_keepwarm.go:242, 296, 321, 328, 567, 581, 591, 619 | Keep-warm cache: unexpected values, e.g. ping model not a str (581). | broken data | unlikely (not verified) | skip and log | S | db_cache_keepwarm.go |
| db_cache_ttl_windows.go:108, 114, 173, 180, 232, 238 | Cache TTL: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_cache_ttl_windows.go |
| db_cache_windows.go:158, 172 | Cache unit: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_cache_windows.go |
| db_coach_costs_windows.go:308, 386, 408 | Coach costs: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_coach_costs_windows.go |
| db_coach_history_windows.go:25, 30, 60, 178, 301, 314, 322 | Coach history: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_coach_history_windows.go |
| db_coach_windows.go:59, 112, 120, 124, 136, 145, 153, 203, 250, 270, 278, 321, 437, 469, 641, 648, 709 | Coach: unexpected values, e.g. model_usage or model mix not a dict (203, 437). | broken data | unlikely (not verified) | skip and log | S | db_coach_windows.go |
| db_counted.go:167, 203, 217, 242, 313, 328, 337, 362, 381, 425, 436, 510 | Counted summary: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_counted.go |
| db_counted_rollup.go:161, 168, 312, 328, 332, 433, 484 | Counted rollup: unexpected values, e.g. oneshot pricing not a dict (484). | broken data | unlikely (not verified) | skip and log | S | db_counted_rollup.go |
| db_detect_cache.go:62, 71, 169, 183, 206, 210, 243, 282, 330 | Detect cache: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_detect_cache.go |
| db_detect_run.go:97, 114, 139, 178, 196, 225, 229, 243, 303, 312, 350, 358, 459, 468 | Detector run: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_detect_run.go |
| db_detect_session.go:33, 120, 189, 223, 230, 236, 249, 264 | Per-session detectors: unexpected values, e.g. weak-model input not a number (189). | broken data | unlikely (not verified) | skip and log | S | db_detect_session.go |
| db_detect_sessions_windows.go:63, 80, 94, 103, 110, 119 | Session list for detectors: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_detect_sessions_windows.go |
| db_detect_transcript.go:409, 425, 518, 558, 633, 665 | Transcript detectors: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_detect_transcript.go |
| db_effect_windows.go:94, 136, 171, 181, 192, 234, 259, 265, 663, 691, 697, 805, 811, 858, 876, 886, 960, 966, 982, 1152 | Effect unit: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_effect_windows.go |
| db_gap_keepwarm_windows.go:67, 69, 71 | Gap keep-warm: probably its unit guard (nv). | broken data | unlikely (not verified) | skip and log | S | db_gap_keepwarm_windows.go |
| db_gap_lean_score_windows.go:71, 95, 195, 209, 227, 293, 332, 379, 463, 653 | Lean score: unexpected values, e.g. a model that is not a str (332). | broken data | unlikely (not verified) | skip and log | S | db_gap_lean_score_windows.go |
| db_gap_lean_windows.go:73, 95, 162, 171, 175, 186, 189, 245, 286, 296, 308, 318, 374, 391, 539, 546, 613 | Lean gap: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_gap_lean_windows.go |
| db_gap_refresh_hooks_windows.go:112, 116, 125 | Refresh hooks gap: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_gap_refresh_hooks_windows.go |
| db_gap_refresh_next_windows.go:152 | Refresh-next gap: unexpected value. | broken data | unlikely (not verified) | skip and log | S | db_gap_refresh_next_windows.go |
| db_health_windows.go:47, 205, 211, 260, 421, 448, 457, 501, 528 | Health unit: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_health_windows.go |
| db_history.go:57, 116 | Dashboard history file: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_history.go |
| db_hooks.go:45, 98, 105, 121, 189, 231, 235, 264, 272, 277, 281, 290, 294, 305, 316, 321 | Hooks inventory (settings.json hook entries): unexpected shapes. | broken data | unlikely (not verified) | skip and log | S | db_hooks.go |
| db_manage_windows.go:30, 46, 61, 66 | Manage data (skills and MCP inventory): unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_manage_windows.go |
| db_model.go:208, 247 | Model assembly: a path value that is not a string (247). | broken data | unlikely (not verified) | skip and log | S | db_model.go |
| db_plan_audits_windows.go:76, 91, 326, 533, 538, 1021, 1192, 1207, 1264, 1272 | Plan audits: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_plan_audits_windows.go |
| db_plan_windows.go:30, 62, 74, 78, 81, 103, 109, 119, 169, 179, 321, 326, 366, 378, 398, 426, 440 | Plan unit: unexpected values, e.g. model mix not a dict (326). | broken data | unlikely (not verified) | skip and log | S | db_plan_windows.go |
| db_pricing_core.go:158, 368, 379, 576, 580, 626, 667, 761, 792, 801, 834, 838, 854 | Pricing core: int() of non-finite, blob or unusual str; a generation tie or number; model_usage not text, unsure or not a dict; NaN in the routing mix. | broken data | unlikely (not verified) | skip and log | S | db_pricing_core.go |
| db_pricing_db.go:82, 103, 109, 249, 254, 261, 370, 393, 411, 438, 458, 753, 761, 765 | Pricing DB rows: not text, a blob, unsure JSON, a null reprice key or day, a date overflow, a NUL in a path, unusual shapes. | broken data | unlikely (not verified) | skip and log | S | db_pricing_db.go |
| db_pricing_ttl.go:24, 217, 221, 225 | TTL pricing: turn model or timestamp not a str, or the wrong shape or range. | broken data | unlikely (not verified) | skip and log | S | db_pricing_ttl.go |
| db_runway_counted_windows.go:175 | Runway counted: unexpected value. | broken data | unlikely (not verified) | skip and log | S | db_runway_counted_windows.go |
| db_runway_ledger_windows.go:42, 54, 69, 73, 187, 236, 250, 330, 384, 509, 536 | Runway ledger: unexpected values, e.g. a usage key that would replace the model (536). | broken data | unlikely (not verified) | skip and log | S | db_runway_ledger_windows.go |
| db_runway_windows.go:94, 167, 206, 224, 232, 337, 388, 463, 522, 661 | Runway: unexpected values, e.g. routing models not a list (522). | broken data | unlikely (not verified) | skip and log | S | db_runway_windows.go |
| db_sbar_payload_windows.go:176, 181, 188, 838 | Status-bar payload: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sbar_payload_windows.go |
| db_sbar_savings_windows.go:73, 85, 133, 142, 146, 154, 167, 425, 457, 469, 473, 476, 498, 505, 522 | Status-bar savings: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sbar_savings_windows.go |
| db_small.go:89, 96, 115, 135, 139, 273, 303 | Small units: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_small.go |
| db_small_feature.go:174, 223, 352, 400 | Feature flags unit: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_small_feature.go |
| db_small_holdout.go:156, 172, 189, 194, 198, 278, 409 | Holdout unit: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_small_holdout.go |
| db_small_memory.go:132, 141, 165, 185, 189 | Memory unit: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_small_memory.go |
| db_small_ttl_windows.go:57 | TTL unit: unexpected value. | broken data | unlikely (not verified) | skip and log | S | db_small_ttl_windows.go |
| db_snap_windows.go:32, 50 | Snapshot unit: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_snap_windows.go |
| db_sv_core_compress_windows.go:77, 114, 169, 244, 291, 316, 325, 402, 439 | Savings, compression: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_core_compress_windows.go |
| db_sv_core_extra_windows.go:59, 361, 382, 395, 403, 419, 426, 458, 469, 485 | Savings extras: unexpected values. 59 is a warning text built with pyReprStr for an invalid env value. | broken data | unlikely (not verified) | skip and log | S | db_sv_core_extra_windows.go |
| db_sv_core_summary_windows.go:126, 154, 158, 166, 179, 343 | Savings summary: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_core_summary_windows.go |
| db_sv_core_windows.go:151, 181, 192, 212, 229, 248 | Savings core: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_core_windows.go |
| db_sv_est_cohort_windows.go:86, 131, 139, 223, 232, 236, 461, 468 | Estimates, cohort: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_est_cohort_windows.go |
| db_sv_est_cold_resolve_windows.go:62, 162, 258, 265 | Estimates, cold resolve: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_est_cold_resolve_windows.go |
| db_sv_est_cold_windows.go:59, 116, 130, 177, 199, 236, 256, 263, 403, 410 | Estimates, cold start: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_est_cold_windows.go |
| db_sv_est_keepwarm_windows.go:171 | Estimates, keep-warm: unexpected value. | broken data | unlikely (not verified) | skip and log | S | db_sv_est_keepwarm_windows.go |
| db_sv_est_nudge_windows.go:71, 121, 125, 304, 357, 359, 367, 390, 396 | Estimates, nudges: unexpected values, e.g. model type (304). | broken data | unlikely (not verified) | skip and log | S | db_sv_est_nudge_windows.go |
| db_sv_est_windows.go:187, 192, 204, 287, 330, 363, 399, 406, 413, 429, 433, 440, 446, 452, 467, 567 | Estimates: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_est_windows.go |
| db_sv_route_ba_windows.go:178, 194, 736, 1133 | Route before/after: unexpected values, e.g. model shares not a dict (736). | broken data | unlikely (not verified) | skip and log | S | db_sv_route_ba_windows.go |
| db_sv_route_wact_windows.go:90, 101, 142 | Route, weighted activity: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_route_wact_windows.go |
| db_sv_route_windows.go:160, 1148, 1311, 1520, 1549, 1676, 1746 | Routing savings: unexpected values, e.g. model not a str (1676). | broken data | unlikely (not verified) | skip and log | S | db_sv_route_windows.go |
| db_sv_route_wp_windows.go:73, 146, 691, 700, 903 | Route, weighted pricing: unexpected values (73 passes a computed reason). | broken data | unlikely (not verified) | skip and log | S | db_sv_route_wp_windows.go |
| db_sv_story_capacity_windows.go:54, 171, 193 | Story, capacity: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_story_capacity_windows.go |
| db_sv_story_close_windows.go:71, 206, 235, 238, 293, 302, 364, 377, 456, 515, 525, 632, 732, 775, 780, 843, 870, 909, 914, 947, 953, 1011, 1025, 1030, 1034, 1073, 1086, 1102, 1112, 1120 | Story, daily closes: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_story_close_windows.go |
| db_sv_story_install_windows.go:75, 101, 232, 285, 312, 418, 427, 502, 523, 528 | Story, install: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_story_install_windows.go |
| db_sv_story_trend_windows.go:148, 154, 191, 213 | Story, trend: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_story_trend_windows.go |
| db_sv_story_windows.go:130, 142, 155, 161, 167, 317, 343, 434, 455, 482 | Savings story: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_story_windows.go |
| db_sv_struct_setup_windows.go:40, 84, 183, 248, 342, 345, 372, 450, 460, 558, 564, 568, 581, 595, 600, 610, 691, 730 | Structural savings, setup: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_struct_setup_windows.go |
| db_sv_struct_value_windows.go:62, 81, 93, 206, 213, 243, 326, 332, 353, 381, 513, 518, 684, 693, 749, 858 | Structural savings, value: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_struct_value_windows.go |
| db_sv_struct_windows.go:130, 143, 224, 383, 575, 586, 597, 708 | Structural savings: unexpected values. | broken data | unlikely (not verified) | skip and log | S | db_sv_struct_windows.go |
| db_turns_windows.go:53, 66, 80, 90, 97, 123 | Turn preload: unexpected values, or an invalid env value in a warning built with pyReprStr (123). | broken data | unlikely (not verified) | skip and log | S | db_turns_windows.go |

## 5. Dashboard serve

| file:line | trigger in plain words | type (missing feature / broken data / rare input) | can it happen on a normal Windows PC (likely / unlikely / never) | proposed handling (port / skip and log / clear error) | size (S/M/L) | Go files a fix would edit |
|---|---|---|---|---|---|---|
| dsh_serve_windows.go:597-613 | Per-turn breakdown of a running session: dmTurns hits the projection hand-off and the server answers 500 "Failed to load per-turn breakdown". No Python retry, but Python would answer, so this degradation does not exist in Python. | rare input | likely | port (same compute fix). **Done 76ee641f** (dsh_serve's per-turn lookup calls colTurns) | M | compute.go, main.go, dm_conversation_windows.go, dsh_serve_windows.go |
| dsh_serve_windows.go:331-347 | Live savings: any unsure value gives HTTP 500 `{"ok": false}` with no retry. Python answers. | broken data | unlikely (not verified) | port | S | dsh_serve_windows.go |
| dsh_cli_windows.go:136, 145, 162 | `--port` or `--days` values that Python's int() reads differently (underscores, spaces, Unicode digits). | rare input | unlikely | clear error | S | dsh_cli_windows.go |
| dsh_cli_windows.go:410, 569 | Hook budget (410) or self-heal max seconds (569): the env value is unusual. | rare input | unlikely | clear error | S | dsh_cli_windows.go |
| dsh_cli_windows.go:313 | The non-quiet "Remote:" hint calls ssMeasurePy before checking that measure.py is gone (314). It calls ptQFail("measure_py_resolve") only if the path cannot be resolved. | rare input | unlikely | port (build the toidx hint first). **Done 7029b576** | S | dsh_cli_windows.go |
| dsh_audit_windows.go:36, 73, 117, 123, 126, 201 | Coordinated serve path: a hand-off reason is returned (36, 73), or dshFallback wraps a build error (117-201) (nv). | rare input | unlikely (not verified) | clear error | S | dsh_audit_windows.go |
| dsh_audit_windows.go:131 | The coordinator's expected file is missing (`dsh_coord_missing_`) (nv). | rare input | unlikely (not verified) | skip and log | S | dsh_audit_windows.go |
| dsh_audit_windows.go:157 | The coordinator's savings payload has an unexpected shape. | broken data | unlikely (not verified) | skip and log | S | dsh_audit_windows.go |
| dsh_lean_carry_windows.go:36, 138, 166, 211, 216 | Lean carry-over: a blob column (36), tokens out of range (138, 211), unsure JSON (166), infinite pre-tokens (216). | broken data | unlikely | skip and log | S | dsh_lean_carry_windows.go |

## 6. Reports

| file:line | trigger in plain words | type (missing feature / broken data / rare input) | can it happen on a normal Windows PC (likely / unlikely / never) | proposed handling (port / skip and log / clear error) | size (S/M/L) | Go files a fix would edit |
|---|---|---|---|---|---|---|
| rp_kwreplay_windows.go:354 | Keep-warm replay reads recent transcripts. A running session's transcript hits the projection hand-off. | rare input | likely | port (same compute fix). **Done 76ee641f** (rpKWTurns calls colTurns) | M | compute.go, main.go, rp_kwreplay_windows.go |
| rp_common_windows.go:43, 92 | Every report command recovers any panic and exits 75 with nothing printed (rpHandoff, line 21). After deletion the user gets empty output. Fed by the keep-warm replay row. | missing feature | likely | clear error (print the reason) | S | rp_common_windows.go |
| rp_common_windows.go:109, 118, 124, 137, 140, 149 | Report context: quality env (109), dashboard ctx (118, 124), hook ctx (137, 140) or the forwarded status (149) cannot be built. | rare input | unlikely | clear error | S | rp_common_windows.go |
| rp_common_windows.go:82 | `--context-size` reaches a report. | rare input | never (avGlobalArgs in main.go:470 strips it before any report runs) | clear error | S | rp_common_windows.go |
| **done 488a3f28, 75a899ae** rp_session_cost_windows.go:93, 1033; rp_savings_windows.go:191 | Case mapping of non-ASCII text: lower() of query text (93), a non-ASCII transcript name under a case-insensitive glob (1033; Claude Code folder names are ASCII), upper() of a non-ASCII letter (191). | rare input | unlikely (not verified) | port | S | rp_session_cost_windows.go, rp_savings_windows.go |
| rp_kwreplay_windows.go:62 | prices.json has no Sonnet card in the anthropic tier (an edited prices file). | broken data | unlikely | clear error | S | rp_kwreplay_windows.go |
| rp_kwreplay_windows.go:332, 361, 367, 516 | Keep-warm replay: unexpected values (nv). | broken data | unlikely (not verified) | skip and log | S | rp_kwreplay_windows.go |
| rp_autocompact_windows.go:132, 429, 440, 493, 518, 528, 547 | Autocompact report: unexpected values. | broken data | unlikely (not verified) | skip and log | S | rp_autocompact_windows.go |
| rp_fmt.go:56, 74, 83, 93, 98, 112, 139, 142, 158, 162, 169, 179, 238, 264, 297, 299, 307, 311, 331, 351, 365, 379, 402, 430, 433, 437 | Number and text formatting that Python would render differently (format specs, non-finite values, unusual types). | broken data | unlikely (not verified) | skip and log | S | rp_fmt.go |
| rp_keepwarm_windows.go:161, 207, 240 | Keep-warm report: unexpected values. | broken data | unlikely (not verified) | skip and log | S | rp_keepwarm_windows.go |
| rp_kwreport_windows.go:37, 42, 172, 203, 303, 339, 342, 391 | Keep-warm summary report: unexpected values. | broken data | unlikely (not verified) | skip and log | S | rp_kwreport_windows.go |
| rp_savings_text_windows.go:38, 67, 110, 278, 315, 332, 351, 578, 590 | Savings text: unexpected values, e.g. reread_pricing_note not a str (278). | broken data | unlikely (not verified) | skip and log | S | rp_savings_text_windows.go |
| rp_savings_windows.go:56, 84, 99, 121, 136, 146, 152, 156, 170, 179, 303, 409, 437, 508, 550 | Savings report: unexpected values, e.g. pricing_note not a str (409). | broken data | unlikely (not verified) | skip and log | S | rp_savings_windows.go |
| rp_session_cost_windows.go:81, 120, 132, 186, 203, 300, 314, 407, 561, 573, 768, 815, 828, 1085 | Session cost: unexpected values, e.g. model_usage value not a number (407). | broken data | unlikely (not verified) | skip and log | S | rp_session_cost_windows.go |
| rp_snapshot_windows.go:31, 42, 50, 81, 89, 92, 96, 110, 118, 149, 224, 385, 387, 398, 420, 435, 439, 448, 452, 456, 469, 472, 573, 626, 645 | Snapshot report: unexpected values. | broken data | unlikely (not verified) | skip and log | S | rp_snapshot_windows.go |
| rp_trends_windows.go:41, 67, 94, 173, 230, 306, 316, 326, 342, 408, 447, 572, 591 | Trends report: unexpected values (295 is in the trends.db section). | broken data | unlikely (not verified) | skip and log | S | rp_trends_windows.go |

## 7. Flush / daemon

| file:line | trigger in plain words | type (missing feature / broken data / rare input) | can it happen on a normal Windows PC (likely / unlikely / never) | proposed handling (port / skip and log / clear error) | size (S/M/L) | Go files a fix would edit |
|---|---|---|---|---|---|---|
| dm_conversation_windows.go:89, 124-127 | The daemon's `/api/session-turns` → `toidx conversation <stem> --json` for a running session: the projection changes three times and dmTurns returns !ok → exit 75 → runChild Python. | rare input | likely | port (same compute fix) | M | compute.go, main.go, dm_conversation_windows.go |
| dm_conversation_windows.go:63-64 | The text form (`conversation` without `--json`) and the current-session form (no session id) always hand off. Only manual CLI use reaches them. | missing feature | unlikely | port | M | dm_conversation_windows.go |
| dm_conversation_windows.go:76-78 | newColEnvLive fails. | rare input | unlikely | clear error | S | dm_conversation_windows.go |
| dm_conversation_windows.go:66-73, 97-98, 115-116, 130, 140-146, 163-164, 172-173, 176 | Other dmTurns failures: no cache root (97-98), an unparsable engine header (115-116), rounds exhausted (130), a large-transcript projection or index refusal (140-176). | rare input | unlikely | clear error | S | dm_conversation_windows.go |
| dm_manage_windows.go:40, 44, 48, 55, 62, 67 | api-manage: no plugin root or context: exit 75. | rare input | unlikely | clear error | S | dm_manage_windows.go |
| **Closed** (dmMove is avMove) dm_manage_windows.go:146 | Moving a skill between enabled and disabled across volumes (the skills dir on another drive) hands off. | rare input | unlikely | port (copy then delete) | S | dm_manage_windows.go |
| dm_manage_windows.go:285 | The MCP server map in settings is not an object. | broken data | unlikely | skip and log | S | dm_manage_windows.go |
| dm_v5_windows.go:62, 70; ss_config.go:48 | v5 toggle: context failure, or config.json is not valid UTF-8 (`config_not_utf8`, e.g. saved as ANSI with non-ASCII text). | rare input | unlikely | clear error | S | dm_v5_windows.go, ss_config.go |
| fl_steps_windows.go:36-54 (43), 97, 103 | Flush collect-block check is unsure → `pyNow("collect-block")` (nv). | rare input | unlikely (not verified) | port. **Done 9b9e48e4, 82fc3ed6** (a damaged attempt count is 0) | S | fl_steps_windows.go |
| fl_steps_windows.go:180-206 | Flush checkpoint step unsure → queued to Python (nv). | rare input | unlikely (not verified) | port | S | fl_steps_windows.go |
| fl_steps_windows.go:231-233, 244-246 | Flush quality-cache step (231-233) and events step (244-246) are queued to Python when unsure (nv). | rare input | unlikely (not verified) | port | S | fl_steps_windows.go |
| fl_steps_windows.go:259-267, 262, 285, 295, 312, 318, 321, 340, 350, 353, 358, 363, 370, 380 | Flush archives step: flArchivesSure raises ptQFail on anything it cannot judge, and the step is queued to Python (nv). | rare input | unlikely (not verified) | port | M | fl_steps_windows.go |
| fl_status_windows.go:22-31, 42-43 | hook-status.json is unsure JSON, so the flush "status" step runs in Python. | broken data | unlikely | port. **Done 82fc3ed6** | S | fl_status_windows.go |
| fl_main_windows.go:331 | flEnv cannot build the quality environment. | rare input | unlikely | clear error | S | fl_main_windows.go |

Also **not** hand-offs in this area:
- `flReclaimOrphans` (`fl_retention_windows.go:37-125`) gives up silently, as Python does.
- The native upgrade-drain spawn runs toidx itself (`col_bf_drain.go:411-423`).
- `colMeasureHint` already falls back to the toidx path when measure.py is gone (rp_pyfree.go).

---

## Shared helpers (coordinate changes with hooks and other measure commands)

**Hand-off types and raisers.** Every area converts to or recovers these:
- `ptQFail` / `ptQUnsure` and `avWhy` (pyn.go:33-39)
- `colFail` / `colHandoff` and `colDBFail` / `colDBError` (col_api.go)
- `fb` / `fallbackErr` (pyval.go:23-25)
- `errDbFallback` and `dbRecover` (db_build.go)
- `avExit` / `avNoPort` (av_handoff.go)
- The exit-75 constants `dmExitHandoff`, `colExitHandoff`, `dbExitFallback`, `rpHandoff`

Changing what a type means, e.g. making `colDBError` I/O errors defer, changes hooks and the other measure commands too.

**Python spawners.** One coordinated change can turn each into a clear error:
- `dmPythonCLI`, `dmCLIContext`, `dmCLICommand` (dm_cli_windows.go)
- `dmFindPython`, `resolveMeasurePy`, `runChild` / `pythonPlan` (dm_child.go)
- `dmDefaultMeasurePy` (dm_serve.go)
- `dshPythonChild` / `dshChild` (dsh_serve_windows.go)
- `colUpgradeDrainPython` / `colBfPythonDrainArgv` (col_bf_drain.go)
- `fdPython`, `fdConsolePython`, `exPython` / `exFallback` (ex_run.go)
- `stDetachedPython`
- the flush `py` / `pythonWorker` / `flWorkerArgv`
- `ssDashSpawnSelfheal` / `ssDmnMeasurePy`

The hooks area uses several of these as well.

**Plugin tree resolvers.** Deleting Python must not delete the files these look for:
- `exFindPluginRoot` looks for `skills/token-optimizer/pricing/prices.json`.
- `dbVersion` reads `plugin.json`.
- `rpMeasureCLI`, `rpPluginScript`, `rpScriptGone`, `rpToidxPath` (rp_pyfree.go)
- `ssMeasurePy` ("measure_py_resolve")

**Environment and paths:**
- `ptQualityEnvLive`, `ptLocalHost`, `ptSnapshotDir`, `ptPluginDataDir`, `ptClaudeHome`
- `newColEnvLive` / `colCtxFor` (the TZ checks live here and in col_tail_util / col_counted_*)

**trends.db:**
- `trendsReady` / `colEnsureTrendsReady` / `colInitTrendsDB` (col_schema_ready.go), `colEnsureCountedViews`
- `pyConnect` / `pyConnectRO`, `pyErr` / `isLockedOrBusy`
- `colSchExec`

**Transcript compute engine.** This is where root cause B lives:
- `computeOne` / `buildOne` / `computeSession` / `computeTurns` (compute.go, main.go)
- `colParseSession` / `colParseSessionWindow` / `colParseLarge` / `colProjectTemp` (col_parse.go)
- `dmTurns` / `dmTurnsLarge` (dm_conversation_windows.go)
- `colTSOpenIndexed` (col_tstream_windows.go)

`colParseSession` is also used by `av_apply_plan` and `mc_sc_payoff` (other measure commands). The engine is shared with the hooks.

**Text and JSON:**
- `redactCredentials` / `customRedactionInPlay` (redact.go), `ptRedactStatusSure` (pt_run.go)
- `pyUnicodeRisky` (pyre.go)
- `pyJSONLoads` / `errPyJSONUnsure`, `pyIntStr`, `pyParseFloatStr`, the `pyNum` ops, `pyReprStr` (pyn.go)
- `colReasonSlug`

**Other shared helpers:**
- `writeConfigFlag` (ss_config.go)
- `rgRecordHandOff` / `flLog`
- `stSpawnDetached`

**Reuse across areas:**
- The dashboard units (db_*) are reused by the reports (`rpDbCtx`) and by the status bar (`runStatusBar`, db_sbar_*).
- A change to a unit's guard or to `dbCtx.run` changes all three.

## Not covered

- I read `ss_eh_misc_dashboard_windows.go` (hooks area) only around the self-heal spawn. Other hooks-area spawns of measure.py belong to the hooks inventory. `ss_dmn2_template.go:810` embeds the Python daemon template, which spawns `measure.py conversation`.
- I summarised the fb() reasons inside compute.go, session.go and turns.go by kind rather than listing each line. They reach these areas only through the col_parse and dmTurns rows above.
- For most per-file "unexpected value" rows I read only the site list and the reason strings, not each code path. Hence "unlikely (not verified)".
- I did not check the dashboard unit order on a first run (does db_counted's init run before db_coach_history or db_sv_core open trends.db?). That row is marked not verified.

## Wave 2

"Port" rows that cannot be closed inside the col_* / db_* / dsh_* / rp_* / fl_* files. Each names the files and the change.

- **dm_child.go:38-43; dm_regen.go:151-154** (likely): register "dashboard" in `dmNativeChildren` so the background refresh runs `toidx dashboard --quiet` (same args as the Python child), keeping runChild's exit handling.
- **dm_post.go:351-371** (likely): the `/api/regenerate` dashboard child goes through the same registered native child (needs the dm_child.go entry above).
- **st_run.go:222-227; fl_main_windows.go; fl_spawn_windows.go** (likely): already in progress in another session's uncommitted changes (the worker accepts a missing `--python` / `--measure`, flWorkerArgv omits them, st_run.go passes "" when measure.py is gone). Not touched here. Its header comments in fl_main_windows.go ("5. dashboard: always Python") and fl_py_windows.go ("the collect, the dashboard ... run at once") are stale since the dashboard step went native; update them with that change.
- **ss_eh_misc_dashboard_windows.go:44, 130-135** (likely): ssDashSpawnSelfheal should spawn this binary (`os.Executable()` + `dashboard --quiet --days N --force`, as dshSpawnSelfheal in dsh_cli_windows.go does) instead of `c.interp measure.py`, and drop the ptQFail on a missing interpreter.
- **dm_conversation_windows.go:89, 124-127** (likely): make `dmTurns` return `colTurns(e, path)` (col_parse.go), which adds the snapshot read on the third change. That also fixes the other dmTurns callers outside these areas (av_apply_lanes_windows.go, mc_kwtick_book_windows.go).
- **dm_conversation_windows.go:63-64** (unlikely): the text table and the current-session form of `conversation` (daemon file).
- **dm_manage_windows.go:146** (unlikely): copy-then-delete for a skill moved across volumes (daemon file).
- **col_parse.go:453, 458** (unlikely): custom redaction closed 0ab3f0ea (no topic, fail closed). Python's status file for a failed custom load is still not written natively (redact_custom.go writes only loads that did not fail). The "unsure redaction" part (U+0130, invalid UTF-8) needs redact.go / pt_run.go (`ptRedactStatusSure`). Closed `6b16f093`, `c1e01313`.
- **Case mapping** (db_coach_windows.go:175, db_sv_core_summary_windows.go:387, db_detect_run.go:399, db_small_memory.go:219, db_plan_windows.go:564, rp_session_cost_windows.go:93, 1033, rp_savings_windows.go:191) (unlikely): needs a Python-exact `str.lower/upper/title` (full special casing: U+0130, final sigma, title-case digraphs) in pyre.go (and ssStructLower in ss_struct_io_windows.go); then the call sites drop their refusals. Only db_coach_windows.go:504 is closed here (a non-ASCII value can never lower to "false"). Later 2294c3f0 closed the lower() sites with pyLower (pyre.go): db_detect_run.go:399 (U+0130 and final sigma; Unicode newer than CPython's still hands off), db_small_memory.go:219, db_plan_windows.go:564. Left: the str.title() sites db_coach_windows.go:175 and db_sv_core_summary_windows.go:387 (dbCoachTitle), waiting for a Python-exact title() in pyre.go (titlecase mapping, special casing such as "ß" to "Ss", cased/uncased runs). Closed `23642b59` (pyTitle).
- **dsh_serve_windows.go:331-347** (unlikely): live savings answers 500 only when a savings/cache_health/runway unit hands off; it closes with those units' own rows (the shared skip-and-log rule), nothing to change in dsh_serve itself.
- **fl_steps_windows.go collect-block** (unlikely): closed for a backfill marker that cannot be stat'ed; still Python for an attempt count int() may read differently (non-ASCII digits, beyond int64: pyIntStr in pyn.go) and for a quality environment that cannot be built (ptQualityEnvLive).
- **fl_steps_windows.go checkpoint, quality-cache, events** (unlikely): every "unsure" comes from the shared quality engine (pt_quality_* compactCapture, cleanupQualityCache, rotateCheckpointEvents); they close there.
- **fl_steps_windows.go archives** (unlikely): flArchivesSure refuses exactly where ptCleanupOldArchives (pt_cleanup.go, shared) would delete something Python keeps. Closing it means changing pt_cleanup.go (junction session dirs, sanitized lease names, *.JSON case, manifest lines read differently), then dropping the matching checks.
- **fl_status_windows.go:22-31, 42-43** (unlikely): rewriting hook-status.json natively when pyJSONLoads is unsure would overwrite the other keys; needs pyJSONLoads (pyn.go) to read those values (or a raw-preserving splice).
- **fl_retention_windows.go:172-180** (unlikely): closed for a value int() rejects; still Python for a value int() may read differently (pyIntStr, pyn.go) and when TZ is set (cross-cutting, left on purpose).

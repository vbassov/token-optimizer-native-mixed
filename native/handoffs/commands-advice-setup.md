# Hand-offs to Python: advice, setup, desktop and cleanup commands

Second part of [commands.md](commands.md), which holds the cross-cutting cases.
Scope: `native/toidx` families `av_*`, `mc_*`, `dk_*`, `uc_*`, `pg_*`.
Paths are relative to `native/toidx/` (the `_windows.go` suffix is left out).
Line numbers are from the tree at `df47f625`.

Not rows (by decision):
- `mcFail` sites (exit 1 "[Token Optimizer] error" where Python itself raises a traceback), for example mc_checkpoint:387, mc_sc_core:198, mc_restore:296.
- Text built through `mcHint` / `ssDmnMeasureCLI` / `rpMeasureCLI` / `mcScCmd` / `rpScriptGone` (mc_recs:346-349, uc_doctor:64, 83, 291, 316, 336, 352, 463, 479, uc_drift:44, pg_purge:132, mc_hooksetup:520, 678, mc_restore:351). They print `python "<measure.py>"` while measure.py ships and the toidx command once it is gone.
- Recovers that reproduce a Python exception class rather than hand off: dk_mod_warm:467, 496 (`dkModNewArm` / `dkModRearm`), dk_kw_headless:926 (`dkKwSamePause`), pg_tree:227 (`pgReprPath` falls back to a plain quote).
- `pgQualityShapes` (pg_cleanup:33) holds the `python3 '<mp>' quality-cache` shape only to *recognise* old entries for removal.
- uc_route, pg_consent and uc_selftest have no hand-off site of their own. uc_selftest:63 spawns `toidx mod-action`, not Python. pg_consent only inherits the cross-cutting `mcWithContext` checks.

## Runner wrappers

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| av_common:24-60 (avRun), mc_checkpoint:66-90 (mcRun), mc_health:845-871 (mcWithContext; also archive-cleanup pg_archive:104-175, consent pg_consent:26), mc_sc_core:56-83 (mcScWith), mc_cleanup:383, mc_setup:53, mc_advice:734, dk_mod:86, dk_kw:127, dk_kw_consent:26, uc_manage:21-28 (ucRun), pg_cleanup:353-360, pg_purge:84-93, :192-194 | any value a per-site check below cannot judge, raised before the command printed or changed anything, becomes exit 75 with nothing printed | missing feature | unlikely | port the per-site cases below; keep the wrapper as a clear error | S | the wrapper files listed |

### quick

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| **done 3fe45b6c** av_quick:191, :207 | the report tells the user to run `python3 $MEASURE_PY memory-review` / `python3 $MEASURE_PY doctor` (hard-coded, not via mcHint) | missing feature | likely | port (build the line with mcHint / rpMeasureCLI) | S | av_quick_windows.go |
| av_common:73 | `measure_components` raised in a way the port does not reproduce (also reached by doctor and drift through `x.components()`) | rare input | unlikely | clear error | M | av_common_windows.go, ss_struct*.go |
| av_common:114, :146 | usage recommendation item not a dict; a measured value not an int | broken data | never | clear error | S | av_common_windows.go |
| av_quick:95, :227 | what the dashboard plan unit (`dbPlanProductFromFacade`) and coach units (`dbCoachRecollectTrends`, `dbCoachDict`) refuse | missing feature | unlikely | port (in the db unit) | M | av_quick_windows.go, db units |

### coach

Coach also calls `avDetcData` (av_coach:55) and `mcCompactAdviceCapped` (av_coach:90): the deterministic-candidates and compact-advice rows apply to it.

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| av_coach:108, :149 | compact advice window or a coach row is not a dict | broken data | never | clear error | S | av_coach_windows.go |
| av_coach:52 | what the dashboard coach units refuse (`dbCoachGenerate` under `dbCoachGuard`, `dbCoachRecollectTrends`, `dbCoachMust` / `dbCoachNum`) | missing feature | unlikely | port (in the db unit) | M | av_coach_windows.go, db units |

### deterministic-candidates

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| **done 8734c843** av_detc_scan:316-317 | a transcript in the scan window is larger than 96 MiB (`largeBytes`); also hits coach | missing feature | likely | port (stream the file line by line) | M | av_detc_scan_windows.go |
| av_detc_scan:235, :242 | a transcript line whose `json.loads` result the port cannot reproduce (very deep nesting, lone surrogates masking cannot fix) | rare input | unlikely | skip and log (skip the line) | M | av_detc_scan_windows.go |
| av_detc_scan:421, :428, :463 | lone surrogate in advisor usage, model name or tool call | rare input | unlikely | skip and log | S | av_detc_scan_windows.go |
| av_detc_scan:496 | `tool_use_id` of an unhashable type (list / dict) | broken data | never | skip and log | S | av_detc_scan_windows.go |
| av_detc_norm:115, :160, :202 | a static regex not translated; command-syntax engine unavailable; scrub regex fails to compile | missing feature | never | clear error | S | av_detc_norm_windows.go |
| **done 8734c843** (final sigma; newer-Unicode text still hands off) av_detc_norm:143 | command text whose lower-casing differs between Python and Go (Greek final sigma, other case-risky Unicode) | rare input | unlikely | port (Python `str.lower` table) | S | av_detc_norm_windows.go |
| av_detc_norm:334, :345, :377 | regex match / finditer / search hits the engine limit on a long command | rare input | unlikely | skip and log | M | av_detc_norm_windows.go |
| av_detc_norm:606 | redaction of a command text cannot be reproduced | rare input | unlikely | skip and log | M | av_detc_norm_windows.go, redact*.go |
| av_detc:163, :179 | `--days` / `--budget` / `--max-sessions` value that `int()` / `float()` would parse in a way the port does not judge (Unicode digits, underscores) | rare input | never | clear error | S | av_detc_windows.go |
| av_detc:197, :204, :208, :275, :280, :285, :289, :515, :551 | result shapes, unexpected types, NaN `saved_at`, all in data the port builds itself | broken data | never | clear error | S | av_detc_windows.go |
| av_detc:456 | cached candidates JSON the port cannot reproduce | broken data | unlikely | skip and log (rebuild the cache) | S | av_detc_windows.go |

### apply-safe

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| av_apply:59-66, :73-93 | any hand-off after the first write turns into an item "RuntimeError" / "apply-safe failed" and exit 1, where Python finishes the item | missing feature | unlikely | port the underlying cases | M | av_apply_windows.go |
| av_apply:337, :344 | receipts file not UTF-8; a receipt line whose JSON the port cannot judge | broken data | unlikely | skip and log | S | av_apply_windows.go |
| av_apply:395 | no random source for the receipt id | missing feature | never | clear error | S | av_apply_windows.go |
| av_apply:868 | skill name containing `:` (fails the item after the write) | rare input | never | clear error | S | av_apply_windows.go |
| **done 3fe45b6c** av_apply:898, :956 | skill archive / restore must move across volumes (skills or `_backups` on another drive or behind a junction); item fails as RuntimeError | missing feature | unlikely | port (copy then delete) | S | av_apply_windows.go |
| av_apply:1121, :1128, :1136, :1192, :1203, :1207, :1213, :1237, :1252 | malformed receipt shapes on `--undo` | broken data | never | clear error | S | av_apply_windows.go |
| av_apply:1320 | current settings `mcpServers` not a dict on undo | broken data | unlikely | clear error | S | av_apply_windows.go |
| av_apply_plan:68, :86, :157, :504, :515, :675, :739 | `int()` of a string or huge float; model / alias / plugin skill name not a string; plan item shapes | broken data | never | clear error | S | av_apply_plan_windows.go |
| av_apply_plan:209, :215, :226, :233, :435, :442 | trends.db `session_log` usage / calls or `daily_metrics_json` stored as a blob or as JSON the port cannot judge | broken data | unlikely | skip and log | S | av_apply_plan_windows.go |
| **done 3fe45b6c** av_apply_plan:393 | MCP server name with non-ASCII characters | rare input | unlikely | port | S | av_apply_plan_windows.go |
| av_apply_plan:416 | `_collect_management_data` (`dmManageData`) refuses | missing feature | unlikely | port | M | av_apply_plan_windows.go, dm_manage_windows.go |
| av_apply_plan:545 | skills directory cannot be listed (permission denied) | rare input | unlikely | skip and log | S | av_apply_plan_windows.go |
| **partly 3fe45b6c** (naive done; odd offsets still hand off) av_apply_lanes:70 | transcript timestamp of a shape the port does not judge (naive, odd offset) | rare input | unlikely | port | S | av_apply_lanes_windows.go |
| **done** (dmTurns is colTurns; only an engine bug is left) av_apply_lanes:96; mc_kwtick_book:299 | `parse_session_turns` not answered natively (`dmTurns` ok=false: no CacheRoot, compute header unparseable, reasons exhausted) | missing feature | unlikely | port | M | dm_conversation_windows.go, av_apply_lanes_windows.go, mc_kwtick_book_windows.go |
| **done 1d252dcd** (colCtdWalk reads a transcript over 96 MiB through the transcript index, colTSOpenIndexed; neither caller checks the size first) av_apply_lanes:165; dk_mod_fresh:145 | `colCtdWalk` hands off on a transcript over 96 MiB | missing feature | likely | port (stream large transcripts) | M | col_counted_scan.go |
| av_apply_lanes:100, :106, :132, :148, :221, :364, :455, :752 | value shapes (modelSettings entry not a dict and similar) | broken data | never | clear error | S | av_apply_lanes_windows.go |
| **done 3fe45b6c** av_apply_lanes:266 | `CLAUDE_CODE_AUTO_COMPACT_WINDOW` set in settings.json `env` | missing feature | unlikely | port | S | av_apply_lanes_windows.go |
| **done 3fe45b6c** av_apply_lanes:380, :543, :848; av_apply_plan:625; av_apply:104, :190 | undo / usage text hard-codes `measure.py apply-safe --undo`, `measure.py cold-guard set warn`, `measure.py keepwarm-decide set off`, `measure.py apply-safe` | missing feature | likely | port (mcHint) | S | av_apply_lanes_windows.go, av_apply_plan_windows.go, av_apply_windows.go |
| av_apply_plan:159, :257, :490; av_apply_lanes:528, :606, :680-687, :746, :754 | what the dashboard pricing, runway, plan, savings-core, cache-ledger and cache-ping units refuse | missing feature | unlikely | port (in the db unit) | M | db units |

### next

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| av_next:53, :169, :203, :251, :260 | next-report file, dashboard.html embedded data or summary / plan stamps hold JSON the port cannot judge | broken data | unlikely | skip and log | S | av_next_windows.go |
| av_next:312, :366, :375, :403, :469, :479, :485, :761, :765 | shapes, pid parse, counted headline shapes | broken data | never | clear error | S | av_next_windows.go |
| av_next:651 | what the dashboard savings-structural unit refuses | missing feature | unlikely | port (in the db unit) | M | db units |
| av_next:575-600 | in the background `next --refresh-cache` any hand-off (plan build, `dbSvCoreMerged`, `dbSvEstMerged`, `dbSvRouteMerged`, `dbSvCloseHeadline`, `dbGapRfPool`) becomes exit 1; next_report.json is never written and the user sees "being prepared" forever | missing feature | unlikely | skip and log (write an error report) | S | av_next_windows.go |
| **done 3fe45b6c** av_next:675, :704, :808 | text hard-codes `measure.py next` | missing feature | likely | port (mcHint) | S | av_next_windows.go |

### pilot-report

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| **done 3fe45b6c** av_pilot:30 | usage text names `python3 measure.py pilot-report` | missing feature | unlikely | port (mcHint) | S | av_pilot_windows.go |
| av_pilot:75, :92, :127, :131, :443, :536 | shapes or out-of-range values | broken data | never | clear error | S | av_pilot_windows.go |
| av_pilot:332 | dashboard context (`dbNewCtx`) fails | missing feature | unlikely | clear error | S | av_pilot_windows.go |
| av_pilot:348 | what the dashboard savings-closes / savings-story / savings-routing, `dbVersion`, `dbSvRouteInstallEvidence` units refuse | missing feature | unlikely | port (in the db unit) | M | db units |

### inject-routing / inject-coach / setup-coach-injection

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| av_inject:84; mc_cleanup:35, :44 | instruction file (CLAUDE.md) unreadable or not UTF-8 (for example saved as ANSI) | rare input | unlikely | clear error | S | av_inject_windows.go, mc_cleanup_windows.go |
| av_inject:78, :110; mc_cleanup:57 | instruction file not writable (locked, read-only) | rare input | unlikely | clear error | S | av_inject_windows.go, mc_cleanup_windows.go |
| av_inject:131, :146, :151 | trends shapes | broken data | never | clear error | S | av_inject_windows.go |
| **done 3fe45b6c** av_inject:48 | text written into CLAUDE.md says `Uninstall: measure.py setup-coach-injection --uninstall` | missing feature | likely | port (mcHint) | S | av_inject_windows.go |
| av_inject:117, :126 | what the dashboard coach (`dbCoachRecollectTrends`) and pricing routing (`dbPricingRoutingBlock`) units refuse | missing feature | unlikely | port (in the db unit) | M | db units |
| mc_cleanup:75-103 | a write fails after the first block removal: the remaining files are left; coach uninstall exits 1, routing ignores it | rare input | unlikely | skip and log | S | mc_cleanup_windows.go |

### plugin-cleanup

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_cleanup:143, :249, :253, :258 | installed_plugins.json or settings.json not UTF-8 / not an object; `enabledPlugins` not an object | broken data | unlikely | clear error | S | mc_cleanup_windows.go |
| mc_cleanup:151, :162, :170 | registry entry shapes | broken data | never | clear error | S | mc_cleanup_windows.go |
| mc_cleanup:182, :293 | a plugin directory cannot be listed | rare input | unlikely | skip and log | S | mc_cleanup_windows.go |
| **done 7e5eecfc** mc_cleanup:212, :222 | installPath / cache dir resolution not reproducible (junctions, long paths); also apply-safe via av_apply:748 | rare input | unlikely | port | M | mc_cleanup_windows.go |

### keepwarm-scheduler

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_cleanup:479, :511, :519, :526 | scheduler stamp JSON too deep, holds infinity or non-ASCII | broken data | never | clear error | S | mc_cleanup_windows.go |

### daemon-consent

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| **done 3fe45b6c** mc_setup:119 | text hard-codes `measure.py daemon-consent` | missing feature | likely | port (mcHint) | S | mc_setup_windows.go |

### setup-quality-bar

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_setup:153; uc_doctor:299 | quality bar state raises (`ssQBarInstalled`: statusLine / hooks not a dict, plugin hooks.json bad UTF-8) | broken data | unlikely | clear error | S | mc_setup_windows.go, uc_doctor_windows.go, ss_qbar.go |
| mc_setup:191, :199, :206, :213, :234 | settings shapes on `--uninstall` | broken data | unlikely | clear error | S | mc_setup_windows.go |
| **done 908228af** (script installs dropped, decision 4: a clear reason once measure.py is gone) mc_setup:286-288 | script (non-plugin) install: `ssQBarPlanInstall` writes a UserPromptSubmit hook `<python> <measure.py> quality-cache --quiet` into settings.json, or hands off (`qbar_unknown_interpreter`) when no Python is found | missing feature | unlikely | port (write a toidx command) | M | ss_qbar.go, mc_setup_windows.go |
| mc_setup:332 | config.json not UTF-8 | broken data | unlikely | clear error | S | mc_setup_windows.go |
| mc_setup:23-32 (used at :252, :344, :346); mc_hooksetup:371, :663 | `mcPastWrite`: a hand-off in a step after the settings write is swallowed (record, clear disabled flag) | missing feature | unlikely | skip and log | S | mc_setup_windows.go, mc_hooksetup_windows.go |

### setup-hook / check-hook

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_hooksetup:85 (also doctor uc_doctor:61) | `mcHookInstalled` meets a settings hook shape it cannot judge | broken data | unlikely | clear error | S | mc_hooksetup_windows.go |
| mc_hooksetup:223, :227 | settings.json unreadable, invalid JSON or not an object (Python prints the exception text) | broken data | unlikely | clear error | S | mc_hooksetup_windows.go |
| mc_hooksetup:293, :332 | hook entry shapes | broken data | never | clear error | S | mc_hooksetup_windows.go |
| **done 908228af** (as mc_setup:286) mc_hooksetup:286 | script install: `ssHHealHookCommand` writes `<python> measure.py session-end-flush`, or hands off when the interpreter is empty or not absolute | missing feature | unlikely | port (write a toidx command) | M | ss_hheal_fossil.go, mc_hooksetup_windows.go |

### setup-smart-compact

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| **done 7e5eecfc** mc_hooksetup:469-474, :502 | `mcCompactCommands` runs before the plugin check, `--status` included; with no Python found (`c.interp` empty) every call hands off on `qbar_unknown_interpreter` | missing feature | likely | port (build commands only for script installs, without Python) | S | mc_hooksetup_windows.go, ss_qbar.go |
| **done 7e5eecfc** mc_hooksetup:472 | script install writes `[ -r mp ] \|\| exit 0; <python> <mp> compact-capture ...` hooks | missing feature | unlikely | port (write a toidx command) | M | mc_hooksetup_windows.go |
| mc_hooksetup:409, :417, :427, :434, :445, :450, :550, :558, :574, :580 | settings or plugin hooks.json shapes | broken data | unlikely | clear error | S | mc_hooksetup_windows.go |
| mc_restore:396-407 | `mcReadInstallSettingsAfterWrite`: compactInstructions silently not written after the hook write | missing feature | unlikely | skip and log | S | mc_restore_windows.go |

### compact-capture / list-checkpoints / checkpoint-stats / resume-lean

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_checkpoint:124 | hook payload JSON the port cannot judge (deep nesting, surrogates) | rare input | unlikely | skip and log | S | mc_checkpoint_windows.go |
| mc_checkpoint:131, :211 | payload `transcript_path` / `session_id` not a string | broken data | never | clear error | S | mc_checkpoint_windows.go |
| mc_checkpoint:522, :531 | session_log columns not text or stored as blob | broken data | unlikely | skip and log | S | mc_checkpoint_windows.go |
| **done 3fe45b6c** mc_checkpoint:659-660 | text hard-codes `measure.py resume-lean` | missing feature | likely | port (mcHint) | S | mc_checkpoint_windows.go |

### compact-restore / continue-last / checkpoint-trigger / compact-instructions

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_restore:67, :182 | stdin payload JSON the port cannot judge | rare input | unlikely | skip and log | S | mc_restore_windows.go |
| mc_restore:41, :187, :196 | payload value is a container; milestone or session_id not a string | broken data | never | clear error | S | mc_restore_windows.go |
| mc_restore:92-110 | `mcAfterWrite`: a hand-off in `ssCompactRestore` / `ssNewSessionPointer` after the marker write prints nothing (restore text silently dropped) | missing feature | unlikely | skip and log | S | mc_restore_windows.go |
| mc_restore:178 | `--milestone` containing U+FFFD | rare input | never | clear error | S | mc_restore_windows.go |
| mc_restore:201, :206 | `pfPlan` refuses; a panic past the plan is swallowed | missing feature | unlikely | port | M | mc_restore_windows.go |

### pull-checkpoint

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_pull:147, :169 | relevance env knobs `float()` / `int()` cannot judge | rare input | never | clear error | S | mc_pull_windows.go |
| mc_pull:183-192, :224-235, :264-275 | any unjudged value in scoring or formatting gives "no match" or score 0 where Python matches (silent) | missing feature | unlikely | skip and log | S | mc_pull_windows.go |
| **done 3fe45b6c** mc_pull:310 | sidecar summary field is a string (Python slices it, the port drops it) | broken data | unlikely | port | S | mc_pull_windows.go |
| mc_pull:337 | container path value | broken data | never | clear error | S | mc_pull_windows.go |

### recommendations / subagent-cache

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_recs:212, :230, :262, :342, :677, :684, :688, :698, :927, :937; mc_sc_core:357, :763; mc_sc_payoff:210, :483 | record shapes: compact_advice, line not a string, KLabel int, items / wins not lists, int beyond int64, model / agentType not a string | broken data | never | clear error | S | mc_recs_windows.go, mc_sc_core_windows.go, mc_sc_payoff_windows.go |
| mc_recs:858-869 | after the write the wins recompute hands off and is swallowed (pre-write wins kept) | missing feature | unlikely | skip and log | S | mc_recs_windows.go |
| mc_sc_core:652 | `--since` float the port cannot judge | rare input | never | clear error | S | mc_sc_core_windows.go |
| mc_selfjob:36-53 (launched from ss_eh_misc_subagent:344, :380 with `--python-fallback`; main.go:568, :570) | detached SessionStart jobs (`subagent-cache scan`, `recommendations refresh`) run Python (`dmPythonCLI`) on any exit 75; after Python deletion they give up silently | missing feature | likely | port all hand-offs, then remove the fallback | M | mc_selfjob_windows.go, ss_eh_misc_subagent_windows.go, main.go |
| mc_selfjob:23, :28 | toidx path not found; running as a test binary | missing feature | never | clear error | S | mc_selfjob_windows.go |
| **done 3fe45b6c** mc_recs:898; mc_sc_core:639 | text hard-codes `measure.py recommendations` / `measure.py subagent-cache` | missing feature | likely | port (mcHint) | S | mc_recs_windows.go, mc_sc_core_windows.go |

### keepwarm-tick

No Windows scheduler starts keepwarm-tick; it runs only when invoked.

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_kwtick:149, :214, :223 | the gate or the dry-run loop meets a value it cannot judge (exit 75) | missing feature | unlikely | port | M | mc_kwtick_windows.go |
| mc_kwtick:285 | dry run: a session the port cannot judge | rare input | unlikely | skip and log | S | mc_kwtick_windows.go |
| mc_kwtick:330 | rate-limits.json JSON the port cannot judge | broken data | unlikely | skip and log | S | mc_kwtick_windows.go |
| mc_kwtick:287-303; mc_kwtick_book:85 | after the first write: unjudged sessions count as errors with no ping, nothing is booked for that pause, sidecar compaction is skipped | missing feature | unlikely | skip and log | S | mc_kwtick_windows.go, mc_kwtick_book_windows.go |
| mc_kwtick_book:96, :113, :295, :314, :368 | pause sid not a string, classification unjudged, transcript path not a string, shapes | broken data | never | clear error | S | mc_kwtick_book_windows.go |
| **done ae524569** (an `_init_trends_db` that raises in Python too: the keep-warm booking inserts 0 rows; the mod-action bookings raise the same class into their except, `_observe` answers False; unsure still hands off) mc_kwtick_book:483; dk_mod:268 | trends.db cannot be created or migrated natively | missing feature | unlikely | port | M | mc_kwtick_book_windows.go, dk_mod_windows.go |
| mc_kwtick_state:56, :59, :224, :306, :311, :318, :463 | records JSON deep or with surrogates; end-marker float; transcript tail in UTF-16/32 or with surrogate-escape bytes; tail JSON unjudged; no Win32 file data | rare input | unlikely | skip and log | S | mc_kwtick_state_windows.go |

### compact-advice

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_advice:145, :625 | id not a string; dollar amount beyond int64 | broken data | never | clear error | S | mc_advice_windows.go |
| mc_advice:167 | transcript JSON nested too deep | rare input | unlikely | skip and log | S | mc_advice_windows.go |
| mc_advice:745 | `--days` value `int()` would parse unusually | rare input | never | clear error | S | mc_advice_windows.go |

### health / kill-stale

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| mc_health:497 | session record JSON nested too deep | rare input | unlikely | skip and log | S | mc_health_windows.go |
| mc_health:965 | `--hours` with non-ASCII digits | rare input | never | clear error | S | mc_health_windows.go |

### mod-action

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| dk_mod:91, :117, :119, :121 | stdin read error; non-UTF-8 inside a JSON string; JSON too deep; lone surrogate in the event | rare input | unlikely | skip and log | S | dk_mod_windows.go |
| dk_mod:130 | diagnostic reason is a list or dict | broken data | never | clear error | S | dk_mod_windows.go |
| dk_mod:306, :452, :455, :471, :490, :500, :509, :538, :545, :591 | model of an unusual type; ints beyond 2**53 / int64 | broken data | never | clear error | S | dk_mod_windows.go |
| dk_mod:338, :398 | unclassified database error; unclassified OS error before a write | rare input | unlikely | clear error | S | dk_mod_windows.go |
| **done d8811da7** dk_mod:712, :716, :722 | transcript_path with NUL, UNC prefix or an unusual drive form | rare input | unlikely | port (UNC) | S | dk_mod_windows.go |
| dk_mod:757, :763, :769, :778, :783 | file identity / FindFirstFile fails (file replaced mid-read) | rare input | unlikely | skip and log | S | dk_mod_windows.go |
| dk_mod:813 | `fromtimestamp` out of range | broken data | never | clear error | S | dk_mod_windows.go |
| **done d8811da7** dk_mod:821 (reached from dk_mod_clean:82 on every clean event, dk_mod_clean:372, dk_mod_fresh:177) | local time within 2 hours of a DST change (only where the time zone has DST) | missing feature | unlikely | port | S | dk_mod_windows.go |
| dk_mod_clean:164, :219, :250 | non-UTF-8 transcript after an AttributeError line; JSON too deep; surrogate in the model | rare input | unlikely | skip and log | S | dk_mod_clean_windows.go |
| dk_mod_clean:268, :274, :411, :475 | bind values of unusual types; blob action_id | broken data | never | clear error | S | dk_mod_clean_windows.go |
| **done d8811da7** dk_mod_fresh:55 | session file name differs in case on disk | rare input | unlikely | port | S | dk_mod_fresh_windows.go |
| dk_mod_fresh:72, :148, :167, :175 | api_calls / model types; year 9999 | broken data | never | clear error | S | dk_mod_fresh_windows.go |
| dk_mod_fresh:134 | stat refused (permission) | rare input | unlikely | skip and log | S | dk_mod_fresh_windows.go |
| dk_mod_kw:273, :302, :305, :362, :365, :471, :621, :642 | lease / ledger / sidecar / transcript JSON too deep or with surrogates; action_id not a string | rare input | unlikely | skip and log | S | dk_mod_kw_windows.go |

### keepwarm-decide (and consent, headless)

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| dk_kw:54, :60, :66, :70, :75, :87, :97, :111 | argparse edge cases (`-h`, positional, abbreviation, missing value, invalid int / float, missing required option); Python exits 2 with usage | rare input | unlikely | clear error (usage, exit 2) | S | dk_kw_windows.go |
| dk_kw:185, :200, :203 | watch fd with non-ASCII digits; std handle missing; fd above 2 | rare input | unlikely | clear error | S | dk_kw_windows.go |
| **done 3fe45b6c** dk_kw:253 | text hard-codes `Run measure.py keepwarm-decide reset-headless-proof` | missing feature | likely | port (mcHint) | S | dk_kw_windows.go |
| dk_kw_consent:58 | unknown consent sub-command | rare input | never | clear error | S | dk_kw_consent_windows.go |
| dk_kw_headless:109, :112, :130 | stdin read error; non-UTF-8 stdin; stdin JSON unjudged | rare input | unlikely | skip and log | S | dk_kw_headless_windows.go |
| **done d8811da7** dk_kw_headless:196, :200, :209 | transcript path relative or UNC; contains `..`; resolution not reproducible | rare input | unlikely | port | S | dk_kw_headless_windows.go |
| dk_kw_headless:76-100 | `dkKwSafeBool` / `dkKwSafeStr` silently fall back to a default once spending started | missing feature | unlikely | skip and log | S | dk_kw_headless_windows.go |
| dk_kw_headless:272; dk_kw_policy:776 | ping context (`prefix_proxy`) not an int | broken data | never | clear error | S | dk_kw_headless_windows.go, dk_kw_policy_windows.go |
| dk_kw_headless:316-323 | a hand-off in `_track_proven_ping` after a recorded ping is swallowed (proof tracking dropped) | missing feature | unlikely | skip and log | S | dk_kw_headless_windows.go |
| **done d8811da7** dk_kw_headless:475, :482, :492 | when finding the session cwd: transcript_path not a string; transcript not valid UTF-8 (Python decodes with errors='replace'); a line's JSON unjudged | rare input | unlikely | port (replace-decode) | S | dk_kw_headless_windows.go |
| dk_kw_headless:973 | end-marker `float()` the port does not judge | broken data | never | clear error | S | dk_kw_headless_windows.go |
| dk_kw_headless:1006, :1011, :1018 | status-bar transcript line with BOM / NUL (encoding detection), surrogate bytes, or JSON unjudged | rare input | unlikely | skip and log | S | dk_kw_headless_windows.go |
| dk_kw_policy:69, :98, :113, :135, :318 | NaN as a set member; int literal unreadable; hash of an unexpected type; model id of an unusual type | broken data | never | clear error | S | dk_kw_policy_windows.go |

### doctor

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| uc_doctor:135-143, :155-159, :451-455, :489 | `ucOptional` and the daemon probe swallow any hand-off: the subagent row, recommendation lines or heal rows vanish, daemon shows "status unknown" | missing feature | unlikely | skip and log | S | uc_doctor_windows.go |

### drift

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| uc_drift:36 | a snapshot file disappears between listing and stat | rare input | unlikely | skip and log | S | uc_drift_windows.go |
| uc_drift:51, :59, :88 | newest auto-snapshot not UTF-8, not an object, or timestamp not a string | broken data | unlikely | clear error | S | uc_drift_windows.go |

### cohorts / pricing-tier / set-baseline / skill / mcp

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| uc_manage:90 | tripwire sidecar the port cannot judge | broken data | unlikely | clear error | S | uc_manage_windows.go |
| uc_manage:173 | `--opus` value `float()` the port cannot judge | rare input | never | clear error | S | uc_manage_windows.go |
| **done 3fe45b6c** uc_manage:79, :153, :219, :247 | text hard-codes `measure.py cohorts promote`, `measure.py pricing-tier`, `measure.py skill ...`, `measure.py mcp ...` | missing feature | likely | port (mcHint) | S | uc_manage_windows.go |

### purge

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| **done 75a899ae** pg_purge:74 | home directory is a drive root (`C:\`) | rare input | never | port | S | pg_purge_windows.go |
| pg_purge:125, :135 | daemon.pid unparseable; PID beyond a DWORD | broken data | never | clear error | S | pg_purge_windows.go |

### cleanup

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| **done 3fe45b6c** pg_cleanup:61-67 | shipped_starter_hooks.py exists but is not readable as UTF-8, or its STARTER_HOOK_CONTEXTS does not parse (the embedded copy is used only once the file is gone) | broken data | unlikely | port (always use the embedded copy) | S | pg_cleanup_windows.go, rp_pyfree.go |
| pg_cleanup:131 | a hook command names a cache root with `:` or `..` | rare input | never | clear error | S | pg_cleanup_windows.go |
| pg_cleanup:300-310 (:421, :441, :522), :362-364 | after the first change an unjudged step prints WARNING and leaves its entries, or cleanup stops with exit 1 | missing feature | unlikely | port | M | pg_cleanup_windows.go |
| **done 3fe45b6c** pg_cleanup:325, :334-335, :556 | text hard-codes `measure.py cleanup ...` / `measure.py subagent-cache status` | missing feature | likely | port (mcHint) | S | pg_cleanup_windows.go |
| pg_reconcile:59, :81, :170 | manifest JSON unjudged; manifest path or installLocation not a string | broken data | unlikely | clear error | S | pg_reconcile_windows.go |

### archive-cleanup

| file:line | trigger in plain words | type | normal Windows PC | proposed handling | size | Go files a fix would edit |
|---|---|---|---|---|---|---|
| pg_archive:35 | `TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS` value `int()` the port cannot judge | rare input | never | clear error | S | pg_archive_windows.go |
| pg_archive:55, :64, :71, :84, :88 | manifest.jsonl not UTF-8, a line unjudged, an entry not a dict, `chars` not a plain int | broken data | unlikely | skip and log | S | pg_archive_windows.go |
| pg_archive:140 | tool-archive directory cannot be listed | rare input | unlikely | clear error | S | pg_archive_windows.go |

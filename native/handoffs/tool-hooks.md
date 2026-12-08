# Python hand-offs: tool hooks

Scope: PreToolUse (Read, MCP refetch guard, Agent|Task fanout), PostToolUse / PostToolUseFailure (with the quality tick), the compaction hooks (PreCompact, PostCompact, StopFailure, CwdChanged) and the helpers they use. A list only; no code changed. State: `df47f625`.

Left out on purpose: the git-blob pin checks and the `TOKEN_OPTIMIZER_NATIVE_*` switches.

**Warning for the cut-over:** `pinsMatch` (`posttool.go:459-461`) returns false when `measure.py` is missing. Deleting the `.py` files before removing the pins sends every native hook to the hand-off path, which then does nothing.

## How to read the table

- Paths are relative to `native/toidx/`. Line numbers are approximate to a few lines.
- Handling `port` often means **drop the guard**: it exists only to avoid differing from Python, and there is no Python to match after the cut-over. Those rows are marked "(drop guard)".
- Broken data is `skip and log`, never imitated.
- Likelihood is for a normal Windows PC with a plugin install.
- Today a hand-off costs only a Python start. After the cut-over, an unclosed hand-off means the whole hook call does nothing, not just the one feature.

## A. Front door and launch (all hooks)

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| posttool.go:107-108 | PostToolUse payload over about 5.25 MiB (`postToolAnswerCap`), for example a very large MCP or image result | missing feature | unlikely | skip and log | S | posttool.go |
| posttool.go:107-108; prr_hook.go:164-165; rg_guard.go:81-82; pf_run.go:86-87; pc_run.go:108-109 | stdin does not reach EOF in time (0.5 s silence, 5 s total) | rare input | unlikely | skip and log | S | posttool.go, prr_hook.go, rg_guard.go, pf_run.go, pc_run.go |
| posttool.go:90-95; prr_hook.go:153-157; rg_guard.go:75-76; pf_run.go:79-80; pc_run.go:101-102 | the process has no stdin handle | rare input | never | skip and log | S | same five files |
| prr_hook.go:166-167 | Read payload of 1,000,000 bytes or more | rare input | never | skip and log | S | prr_hook.go |
| pf_run.go:88-89 | Agent/Task payload over 64 KiB (a very long subagent prompt) | missing feature | unlikely | port (parse the whole payload). **Closed** `4d767dc4`: over 64 KiB counts as `{}`, as in Python | S | pf_run.go |
| pt_json.go:29-45 (callers: pt_run.go:408, prr_plan.go:628, rg_guard.go:151, pf_run.go:158, pc_run.go:125) | payload is not a JSON object, only whitespace, nested over 400 levels, or has an unpaired surrogate escape | broken data | unlikely | skip and log | S | pt_json.go |
| rg_handoff.go:95-105 | any panic inside a native attempt (guard, compaction, and the non-tool hooks) | broken data | unlikely | skip and log | S | rg_handoff.go |
| fd_front.go:150-151 | a hook command with no native handler (none of the commands in hooks.json today) | missing feature | never | clear error (log it) | S | fd_front.go |
| posttool.go:117-121; prr_hook.go:176-179; rg_handoff.go:121-128; hook.go:43 | Python cannot start: handler returns 75, which `fd_front.go` discards | missing feature | never (after cut-over) | delete with the spawn | S | posttool.go, prr_hook.go, rg_handoff.go, hook.go, fd_front.go |
| fd_front.go:126; fd_python.go (whole file) | no Python found: every hand-off silently does nothing | missing feature | likely (after cut-over) | delete with the last hand-off | S | fd_python.go, fd_front.go |

## B. Shared helpers

Used by the sections below. "Also used by" lists areas outside this file's scope.

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| pyre.go:366-385 (`pyCaseRisky`); callers: pt_compress_git.go:722, pt_build_compress.go:569, pt_errgates.go:126-134, pt_intel.go:316-345, pt_mcp.go:113-145, pt_thrash.go:298, pt_cmdfilters.go:274-288, pt_compress_search.go:313, prr_bignoncode.go:897-1645 | text holds a character with three or more case forms: `µ` (as in "µs" timings), `å`, many Greek letters, `İ`. Compression, error gates, intel and failure detection give up. | rare input | **likely** | port (drop guard). **Partly** `3a2d80e1`: tool-hook callers now refuse only `İ` and `Σ`; wave 2: checkpoint capture (`ckstate`), `prr_struct.go`. **Closed** `de48de8e`, `2e547c5d`, `25543bcf` | M | pyre.go and the listed callers |
| pyre.go:393-444 (`pyUnicodeRisky`); redact.go:263-266; callers in pt_*, prr_* | text holds letters or digits outside the "stable" Unicode blocks (math alphanumerics, many Asian scripts), a code point Go does not know (new emoji), or invalid UTF-8 | rare input | unlikely | port (drop guard). **Closed** `f7e14655`: only invalid UTF-8 and letters newer than Unicode 15.0 are refused | M | pyre.go, redact.go and callers |
| redact.go:267-275 | the redaction engine fails to build or run | broken data | never | skip and log (never write unredacted text) | S | redact.go |
| **closed `6b16f093`, `908228af`** redact_custom.go:80-83; redact.go:718-721; pt_run.go:50-61, 207-208; pt_archive_big.go:226-228, 602; prr_plan.go:773-775; pc_capture.go:108-109 | the user has a custom redaction file that failed to load or uses a regex Go cannot run the same way | missing feature | unlikely | clear error (say which pattern; keep writes withheld) | M | redact_custom.go, redact.go |
| pt_env.go:41-63 (`ptLocalHost`); callers: pt_run.go:106, prr_plan.go:609, rg_guard.go:167, pc_capture.go:64, pc_clear.go:74, pc_dynamic.go:144, pc_post.go:82 | cloud or Cowork VM, or a plugin path under `/plugins/synced/` | missing feature | never | clear error | S | pt_env.go and callers |
| pt_env.go:66-197 (`ptSnapshotDir`, `ptClaudeHome`, `ptPluginDataDir`); hook.go:208-300 | `CLAUDE_CONFIG_DIR` or `TOKEN_OPTIMIZER_SNAPSHOT_DIR` is relative, uses `~` or `..`, is UNC or a symlink; or `installed_plugins.json` is not readable JSON | rare input | unlikely | port (resolve these normally; skip and log a broken registry). **Closed** `e3ed09ac` | M | pt_env.go, hook.go |
| pt_resolve_windows.go:70-98 (`ptResolveExisting`) | path is UNC (includes `\\wsl.localhost\...`), relative, has `.` or `..` parts, or does not exist | missing feature | unlikely | port. **Closed** `4314edb9` | M | pt_resolve_windows.go |
| pt_refresh.go:44-89 (`ptV5Flag`) | a feature flag in `config.json` has an unrecognized value, or the file is not readable JSON | broken data | unlikely | skip and log (use the default) | S | pt_refresh.go |
| pt_refresh.go:117-135 (`ptTextRead`) | a file to be read is not UTF-8 (UTF-16, cp1252) or cannot be opened | rare input | unlikely | port (decode with replacement characters). **Closed** `d897ab4c` | S | pt_refresh.go |
| pt_builtin.go:670-690 (`ptSavingsCostPerMtok`) | `TOKEN_OPTIMIZER_COST_PER_MTOK` is not a plain number, or the model env var is not ASCII | rare input | unlikely | skip and log (default price) | S | pt_builtin.go |
| ex_pointer.go:83-88; pt_bash_compress.go:67-74 | no plugin root, or the scripts directory cannot be resolved, so no `expand` pointer can be printed | rare input | never | clear error | S | ex_pointer.go, pt_bash_compress.go |
| pt_recovery.go:118-290; ex_pointer.go:95-115; pt_archive.go:50-53 | cannot tell whether a Bash command is an `expand` recovery command (non-ASCII or UNC path, `py*` name with non-ASCII) | rare input | unlikely | port (after cut-over only the `toidx expand` form is needed; delete the `measure.py` forms). **Closed** `34882eb6` (forms judged, not deleted) | S | pt_recovery.go, ex_pointer.go |
| ex_run.go:40-68, 79-125, 133-137 | `toidx expand` (the command the pointers print) falls back to `measure.py expand`: `--runtime`, not a local host, or any panic while planning | missing feature | unlikely | clear error | M | ex_run.go |

## C. PreToolUse: Read

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| prr_plan.go:636, 655, 665, 674, 795 | `tool_name`, ids, `tool_input` or `transcript_path` has the wrong JSON type | broken data | never | skip and log | S | prr_plan.go |
| prr_plan.go:617 (177-229) | read-cache `config.json` is not readable JSON | broken data | unlikely | skip and log | S | prr_plan.go |
| prr_plan.go:624 (194-207) | `TOKEN_OPTIMIZER_READ_CACHE_MODE` is not ASCII | rare input | never | skip and log | S | prr_plan.go |
| prr_plan.go:644 (211-255) | context-pressure check cannot be judged: non-ASCII session id or odd quality-cache JSON | broken data | never | skip and log | S | prr_plan.go |
| prr_plan.go:681; prr_gone.go:24-52, 88 | the file path cannot be resolved: a missing file with a non-ASCII or unclean path, a UNC path, or a stat error other than "not found" | missing feature | unlikely | port. **Partly** `3906868b`: missing non-ASCII or unclean paths resolve; UNC and other stat errors left. **Closed** `4314edb9` | M | prr_plan.go, prr_gone.go |
| prr_plan.go:685, 755 | session id is not a plain scalar or file-name part | broken data | never | skip and log | S | prr_plan.go |
| prr_plan.go:690 (133-157) | `offset` or `limit` is a non-number string or beyond int64 | broken data | never | skip and log | S | prr_plan.go |
| prr_plan.go:694, 698 | the file suffix cannot be judged (for example a name ending in a dot) | rare input | never | port (drop guard) | S | prr_plan.go, prr_struct.go |
| prr_plan.go:704 (278-345) | a `.contextignore` is not UTF-8 (UTF-16 from PowerShell redirection), or a pattern match cannot be judged | broken data | unlikely | skip and log | S | prr_plan.go |
| prr_plan.go:751; prr_codemap.go:75-90 | pending code-map file is over 16 MiB, has a BOM or odd JSON | broken data | never | skip and log | S | prr_codemap.go |
| prr_plan.go:786, 824, 955; prr_gone.go:98 | the session store cannot be read, or a row has an unexpected shape | broken data | unlikely | skip and log | S | prr_plan.go, prr_gone.go |
| prr_plan.go:799; prr_compact.go:37, 77-100, 311-312 | over 64 MiB of new transcript to scan for compaction, or a damaged scan cursor | missing feature | unlikely | port (scan the tail; reset a damaged cursor). **Closed** `d897ab4c`: 64 MiB per call, the cursor resumes, as in Python | S | prr_compact.go |
| prr_run.go:55-56 | the post-compaction reset write failed | broken data | unlikely | skip and log | S | prr_run.go |
| prr_plan.go:811, 905, 917, 1223; prr_periphery.go:70 | a feature flag cannot be judged (see `ptV5Flag`) | broken data | unlikely | skip and log | S | pt_refresh.go |
| prr_plan.go:881, 963, 1029, 1120; prr_shadow.go:83; prr_revive.go:136; prr_bignoncode.go:1729; prr_periphery.go:635 | the file being read is not UTF-8 or cannot be opened (delta, shadow, preview, periphery) | rare input | unlikely | port (decode with replacement characters). **Closed** `d897ab4c` | S | pt_refresh.go, prr_periphery.go |
| prr_plan.go:893, 971, 1037, 1047, 1073; prr_shadow.go:119-129; prr_revive.go:148-154; prr_periphery.go:203; prr_bignoncode.go:1735-1741 | content or path cannot be redacted natively (Unicode guard or custom patterns, see B) | rare input | unlikely | port (fixed by the B rows). **Closed** `f7e14655` (Unicode), `1001930e` (non-ASCII custom patterns; others stay withheld) | S | redact.go |
| prr_struct.go:336-338; prr_plan.go:922, 1115; prr_periphery.go:345 | `TOKEN_OPTIMIZER_STRUCTURE_MAP_TREESITTER=1` and a language outside py/js/ts/md/json/yaml/toml | missing feature | unlikely | skip and log (**owner decision: this drops an opt-in feature**; porting it is L) | S | prr_struct.go |
| prr_plan.go:1124; prr_shadow.go:90; prr_periphery.go:641; prr_struct.go:263-288; prr_nocode.go:84-95 | the structure summary cannot be built exactly (odd JSON values, generated-file test unsure) | rare input | unlikely | port (drop guard; plain fallback summary). **Closed** `25543bcf` | S | prr_struct.go, prr_nocode.go |
| prr_plan.go:1258; prr_structbeta.go:27-40 | structure-map beta (opt-in) has no quality environment or cannot redact | missing feature | unlikely | skip and log | S | prr_structbeta.go |
| prr_periphery.go:78, 86 (104-135); prr_revive.go:59-70 | first-read tripwire or revive sidecar cannot be read or parsed | broken data | never | skip and log | S | prr_periphery.go, prr_revive.go |
| prr_periphery.go:300, 330, 340 | a periphery candidate is a reparse point, or two paths differ only by case | rare input | unlikely | port (drop guard). **Closed** `d897ab4c` | S | prr_periphery.go |
| prr_periphery.go:476, 483, 495, 514, 565, 572, 582 | an import path is non-ASCII or unusual, or the working directory cannot be resolved | rare input | unlikely | skip and log (no periphery for that import) | S | prr_periphery.go |
| prr_savings.go:89-157, 296 | the session model cannot be looked up in `trends.db` (unreadable, locked, odd JSON or counts) | broken data | unlikely | skip and log (default model) | S | prr_savings.go |
| prr_savings.go:306, 314; prr_hint.go:49-53 | the savings price cannot be computed | broken data | unlikely | skip and log | S | prr_savings.go, prr_hint.go |
| prr_revive.go:160; prr_bignoncode.go:1637 | no `expand` pointer (see B) | rare input | never | clear error | S | ex_pointer.go |
| prr_bignoncode.go:820 | big-file preview (opt-in): CSV with a NUL byte | broken data | unlikely | skip and log | S | prr_bignoncode.go |
| prr_bignoncode.go:898, 954, 960, 1417, 1575, 1585, 1645, 1701 | big-file preview (opt-in): Unicode guard on names, keys or content | rare input | unlikely | port (drop guard). **Closed** `f7e14655`, `de48de8e` | S | prr_bignoncode.go |
| prr_bignoncode.go:1579, 1612, 1713 | big-file preview: a pattern fails to compile, a builder is unsure, or the edit ledger cannot be read | broken data | unlikely | skip and log | S | prr_bignoncode.go |
| prr_bignoncode.go:1707-1708 | big-file preview on the first read right after a compaction reset | missing feature | unlikely | port. **Closed** `3906868b` | S | prr_bignoncode.go |

## D. PreToolUse: MCP refetch guard

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| rg_guard.go:159, 182 | `tool_name` has the wrong type, or the payload holds a huge integer | broken data | never | skip and log | S | rg_guard.go |
| rg_guard.go:199 | **closed `e3ed09ac`** snapshot directory cannot be resolved (see B) | rare input | unlikely | port | S | pt_env.go |
| rg_guard.go:205 | manifest path is 240 characters or longer | rare input | never | port (drop guard) | S | rg_guard.go |
| rg_guard.go:213, 223, 365, 373 | archive manifest cannot be stat'ed or read, is not a regular file, or is over 256 MiB | broken data | unlikely | skip and log (allow the call) | S | rg_guard.go |
| rg_guard.go:256, 268, 282, 397 | a manifest entry has an unusual timestamp, id, token count or JSON | broken data | unlikely | skip and log the entry | S | rg_guard.go |
| rg_guard.go:414-450 | the context-reset marker has unusual content | broken data | never | skip and log (treat as no reset) | S | rg_guard.go |
| rg_guard.go:468 | the refetch window env var is not ASCII | rare input | never | skip and log (default window) | S | rg_guard.go |
| rg_guard.go:290, 295 | cost per token or `expand` pointer unavailable (see B) | rare input | unlikely | skip and log (default price) | S | rg_guard.go |
| rg_guard.go:608-646 | the archived result file cannot be stat'ed, is over 8 MiB, or is not clean UTF-8 JSON | broken data | unlikely | skip and log (allow the call) | S | rg_guard.go |

## E. PreToolUse: Agent|Task (pre-fanout checkpoint)

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| pf_run.go:163 | session id has the wrong type | broken data | never | skip and log | S | pf_run.go |
| pf_run.go:142, 168 | the shared quality engine gives up during capture (section H) | missing feature | see H | see H | see H | pt_quality_*.go |
| pf_run.go:189, 204, 210 | the quality cache has milestone fields of the wrong type or non-ASCII names | broken data | never | skip and log (start a fresh list) | S | pf_run.go |
| pf_run.go:327, 357, 367 | the `projects` folder, a project folder or a transcript cannot be listed or stat'ed | broken data | unlikely | skip and log that entry | S | pf_run.go |
| pf_run.go:348 | **closed `d9744704`** no transcript path given and the same session id exists in several project folders | rare input | unlikely | port (take the newest) | S | pf_run.go |
| pf_run.go:382 | **closed `d9744704`** two transcripts have the same modification time | rare input | unlikely | port (drop guard; take either) | S | pf_run.go |

## F. PostToolUse and PostToolUseFailure

### F1. Dispatch, Bash and compression

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| pt_run.go:101, 119; pt_bash.go:273-277, 326-344, 366, 374 | payload fields have the wrong JSON type (including a boolean exit code) | broken data | never | skip and log | S | pt_run.go, pt_bash.go |
| pt_run.go:113 | **closed `f7e14655`, `de48de8e`** the PostToolUseFailure plan is unsure (failure detection, F2) | rare input | unlikely | port (fixed by the guard rows). **Partly** `3a2d80e1`: case guard; Unicode guard left | S | pt_run.go, pt_thrash.go |
| pt_run.go:144, 156, 167, 184 | coarse "bash / archive / intel / edit" codes: one of the rows below gave up | missing feature | see rows | see rows | S | pt_run.go |
| pt_run.go:179, 202 | **closed `e3ed09ac`** snapshot directory cannot be resolved (see B) | rare input | unlikely | port | S | pt_env.go |
| pt_run.go:192-195 | the quality tick gives up (section H) | missing feature | see H | see H | see H | pt_quality_*.go |
| pt_bash.go:287-288 | `TOKEN_OPTIMIZER_FAIL_STREAK_THRESHOLD` or `..._INLINE_SCRIPT_THRESHOLD` is not an integer | rare input | unlikely | skip and log (default) | S | pt_thrash.go |
| pt_bash.go:300, 310, 343 | exit-code text uses non-ASCII or more than 18 digits | rare input | never | port (drop guard) | S | pt_bash.go |
| pt_bash_gates.go:441-443 | **closed `f7e14655`, `b5d7020b`** the command holds non-ASCII letters outside the stable blocks, or non-ASCII digits | rare input | unlikely | port (drop guard) | S | pt_bash_gates.go |
| pt_bash.go:417-452 (`bash_gate`, `bash_compress`); pt_bash_gates.go:465-508; pt_errgates.go:122-138; pt_compress_git.go:705-735; pt_readonly.go:473-475, 757 | stdout or stderr trips a Unicode or case guard (see B), so the gate or compressor gives up | rare input | **likely** | port (drop guard). **Partly** `3a2d80e1`: case guard; Unicode guard goes with `redact.go` (wave 2). **Closed** `f7e14655`, `de48de8e` | M | pt_compress_git.go, pt_errgates.go, pt_bash_gates.go, pt_readonly.go |
| pt_detect.go:57-60; pt_cmdfilters.go:416-420; pt_mcp.go:111-117 | user command filters exist and the command trips the case guard while matching | rare input | unlikely | port (drop guard). **Closed** `3a2d80e1` | S | pt_mcp.go, pt_cmdfilters.go |
| pt_detect.go:117-118 | a pipe written inside a token (`\|&`) that the tokenizer will not split | rare input | unlikely | skip and log (no compression) | S | pt_detect.go |
| pt_bash_compress.go:104-165; pt_pipe_compress.go:26-103; pt_build_compress.go:300-312, 458, 483, 566-623 | compression tail gives up: session id not usable, redaction guard, no `expand` pointer, custom redaction, or a pattern failed to compile | rare input | unlikely | port (drop guards); skip and log for bad ids. **Closed** `f7e14655`, `b5d7020b` (custom patterns that cannot run stay withheld) | M | pt_bash_compress.go, pt_pipe_compress.go, pt_build_compress.go |
| pt_cat.go:51-65, 95-97; pt_resolve_windows.go:20-43 | `cat` re-read check on a target starting with `~` or `\`, a UNC path or a drive-relative path | missing feature | **likely** (`cat ~/...`) | port (expand `~`; leave UNC alone). **Closed** `1e229a90` | S | pt_resolve_windows.go, pt_cat.go |
| pt_cat.go:162, 183, 210-214, 229, 239, 256-273, 287-315 | `cat` re-read: odd field types, unusable session id, unreadable store or entry, compaction scan unsure, unresolvable path, redaction guard | broken data | unlikely | skip and log (no re-read dedup) | S | pt_cat.go |
| pt_thrash.go:332-361 | failure-streak tracking: trailing newline in an id, Unicode guard on command or output, redaction refused | rare input | unlikely (**likely** for the case guard on failing output) | port (drop guard). **Partly** `3a2d80e1`: case guard; the rest left. **Closed** `f7e14655`, `b5d7020b` | S | pt_thrash.go |
| pt_bash.go:389-393; pt_holdout.go:258-313 | holdout measurement (opt-in share above 0) cannot plan the shadow compression | rare input | unlikely | skip and log | S | pt_holdout.go |
| pt_bash.go:482-501; pt_large.go:217-286 | large-output replacement (opt-in) or shadow mode: unusable id, redaction guard, no pointer, pattern failure | rare input | unlikely | port (drop guard); skip and log for bad ids. **Closed** `f7e14655`, `b5d7020b` | S | pt_large.go |

### F2. Archive, MCP, intel, edit

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| pt_archive.go:165-168 | **closed `34882eb6`** recovery-command check unsure (see B) | rare input | unlikely | port | S | pt_recovery.go |
| pt_archive_big.go:223-224, 331, 341, 362 | ids, command or `file_path` have the wrong type or an unusable session id | broken data | never | skip and log | S | pt_archive_big.go |
| pt_archive_big.go:232-247; pt_cleanup.go:24-40, 373-375 | archive or plugin-data folders cannot be resolved, or the session archive folder is a symlink or not a folder | broken data | unlikely | clear error | S | pt_archive_big.go, pt_cleanup.go |
| pt_archive_big.go:266-288, 345-366 | the result, command or path cannot be redacted (Unicode guard) | rare input | unlikely | port (fixed by the B rows). **Closed** `f7e14655` | S | redact.go |
| pt_archive_big.go:151-162, 353-354, 368-376 | preview cut or language name unsure: new or unstable characters at the cut point, non-ASCII tool name, file name ending in a dot | rare input | unlikely | port (drop guard). **Closed** `1d04243b` | S | pt_archive_big.go |
| pt_archive_big.go:252-256; pt_mcp.go:483-499 | MCP pre-checks fail: case guard on the tool name, or the tripwire query fails | broken data | unlikely | skip and log | S | pt_mcp.go |
| pt_mcp.go:343-428 | `trends.db` is locked (50 ms wait), unreadable or has unexpected column types | broken data | unlikely | skip and log (no demotion this call) | S | pt_mcp.go |
| pt_mcp.go:179-188, 235-270, 518-568 | MCP replacement unsure: grapheme cut in the preview, JSON it cannot judge, no cost or pointer, transcript type, verify step | rare input | unlikely | port (drop guard). **Partly** `1d04243b`: preview cut; broken-data parts left | M | pt_mcp.go |
| pt_archive_big.go:292-320, 380-381; pt_builtin.go:937-975 | archive verification cannot run: `trends.db` unreadable, odd rows, or transcript JSON it cannot judge | broken data | unlikely | skip and log | S | pt_builtin.go |
| pt_intel.go:254-279, 312-314 | session id, tool name, command or tool-use id has the wrong type | broken data | never | skip and log | S | pt_intel.go |
| pt_intel.go:257-259, 287-345 | intel gives up on Unicode or case guards for the command or a long response (decisions, large-output index), or redaction refused | rare input | **likely** (case guard on 8 KiB+ output) | port (drop guard). **Partly** `3a2d80e1`: case guard; Unicode and redaction left. **Closed** `f7e14655`, `de48de8e` | S | pt_intel.go |
| pt_invalidate.go:40-48, 60-67 | edit hook: `tool_input`, path or ids have the wrong type | broken data | never | skip and log | S | pt_invalidate.go |
| pt_invalidate.go:50-52 | the edited file cannot be resolved: UNC or WSL path, or the file is already gone | missing feature | unlikely | port. **Partly** `3906868b`: vanished files; UNC/WSL left. **Closed** `4314edb9` | S | pt_resolve_windows.go, pt_invalidate.go |
| pt_invalidate.go:71, 77-117; pt_invalidate_marker.go:60-109 | edit hook: redaction refused, session store unreadable, or a first-read marker is damaged | broken data | unlikely | skip and log (drop the damaged marker) | S | pt_invalidate.go, pt_invalidate_marker.go |
| pt_invalidate.go:84-87; pt_refresh.go:152-170 | refreshing the read cache after an edit: the file is not UTF-8, redaction refused or flag unsure | rare input | unlikely | port (decode with replacement characters). **Closed** `d897ab4c` (redaction and flag parts have their own rows) | S | pt_refresh.go |

## G. Compaction hooks

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| pc_run.go:135 | the shared quality engine gives up (section H) | missing feature | see H | see H | see H | pt_quality_*.go |
| pc_run.go:151; pc_post.go:92-96 | unknown command, odd `hook_event_name`, or PostCompact command run as SessionStart | rare input | never | skip and log | S | pc_run.go, pc_post.go |
| pc_capture.go:70; pc_clear.go:63, 70; pc_dynamic.go:140; pc_post.go:108 | session id or transcript path has the wrong type or is not a plain file-name part | broken data | never | skip and log | S | pc_capture.go, pc_clear.go, pc_dynamic.go, pc_post.go |
| pc_capture.go:73-75; pc_dynamic.go:152-154; pc_post.go:85-87 | no quality environment can be built (section H) | rare input | see H | see H | see H | pt_quality_*.go |
| pc_clear.go:79; pc_dynamic.go:149 | **closed `e3ed09ac`** snapshot directory cannot be resolved (see B) | rare input | unlikely | port | S | pt_env.go |
| pc_dynamic.go:196, 220, 237, 259-317, 391-444 | session store holds values of the wrong type or JSON of an unexpected shape | broken data | never | skip and log that value | M | pc_dynamic.go |
| pc_dynamic.go:355, 603 | lower-casing `İ` or `Σ`, or `float()` of an unusual string | rare input | unlikely | port (drop guard). **Partly** `4d62a9de`: lower-casing; odd `float()` strings left. **Closed** `4d49cd7a` | S | pc_dynamic.go |
| pc_dynamic.go:363-368 | a path in the stored anchor is UNC or drive-relative | rare input | unlikely | port. **Closed** `4d62a9de` | S | pc_dynamic.go |
| pc_dynamic.go:458; pc_post.go:297 | retention days out of range, or a numeric env var that is not a number | rare input | unlikely | skip and log (default) | S | pc_dynamic.go, pc_post.go |
| pc_dynamic.go:697 | the home folder cannot be found | rare input | never | clear error | S | pc_dynamic.go |
| pc_post.go:120, 153, 374 | quality cache cannot be stat'ed, holds a boolean fill value, or a transcript line starts with a BOM | broken data | unlikely | skip and log | S | pc_post.go |
| pc_post.go:171-172 | `trends.db` cannot be brought up to date (locked or damaged) | broken data | unlikely | skip and log | S | pc_post.go, col_schema_ready.go |
| pc_capture.go (no `resolveMissing`); pt_quality_capture.go | **closed `05a2241e`** PreCompact capture on a transcript path that does not exist yet (only Stop writes the placeholder) | missing feature | unlikely | port (reuse the Stop behaviour) | S | pc_capture.go |

## H. Quality engine

The engine is shared by the PostToolUse quality tick, PreCompact, PostCompact, pre-fanout, Stop and Read pricing. A give-up is `ptQFail` (a panic), recovered at pt_quality_tick.go:55-63, pt_quality_cache.go:220-227 and in each caller; the margin tick (pt_quality_margin.go:66-69) just drops. File names below omit the `pt_quality_` prefix (`capture.go` is `pt_quality_capture.go`).

| file:line | trigger | type | on a normal PC | handling | size | Go files to edit |
|---|---|---|---|---|---|---|
| daemon_windows.go:119-120; fd_front.go:126 | **closed `cdcf330b`** no Python found, so `ptInterp` is empty and the due daemon probe gives up. The probe time is never stamped, so every due tick fails and the quality bar stops updating (also SessionStart, UserPromptSubmit, PostCompact) | missing feature | **likely** | port (`toidx daemon-revive` needs no `--python`) | S | daemon_windows.go, dm_cli_windows.go |
| daemon_windows.go:239-250; dm_cli_windows.go:140-141 | detached revive falls back to `pythonw measure.py daemon-revive` | missing feature | never | port (remove the fallback, log a spawn failure) | S | dm_cli_windows.go |
| ckdirection.go:109-112 (from :323, ckextract.go:237, :310) | **closed `50ac7a97`** a recent user record is a built-in slash command without arguments (`/model`, `/context`, `/mcp`...): the installed-skill lookup is not ported, so every checkpoint capture gives up | missing feature | **likely** | port | M | ckdirection.go, new skill lookup |
| ckextract.go:93-95 | **closed `50ac7a97`** transcript over 96 MiB at checkpoint time | missing feature | **likely** | port (the tail reader already reads from the end) | S | ckextract.go |
| ckstate.go:42-44, called at ckstate.go:60, :151, :375, ckextract.go:478, ckdirection.go:288 | **closed `2e547c5d`** same case guard as B (`µ`, `π`, `å`): one such letter in assistant or user text stops the checkpoint | missing feature | **likely** | port (drop guard; only `İ` and final sigma differ) | S | ckstate.go, pyre.go |
| capture.go:230-231; ckretention.go:79-81; recovery.go:126-127 | **closed `2e547c5d`** the `TZ` environment variable is set | missing feature | unlikely | port | M | capture.go, ckretention.go, recovery.go |
| recovery.go:129-141, :243-244; telemetry.go:120-122; parse.go:918-921 | **closed `2e547c5d`** a timestamp without offset far from now or near a DST change | rare input | unlikely | port (drop guard) | S | recovery.go |
| **closed `908228af`** capture.go:280-281; trends.go:338-352; ckdirection.go:190-193 | custom redaction file Go cannot run, or its status file cannot be written | missing feature | unlikely | clear error (keep the write withheld) | M | capture.go, trends.go, redact_custom.go |
| redact.go:263-266 via ckdirection.go:190-193, trends.go:350-352; ckrender.go:105-106 | Unicode guard on redaction and note text (see B) | missing feature | unlikely | port (drop guard). **Partly** `f7e14655`: redaction and `pyUnicodeRisky` done; `ckrender.go` not checked. **Closed**: it uses the narrowed `pyUnicodeRisky` | M | pyre.go, redact.go, ckrender.go |
| ckextract.go:70-73; ckdirection.go:200-219; trends.go:277-280; telemetry.go:99-102 | **closed `c19e424a`** a transcript line has a lone surrogate escape or huge integer. One such line blocks the model scan for the whole session | rare input | unlikely | port (use the surrogate-mask loader the main parser uses) | S | ckextract.go, ckdirection.go, trends.go, telemetry.go |
| parse.go:1388-1389; ckextract.go:66-68, :119-121, :221-222; trends.go:266-270; telemetry.go:91-97; ckdirection.go:200-204 | a transcript line is not UTF-8, has a BOM, or the file has a bare CR | broken data | never | skip and log the line | S | parse.go, ckextract.go, trends.go, telemetry.go |
| ckextract.go:214-215 | one transcript line over 64 MiB | rare input | never | skip and log the line | S | ckextract.go |
| parse.go:679-784, :1416-1418, :1565-1673; ckextract.go:253-256, :399-421; telemetry.go:165-167; messages.go:185-237 | a transcript record field has the wrong JSON type | broken data | never | skip and log the record | S | parse.go, ckextract.go, telemetry.go, messages.go |
| parse.go:652-668 | **closed `c19e424a`** a tool file path is UNC, `/c/...`, rooted without a drive or drive-relative, or the cwd is UNC | rare input | unlikely | port | S | parse.go |
| parse.go:964-1211 | the saved `_quality_checkpoint` has another shape (older plugin version or hand edit) | broken data | unlikely | skip and log (reparse from the start) | S | parse.go |
| cache.go:106-189; telemetry.go:42-66, :228-261; recovery.go:276-541; flags.go:80-82 | a value read back from the plugin's own cache or config has the wrong type | broken data | unlikely | skip and log (treat as empty) | S | cache.go, telemetry.go, recovery.go, flags.go |
| score.go:316-337; messages.go:57-61 | `live-fill.json` is too large or not a readable object | broken data | unlikely | skip and log | S | score.go, messages.go |
| window.go:128-150, :504-523 | `settings.json` is too large, not UTF-8, not an object, or `model` is not text | broken data | unlikely | skip and log that file | S | window.go |
| window.go:496-498, :529-530 | **closed `13ade29e`** configured model contains `3-haiku` (Python prints a retirement warning) | missing feature | unlikely | port | S | window.go |
| window.go:236-482; size.go:187-190; cache.go:403-407; ckretention.go:157-158, :365-400 | **closed `13ade29e`** a hand-set `TOKEN_OPTIMIZER_*` tuning variable is invalid or out of range | rare input | unlikely | port (warn, use default or clamp) | S | window.go, size.go, cache.go, ckretention.go |
| fresh.go:47-55 | **closed `81ff6149`** pricing override variables (`PRICING_AS_OF`, `BUNDLED_PRICES=0`, `PRICES_FILE`); also hits Read pricing | missing feature | unlikely | port | M | fresh.go |
| fresh.go:56-84 | bundled `prices.json` missing or unreadable | broken data | never | skip and log | S | fresh.go |
| fresh.go:184-210 | **closed `81ff6149`** fresh-session economics: session store does not exist yet, cannot be read, or has odd values | missing feature | unlikely | port (missing store = floor); skip and log the rest | S | fresh.go |
| trends.go:218-222 | **closed `81ff6149`** session model not found in the transcript or env: the `session_activity` query is not ported (always hit by rp_snapshot_windows.go:647, outside hooks) | missing feature | unlikely | port | M | trends.go |
| messages.go:321-328; trends.go:341-342 | `trends.db` cannot be brought up to date (locked, read-only) | broken data | unlikely | skip and log (drop that row) | S | messages.go, trends.go, col_schema_ready.go |
| recovery.go:195-217 | **closed `81ff6149`** read-only open of `trends.db` fails; includes a path with `?`, `#`, `%` or UNC | rare input | unlikely | port (escape the URI); skip and log db errors | S | recovery.go |
| pt_env.go:15-178; hook.go:208-311 via tick.go:87-89, daemon_windows.go:98-100, capture.go:167-170, recovery.go:195-197, flags.go:26-35, fresh.go:187-189 | **closed `e3ed09ac`** data directories cannot be resolved (see B) | rare input | unlikely | port | M | pt_env.go, hook.go, flags.go |
| window.go:57-59; margin.go:44-46 | cloud or remote host markers | missing feature | never | clear error | S | window.go, margin.go |
| margin.go:48-56; pt_quality.go:21-32 | throttle marker cannot be judged (odd transcript path, missing marker) | rare input | unlikely | port (missing marker = not due). **Closed** `da8f5b1e` | S | margin.go, pt_quality.go |
| pyn.go:59-669; parse.go:167-363, :855-863; window.go:316-993; and number checks in recovery, ckrender, capture, ckticks, messages, fresh, score, size | numeric exactness guards (overflow, NaN or inf, division by zero, odd strings) | rare input | never | skip and log that metric | S | pyn.go and the listed files |
| ckrender.go:97-631; capture.go:399-414; ckticks.go:93-97, :195-202; recovery.go:277-280; ckdirection.go:262-273 | in-process checkpoint state has an unexpected shape | broken data | never | skip and log | S | ckrender.go, capture.go, ckticks.go, recovery.go, ckdirection.go |
| pyn.go:311-314 via window.go:790-795, :878; parse.go:136-167 | `repr()` of a non-ASCII value for a settings note | rare input | unlikely | port. **Closed** `f7e14655` | S | pyn.go, window.go |
| window.go:95-98 (`ptQLower`) and callers; selfheal.go:48, :58; trends.go:198 | **closed `2e547c5d`** lower-casing a non-ASCII model name, env value or key | rare input | unlikely | port (same fix as the case guard) | S | window.go, selfheal.go, trends.go |
| window.go:85-90 | an env value contains a replacement character | rare input | never | skip and log (treat as unset) | S | window.go |
| selfheal.go:95 | script (non-plugin) install would rewrite `settings.json` (dropped install type) | missing feature | never | clear error | S | selfheal.go |
| selfheal.go:25-27; daemon_windows.go:122-124 | the plugin scripts directory cannot be resolved | broken data | unlikely | skip and log | S | selfheal.go, daemon_windows.go, rp_pyfree.go |
| daemon_windows.go:66-67 | no home folder (`USERPROFILE`) | rare input | never | clear error | S | daemon_windows.go |
| capture.go:70-91 | checkpoint transcript path starts with `~` or does not resolve | rare input | unlikely | skip and log | S | capture.go |
| capture.go:118-125 | **closed `c19e424a`** credential redaction would change a dictionary key | missing feature | unlikely | port | S | capture.go |
| capture.go:194-206; ckdirection.go:413-416; tick.go:92-94; tripwire.go:39-42 | the plugin's side files (archive manifest, direction or tripwire sidecar) are unreadable | broken data | unlikely | skip and log | S | capture.go, ckdirection.go, tripwire.go |
| ckretention.go:220-222 | an existing checkpoint `.md` is not UTF-8 | broken data | unlikely | skip and log | S | ckretention.go |
| capture.go:316-318 | cold quality cache with `parseCold=false` | missing feature | never | clear error | S | capture.go |
| cache.go:53-61, :232-244; messages.go:276-281; fresh.go:184-185; flags.go:57-98 | guards a Claude Code payload cannot trigger | rare input | never | clear error | S | cache.go, messages.go, fresh.go, flags.go |
| fstat_windows.go:38-43; the `*_other.go` stubs | transcript handle is not a disk file, or a non-Windows build | rare input | never | clear error | S | fstat_windows.go |

## Counts

Pointer rows ("see H", "see rows") are not counted. A cause that shows up in two sections is counted in both.

| | rows | likely | unlikely | never | missing feature | broken data | rare input |
|---|---|---|---|---|---|---|---|
| A-G | 107 | 5 | 71 | 31 | 17 | 41 | 49 |
| H | 44 | 4 | 26 | 14 | 16 | 12 | 16 |
| total | 151 | 9 | 97 | 45 | 33 | 53 | 65 |

The 9 "likely" rows are 5 distinct causes:

1. The case guard (`µ`, `π`, `å`) stops compression, intel and checkpoint capture.
2. With no Python, the daemon probe stops every due quality tick.
3. A built-in slash command without arguments stops checkpoint capture.
4. A transcript over 96 MiB stops checkpoint capture.
5. `cat ~/...` stops the whole PostToolUse call.

## Wave 1

Of the 58 `port` rows marked likely or unlikely: **12 closed**, 9 partly closed, 37 left. Line numbers above predate wave 1. "Also used by another area" was judged per function, so a file with an unrelated shared helper was still edited.

Left for wave 2, by the shared file that has to change:

| shared file | rows it unblocks |
|---|---|
| `redact.go`, `pyre.go` | the Unicode guard (B, and the rest of the Bash, thrash, intel and big-preview rows), compression tail, large output |
| `pt_env.go`, `hook.go` | snapshot and data directory resolution |
| `pt_resolve_windows.go` (`ptResolveExisting`) | UNC and WSL paths |
| `ex_pointer.go`, `pt_recovery.go` | recovery-command check (drop the `measure.py` forms) |
| `pf_run.go` (`pfCurrentTranscript`, also UserPromptSubmit) | several or tied transcripts |
| `prr_struct.go` (also codemap) | structure summary guard |
| `pc_capture.go` | PreCompact capture of a missing transcript |
| `pt_quality_daemon_windows.go` | daemon probe without Python (**likely**) |
| `pt_quality_{ckdirection,ckextract,ckstate}.go` | slash command, 96 MiB transcript, case guard in capture (**all likely**) |
| `pt_quality_{capture,ckrender,fresh,parse,recovery,selfheal,telemetry,trends,window}.go` | the other quality-engine rows |

Cross-cutting, also wave 2: `TZ` set, custom redaction file, Cowork/remote hosts.

## Helpers other areas also depend on

Fixing these closes hand-offs outside this file too. Checked in `st_*`, `ss_*`, `ups_*`, `ch_*`.

| helper | also used by |
|---|---|
| `rgPython`, `rgNativeStdin`, `rgSafe` | codemap hint, Stop/SessionEnd, SessionStart |
| `ptParsePayload` | codemap hint, Stop, SessionStart, UserPromptSubmit |
| `ptLocalHost`, `ptSnapshotDir`, `ptClaudeHome` | codemap hint, Stop, SessionStart, UserPromptSubmit |
| `ptResolveExisting` | codemap hint, Stop, SessionStart, UserPromptSubmit |
| `pyUnicodeRisky`, `pyCaseRisky` | SessionStart, UserPromptSubmit |
| `redactCredentials` | SessionStart |
| `ptV5Flag` | codemap hint |
| `ptQualityEnvLive` | Stop, SessionStart, UserPromptSubmit |
| `compactCapture` | Stop, the CLI checkpoint command, the flush worker |
| quality score and context-window code | UserPromptSubmit, CLI reports, dashboard and daemon |
| `resolveSessionModel`, `priceCard`, `trendsReady` | SessionStart compact restore, CLI snapshot report, collector |

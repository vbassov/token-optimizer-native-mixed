# Wiring: what still starts or points at Python

Checked 2026-12-08 on main at df47f625. List only, no code changed, nothing built or run.

Paths: `*.go` = `native/toidx/`; `scripts/` = `skills/token-optimizer/scripts/`.
Command-level exit 75 cases are in `commands.md` (another session); this file has the wiring and the
spawns. Test files are not listed: many assert the Python form and will need the same edits.

**60 cases to change: 35 S, 21 M, 4 L** (X5 and X6 are listed but need nothing of their own).

**Wave 1 (2026-12-08), Python still shipped:** closed D2, D3, S6, C1; partly closed D4, D11. Rows
marked **DONE** or **PARTLY** below; their file:line is from before the fix. Nothing was switched: see
"The final switch change".

## Three things that break the one-release switch if missed

1. **Fixed (D2).** Flipping `ssDmn2LaunchGoDaemon` did not move an installed daemon; the update step
   now re-registers the task in Go mode (`ssDmn2MoveTask`).
2. **Deleting any `.py` with the pins still in place disables every native hook.** `pinsMatch` also
   requires `measure.py` to exist (`posttool.go:460`) (row H3).
3. **Fixed (S6).** `statusline.js` blanked itself without `measure.py`.

## Daemon and scheduled task

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| D1 | ss_dmn2_windows.go:90-105 | task starts `pythonw dashboard-server.py` or the `.cmd` | Go target only; drop the Python branch | S | ss_dmn2_windows.go |
| D2 | ss_eh_daemon_windows.go:63-94; ss_dmn2_windows.go:782-796, :901-931, :1106-1156 | staleness = version marker inside the `.py`; restart keeps the old task action | **DONE** (4803a8fa), off until the switch: in Go mode the update step reinstalls when the task command is not this version's `toidx.exe` (forward only, a failed try waits a day) | M | ss_eh_daemon_windows.go, ss_dmn2_windows.go |
| D3 | ss_dmn2_windows.go:107-122 | task would name `<version folder>\native\bin\toidx.exe`; an old folder that still exists is never "dead", and a running exe locks it | **DONE**, chosen: rewrite the task on a version change (D2), no copy of the exe | M | ss_dmn2_windows.go |
| D4 | ss_dmn2_windows.go:124-140, :710-722, :1126-1139; ss_dmn2_gen.go; ss_dmn2_template.go | install and update generate the Python server and the `.cmd` launcher | **PARTLY**: Go mode writes neither file. Left: delete the generator and the Python update path; keep removing both on uninstall | M | ss_dmn2_windows.go, ss_dmn2_gen.go, ss_dmn2_template.go, ss_daemon_windows.go |
| D5 | ss_dmn2_windows.go:113-120; dm_serve.go:47-50, :107-174 | `serve` gets root and version through `--measure-py`, and takes `--python` | `--plugin-root`; ignore the old flags | M | dm_serve.go, ss_dmn2_windows.go |
| D6 | dm_child.go:38-43 | no native `dashboard` child: regenerate and background refresh run `measure.py dashboard` | **DONE** (wave 2): `"dashboard"` is in `dmNativeChildren`; the Python retry stays until commit C | S | dm_child.go |
| D7 | dm_child.go:157-175, :263-400; dm_post.go:368; dm_regen.go:153 | exit 75 retry in Python, `measure.py` and interpreter search | delete; report the Go error | M | dm_child.go, dm_post.go, dm_regen.go |
| D8 | dm_http.go:71 | `TOKEN_OPTIMIZER_DAEMON_FORCE_PYTHON` | delete | S | dm_http.go |
| D9 | dm_cli_windows.go:76-103, :115 | `setup-daemon`, `daemon-status`, `daemon-revive` fall back to `measure.py` (`dmPythonCLI`) | print the reason, exit 1; delete `dmPythonCLI` after its other callers (J2, J4) | S | dm_cli_windows.go |
| D10 | dm_cli_windows.go:136-141; ss_eh_daemon_windows.go:46-49; pt_quality_daemon_windows.go:119-129 | revive pulses refuse to run without an interpreter | drop the requirement and `--python` | S | dm_cli_windows.go, ss_eh_daemon_windows.go, pt_quality_daemon_windows.go |
| D11 | ss_daemon_windows.go:207-256, :418; ss_dmn2_windows.go:673-679, :720-721, :794 | install refuses a Store Python and needs `pythonw` | **PARTLY**: the Store-Python refusal is skipped in Go mode. Left: delete the checks (keep recognising console actions so old tasks are replaced) | S | ss_daemon_windows.go, ss_dmn2_windows.go |
| D12 | ss_dmn2_windows.go:679, :768, :941, :947, :1031, :1035; ss_eh_daemon_windows.go:119 | notices say `measure.py ...` / `python -m measure ...` | name `toidx` | S | ss_dmn2_windows.go, ss_eh_daemon_windows.go |

## Dashboard, self-heal, flush worker, detached jobs

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| J1 (**DONE** d885955f) | ss_eh_misc_dashboard_windows.go:127-145 | SessionStart self-heal spawns `<interp> measure.py dashboard` | spawn `toidx dashboard`, same flags and env | S | ss_eh_misc_dashboard_windows.go |
| J2 | dsh_cli_windows.go:62-115, :505-520 | `dashboard` hands the whole command to Python; one detached spawn falls back to `pythonw` | error line, exit 1 | M | dsh_cli_windows.go |
| J3 | dsh_serve_windows.go:430-445, :503-529 | `dashboard --serve` regenerate and children retry in Python | answer 500 with the reason | S | dsh_serve_windows.go |
| J4 | mc_selfjob_windows.go:17-53; main.go:568, :570; ss_eh_misc_subagent_windows.go:344, :380 | detached `subagent-cache` / `recommendations` jobs carry `--python-fallback` | drop the flag and `mcOrPython`; log the hand-off | S | mc_selfjob_windows.go, main.go |
| J5 | col_upgrade.go:36-54; col_bf_drain.go:425-452 | `upgrade-drain` reruns in Python | log the failure, exit 1 | S | col_upgrade.go, col_bf_drain.go |
| J6 | st_run.go:222-229; fl_spawn_windows.go:11 | Stop and SessionEnd hand off without an interpreter and `measure.py`; both go into the worker argv | drop both | S | st_run.go, fl_spawn_windows.go |
| J7 | fl_main_windows.go:121-197 | worker refuses to start without them; `pythonWorker` reruns it all | drop | M | fl_main_windows.go |
| J8 | fl_steps_windows.go:152; fl_py_windows.go:39-100; fl_main_windows.go:336-348 | dashboard step is always Python; doubtful steps and `post_flush.py` run through `flush_worker_steps.py` | `toidx dashboard --quiet`; skip and log the rest; drop `post_flush.py` (decision 1). Per-step cases: `commands.md` | M | fl_steps_windows.go, fl_py_windows.go, fl_main_windows.go |

## Hooks and hand-offs

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| H1 | ss_run.go:281-283, :305 | SessionStart is 100 % Python (`ssReady = false`); all steps and blocks are registered | set `true` | S | ss_run.go |
| H2 | rg_handoff.go:118; rg_guard.go:72-90; ch_hint.go:82-100; pc_run.go:98-117; pf_run.go:76-97; ss_run.go:56-75; st_run.go:110-129; posttool.go:88-117; prr_hook.go:151-178; ups_run.go:47-73 | every native hook hands off to `module_runner.py` | exit 0, no output, keep the one-line reason; redaction stays fail-closed | L | the files listed |
| H3 | posttool.go:53-72, :390-471; the `*Pins` lists in ch_hint.go, pc_run.go, pf_run.go, prr_hook.go, rg_guard.go, ss_codemap.go, ss_compact.go, ups_pins.go, fl_main_windows.go, ss_run.go, st_run.go | git-blob pins of `.py` files and "`measure.py` exists" | delete `pinsMatch`, the lists and their tests | M | the files listed |
| H4 | fd_front.go:126-133, :148-152 | `TOKEN_OPTIMIZER_NATIVE_HOOK=0` / `NATIVE_INDEX=0` run Python; a hook with no Go handler is spawned | delete both paths | S | fd_front.go |
| H5 | hook.go:452, :504-526 | hook plan builds the `module_runner.py` argv and `PYTHON*` env | keep root and env; drop the Python parts | S | hook.go |
| H6 | fd_python.go; fd_python_windows.go; fd_front.go:126; the interpreter record | interpreter discovery and probing | delete, last of all | M | fd_python*.go and every `interp` parameter |
| H7 | main.go:477-480 (`procs`, `compute`), the `-cache` mode, the `hook <run.py>` form (fd_front.go:112-114) | entry points only Python calls | delete (keep code the dashboard and collect use) | M | main.go, fd_front.go |

## `settings.json` writers and status line

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| S1 | mc_hooksetup_windows.go:468-474 | `setup-smart-compact` writes `<py> measure.py compact-capture\|compact-restore` (4 lines) | `[ -x "<toidx>" ] \|\| exit 0; "<toidx>" ...` | M | mc_hooksetup_windows.go |
| S2 | mc_hooksetup_windows.go:388-401, :456-458, :690-691; db_hooks.go:327-329 | only `measure.py` lines count as ours or as installed | also recognise the toidx form; keep the old form so it is replaced | M | mc_hooksetup_windows.go, db_hooks.go, ss_hheal*.go |
| S3 | mc_hooksetup_windows.go:285-287; ss_hheal_fossil.go:23, :52-60, :64 | `setup-hook` and fossil heal write `measure.py session-end-flush` | stop writing; only remove old lines (decision 4) | M | mc_hooksetup_windows.go, ss_hheal_fossil.go |
| S4 | ss_qbar.go:38, :321-329, :409-438 | quality bar writes `<py> measure.py quality-cache` (script installs) | remove that part, keep `statusLine` (decision 4) | S | ss_qbar.go |
| S5 | ss_eh_misc_windows.go:407-430 | daily `install.sh` self-update of script installs (no `install.sh` in this repo) | delete (decision 4) | S | ss_eh_misc_windows.go |
| S6 | scripts/statusline.js:40-50 | blank when `measure.py` is missing | **DONE** (b5fcb07e): blank only when both `measure.py` and `hooks/hooks.json` are missing | S | statusline.js, tests/test_statusline_self_disable.py |
| S7 | ss_qbar.go:500, :508; mc_setup_windows.go:18, :119, :174, :247, :338; mc_hooksetup_windows.go:520, :678 | opt-out and "run this" text says `measure.py` | name `toidx` | S | ss_qbar.go, mc_setup_windows.go, mc_hooksetup_windows.go |

## Codemap, expand, read cache

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| X1 | ex_run.go:79-125 | `expand` falls back to `measure.py expand` | error line, exit 1; delete `exPython`, `exFallback` | S | ex_run.go |
| X2 | ex_pointer.go:50-80; pt_bash_compress.go:66-79; pt_mcp.go:428 | pointers use the `python measure.py expand` form unless the installed binary runs or the file is gone | toidx form only (decision 3); `pt_mcp.go:428` is only a length estimate | S | ex_pointer.go, pt_bash_compress.go, pt_mcp.go |
| X3 | pt_recovery.go:91-235 | recognises the Python expand command as ours (resolves `measure.py`) | keep only the toidx form | S | pt_recovery.go |
| X4 | db_effect_windows.go:1065-1066 | expand injections are counted only on lines containing `measure.py`: `toidx.exe expand` is not counted today | match the toidx form too. Check what Python does first | S | db_effect_windows.go |
| X5 | ch_hint.go:38, :65-71; ss_codemap.go:31 | codemap hint: pins and hand-offs only (rows H2, H3); `hooks.json` still names `codemap_hint.py` | nothing beyond H2/H3 | - | - |
| X6 | mt_readcache_windows.go:24-36 | `read-cache-*` needs a plugin root, with comments about the `read_cache.py` child | no Python spawn; root case in `commands.md` | - | - |

`hooks/hooks.json` passes `.py` paths as dispatch keys to all 16 entries. No change needed:
`rpHookScriptPath` serves a missing script (rp_pyfree.go:110-137). Renaming the keys is optional cleanup.

## Hint strings, dashboard page, missing command

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| T1 | rp_pyfree.go:91-103; col_agg.go:149-159; mt_common_windows.go:710-723; fa_adapter_windows.go:674-704; dsh_cli_windows.go:313-314 | hints say `python "measure.py"` while the file exists | no edit if the `.py` files are deleted in the same release; else always toidx | S | rp_pyfree.go |
| T2 | 85 string lines in 43 Go files, mostly `av_*`, `dm_v5`, `pg_cleanup`, `uc_*`, `ss_eh_misc_welcome`, `dk_kw_windows.go:253`, `mc_checkpoint_windows.go:659-660` | literal `measure.py <cmd>` that does not pass through T1 | name `toidx`. Find with `^[^/]*["`][^"`]*(measure\.py\|-m measure) [a-z$<-]` | L | those files |
| T3 | dbassets/dashboard.html and assets/dashboard.html: :4274, :4942 | hardcoded `python3 .../measure.py setup-daemon` and `measure.py cohorts promote`; other hints switch through `health.cli` | use `tcli`; change the `'python3 measure.py'` default at :2806, :5095. Both copies must stay equal (test) | S | both dashboard.html |
| T4 | references/implementation-playbook.md:84; scripts/structural.py | `structural.py tick --force` has **no toidx command** (the throttled tick itself is ported, `ssStructTick`) | add `toidx structural tick [--force]`, or drop the doc step | S | main.go, one new file |

## Commands, skills, manifests (markdown and JSON)

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| M1 | commands/quick.md, health.md, next.md, pilot-report.md, apply-safe.md (:11-21) | `bash python-launcher.sh measure.py <cmd>`; root found by `measure.py` | find root by `native/bin/toidx.exe` (else `toidx-launch.sh` and "retry in a minute"); run from Bash | S | the 5 files |
| M2 | skills/token-optimizer/SKILL.md:13-90 | `$PY` + `$MEASURE_PY` discovery and calls | one `$X` block, `"$X" <cmd>` | M | SKILL.md |
| M3 | skills/token-optimizer/references/: phase0-setup, presentation-workflow, optimization-checklist, implementation-playbook, keepwarm-consent, agent-prompts, session-continuity, cli-reference (:5-81), error-recovery, quick text in token-flow-architecture | `"$PY" "$MEASURE_PY"`, `measure.py <cmd>`, `python3 ... mod-action` | same names with `"$X"`. keepwarm-consent wording is fixed: change only the command | L | those references |
| M4 | skills/token-coach/SKILL.md:13-110; references/keepwarm-consent.md:8-45; coaching-scripts.md:110-146; coach-patterns.md:77; deterministic-stages.md:36; quick-reference.md:78, :147 | same | same | M | those files |
| M5 | skills/token-dashboard/SKILL.md:12-64 | launcher + `measure.py` | `"$X" ...` | S | SKILL.md |
| M6 | skills/fleet-auditor/SKILL.md:18-87, :116 | `python3 fleet.py` | `"$X" fleet ...` | S | SKILL.md |
| M7 | skills/resume-checkpoint/SKILL.md:33-47 | `python3 pull_checkpoint.py` | `"$X" pull-checkpoint ...` | S | SKILL.md |
| M8 | skills/token-optimizer/examples/hooks-starter.json (15 lines) | template hooks run Python | rewrite for toidx or delete | S | hooks-starter.json, 2 references that name it |
| M9 | README.md, HOOKS.md, PRIVACY.md, SECURITY.md, BENCHMARK.md, docs/uninstall.md, docs/local-extensions.md | describe Python | update; not needed to run | M | those files |

`.claude-plugin/plugin.json` and `marketplace.json` run nothing. They need only the version bump.

**M1-M9 and T4 DONE** (commit B part): callers run `native/bin/tokopt.exe` (T4: the playbook uses
`skill archive <name>`). Deleted: `hooks-starter.json`, `docs/local-extensions.md`, `docs/evals/README.md`
(its evaluator is Python only). Removed from the docs and not ported: `kill-stale --include-orphans`
(no effect on Windows), `list-checkpoints --cwd/--max-age` (Python's CLI never had them; doc error).
`counted-total` is ported and back in METHODOLOGY.md.

## Desktop mod

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| K1 | hooks/data.ts:242-290; src/parse.ts:52-55, :369-397 | install found by `measure.py`; argv through `module_runner.py` | look for `native/bin/toidx.exe`; argv `[exe, ...args]` | M | data.ts, parse.ts |
| K2 | hooks/data.ts:40-105, :305-386, :399-515, :631-642 | `py -3`/`python` probing, `PythonNotFoundError`, "needs Python 3" | delete; "binary not downloaded yet" state; treat exit 75 as unavailable | M | data.ts |
| K3 | src/actions.ts:285-292, :311 | Start-fresh failure reason names Python | name the missing binary | S | actions.ts |
| K4 | tests/pure/data.spec.ts, parse.spec.ts, actions.spec.ts; tests/engine/world.ts, data.test.ts, dashboard.test.ts | assert launchers and `measure.py` | update | M | those tests |
| K5 | README.md (3 lines) | `python3 measure.py mod-action` | `toidx mod-action` | S | README.md |

`register.tsx:713, :735, :838, :899` only call `runMeasure`: unchanged if the name stays.

**K1-K5 DONE** (commit B part): the mod runs `<install>/native/bin/tokopt.exe`. Every command, flag,
stdin form and output it reads has a Go form (`status-bar`, `mod-action`, `keepwarm-decide` and
`headless`, `dashboard --user`, `compact-capture`, `resume-lean`). Exit 75 reads as "no answer".
Script installs are looked for in `<claude>/token-optimizer` (the skill folder alone holds no binary).
Left for commit C: `dashboard` still hands off through `dmPythonCLI`.

## CI

| ID | file:line | depends on Python | must change | size | files a fix edits |
|---|---|---|---|---|---|
| C1 | .github/workflows/native-release.yml:33-44, :91 | release digest and `toidx.lock.json` written by Python | **DONE** (e036d0c6): `native/source-digest.sh` and `jq` | M | native-release.yml |
| C2 | .github/workflows/native.yml:67-78 | compares Go, Python and shell digests | drop Python and `setup-python`; keep Go against shell | S | native.yml |
| C3 | .github/workflows/native.yml:79-130 | 15 equivalence scripts and a bench, Python is the oracle | freeze fixtures once, then delete | L | native.yml, native/tests/ |
| C4 | .github/workflows/tests.yml:21-89 | pytest; launcher safety job | delete; add "hooks exit 0 with no binary" | S | tests.yml |

## `native/CUTOVER-PLAN.md` against the code

**Stale (done since it was written):**

- "Not ported yet": `next`, `apply-safe`, `pilot-report`, `keepwarm-forecast`, `-backfill`,
  `dashboard --user/--serve`, `savings`, `deterministic-candidates` all have a `case` in `main.go`.
  So areas 2 and 3 no longer wait for anything.
- Area 4 "`dbNewCtx` takes the root from `CLAUDE_PLUGIN_ROOT` only": it now falls back to the binary's
  own tree (db_ctx.go:72-80).
- "Order" is a staged rollout with waiting days. Replaced by the section below.
- "~110 hint lines": now 85 string lines, plus the automatic ones (T1).

**Still true:** `ssReady = false`; `ssDmn2LaunchGoDaemon = false`; no native `dashboard` child; `serve`
uses `--measure-py`; no `quality-cache` / `session-end-flush` commands (decision 4 removes the need);
areas 5, 6, 7 and "Removing the fallbacks".

**Missing from it:** D2 (installed task is not migrated), D4 detail, X4, T3, T4, S5, M8, M9, K4,
J2, J3, `TOKEN_OPTIMIZER_DAEMON_FORCE_PYTHON` (D8), and that the rollback does not restore the daemon.

**Answered:** "check that a plugin update rewrites the task": it does not (D2).

## Wave 2: rows for `dm_*`, `fd_*`, `main.go`

Closed (`be8edd40`, `ed2b2c5f`), in whichever list names them:

- dashboard-collect: the daemon's dashboard child and `/api/regenerate`; `conversation` text and
  current-session forms; `/api/session-turns` on a running transcript; skill move across disks.
- commands, commands-advice-setup: the same `conversation`, `dmTurns` and skill-move rows; the Python
  lookup at command setup.
- session-hooks, tool-hooks: the Python lookup on every hook (skipped once `measure.py` is gone).

Left:

| Row | Why |
|---|---|
| av_apply_plan with `dmManageData` | it refuses only where Python raises; nothing to port in `dm_*` |
| `--python-fallback` (mc_selfjob, ss, main.go) | several owners: removed in commit C |
| `serve --plugin-root` (D5) | dm_serve and ss_dmn2: commit C |
| `structural tick --force` (T4) | session-hooks file plus main.go; commit B avoids the need |
| commands with no `toidx` form | port or drop is the user's decision |

## The final switch change (commit A is done, B to E are not)

**Commit A as made (2026-12-08):** the table below, plus what it missed: `native_index.py`,
`recovery_output.py`, `python-launcher.sh`, the `toidx expand` pattern in `pt_emitgate.go`, and the
pins of the two edited `.py` files and of the templates. `rp_shipped_hooks.go` is unchanged:
`ssHHealRenamed` derives the `tokopt` lines. `mcIsToidxCompact` accepts the former name in the same
folder only (script installs; a plugin install has no such lines).

**Before the first commit, state:**

- Tag `last-python` is on `f5910a6e`, local only.
- No fixtures were recorded: the Go golden tests that replayed them were deleted (92203ab0), so
  nothing would read them. The tag keeps the Python oracle, and the harnesses still take `--record`.
- Dropped by the user: cloud, Cowork and remote hosts (commit C: do nothing and log),
  `cloud-setup-script`, `cloud-doctor`, `dashboard-diagnose`,
  `structural.py status|seed|attest|whatif|close`.
- Still open, port or drop: `coverage-replay`, `file-refetch`, `runway-json`, `setup-all-hooks`,
  `cleanup-duplicate-hooks`, `check-staleness`, `validate-impact`, `counted-backfill`, `benchmark`,
  `structure-map`, `setup-vscode-extension`, `pin-baseline`, `structure-proof`. No command, skill,
  hook or the desktop mod calls any of them.

Five commits on local `main`, in this order. Names are symbols, not line numbers: lines still move.

### Before the first commit

1. Wave-2 rows are in, `go build` and `go vet` are clean, CI is green on `main`.
2. Freeze the fixtures and tag `last-python` (C3). From commit B on, Go differs from Python on purpose.
3. Decide port or drop for the commands with no `toidx` form: the list at the end of `commands.md`,
   and `structural.py status|seed|attest|whatif|close`.

### Commit A: rename the binary `toidx` to `tokopt` (alone, so CI proves it with Python still there)

| File | Edit |
|---|---|
| hooks/hooks.json | all 16 commands: `native/bin/tokopt.exe`, `hooks/tokopt-launch.sh` (both uses) |
| hooks/toidx-launch.sh, toidx-bootstrap.ps1 | `git mv` to `tokopt-*`. Inside: exe, `.digest`, `.old-*`, `.new`, verify names; asset `tokopt-windows-$arch.exe`; tag `^tokopt-[0-9a-f]{12}$`; `native\tokopt.lock.json`; cache folder `tokopt\bin` |
| native/toidx.lock.json | delete; the release workflow writes `native/tokopt.lock.json` |
| native-release.yml, native.yml | asset names, tag prefix, lock path, `dist/tokopt.exe`, artifact name, harness arguments |
| fd_front.go | `fdKickBootstrap` script name |
| rp_pyfree.go, ex_pointer.go | `rpToidxPath`, `exToidxPath`, the name check in `exIsToidxExpand` |
| ss_dmn2_windows.go | `ssDmn2GoServeAction` path |
| col_bf_drain.go | the "not the toidx binary" base-name check (missed, `upgrade-drain` refuses to run) |
| pg_purge_windows.go | `plan.ours`: add `tokopt`, keep `toidx` |
| mc_hooksetup_windows.go | `mcIsToidxCompact`: any `native/bin/(toidx or tokopt).exe compact-*` line, any version folder |
| rp_shipped_hooks.go, shipped_hook_templates.py | add the `tokopt` hook lines, keep the old ones so copies in `settings.json` are still recognised |
| av_handoff.go, av_next_windows.go, dsh_cli_windows.go, main.go, compute.go, procs_*.go, uc_doctor_windows.go | user-visible `toidx ...` text |
| `*_test.go`, native/tests/, .gitignore, .betterleaksignore, native/README.md | follow the new name |

Keep: the source folder `native/toidx`, the module path, Go identifiers, the `<snapshot>/toidx/` cache
folder (renaming it only loses caches) and every `TOKEN_OPTIMIZER_*` variable.

### Commit B: point everything at Go

1. `ssDmn2LaunchGoDaemon = true`, delete the Python branch of `ssDmn2LaunchTarget` (D1).
2. `ssReady = true` (H1). The task move (D2) runs only from the native SessionStart.
3. Self-heal starts `tokopt dashboard` (J1). D6 and J8 are already done.
4. `exPointerToidx` always names the binary (X2).
5. Settings writers: S1-S4 and S7 (`ss_qbar.go`, `ss_hheal_fossil.go`, the `qbar_unknown_interpreter`
   check in `ups_quality.go`, `mcCompactCommands` always the binary form), delete S5; X4; T3.
6. Callers, M1-M8 and K1-K5, all through `native/bin/tokopt.exe`. For T4 replace the playbook's `mv`
   plus `structural.py tick --force` with `"$X" api-manage skill/archive <name>`, which records the
   trim itself. No new command is needed.

**Done** (items 1-5 and 6). Left for C: the dead branches behind `ssDmn2LaunchGoDaemon`, `health.cli`
and the other hints that still name `python` while `measure.py` ships. CI equivalence jobs that compare
the changed output with Python (settings writers, expand pointer text, `ensure-health` notices) now
differ on purpose.

### Commit C: remove the fallbacks and pins

**DONE.** Messages that name a command go through `mcCmdText`, so they keep Python's text while
`measure.py` ships and name the binary once Commit D removes it.

Callers first, so the compiler lists what is left:

1. Daemon (D4, D7, D8): `pythonPlan`, `resolveMeasurePy`, `dmPythonEnv`, `dmFindPython`, the retry in
   `runChild`, the `plan.python` checks in dm_regen.go and dm_post.go,
   `TOKEN_OPTIMIZER_DAEMON_FORCE_PYTHON`. `serve` takes `--plugin-root` (D5; no installed task names
   the old flags, so change both sides at once).
2. Commands (D9, D10, J2-J5): `dmPythonCLI` and its callers, the Python branch of `dmReviveArgv`, the
   lookup in `dmCLIContext`.
3. Hooks (H2, H4, H5, H7, J6, J7, X1, X3) and the rest of D11, D12.
4. Pins (H3), then `fd_python*.go` and the `interp` parameters (H6). Last text sweep (T2).

### Commit D: delete Python

The list in CUTOVER-PLAN "Delete in step 4", plus C2 and C4.

Then rehearse before pushing: copy the plugin, temporary `CLAUDE_CONFIG_DIR`, no Python on `PATH`, run
each hook and command. Never `keepwarm-tick` or `keepwarm-decide headless` (spends money).

### Commit E: version bump, pushed separately

1. Push A-D **with the old version number**.
2. Wait until `native-release.yml` has committed `native/tokopt.lock.json`.
3. Bump the version in plugin.json and marketplace.json, commit, push, update the plugin.

The host updates only when the version changes, so no installed copy can get a tree whose lock names
no `tokopt` release (it would download nothing until the next version).

### How an installed copy gets the new name

- Nothing is renamed in place. The update is a new version folder with an empty `native/bin`.
- The first hook finds no `tokopt.exe`, so `tokopt-launch.sh` downloads it. Hooks do nothing until
  it arrives.
- The next SessionStart moves the `pythonw` task to `tokopt.exe serve` (D2).
- Sessions still open on the old version keep their old `toidx.exe` while that folder exists. If the
  host removes it, they find no `toidx-launch.sh` in the newest version and do nothing (exit 0)
  until restarted.
- Recovery commands already in transcripts name the old folder's `toidx.exe`. After that folder goes,
  the same result is read with the new binary: the archive is shared.
- `setup-smart-compact` writes lines only for script installs; a plugin install has none to redo.
- Old downloads under the plugin data folder `toidx\bin\` are unused and can be deleted.

Check afterwards: `daemon-status` shows the new version, the task action is `tokopt.exe serve`, the
dashboard opens, `~/.cache/token-optimizer/native-hook/` has no repeating reason.

## Rollback

| Part | How |
|---|---|
| code, hooks, commands, mod | revert the commits, bump the version again (never lower it), push, wait for the lock, update |
| daemon | **manual**: the old build restarts the Go task and does not replace it. Run `setup-daemon --uninstall`, then `setup-daemon` |
| `settings.json` lines written as toidx | rerun `setup-smart-compact`, or restore the settings backup |
| archived results | nothing to do: both engines read the same store |

A forward fix is cheaper than a revert: the same push-lock-update cycle, with no manual daemon step.

## Parallel groups (no shared files)

| Group | Rows | Owns |
|---|---|---|
| A daemon | D1-D12 | ss_dmn2*.go, ss_daemon_windows.go, ss_eh_daemon_windows.go, dm_*.go (not dm_v5), pt_quality_daemon_windows.go |
| B stop, flush, jobs | J1-J8 | ss_eh_misc_dashboard_windows.go, ss_eh_misc_subagent_windows.go, dsh_*.go, st_*.go, fl_*.go, col_upgrade.go, col_bf_drain.go, mc_selfjob_windows.go, main.go |
| C settings | S1-S5, S7 | mc_hooksetup_windows.go, mc_setup_windows.go, ss_hheal*.go, ss_qbar.go, db_hooks.go, ss_eh_misc_windows.go |
| D expand | X1-X4 | ex_run.go, ex_pointer.go, pt_bash_compress.go, pt_mcp.go, pt_recovery.go, db_effect_windows.go |
| E markdown | M1-M9, K5 | commands/, skills/**/*.md, examples/, docs |
| F desktop mod | K1-K4 | desktop/token-optimizer-desktop code and tests |
| G page, status line, release CI | T3, S6, C1 | both dashboard.html, statusline.js, native-release.yml |

Not parallel:

- H2-H7 touch st_run.go, fl_main_windows.go and main.go (group B), and shared helpers: run after A-D.
- T2 spreads over files of A, B, C and of the `commands.md` fixes: run alone, last Go edit.
- T4 edits main.go: give it to group B.
- `commands.md` fixes touch `ex_*`, `fl_*`, `rp_*`, `mt_*`, `fa_*`: merge them into D and B, or run after.
- One Go build at a time on this machine; no local `go test`.

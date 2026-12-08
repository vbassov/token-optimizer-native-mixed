# Cut-over plan: Python to `toidx`

State: 2026-12-07, main at 5b83ab37. Read-only research, nothing built or run, no caller changed.
Other sessions were still porting commands and dashboard units; recheck "Not ported" before step 2.
Where this disagrees with `PYTHON-REMOVAL-INVENTORY.md` sections 0-2, this file is newer.

## Not ported yet

| What | State |
|---|---|
| `next`, `apply-safe`, `pilot-report` | in progress (`av_*.go`, uncommitted, no `case` in `main.go` yet) |
| `keepwarm-forecast`, `keepwarm-backfill` | in progress (uncommitted `main.go`) |
| `dashboard --user` / `--serve` (build **and open** the page) | `dashboard-build` only builds, and has no production caller |
| `savings`, `deterministic-candidates` | not ported; named in skills, hints or the injected CLAUDE.md block |
| `quality-cache`, `session-end-flush` as commands | not ported; only the `settings.json` writers need them (area 5) |

## 1. Hooks

Binary: `<root>/native/bin/toidx.exe`, root = `CLAUDE_PLUGIN_ROOT` or the newest sibling version. Missing:
`toidx-launch.sh` -> `toidx-bootstrap.ps1` downloads it; hooks do nothing until then. **Done, no change.**

| Caller (`hooks/hooks.json`) | Python today | To do |
|---|---|---|
| all 16 entries | none by name; `toidx hook` hands off to `module_runner.py` | remove hand-offs and pins ("Removing the fallbacks") |
| SessionStart | **100 % Python**: `ssReady = false` (`ss_run.go`) | set `true` (step 1) |
| Stop, SessionEnd | require an interpreter and `measure.py` (`st_run.go:222`) | drop the requirement |
| `modules` -> desktop mod | see area 3 | - |
| `hooks/run.py`, `python-launcher.sh`, `module_runner.py`, 4 `*_runner.py` | only hand-offs, `TOKEN_OPTIMIZER_NATIVE_HOOK=0`, commands, mod | delete in step 4 |

## 2. Commands and skills

Binary: keep today's `TO_ROOT` resolver, then `X="$TO_ROOT/native/bin/toidx.exe"`; if `! -x`, run
`bash "$TO_ROOT/hooks/toidx-launch.sh" "$TO_ROOT"` and print "toidx is downloading, retry in a minute".
Commands find the plugin from the binary's own path (except `dashboard-build` and `serve`, see area 4).
Run them from Bash: `toidx.exe` is a GUI program, which interactive PowerShell does not wait for.

| Caller | Call today | Replacement |
|---|---|---|
| `commands/quick.md`, `health.md` | `bash python-launcher.sh measure.py quick --json` / `health` (+ `kill-stale`) | `"$X" quick --json` / `health` / `kill-stale` |
| `commands/next.md`, `pilot-report.md`, `apply-safe.md` | same form | same names, **after they land** |
| `token-optimizer/SKILL.md` + `references/*.md` | `"$PY" "$MEASURE_PY" <sub>` | `"$X" <sub>`; replace the `MEASURE_PY`/`PY` discovery block; unported subs above |
| `token-coach/SKILL.md` | `coach`, `quality`, `subagent-cache`, `compact-advice`, `recommendations`, `setup-smart-compact`, `keepwarm-consent-status`, `dashboard --user` | same names; dashboard open is missing |
| `token-dashboard/SKILL.md` | `session-cost`, `collect`, `dashboard --user`, `daemon-status`, `setup-daemon` | same names; dashboard open is missing |
| `fleet-auditor/SKILL.md` | `python3 fleet.py detect\|scan\|audit\|dashboard` | `"$X" fleet ...` |
| `resume-checkpoint/SKILL.md` | `python3 pull_checkpoint.py --prompt ...` | `"$X" pull-checkpoint ...` |
| desktop `README.md` | `python3 measure.py mod-action [--selftest]` | `toidx mod-action` |

## 3. Desktop mod

Binary: the roots `data.ts:244-276` already checks, testing for `native/bin/toidx.exe` instead of
`measure.py`. Spawn it directly; delete the `py -3`/`python`/`python3` probing and the Python messages.
Not checked: whether the mod is loaded in the live install.

| Call (`runMeasure`) | Replacement |
|---|---|
| `status-bar --session S --json` | `toidx status-bar` |
| `mod-action` (stdin) | `toidx mod-action` |
| `keepwarm-decide [headless]` | `toidx keepwarm-decide` |
| `compact-capture --trigger start-fresh`, `resume-lean <sid> --print` | `toidx compact-capture`, `resume-lean` |
| `dashboard --user` | missing (build and open) |

## 4. Daemon and scheduled task

| Caller | Today | Replacement |
|---|---|---|
| task `TokenOptimizerDashboard` (written by Go and Python) | `pythonw dashboard-server.py` or `dashboard-launcher.cmd` | `toidx serve`: flip `ssDmn2LaunchGoDaemon` |
| `serve` child `dashboard`; flush step `dashboard`; SessionStart self-heal | always `measure.py dashboard` | `toidx dashboard` with the same flags (the command port, with its hook budget, self-heal and history; `dashboard-build` stays a harness entry). Register in `dmNativeChildren`, change both spawns |
| `serve` children `collect`, `v5`, `api-manage`, `conversation` | Go, Python on exit 75 | remove the retry |

Needed before the flip:

- `dbNewCtx` takes the plugin root from `CLAUDE_PLUGIN_ROOT` only; the task does not set it. Use the
  binary's path as the other commands do.
- `serve` gets root and version through `--measure-py`. Replace with `--plugin-root`.
- The task would name `<version folder>\native\bin\toidx.exe`. Check that a plugin update rewrites the
  task, or copy the binary to a stable folder in plugin data. Not verified.
- Bump the daemon version so installed Python daemons are replaced.

## 5. `settings.json` writers and status line

Binary: absolute path with a guard, `[ -x "<X>" ] || exit 0; "<X>" ...`; SessionStart hook-heal rewrites
it when the version folder changes and must treat the old Python lines as its own, so it replaces them.

| Writer | Line written today | Replacement |
|---|---|---|
| `setup-smart-compact` | `<py> measure.py compact-capture\|compact-restore ...` (4 lines) | `toidx compact-capture\|compact-restore` |
| `setup-hook`, fossil heal | `<py> measure.py session-end-flush --trigger end` | remove: the plugin's SessionEnd hook does this (decision 4) |
| `setup-quality-bar` (script installs) | `<py> measure.py quality-cache --quiet` | remove (decision 4) |
| status line (`node statusline.js`) | no Python, but **blanks itself when `measure.py` is missing** (`statusline.js:40-50`) | test `hooks/hooks.json` instead; ship this first |
| hint strings: ~110 lines in Go, `dashboard.html`, injected CLAUDE.md block | "run `measure.py ...`" | `toidx` path form |
| archive pointers | already `toidx.exe expand` from the installed binary; the only form once `measure.py` is gone (`ex_pointer.go`) | drop the Python form in step 4 (decision 3) |

## 6. Python started by Go itself

| Site | Today | Replacement |
|---|---|---|
| Stop -> `flush-worker` | needs `--python`, `--measure`; falls back to `session-end-flush-worker` | drop both arguments and `pythonWorker` |
| flush steps (`fl_py_windows.go`) | `flush_worker_steps.py`: dashboard always, the rest on doubt, `post_flush.py` | `toidx dashboard --quiet`; skip and log the rest; remove the `post_flush.py` call (decision 1) |
| `daemon-revive`, `setup-daemon`, `subagent-cache`/`recommendations --python-fallback`, `upgrade-drain`, `expand` | run `measure.py <cmd>` when unsure | print the reason, exit 1 |
| files that resolve, read or hash a plugin `.py` on the native success path | done (`rp_pyfree.go`): a missing file keeps its place, hints name toidx, the hook front door dispatches without the script, `shipped_*` data is in `rp_shipped_hooks.go` | still needing a `.py`: fallbacks, the rows above, areas 4 and 5 |
| `interp == ""` guards (`st_run`, daemon pulse and revive, self-heal, settings writers) | path disabled with no Python installed | delete with `fd_python*.go` and the interpreter record |

## 7. Manifests, file lists, CI

Manifests (`plugin.json`, `marketplace.json`) run nothing. `cloud_kit.py` lists `.py` files for
cloud/Cowork, which this Windows fork does not use: delete it. Binary install is already PowerShell only.

| Workflow | Python | Change |
|---|---|---|
| `native-release.yml` | computes the release tag digest; writes `toidx.lock.json` | `toidx source-digest`; `jq`. **Do this before deleting `native_index.py`** |
| `native.yml` build | compares Go and Python digests | delete the step |
| `native.yml` hooks matrix | 13 `hook_equivalence*.py` + `posttool_bench.py`, Python is the oracle | freeze fixtures once, then delete |
| `tests.yml` `pytest`, `no-python-hook-safety` | Python suite; tests a launcher no hook uses | delete; add "hooks exit 0 with no binary" |
| `refresh-prices.yml` | none: builds and runs `native/pricerefresh` (decision 5) | done |

## Removing the fallbacks (exit 75 and pins)

One change, **before any `.py` is edited or deleted**: a missing or changed pinned file makes every
native hook hand off.

| Mechanism | After |
|---|---|
| hook hand-off (`rgPython`, `posttool.go`, `prr_hook.go`, `ups_run.go`) | exit 0, no output, same one-line reason in `~/.cache/token-optimizer/native-hook/`. Never block a tool call; redaction stays fail-closed (store nothing) |
| command exit 75 | one line "toidx <cmd>: cannot handle this (<reason>)", exit 1. Never exit 75 after a write |
| `pinsMatch`, `*Pins` lists, their tests | delete |
| `TOKEN_OPTIMIZER_NATIVE_*=0` switches that mean "use Python" | delete |

## Order, and the way back

Each Go change reaches installs only after `native-release.yml` commits a new lock; until then hooks
exit 0 and do nothing. A revert has the same short gap.

| Step | Content | Gate to continue | Way back |
|---|---|---|---|
| 0 | finish "Not ported"; the user's memory/startup optimization; review the new commands | they build; CI green | - |
| 1 | switch on, one release each: `ssReady`, `measure.py dashboard` -> `toidx dashboard`, then the daemon task | a few days of hand-off logs with nothing common; dashboard opens | flip the constant back (daemon: also bump its version) |
| 2 | move callers (areas 2, 3, 5). While exit 75 exists: wrap every command in `mcOrPython`, markdown passes `--python-fallback`, the mod reruns Python on 75 (it keeps the stdin) | each command and mod button used once for real | revert the commit; Python is still shipped |
| 3 | freeze golden fixtures; change `native-release.yml`; remove fallbacks and pins | **rehearsal**: copy the plugin, delete every `.py`, run each hook and command against a temporary `CLAUDE_CONFIG_DIR` with no Python on `PATH` | revert; Python files are untouched |
| 4 | delete Python, its tests and CI jobs; version bump | CI green; one day of normal use | tag `last-python` before it; revert the commit |

## Delete in step 4

- `hooks/*.py`, `hooks/python-launcher.sh`.
- Every `.py` under `skills/` (`_measure/`, `detectors/`, `fleet-auditor`, `resume-checkpoint`).
  Delete files, not folders: `pricing/prices.json`, `statusline.js`, assets and markdown stay.
- `tests/`, `native/tests/`, `scripts/*.py`, `scripts/mutations/`.
- Go: pins, hand-off spawns, `fd_python*.go`, `ss_dmn2_template.go`, the `.cmd` launcher writer, the
  daemon's Python child path, `fl_py_windows.go`, the `toidx hook <run.py>` form, and the entry points only
  Python calls (`-cache`, `procs`, `compute`; keep the code the Go dashboard and collect use).
- The CI jobs in area 7.

## Decisions (2026-12-07)

1. **`<config>/extensions/post_flush.py`** (your own script run after each session): **dropped**, no
   replacement. Anyone using it loses it. The call goes at cut-over, together with `fl_py_windows.go`.
2. **Commands nothing calls: port only the user-facing ones** (`doctor`, `purge`, `consent`, `cleanup`).
   Developer and cloud ones are dropped (`benchmark`, `coverage-replay`, `structure-proof`, `cloud-*`,
   `setup-vscode-extension`).
   - Ported, none run for real: `route`, `v5`, `mod-action --selftest`, `doctor`, `drift`, `cohorts`,
     `pricing-tier`, `set-baseline`, `skill`, `mcp`, `security-report`, `purge`, `cleanup`,
     `archive-cleanup`, `consent`.
   - Also dropped: `file-refetch`, `structure-map` (developer diagnostics); `counted-backfill`,
     `pin-baseline` (`collect` does the same work in steps); `check-staleness`, `runway-json` (internal);
     `setup-all-hooks`, `cleanup-duplicate-hooks` (decision 4; SessionStart already removes duplicate
     hooks); `validate-impact` (in no user document). `dashboard-diagnose` is left to the dashboard work.
3. **Old `measure.py expand <id>` pointers: dropped at once**, no forwarder. A resumed old session cannot
   expand what was archived before the cut-over.
4. **Non-plugin ("script") installs: dropped**, with their `settings.json` hooks and the `install.sh`
   self-update.
5. **Price refresh: rewritten in Go** (`native/pricerefresh`, its own module, not part of `toidx`). No
   Python stays in the repo. `refresh_prices.py` and its tests go in step 4.

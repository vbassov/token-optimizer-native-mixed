# Commit D: delete Python

Prepared 2026-12-08 against `9cca454d`. Run the steps in order. Nothing here is executed yet.

## 0. Record the fixtures first (Python must still be there)

Add this job to `.github/workflows/native.yml`, push, then download the artifact. Tag
`last-python` is local only, so CI records from `main`.

```yaml
  record-fixtures:
    runs-on: windows-latest
    timeout-minutes: 45
    steps:
      - name: Exclude the workspace and temp dir from Defender
        continue-on-error: true
        shell: pwsh
        run: Add-MpPreference -ExclusionPath $env:GITHUB_WORKSPACE, $env:RUNNER_TEMP, $env:TEMP, $env:RUNNER_TOOL_CACHE
      - uses: actions/checkout@v7
      - uses: actions/setup-python@v7
        with:
          python-version: '3.12'
      # First: it empties its output folder.
      - name: redaction, destructive commands, keep-warm
        shell: bash
        run: python native/tests/record_fixtures.py "$RUNNER_TEMP/fixtures"
      - name: hooks that overwrite, delete or archive
        if: ${{ !cancelled() }}
        shell: bash
        run: |
          rc=0
          python native/tests/hook_equivalence.py --record "$RUNNER_TEMP/fixtures/posttool" || rc=1
          python native/tests/hook_equivalence_session_start.py --record "$RUNNER_TEMP/fixtures/session-start" || rc=1
          python native/tests/hook_equivalence_stop.py --record "$RUNNER_TEMP/fixtures/stop" || rc=1
          python native/tests/hook_equivalence_compact.py --record "$RUNNER_TEMP/fixtures/compact" || rc=1
          exit $rc
      - uses: actions/upload-artifact@v7
        if: ${{ !cancelled() }}
        with:
          name: golden-fixtures
          path: ${{ runner.temp }}/fixtures
```

Then:

```bash
gh run download <run-id> -n golden-fixtures -D native/toidx/testdata
betterleaks dir native/toidx/testdata
```

Commit the fixtures before deleting anything.

- `record_fixtures.py` has not been run (CI only; `ruff check` is clean). It exits 1 and names each
  case that did not do what it targets. Fix those before continuing.
- **Nothing reads the fixtures yet.** For the four hook sets, the `*_golden_test.go` readers deleted
  in `92203ab0` can be restored from history. `redaction/`, `writes/` and `keepwarm/` need a new
  reader; their format is in the docstring of `record_fixtures.py`, and it can be written after
  Python is gone.
- Go differs from Python on purpose since commit B (settings writers, hint text). In `writes/`,
  `go_differs: true` marks those steps.

Not frozen: reports, dashboard, daemon, collect, codemap, fan-out, prompt, pre-read, guard and
expand. They neither delete or overwrite user files, spend tokens, nor hide secrets.

## 1. Move two files that survivors read

| From | To | Then edit |
|---|---|---|
| `tests/fixtures/redaction_vectors.json` | `native/toidx/testdata/redaction_vectors.json` | `native/toidx/redact_test.go:48` to `filepath.Join("testdata", "redaction_vectors.json")` |
| `tests/fixtures/compact_window_env_vectors.json` | `desktop/token-optimizer-desktop/tests/fixtures/compact_window_env_vectors.json` | `tests/pure/parse.spec.ts:426` to `'../fixtures/compact_window_env_vectors.json'` (drop "Python and" from the test name at :424); path comments at `src/parse.ts:318` and `skills/token-optimizer/scripts/statusline.js:423` |

```bash
mkdir -p native/toidx/testdata desktop/token-optimizer-desktop/tests/fixtures
git mv tests/fixtures/redaction_vectors.json native/toidx/testdata/redaction_vectors.json
git mv tests/fixtures/compact_window_env_vectors.json desktop/token-optimizer-desktop/tests/fixtures/compact_window_env_vectors.json
```

The second one is not in `CUTOVER-PLAN.md`: without it the `desktop-mod-pure` CI job fails.

## 2. CI

`.github/workflows/tests.yml`

- Delete the jobs `pytest` and `no-python-hook-safety`. Keep `desktop-mod-pure`. Rewrite the header.
- Replace `no-python-hook-safety` with a "hooks exit 0 with no binary" check: on `windows-latest`,
  with no `native/bin/tokopt.exe`, run one `hooks/hooks.json` command with downloads off
  (`TOKEN_OPTIMIZER_NATIVE_DOWNLOAD=0`) and expect exit 0.

`.github/workflows/native.yml`

- `build`: delete the `setup-python` step. In the digest step delete `py_digest` and its comparison;
  keep Go against `source-digest.sh`; drop "native_index.source_digest" from the step name.
- Delete the `hooks` job (the whole matrix and `posttool_bench`) and `record-fixtures`.
- Rewrite the header (it describes the `hooks` job) and the "run.py" comment on the Defender step.
- Keep `rehearsal`: `rehearsal.ps1` already copies the plugin without any `.py` file. Remove its
  `continue-on-error` once its to-do table is empty.

`native-release.yml`, `refresh-prices.yml`, `upstream-watch.yml`: no change.

## 3. Delete

855 tracked `.py` files, plus their data.

```bash
git rm -r tests native/tests scripts
git rm 'hooks/*.py' hooks/python-launcher.sh
git rm -r skills/token-optimizer/scripts/_measure/_vendor skills/token-optimizer/scripts/fixtures
git rm 'skills/*.py'
git ls-files '*.py'
```

The last command must print nothing.

- `tests/test_statusline_next_action.js` goes with `tests/`: it covers display text only, and no CI
  job runs it.
- `scripts/` is only `.py` files and `mutations/`.

### Must stay

| Path | Why |
|---|---|
| `hooks/hooks.json`, `tokopt-launch.sh`, `tokopt-bootstrap.ps1` | the hook front door. `hooks.json` keeps its `.py` names: they are Go dispatch keys |
| `skills/token-optimizer/scripts/` (the folder) | `rpHookScriptPath` needs the parent folder of a dispatch key; `statusline.js` keeps it |
| `skills/token-optimizer/scripts/statusline.js` | the status line (`ss_settings_hooks.go`) |
| `skills/token-optimizer/pricing/prices.json` | plugin root marker (`ex_run.go`) and prices |
| `skills/**/assets`, `references`, `examples`, `SKILL.md` | the skills; `dm_serve_test.go` reads `assets/dashboard.html` |
| `.claude-plugin/` | Go reads `plugin.json` |
| `native/pricerefresh`, `native/toidx/dbassets` | Go; `dbassets` is embedded |

### Checked: safe to delete although Go names them

- `_measure/first_call_context.py`, `setup_step.py`: `db_trends_setup_windows.go` falls back to
  built-in hashes, and both match the current files.
- `shipped_hook_templates.py`, `shipped_starter_hooks.py`: `ss_hheal.go` and `pg_cleanup_windows.go`
  fall back to `rp_shipped_hooks.go` (293 embedded lines cover both).
- `measure.py`, `fleet.py`: `rp_pyfree.go` and `fa_adapter_windows.go` handle them being gone, and
  hint text switches to `tokopt` by itself.
- `native/source-digest.sh` and `sourceDigest` hash only `*.go`, `go.mod`, `go.sum`.

## 4. Config

- `.gitignore`: delete `__pycache__/`, `*.pyc`, `*.pyo`, `*.egg-info/`, `.venv/`, `venv/`,
  `.pytest_cache/`, `.regression-guards-tmp/`, and the golden-run comment and line (57-58) unless a
  restored golden test writes there.
- `.gitattributes`: delete the `*.py` line.
- `.betterleaksignore`: keep (fingerprints of past commits).

## 5. Text that still names Python

`README.md`, `native/README.md` and the uninstall docs are already Go-only. Left:

| File | What |
|---|---|
| `skills/token-optimizer/references/cli-reference.md:47` | two `python3` commands |
| `skills/token-optimizer/references/token-flow-architecture.md:320`, `skills/token-coach/references/deterministic-stages.md:49` | check whether it means the user's code or the plugin |
| `skills/token-coach/assets/coach-dashboard-tab.html:3,18` | `measure.py` |
| `skills/token-optimizer/assets/fleet-demo.html:543,641-645` | `measure.py`, `fleet.py` in demo text |
| `skills/token-optimizer/assets/dashboard.html:6799` | "Python"; same line in `native/toidx/dbassets/dashboard.html`, change both |
| `statusline.js` | `:7` install hint names `measure.py`; other mentions are comments |
| `docs/METHODOLOGY.md`, `docs/STATE-MACHINES.md`, `docs/solutions/security-issues/custom-redaction-patterns-placeholder-safety.md` | describe Python files: add "Python paths refer to files removed in 6.0.0; see git history" at the top instead of rewriting (not tag `last-python`, which is the older published 5.13.76) |
| `docs/STATE-MACHINES-REVIEW-LOG.md`, `CHANGELOG.md`, `native/*-spec.md`, `native/handoffs/` | history: leave |
| `native/CUTOVER-PLAN.md`, `native/PYTHON-REMOVAL-INVENTORY.md` | finished plans: delete or leave |

`statusline.js:48` goes blank only if both `measure.py` and `hooks/hooks.json` are missing: no edit.

## 6. Verify

1. In `native/toidx`: `gofmt -l .`, `go vet ./...`, `go build ./...`. No `go test` on the PC.
2. Push with the old version number. CI: `go test`, `rehearsal`, `desktop-mod-pure`.
3. `native-release.yml` runs (`native/toidx/**` changed); wait for `native/tokopt.lock.json`, then
   Commit E.

Never run `keepwarm-tick` or `keepwarm-decide headless` on the PC: they spend money.

## Separate, not part of D

`source-digest.sh` skips `native/toidx/dbassets`, which is embedded in the binary. A change to
`dashboard.html` alone would not publish a new binary.

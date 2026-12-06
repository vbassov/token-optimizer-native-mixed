# Dashboard port contract (package C2)

Status: stage 1 (written 2026-12-04). Owner of the foundation: the C2 stage-1 session.
Goal: `generate_standalone_dashboard` (and the status-bar cache) run in Go with no Python, byte-for-byte
the same data model and the same HTML, then the Python is deleted. No feature cuts.

Read with: `native/PYTHON-REMOVAL-INVENTORY.md` (section 6, package C2), `native/README.md`,
`native/dashboard-data-shape.md` (field names of the data model, generated from a real page).

Contents: 1 What is reachable. 2 Entry points and outputs. 3 The build, step by step. 4 Data model
(every top-level key: producer, inputs, unit). 5 Numeric and time semantics. 6 Inputs catalogue.
7 Work units (sizes, dependencies, files, waves). 8 Oracle and how a unit is verified. 9 Go foundation
API. 10 Known quirks, risks, decisions still open.

---

## 1. What is reachable (exact method, so the numbers can be rechecked)

`generate_standalone_dashboard` is `_measure/dashboard.py:1294-1678` (385 lines). It calls about 45
functions directly (listed in section 3); every data key below is one call or a few.

Static call graph (AST, all `*.py` under `skills/token-optimizer/scripts`, excluding tests/fixtures/_vendor;
`_measure_facade.X` resolved by name across `_measure/*`, `from . import m` / `import m` resolved to the module,
`self.X` to the same class; names in strings are NOT followed). Script: `native/tests/dashboard_callgraph.py`.

| Measure | Value |
|---|---|
| Functions reached from `generate_standalone_dashboard` | 1,009 |
| Their body lines | **29.4k** (upper bound: name-based facade resolution links same-named private helpers) |
| Union of the per-key producer closures (section 4) | 992 functions, 28.7k lines |
| Same graph, inventory's coarser estimate | 38.9k (includes string-registered paths) |

By file (reachable body lines, upper bound): `savings.py` 4.9k, `audit.py` 3.1k, `quality_archive.py` 2.2k,
`sessions.py` 1.9k, `cache_policy.py` 1.6k, `daemon.py` 1.5k (health only), `dashboard.py` 1.3k,
`trends.py` 1.3k, `credential_patterns.py` 0.8k, `pricing.py` 0.75k, `lifecycle.py` 0.64k, `runtime.py` 0.6k,
then ~60 files of 50-500 lines (`subscription_audits`, `session_effect`, `limit_units`, `native_compute`,
`nudge_followthrough`, `like_for_like`, `baseline_provenance`, ...).

Most of `savings.py` (7,151), `cache_policy.py` (6,330), `audit.py` (5,807), `quality_archive.py` (6,814),
`daemon.py` (6,815) and `lifecycle.py` (5,517) is CLI, keep-warm tooling, hook installers and report printers
that the dashboard never calls. Port only what a unit's list names.

**What the static graph misses (keep):**
- `detectors/` (1,730 lines): `audit.generate_coach_data` imports `detectors.registry.run_all_detectors`
  (`audit.py:4252`) and `detectors.websearch_routing` (`audit.py:4235`) inside the function body. The registry
  runs 12 detectors (`retry_churn, tool_cascade, looping, overpowered, weak_model, bad_decomposition,
  wasteful_thinking, output_waste, cache_instability, respond_to_bash, pdf_ingestion(inline), websearch_routing`)
  and `triage`. All stay (unit `coach-detectors`).
- Callbacks passed as data (`TRANSCRIPT_DETECTORS`, per-feature tables in `savings.py`/`limit_units.py`) and the
  asset renderer `dashboard_assets.inline`.
- The facade (`measure.py`) constants the code reads as `_measure_facade.NAME` (`PRICING_TIERS`,
  `TOKEN_OPTIMIZER_VERSION`, `_DASHBOARD_SHAPE_MARKER`, `_STATUS_BAR_*`, ...): list in section 6.3.

Already native in Go (reuse, do not rewrite): transcript parsers `session.go` (`_parse_session_jsonl`),
`turns.go` (`parse_session_turns`), `counted.go` (`counted_subagents.walk/index_results`), `product.go`
(`transcript_product.scan`), `detect.go` (detector transcript projection), pricing formula inside `compute.go`,
quality score `pt_quality_score.go` + `pt_quality_parse.go` + `pt_quality_window.go`, redaction `redact.go`,
SQLite `pt_sqlite.go` (`pyConnect`, `pyConnectRO`, Python-compatible transactions), process table
`procs_windows.go`, Python numerics/JSON `pyn.go` / `pt_json.go` (`pyNum`, `pySumN`, `pyRoundN`, `pyDumps`,
`pyObj`), env/paths `pt_env.go` (`ptClaudeHome`, `ptPluginDataDir`, `ptSnapshotDir`), `ptQEnv`.
Sibling packages: C1 (`col_*.go`, writes trends.db), D1 (`dm_*.go`, daemon; calls the dashboard build).

---

## 2. Entry points and outputs

### 2.1 Callers of the build
| Caller | Call | Notes |
|---|---|---|
| Stop/SessionEnd flush worker | `lifecycle._run_session_end_flush_worker` -> `generate_standalone_dashboard(quiet=True)` | throttled: skip if `dashboard.html` mtime < 60 s (`quiet and not force`) |
| ensure-health (version mismatch) | `generate_standalone_dashboard(force=True)` | `force` bypasses only the 60 s throttle, never the downgrade guard |
| Daemon (`dashboard-server.py`, D1) | `measure.py dashboard --quiet [--force] [--days N]` child | regen on stale page and `POST api/regenerate` |
| CLI | `measure.py dashboard [--user] [--serve]` (`_dispatch_dashboard`, `dashboard.py:1681`) | `--serve` stays out of scope for C2 (D1 owns serving) |
| Hook budget self-heal | `_arm_dashboard_selfheal_on_timeout` (`quality_archive.py`) | only under a hook: spawns a detached retry |

### 2.2 Files written by the build
| Output | Path | Content | Readers |
|---|---|---|---|
| Standalone HTML | `DASHBOARD_PATH` = `<snapshot dir>/dashboard.html` (default `~/.claude/_backups/token-optimizer/`) and ALSO `<runtime dir>/_backups/token-optimizer/dashboard.html` (`legacy_dashboard`, written when different) | template + inlined JS/fonts + `window.__TOKEN_DATA__ = <json>;` | browser, daemon (serves the file), `ensure-health` staleness check |
| Sidecar | `dashboard.meta.json` next to each HTML written (`Path.with_suffix(".meta.json")`) | `json.dumps({"version": TOKEN_OPTIMIZER_VERSION, "shape": "estimated_volume_transformation_usd"})` (default separators) | SessionStart staleness check (`_dashboard_meta_is_fresh`), downgrade guard |
| Data JSON | embedded in the HTML only | `json.dumps(data, ensure_ascii=True, default=str)` then `"</"` -> `"<\\/"` | the page, `dashboard-server.py` (greps the page, serves it) |

The standalone build does not write a separate data JSON file; the page is the data carrier. (`/api/session-turns`
and friends are D1.) A Go-native build will additionally expose the data model in-process as `pyObj`
(section 9) so tests and D1 can read it without parsing HTML.

### 2.3 Status-bar cache (separate producer, same package)
`status-bar --session S [--sync]` (`dashboard.py:2584-3345`, `status_bar_refresh.py` 253, `status_bar_lock.py` 117,
`poc_commands.status_extras`). Output files under `<snapshot dir>/status-bar/`:

| File | Writer | Content | Readers |
|---|---|---|---|
| `global.json` | `status_bar_refresh.write_cache` (atomic: `.global.json.<32 hex>.tmp` + `os.replace`, 3 retries on `PermissionError`, then `global-pending-<32 hex>.json`) | `{schema:1, computed_at, savings, reason, stale, last_attempt, failures, refresh_failed, ...status_extras}`; `savings` = `{unit:"tokens", session_tokens, session_usd, daily[30 x {date,tokens,usd}], total_30d_usd, total_30d_tokens, total_30d_measured_tokens, savings_headline, keepwarm_note, computed_at}` | `statusline.js`, desktop mod (`hooks/data.ts` through `status-bar --json`), `status_bar_payload` |
| `global-pending-*.json` | same, when `global.json` is locked by a reader | same | `read_cache` picks max(`computed_at`, `last_attempt`, mtime_ns) |
| `session-<key>.session` | `status_bar_refresh._save_session` | `{session_tokens, session_usd}`, reused 300 s (30 s retry window after a failure, mtime tricks) | `for_session` |
| `global.refresh.lock` | `status_bar_lock` (token + PID, stale after 120 s) | lock token | refresh child |
| `compactions-*.json` | `_status_bar_compactions` | per-session compaction cache | `status_bar_payload` |

Retention: `.json/.session` older than 30 days and `.tmp/.stale/.release` older than 1 day are deleted on each write.
`status_bar_payload` (`dashboard.py:3141`) is the JSON the CLI prints (schema 1; keys `schema, session_id, savings,
savings_state, savings_age_s, savings_refresh_failed, savings_reason, refresh_started, last_request_epoch,
cache_lifetime, cache_expires_at, cache_warm, cache_source, cache_model, compactWindow{tokens,source},
last_checkpoint_epoch, earlier_checkpoint, compactions`); non-finite floats become `null`
(`_status_bar_finite`), `json.dumps(..., allow_nan=False)`.
The computation `_status_bar_savings_or_reason` needs units `savings-*` (it reuses `_get_merged_savings`,
`_counted_cumulative_summary`, `_action_savings_components`, `savings_headline.build`): its port is the last
task of the savings chain (unit `statusbar-compute`, wave 5). The cache writer/reader/lock (everything that
needs no savings math) belongs to the foundation (`db_statusbar.go`).

---

## 3. The build, step by step (`dashboard.py:1294-1678`)

Everything marked [F] is foundation; the other steps call a unit (section 4).

1. `days` = `dashboard_history.resolve_days(dashboard_history.load(RUNTIME_DIR), TRENDS_DB)`:
   `<runtime dir>/token-optimizer/dashboard-history.json` (symlink or > 1024 bytes -> 30; `days` must be `"all"` or int
   1..365000); `"all"` -> `max(30, (today - earliest activity day).days + 1)` read from `trends.db` read-only
   (`session_log.date/first_activity_day`, then `daily_usage_json`, `parent_daily_usage_json`, `daily_calls_json`
   keys), else 1900-01-01 baseline. [F]
2. Throttle: `quiet and not force and DASHBOARD_PATH.exists()` and age < 60 s -> return path. [F]
3. `_running_under_hook()` -> `_arm_dashboard_selfheal_on_timeout(days)` (spawns a detached retry; D1/F decision, section 10).
4. Downgrade guard: `_dashboard_on_disk_is_newer(DASHBOARD_PATH)`: HTML >= 4096 bytes, sidecar present and parseable,
   sidecar semver > ours (`_parse_semver`: strip `v`, drop `-pre`/`+build`, pad to 3 ints) -> print/return, fail-open. [F]
5. Template `assets/dashboard.html` must exist (else `Error: dashboard template not found` and `None`). [F]
6. `native_index.warm_window(max(days,30))`: a batch pre-warm of the native parsers. In Go the parsers are in-process;
   this step disappears (units call the parsers directly) but the cache dirs (`toidx/<profile>/v2`, compute cache)
   are the same files, so a mixed Python/Go period stays coherent.
7. Build the sections, in this order (each may swallow its own exception as noted): `measure_components`,
   `calculate_totals`, `get_session_baselines(5)`, `detect_calibration_gap`, `detect_context_window` ->
   **snapshot**; `_collect_trends_data(days)` -> **trends** (exception -> `None`); `_collect_health_data()` -> **health**
   (exception -> `None`); `generate_auto_recommendations(components, trends, days)` -> **plan** (+count);
   `generate_coach_data(components, trends)` -> **coach** (exception -> `None`); `_collect_quality_for_dashboard()`
   -> **quality**; `_collect_hook_status_for_dashboard()` -> **hooks**; `_collect_management_data(components, trends)` ->
   **manage**; per-turn preload -> **session_turns**; `_load_pricing_tier()`; two `_build_ttl_period_summary` (7, 30) ->
   **ttl_period_summary**; lightweight memory health -> **memory_review**; CLAUDE.md summary ->
   **claude_md_health**; inside `savings.build_memo()`: `_dashboard_savings_data(days=30, include_billing_mode=True)`
   (+ `keepwarm_billing_mode`) -> **savings**; `_cache_ttl_waste_cached(30)` + keep-warm blocks -> **cache_health**;
   `runway_snapshot(30, token_headline)` -> **runway**.
8. Assemble `data` (30 keys, fixed order, section 4). `capacity_gain.attach(savings_data)`,
   `archive_health.replacement_check`, `feature_health.collect`, `coverage_report.collect`, `holdout_report.collect`,
   `generated_at = datetime.now().isoformat()` (local, naive, microseconds), `_get_v5_savings_recommendation`,
   `detect_runtime`, `runtime_name_for_humans`. `_sanitize_dashboard_paths(data)` rewrites
   `trends.daily[].session_details[].jsonl_path` with `_display_path` (home prefix -> `~`), `quality.session_file` to the file
   name, `memory_review.target` with `_display_path`. [F, with unit outputs as input]
9. Render [F]: read the template (UTF-8), `dashboard_assets.inline(template, assets_dir)`: replace each
   `/*@include NAME.js*/` (6 markers: `savings_story, first_call_context, feature_health, coverage_funnel, holdout_card,
   keepwarm_health`) with the file text where `</script` -> `<\/script` (a missing file leaves the marker); replace the first
   `/*@fonts*/` with `@font-face` rules (2 families: Space Grotesk `300 700`, JetBrains Mono `300 500`, woff2 as base64
   `data:` URIs, joined by `\n`). Then `data_json = json.dumps(data, ensure_ascii=True, default=str)`,
   `data_json.replace("</", "<\\/")`, and replace the FIRST `window.__TOKEN_DATA__ = null;` with
   `window.__TOKEN_DATA__ = <data_json>;`. Placeholder missing -> warning, `None`.
10. Write [F]: for each of `{DASHBOARD_PATH, legacy_dashboard}` (a set: iteration order is not defined, the content is
    identical): mkdir parents, `mkstemp(.dash-*.tmp)` in the same dir, write UTF-8 through `os.fdopen(fd, "w", encoding="utf-8")`:
    text mode, so on Windows every `\n` of the page becomes `\r\n` (verified: a real page on disk has CRLF line endings; the
    one-line data JSON has none). The Go writer must write CRLF or the page's sha256 differs. `os.replace`. Any `OSError` on
    a path skips that path; none written ->
    `[Error] Failed to write dashboard to any path`, `None`. Then the sidecar for each path that exists (atomic, fail-soft).
11. Print (non-quiet): progress lines and `Dashboard: <path>`, `Local:  <file uri>`, `Remote: <python> <measure.py> dashboard --serve`.
    Quiet is the hook/daemon mode; verbose output text is not compared (CLI only).

Exceptions and fail-open rules inside the sections are part of the contract; every unit lists the `except` branches it must keep.

---

## 4. Data model: every top-level key

Order is the order of the `data` dict literal (`dashboard.py:1568-1599`). Sizes: "own" = lines of the producer
functions named, "closure" = static upper bound of everything they reach (section 1).

| # | Key | Producer (Python) | Own lines | Closure (ub) | Main inputs | Unit |
|---|---|---|---|---|---|---|
| 1 | `runway` | `savings.runway_snapshot` (`savings.py:2304-2692`) + `_weekly_full_savings`, `_runway_routing_lever`, `_runway_saved_tokens`, `limit_units.plan_limits_summary` (490), `runway_all_in.safe_extra_work`, `weekly_activity`, `cache_policy._keepwarm_read_meters` | 389 + ~900 | 15.8k (mostly shared with savings) | merged savings (`token_headline`), `rate-limits.json`, `weekly_full_value.json`, `subagent_pool.json`, pricing tier | `runway` |
| 2 | `snapshot` | `audit.measure_components` (`audit.py:655-1155`, 500), `calculate_totals` (1157), `runtime.get_session_baselines` (41), `detect_calibration_gap` (2682), `detect_context_window` (1606) with `_resolve_compact_window` (1475, 117) | ~1.2k | 2.0k | `~/.claude` (settings, CLAUDE.md, memory, skills, agents, commands, plugins, `.mcp.json`, hooks), env (`CLAUDE_MODEL`, ...), `snapshot_before.json`, `baseline_state.json` | `snapshot` |
| 3 | `audit` | literal `{}` | 0 | 0 | none | foundation |
| 4 | `plan` | `audit.generate_auto_recommendations` (`audit.py:3252-3685`, 434) + `subscription_audits.append_claude_recommendations` + `lifecycle._resolve_feature_env`, `_model_routing_handled_elsewhere`, `_is_plugin_installed`; `auto_plan if auto_plan else None` (a string, `None` when empty) | 434 + 442 | 1.7k | snapshot + trends + settings | `plan` |
| 5 | `trends` | `dashboard._collect_trends_data` (2409) -> `_collect_trends_from_db` (1819) / `_query_trends_db` (1869-2235, 367) / `_query_dashboard_population_metrics` (2236) / `_collect_trends_from_jsonl` (2262, fallback) / `_collect_git_commits` (2339, runs `git`) + `first_call_context.collect` + `setup_step.collect` + `structural_value.card_resolver` | ~1.1k | 9.6k (ub) | `trends.db` (`session_log, daily_stats, model_daily, skill_daily, subagent_daily, savings_events, compression_events, session_activity, token_optimizer_meta`), transcripts (fallback), installed skills | `trends` |
| 6 | `health` | `daemon._collect_health_data` (`daemon.py:1400-1591`) + `_collect_windows_claude_sessions` (136), `_collect_posix_*` (skip: Windows only), `_find_session_version_for_pid` (75), `session_activity.activity`, `_resolve_runtime_bin`, `_semver_key`, `_format_elapsed` | ~1.5k | 2.1k | process table (`toidx procs` exists), `plugin_env`, `toidx.lock.json`, session activity files | `health` |
| 7 | `coach` | `audit.generate_coach_data` (`audit.py:3928-4728`, 800) + `_coach_*` helpers (3792-3927), `_coach_costly_prompts`/`_extract_costly_prompts`, `quality_archive._coach_compact_advice_block`, `compact_advice` (5896-6070, 175) + `_advice_session_data` (115), `sessions._analyze_subagent_costs`, `trends._get_compression_coverage`, `subscription_audits.append_coach_findings`, `cache_policy._recs_*`, `pricing._simulate_model_switch`, `deterministic_candidates` (1,268, `_deterministic_candidates_data`), `detectors/*` (1,730) | 800 + ~2.6k + 1.27k + 1.73k | 13.4k (ub) | components, trends, transcripts (10 most recent sessions for detectors), `compact_advice_cache.json`, `compute-models.json`, `quality-cache-*.json` | `coach-*` (4 units) |
| 8 | `quality` | `quality_archive._collect_quality_for_dashboard` (1919) -> `compute_quality_score` (1135-1682, 548) + `_parse_jsonl_for_quality` (465-793, 329) | ~900 | 2.6k | newest transcript, `live-fill.json`, settings | `quality` (Go: `pt_quality_*` already ports score/parse; the unit = dashboard-flavoured call + equivalence) |
| 9 | `manage` | `dashboard._collect_management_data` (`dashboard.py:823-946`, 122) -> `measure_components`, `lifecycle._get_v5_feature_status` (34), `_read_settings_json`, skills/MCP listing | ~300 | 2.1k | components, settings, `.mcp.json`, skills dirs, `claude_desktop_config.json` | `manage` |
| 10 | `hooks` | `dashboard._collect_hook_status_for_dashboard` (773) + `owned_hooks` (420) + `hook_provenance` | ~300 | 0.4k | `settings.json`, `hooks.json` | `hooks` |
| 11 | `savings` | `savings._dashboard_savings_data` (1252-1319) -> `_get_merged_savings` (6057) -> `_merged_savings_uncached` (6076-6232), `_get_savings_summary`, `_savings_since_install` (6243), `_counted_cumulative_summary` (1124), `_action_savings_components` (5997), `savings_headline.build`, `structural_report.skill_listing_budget`, `cost_per_message_trend.query`, then `capacity_gain.attach` and `billing_mode` | see section 7 (13 units) | 16.3k (ub) | trends.db (all savings tables), transcripts, pricing | `savings-*` |
| 12 | `archive_replacement_check` | `archive_health.replacement_check` -> `archive_verify` | 33 | 0.03k | `tool_outputs`/manifests (sqlite_master) | `small` |
| 13 | `cache_health` | `cache_policy._cache_ttl_waste_cached` (301) -> `ttl_period.cache_health` (57) -> `_get_cache_ttl_waste` (16-298, 283) + `ttl_file_memo` + `keepwarm_cache_health_block` (4008-4076) + `keepwarm_economics` + `keepwarm_auto.health_block` + `keepwarm_safety` parts | ~1.0k | 1.7k | transcripts (`turns` profile), `cache_health.json`, `rate-limits.json`, config flags (`keepwarm_*`) | `cache` |
| 14 | `feature_health` | `feature_health.collect` (271 file, 177 reached) | 177 | 0.18k | `session_log`, sqlite_master | `small` |
| 15 | `coverage_funnel` | `coverage_report.collect` (295 file, 68) | 68 | 0.07k | `bash_coverage` | `small` |
| 16 | `holdout` | `holdout_report.collect` (89 reached) | 89 | 0.09k | `holdout_sessions`, `savings_events` | `small` |
| 17 | `standalone` | literal `True` | 0 | 0 | | foundation |
| 18 | `auto_plan` | literal `True` | 0 | 0 | | foundation |
| 19 | `generated_at` | `datetime.now().isoformat()` | 0 | 0 | local clock (naive) | foundation |
| 20 | `pricing_tier` | `pricing._load_pricing_tier` | 11 | 0.15k | config flag `pricing_tier` | `small` |
| 21 | `pricing_tier_label` | `pricing._pricing_tier_label` | 3 | | | `small` |
| 22 | `pricing_tiers` | `{k: v["label"] for k,v in PRICING_TIERS.items()}` (4: anthropic, vertex-global, vertex-regional, bedrock) | 0 | | facade constant | foundation |
| 23 | `ttl_period_summary` | `dashboard._build_ttl_period_summary(7)`, `(30)` (2433-2480) | 49 | | session cache TTL evidence (`ttl_period.py`) | `small` |
| 24 | `session_turns` | preload loop in the generator (`dashboard.py:1403-1455`) + `sessions.parse_session_turns` (native `turns.go`) | ~60 + 1.0k closure | | `trends.daily[:7].session_details[].jsonl_path`; knobs `TOKEN_OPTIMIZER_TURN_PRELOAD_MAX` (default 40, 0 when the daemon answers), `TOKEN_OPTIMIZER_TURN_PRELOAD_MAX_BYTES` (8,000,000) | `session-turns` |
| 25 | `memory_review` | inline block (`dashboard.py:1472-1499`) + `audit._mr_parse_memory_index`, `_mr_scan_topic_files`; line limit `_MR_MEMORY_LINE_LIMIT` | ~140 | | `memory_md` path from components | `small` |
| 26 | `claude_md_health` | inline block (`dashboard.py:1501-1522`) | 22 | | components, coach `patterns_bad` | foundation (assembly) |
| 27 | `v5_recommendation` | `lifecycle._get_v5_savings_recommendation` (3789-3858) | 70 + ~400 | 0.5k | settings, config flags, plugin install state | `manage` (shares `_get_v5_feature_status`) |
| 28 | `version` | `TOKEN_OPTIMIZER_VERSION` (`_read_plugin_version`) | | | `plugin.json` | foundation |
| 29 | `runtime` | `runtime_env.detect_runtime()` (always `claude`) | 10 | | | foundation |
| 30 | `runtime_label` | `runtime_env.runtime_name_for_humans()` | 10 | | | foundation |

Nested cards of `savings` (58 keys, order as Python builds them; listed in `native/dashboard-data-shape.md`): `resume_lean_verified,
feature_net, round_trip_unknown, expand_round_trip_tokens, expand_round_trip_usd, total_tokens, total_cost_usd, total_events,
compression_unpriced_tokens, oneshot_pricing, compression_unpriced_credit_tokens, compression_unpriced_debit_tokens, by_category,
category_labels, daily_avg_usd, period_days, pricing_detail, repriced_to_session_mix, reprice_detail, structural_detail,
structural_potential, uncaptured_runtime, behavioral_estimate, model_routing, output_waste, cache_drop, contamination_exit,
handover_rerun, retrieval_serve, before_after, stale_reads_reclaimable, progressive_disclosure, one_time_setup, keepwarm_estimated,
autocompact_window_estimated, mod_fresh_estimated, mod_compaction_actions, cold_guard_estimated, hint_followed, nudge_followed,
verbosity_steer, resume_lean_estimated, checkpoint_restore_estimated, verbosity_output_estimated, cost_per_message_trend,
skill_listing_budget, since_install, counted_cumulative, counted_period, token_type_breakdown, token_headline, session_effect,
action_savings, savings_headline, counted_headline, overall_headline, billing_mode, capacity_gain`. Which keys exist depends on the
state (a card is `null` or absent when its feature never fired); the A/B scenarios cover both.

Dynamic key spaces (map keys are data): `snapshot.components.*`, `trends.tool_calls`, `trends.subagents`, `trends.model_mix`,
`trends.skills.used`, `session_turns`, `savings.by_category`, `savings.feature_net`.

---

## 5. Numeric, ordering and time semantics that must match

The dashboard is a numeric report; every one of these has already caused diffs in the earlier ports (`native/README.md`).

1. **Sums**: Python 3.12+ `sum()` of floats uses Neumaier compensation. Use `pySumN` (`pyn.go`) for every `sum(...)` over floats;
   a plain `+=` loop is a different result in the last bit and that bit shows up through `round(x, 6)`. Integer sums stay `int`
   (arbitrary precision in Python: guard overflow with `ptQFail`-style checks above 2^63).
2. **Rounding**: `round(x, n)` is round-half-to-even on the exact binary value (`pyRoundN`); `round(x)` returns `int`; `max(0, x)` returns the
   *int* `0` when `x <= 0` and `x` otherwise (type preservation: `0` vs `0.0` is visible in JSON); `int(x)` truncates; `x // y`, `%` use floor semantics.
3. **int vs float**: JSON output must show `1` vs `1.0` exactly as Python does. Carry `pyNum` (int|float) through arithmetic; true division
   is always float, `a * b` of an int and a float is float, `sum([])` is `0` (int), `float("nan")`/`inf` are written by `json.dumps` as
   `NaN`/`Infinity` (the page's JSON.parse would reject them: units that can emit them must be tested; the status bar nulls them).
4. **JSON encoding**: `json.dumps(ensure_ascii=True, default=str)` (default separators `", "` / `": "`), `\uXXXX` lowercase hex, surrogate pairs
   for astral code points; float repr = shortest round-trip (`pyRepr`); dict key order = insertion order; `default=str` applies to `Path`,
   `datetime`, `set`-like values (a `set` is NOT JSON-serialisable even with `default=str`: it becomes `str(set)` like `{1, 2}`; check units that
   put sets in the model).
5. **Local time**: `datetime.now()`, `date.today()`, `datetime.fromtimestamp()`, `astimezone()` are local-zone, naive unless stated. Savings
   events carry **naive local ISO** timestamps; "today", day buckets (`_realized_savings_buckets`) and `cutoff` are local days. `astimezone()` rounds a
   timestamp to the nearest second before conversion (documented in `native/README.md`). Decision pending (section 10): Go uses `time.Local`;
   the A/B harness runs on UTC runners; DST behaviour needs targeted Go tests with an injected zone.
6. **Sorting**: Python `sorted` is stable and compares strings by code point (not locale): use `sort.SliceStable` with byte-wise/rune-wise compare
   (UTF-8 byte order equals code point order). Tuples compare lexicographically with `None` raising `TypeError` (units must reproduce which inputs raise).
7. **Dict/set iteration order**: dicts are insertion ordered; `set` iteration order of strings is hash-randomised (PYTHONHASHSEED) so any output that
   depends on set order is already non-deterministic; scenarios must not depend on it. The harness sets `PYTHONHASHSEED=0`; find these cases
   during porting and sort (record each in the quirks ledger).
8. **Text**: `str.strip()` strips Unicode whitespace, `str.lower()` is full Unicode (use `strings.ToLower` + the existing `pyre.go`/`ups_casefold.go`
   tables for the special cases), `len(str)` counts code points (`pyStrLen`), slices are by code point (`pyHead/pyTail`), `splitlines()` splits on
   10 line-boundary kinds (`pySplitlines`), `str.format`/`%` float formatting follow C rules (`pyFormatG`).
9. **Files**: text mode reads decode as UTF-8 with `errors` per call site (`replace` vs strict raising `UnicodeDecodeError` caught as `ValueError`);
   `Path.exists()`/`is_file()` follow symlinks; `Path.expanduser`, `Path.resolve` (Windows: `\\?\` and 8.3 handling) matter for `_display_path`.
10. **Time budget**: Python runs the build under a hook budget (20 s flush worker, 45 s `REGEN_STEP_TIMEOUT`) and raises `_HookTimeout`
    (BaseException). The Go build must honour a deadline through `dbCtx` and abort without leaving `.dash-*.tmp` files.

---

## 6. Inputs catalogue

### 6.1 `trends.db` (`<snapshot dir>/trends.db`, written by C1 `col_*.go` / `measure.py collect` and by hooks)
Opened read-only (`file:...?mode=ro`, `busy_timeout`); the build never creates or migrates it, except the status-bar retry that calls
`_init_trends_db` on `no such column|table` (delegate to C1's `col` schema code).
Tables read by the dashboard (reached functions): `session_log, session_log_aliases, daily_stats, model_daily, skill_daily, subagent_daily,
usage_request_claims, savings_events, compression_events, session_activity, token_optimizer_meta, schema_migrations, counted_reread,
counted_savings_events/compression_events (views, `_ensure_counted_views`), counted_day_close, counted_corrections, overall_day_close,
overall_corrections, nudge_events, autocompact_receipts, mod_fresh_receipts, mod_action_receipts, mod_action_observations,
lean_receiver_generations/candidates/scans/state, to_session_evidence, archive_void_evidence_v, archive_full_fetches, first_read_confirmations(+scopes),
bash_coverage, holdout_sessions, setup_budget_observations, setup_connector_actions, mcp_archive_*, spool_receipts`.
The transcript index `transcript-index.db` (`transcript_stream.py`) is read for transcripts over 96 MB.

### 6.2 Files
`<claude dir>`: `settings.json`, `settings.local.json`, `.claude.json`, `CLAUDE.md`, `CLAUDE.local.md`, project `CLAUDE.md` chain
(`project_md_walk`), `rules/*.md`, `skills/*/SKILL.md`, `agents/*.md`, `commands/*.md`, plugins (`plugins/installed_plugins.json`, plugin
`.claude-plugin/plugin.json`, `skills`, `commands`, `hooks/hooks.json`, `.mcp.json`), memory dir (`MEMORY.md` + topic files),
`projects/*/*.jsonl` + `subagents/agent-*.jsonl`, managed settings (`/etc/claude-code/managed-settings.json`, Windows path), `claude_desktop_config.json`.
`<snapshot dir>`: `trends.db`, `baseline_state.json`, `baseline_state.candidate.json`, `snapshot_before.json`, `snapshot_*.json`, `structural_baseline.json`,
`prefix_history.jsonl`, `live-fill.json`, `compact_advice_cache.json`, `compute-models.json`, `cache_health.json`, `rate-limits.json`,
`weekly_full_value.json`, `subagent_pool.json`, `workload_anchor*.json`, `pretool_baseline.json`, `.current-overhead-cache.json`, `quality-cache-*.json`,
`apply_safe_receipts.jsonl`, `nudge-resolve.log`, `spawn-failures.log`, `.keepwarm-pauses-v2.lock`, `status-bar/*`, `toidx/**` (native caches),
`dashboard-history.json` (under `<runtime dir>/token-optimizer/`), `config.json` (`~/.claude/token-optimizer/config.json`, flags below).

### 6.3 Environment and flags
Env read by reached code (non-exhaustive, from the closure scan): `CLAUDE_MODEL, ANTHROPIC_MODEL, CLAUDE_CODE_EFFORT_LEVEL, CLAUDE_CODE_DISABLE_1M_CONTEXT,
CLAUDE_CODE_DISABLE_MCP_DEFERRED, CLAUDE_CODE_AUTO_COMPACT_WINDOW, CLAUDE_AUTOCOMPACT_PCT_OVERRIDE, CLAUDE_PROJECT_DIR, CLAUDE_PLUGIN_DATA,
CLAUDE_CONFIG_DIR, TOKEN_OPTIMIZER_SNAPSHOT_DIR, TOKEN_OPTIMIZER_PLUGIN_DATA, TOKEN_OPTIMIZER_NATIVE_INDEX, TOKEN_OPTIMIZER_CONTEXT_SIZE,
TOKEN_OPTIMIZER_BASELINE_ADOPT, TOKEN_OPTIMIZER_TOOL_CALL_WARN, TOKEN_OPTIMIZER_TOOL_CALL_CRITICAL, TOKEN_OPTIMIZER_PRETOOL_OPUS,
TOKEN_OPTIMIZER_EFFECT_SCAN_BUDGET_S, TOKEN_OPTIMIZER_LEAN_SCORE_CACHE, TOKEN_OPTIMIZER_DETECT_CACHE, TOKEN_OPTIMIZER_COACH_PROMPT_CACHE,
TOKEN_OPTIMIZER_SKIP_MODEL_PIN_HINT, TOKEN_OPTIMIZER_REMOTE_LEAN, TOKEN_OPTIMIZER_BUILD_MEMO, TOKEN_OPTIMIZER_TURN_PRELOAD_MAX(_BYTES), HOMEDRIVE/HOMEPATH`.
Config flags (`_read_config_flag`, `~/.claude/token-optimizer/config.json`): `pricing_tier, keepwarm_auto, keepwarm_limits_lab, keepwarm_consent, v5_keepwarm,
pretool_opus_baseline_confirmed` and the `v5_*` feature switches read by `_get_v5_feature_status`.
Facade constants: `TOKEN_OPTIMIZER_VERSION` (from `.claude-plugin/plugin.json`), `PRICING_TIERS`, `_DASHBOARD_SHAPE_MARKER`, `_DASHBOARD_MIN_VALID_BYTES = 4096`,
`_STATUS_BAR_SCHEMA = 1`, `_STATUS_BAR_DAYS = 30`, `_STATUS_BAR_CACHE_MAX_AGE_S = 60`, `_STATUS_BAR_LOCK_STALE_S = 120`, `_STATUS_BAR_CACHE_RETENTION_S = 30 d`,
`_STATUS_BAR_CHILD_BUDGET_S = 90`, `_MR_MEMORY_LINE_LIMIT`, model price tables (`pricing/` + `prices.json`).

---

## 7. Work units

Rules for a unit session:
- Files: **only** `native/toidx/db_<unit>_*.go` and `db_<unit>_*_test.go`. Never edit a `db_core*`, `db_model*`, `db_render*`, `db_statusbar*` file or another
  unit's file; ask the foundation owner (or add an exported helper in your own file). Do not edit `pc_*`, `pf_*`, `ss_*`, `col_*`, `dm_*`, `prr_*`, `ups_*`.
- Register in `init()`: `dbRegister(dbUnit{...})` (section 9). Output = ordered `pyObj` values for the unit's keys, exactly as Python builds them,
  including key order and int/float types.
- Fallback: anything exotic -> `ptQFail("db_<unit>_<reason>")` (abandons the native build; the orchestrator then runs the Python build). List every fallback site in the report.
- Verification: live A/B against Python in CI (section 8): the dashboard matrix entry reports `<scenario> <unit>: equal` for every scenario. Targeted Go
  unit tests locally; no stored golden fixtures, no per-slice golden tests.
- Local tests: targeted `go test -run` only (never the whole package, never Python tests, never real hooks).
- Pins: list every Python file mirrored so the coordinator pins its blob id (as in earlier ports).

Sizes: "fn-lines" = body lines of the Python functions to port (own + the helpers only this unit needs); "shared" helpers are listed as their own units.
Estimates; the static closure is an upper bound (section 1).

### 7.1 Foundation (stage 1, this session)
| Unit | Go files | Python mirrored | Lines |
|---|---|---|---|
| `F0 core` | `db_core.go`, `db_ctx.go`, `db_clock.go` | registry, `dbCtx` (paths, clock, env, db, memo), deadline | new |
| `F1 model` | `db_model.go` | `data` assembly (order, literals, `audit: {}`, `standalone`, `auto_plan`, `generated_at`, `pricing_tiers`, `version`, `runtime*`, `claude_md_health`, `_sanitize_dashboard_paths`) | ~120 |
| `F2 render` | `db_render.go`, `db_write.go`, `db_history.go`, `db_assets.go` + `dbassets/` | `dashboard_assets.inline`, JSON encode, placeholder, dual-path atomic write, sidecar, downgrade guard, throttle, `dashboard_history` | ~330 |
| `F3 statusbar` | `db_statusbar.go` | `status_bar_refresh.py`, `status_bar_lock.py`, `_status_bar_dir/key/cache_path`, `_status_bar_finite` | ~420 |
| `F4 build` | `db_build.go`, `db_cli.go` | `generate_standalone_dashboard` orchestration, `toidx dashboard-build` entry (D1 and the harness call it) | ~200 |

### 7.2 Units and dependencies
`deps` = units whose output or code this unit consumes; the foundation never blocks a unit that only needs `dbCtx` + the existing native parsers.

| Unit | Keys / output | Python source (lines) | fn-lines | Depends on | Go prefix |
|---|---|---|---|---|---|
| `small` | `archive_replacement_check, feature_health, coverage_funnel, holdout, pricing_tier(+label), ttl_period_summary, memory_review` | `archive_health` 14, `archive_verify` 22 reached, `feature_health` 177 (+`assets/feature_health.js` is template), `coverage_report` 68, `holdout_report` 89, `ttl_period` 65 + `dashboard._build_ttl_period_summary` 46, `audit._mr_*` 81, `pricing._load_pricing_tier/_pricing_tier_label` 14 | ~600 | F0 | `db_small_` |
| `hooks` | `hooks` | `dashboard._collect_hook_status_for_dashboard` 30, `owned_hooks` (reached 129), `hook_provenance` (reached 12), `lifecycle` readers (175) | ~350 | F0 | `db_hooks_` |
| `snapshot` | `snapshot` (+ shared `components`, `totals`, `ctx_window` for others) | `audit.measure_components` 500, `count_mcp_tools_and_servers` 265, `_scan_plugin_skills_and_commands` 101, `_get_frontmatter_description_length` 42, `_detect_imports` 28, `calculate_totals` 25, `detect_calibration_gap` 20, `detect_context_window` 83, `_resolve_compact_window` 117 + `_model_settings_window`, `_context_window_for_model_str` ..., `runtime.get_session_baselines` 41, `find_projects_dir` 63, skill/agent scan dirs, `project_md_walk` 29, `runtime_env` reached 273 | ~1.9k | F0 | `db_snap_` |
| `manage` | `manage`, `v5_recommendation` | `dashboard._collect_management_data` 122, `lifecycle._get_v5_feature_status` 34, `_get_v5_savings_recommendation` 70, `_read_settings_json` 13, `_shell_script_path`, `_measure_cli`/`_hint` helpers | ~500 | F0, `snapshot` | `db_manage_` |
| `health` | `health` | `daemon._collect_health_data` 192, `_collect_windows_claude_sessions` 136, `_find_session_version_for_pid` 75, `session_activity.activity` 68, `_resolve_runtime_bin` 41, `_semver_key` 23, `_format_elapsed` 12, `plugin_env` reached 155 | ~900 (Windows only; POSIX branch dropped, fork scope) | F0, `procs_windows.go` | `db_health_` |
| `quality` | `quality` | `quality_archive._collect_quality_for_dashboard` 21, `compute_quality_score` 548, `_parse_jsonl_for_quality` 329, `_find_current_session_jsonl` 18 | ~920 (Go `pt_quality_*` already holds most) | F0 | `db_quality_` |
| `session-turns` | `session_turns` | preload loop 60 + `turns.go` | ~80 | F0, `trends` (session list), native `turns.go` | `db_turns_` |
| `trends` | `trends` | `dashboard._collect_trends_data` 22, `_collect_trends_from_db` 29, `_query_trends_db` 367, `_query_dashboard_population_metrics` 26, `_activity_window_predicate` 19, `_collect_trends_from_jsonl` 75 (fallback), `_collect_git_commits` 68 (runs `git`), `first_call_context.collect` 216 file/182 reached, `setup_step.collect` 131 reached, `structural_value.card_resolver`, shared `pricing` pieces | ~1.2k | F0, `pricing` | `db_trends_` |
| `pricing` | shared (no key) | `pricing._get_model_cost` 64, `_resolve_session_model` 92, `_session_model_reprice` 107, `_session_mix_class_terms` 54, `_detect_explicit_ttl` 123, `_routing_usage_by_model` 63, `_routing_pending_sessions` 57, `_simulate_model_switch` 24, `generate_model_routing_block` 52 (reached 750 of 1,454) | ~750 | F0, `compute.go` pricing | `db_pricing_` |
| `plan` | `plan` | `audit.generate_auto_recommendations` 434, `subscription_audits.append_claude_recommendations` ~300 of 538, `lifecycle._resolve_feature_env/_model_routing_handled_elsewhere/_is_plugin_installed` 56 | ~900 | F0, `snapshot`, `trends` | `db_plan_` |
| `coach-core` | `coach` (assembly, patterns, history, guide, costly prompts) | `audit.generate_coach_data` 800, `_coach_refresh_native/_prompts_*/_costly_prompts/_plain` ~190, `sessions._extract_costly_prompts` 76 + `_analyze_subagent_costs` 51, `trends._get_compression_coverage` 62, `subscription_audits.append_coach_findings`, `quality_archive._coach_compact_advice_block` 45 + `compact_advice` 175 + `_advice_session_data` 115, `cache_policy._recs_*` 250 | ~2.4k | F0, `snapshot`, `trends`, `quality`, `pricing`, `coach-detectors`, `coach-candidates` | `db_coach_` |
| `coach-detectors` | `findings` list consumed by coach | `detectors/*` 1,730 (registry 64, `__init__` 264, cache_instability 518, + 10 detectors), uses `detect.go` projection and the findings cache `toidx/detect/findings` | ~1.7k | F0 | `db_detect_` |
| `coach-candidates` | `deterministic_candidates` block | `deterministic_candidates.py` 1,268 (`_deterministic_candidates_data` 33 and its 4 measured detectors) | ~1.2k | F0, `pricing` | `db_cand_` |
| `cache` | `cache_health` | `cache_policy._get_cache_ttl_waste` 283, `_cache_ttl_waste_cached` 3, `ttl_period.cache_health` 57, `ttl_file_memo` 117, `keepwarm_cache_health_block` 69, `keepwarm_economics` 205, `keepwarm_auto.health_block` + `status_headline` ~130, `keepwarm_safety` reached 160, `keepwarm_linux` 25, `lease_candidate_cleanup` 34, `keepwarm_billing_mode` 37, `_keepwarm_read_meters` 67 | ~1.4k | F0, `pricing`, native `turns.go` | `db_cache_` |
| `savings-counted` | `savings.counted_cumulative`, `counted_period`, `counted_headline`, `overall_headline`, `token_type_breakdown`, `counted_pricing` | `savings._counted_cumulative_summary` 126, `_counted_rollup_rows` 70, `_counted_window_summary` 72, `_counted_media_results` 56, `_counted_coverage_totals` 29, `_counted_event_utc`, `_update_counted_cumulative` 138, `_counted_marker_backfill` 164 (backfill writes: stays with C1), `_apply_counted_oneshot_pricing` 12, `counted_closes` 398, `counted_headline` 112, `counted_cap` 30, `counted_position` 20, `counted_pricing_v5` 267, `counted_orphans` 190, `counted_subagents` 460 (native `counted.go`), `token_type_split` 29 | ~2.0k (read side; the writers are C1) | F0, `pricing` | `db_counted_` |
| `savings-core` | `savings` base: `total_*`, `by_category`, `category_labels`, `daily_avg_usd`, `period_days`, `pricing_detail`, `reprice_detail`, `oneshot_pricing`, `compression_unpriced_*`, `feature_net`, `round_trip_*`, `resume_lean_verified`, `progressive_disclosure`, `stale_reads_reclaimable`, `output_waste`, `cache_drop` | `savings._get_merged_savings` 17, `_merged_savings_uncached` 157, `_get_savings_summary` 10, `_savings_summary_uncached` 108, `_net_realized_savings` 92, `trends._get_compression_summary` 126, `_estimate_compression_cost_per_mtok`, `_merge_v5_compression` 39, `_estimate_output_waste` 42, `_estimate_cache_drop_savings` 56, `_estimate_stale_reads_reclaimable` 41, `_progressive_disclosure_summary` 41, `_logged_oneshot_pricing`, `limit_units.apply_round_trip_and_feature_net` 90, `lean_resume_carry.verified_summary` (745-line module, ~470 reached), `_build_memoized`/`build_memo` | ~2.1k | F0, `pricing`, `savings-counted` | `db_sv_core_` |
| `savings-estimators` | `uncaptured_runtime, behavioral_estimate, contamination_exit, handover_rerun, retrieval_serve, keepwarm_estimated, autocompact_window_estimated, mod_fresh_estimated, mod_compaction_actions, cold_guard_estimated, hint_followed, nudge_followed, verbosity_steer, resume_lean_estimated, checkpoint_restore_estimated, verbosity_output_estimated, one_time_setup` | `_estimate_uncaptured_runtime` 79, `_estimate_behavioral_savings` 66, `_estimate_contamination_exit_savings` 74, `_estimate_handover_rerun_savings` 66, `_estimate_retrieval_serve_savings` 90, `cold_guard.estimate` ~140 of 777, `nudge_followthrough` 403, `autocompact_advice` 457, `mod_fresh_booking` 105, `mod_compaction_booking` 276, `mod_action_booking` 257, `routing_credit` 60, `session_store_spool`/`first_read_outcomes` parts | ~2.4k | F0, `pricing`, `savings-core` | `db_sv_est_` |
| `savings-structural` | `structural_detail`, `structural_potential`, `skill_listing_budget` | `savings._compute_structural_savings` 13 + `_compute_structural_potential`, `structural_ledger` 418, `structural_report` 358, `structural_value` 274, `structural_seed` 164, `structural_dedupe` 91, `structural_listing` 163, `structural_archives` 79, `setup_attachment_counter`, `setup_budget_monitor`, `setup_connector_ledger`, `transcript_product` (native `product.go`), `first_call_context` | ~1.9k | F0, `snapshot` | `db_sv_struct_` |
| `savings-routing` | `model_routing`, `before_after` | `savings._estimate_before_after_savings` 834, `_subagent_pool_savings` 171, `_short_session_pool_savings` 87, `_session_weight_pool_savings` 228, `_weight_pool_payload` 44, `_mix_from_session_rows` 52, `_baseline_adoption_candidates` 63, `_baseline_progress` 45, `_price_parent_window` 50, `_winsorized_mean_session` 40, `_write_subagent_pool_sidecar` 54 (a write: keep), `baseline_provenance` 341, `routing_default` 360, `routing_savings` 368, `routing_period` 48, `like_for_like` 324 | ~3.2k | F0, `pricing`, `savings-core`, `trends` | `db_sv_route_` |
| `savings-effect` | `session_effect` | `session_effect` 557 (+ `output_reread` 629, `file_refetch` 250, `first_read_outcomes` 261, `rework_metrics` 194 where reached) | ~1.0k (reached 449 of 557 + helpers) | F0, `pricing` | `db_effect_` |
| `savings-story` | `since_install`, `action_savings`, `savings_headline`, `billing_mode`, `capacity_gain`, `cost_per_message_trend`, final `savings` assembly | `_savings_since_install` 96, `_action_savings_components` 58, `_action_savings_display`, `savings_story` 197, `savings_headline` 126, `headline` 100, `capacity_gain` 50, `_dashboard_savings_data` 68, `cache_policy.keepwarm_billing_mode` 37, `cost_per_message_trend` 57, `install_baseline` 158, `own_price_card` 295 | ~1.2k | all other `savings-*` | `db_sv_story_` |
| `runway` | `runway` | `savings.runway_snapshot` 389, `_runway_saved_tokens` 40, `_runway_routing_lever` 40, `_weekly_full_savings` 58, `_counted_window_summary`, `limit_units.plan_limits_summary` 111 + (reached 330 of 490), `runway_all_in` 42, `weekly_activity` 138, `cache_policy._keepwarm_read_meters` 67, `savings_story.last_known_windows` | ~1.1k | `savings-story`, `savings-routing` | `db_runway_` |
| `statusbar-compute` | status-bar `savings` object | `dashboard._status_bar_savings_or_reason` 70, `_realized_savings_buckets` 66, `_dashboard_saved_tokens` 26, `status_headline` (keepwarm_auto), `poc_commands.status_extras`, `status_bar_payload` 130, `_status_bar_transcript_state/_compactions/_prompt_cache/_checkpoint_*` ~450 | ~800 | F3, `savings-story` | `db_sbar_` |

Totals (fn-lines to port): foundation ~1.1k + units ~21k, i.e. of the order of 22k lines of Python, below the 29k static upper bound because
CLI/installer/writer functions the closure drags in are not part of any unit. 21 units + 5 foundation pieces.

### 7.3 Order (waves; units in a wave can run in parallel on disjoint files)
- **Wave 0** (stage 1): contract, oracle, F0-F4. Units can start coding against section 9 once `db_core.go` is committed; until then they
  write pure functions (`func dbXxx(c *dbCtx) ...`) in their own files.
- **Wave 1** (need only F0): `small`, `hooks`, `snapshot`, `health`, `quality`, `pricing`, `coach-detectors`, `coach-candidates`, `cache`, `savings-counted`.
- **Wave 2**: `trends` (needs `pricing`), `manage` (`snapshot`), `session-turns` (`trends`), `savings-structural` (`snapshot`), `savings-effect` (`pricing`).
- **Wave 3**: `plan` (`snapshot`+`trends`), `coach-core` (all of its deps), `savings-core` (`pricing`+`counted`).
- **Wave 4**: `savings-estimators`, `savings-routing` (both on `savings-core`).
- **Wave 5**: `savings-story`, `runway`, `statusbar-compute`, then the integration pass (all keys in one build; byte-identical page; hand D1 the entry point; delete Python `generate_standalone_dashboard` callers).
Critical path: `pricing` -> `savings-counted` -> `savings-core` -> `savings-routing` -> `savings-story` -> `runway`. Start `pricing`, `savings-counted` and `snapshot` first.

### 7.4 Inputs per unit (fan-out table)
Files of a unit: `native/toidx/<prefix>*.go`, its `_test.go`, and `native/tests/dashboard_scenarios/<unit>_*.py`. `db` = tables of `trends.db`.

| Unit | Prefix | fn-lines | Wave (deps) | Inputs |
|---|---|---|---|---|
| `small` | `db_small_` | ~600 | 1 | db `session_log`, `bash_coverage`, `holdout_sessions`, `savings_events`, sqlite_master; MEMORY.md + topic files; config `pricing_tier`; TTL evidence of `ttl_period.py` |
| `hooks` | `db_hooks_` | ~350 | 1 | `settings.json`, `settings.local.json`, plugin `hooks.json`, hook provenance ledger |
| `snapshot` | `db_snap_` | ~1.9k | 1 | `<claude dir>` setup files (CLAUDE.md chain, memory, skills, agents, commands, rules, plugins, `.mcp.json`, settings), env `CLAUDE_*`/`ANTHROPIC_MODEL`, `snapshot_before.json`, `baseline_state.json` |
| `health` | `db_health_` | ~900 | 1 | process table (`procs_windows.go`), session activity files, plugin install records, `toidx.lock.json` |
| `quality` | `db_quality_` | ~920 | 1 | newest transcript, `live-fill.json`, settings (reuse `pt_quality_*`) |
| `pricing` | `db_pricing_` | ~750 | 1 | price tables (`pricing/`, `prices.json`), db `session_log`, `model_daily`, transcripts' usage |
| `coach-detectors` | `db_detect_` | ~1.7k | 1 | last 10 transcripts (`detect.go` projection), `toidx/detect/findings` cache |
| `coach-candidates` | not a dashboard unit | - | - | `generate_coach_data` skips it (and `_coach_compact_advice_block`) unless `include_deterministic`, which the dashboard never sets; it belongs to the `coach` CLI port |
| `cache` | `db_cache_` | ~1.4k | 1 (`pricing`) | transcripts (`turns.go`), `cache_health.json`, `rate-limits.json`, config `keepwarm_*` |
| `savings-counted` | `db_counted_` | ~2.0k | 1 (`pricing`) | db `counted_*`, `overall_*`, `savings_events`, `compression_events`, `session_log` |
| `trends` | `db_trends_` | ~1.2k | 2 (`pricing`) | db `session_log`, `daily_stats`, `model_daily`, `skill_daily`, `subagent_daily`, `savings_events`, `compression_events`, `session_activity`; transcripts (fallback); `git log`; installed skills |
| `manage` | `db_manage_` | ~500 | 2 (`snapshot`) | snapshot components, settings, `.mcp.json`, skills dirs, `claude_desktop_config.json`, `v5_*` flags |
| `session-turns` | `db_turns_` | ~80 | 2 (`trends`) | `trends.daily[:7].session_details[].jsonl_path`, transcripts (`turns.go`), `TOKEN_OPTIMIZER_TURN_PRELOAD_MAX(_BYTES)` |
| `savings-structural` | `db_sv_struct_` | ~1.9k | 2 (`snapshot`) | snapshot, `structural_baseline.json`, `prefix_history.jsonl`, db `setup_*`, transcripts (`product.go`) |
| `savings-effect` | `db_effect_` | ~1.0k | 2 (`pricing`) | db `session_log`, `first_read_confirmations`, transcripts |
| `plan` | `db_plan_` | ~900 | 3 (`snapshot`, `trends`) | their results, settings, plugin install state |
| `coach-core` | `db_coach_` | ~2.1k | 3 (`snapshot`, `trends`, `quality`, `pricing`, `coach-detectors`) | their results, `compact_advice_cache.json`, `compute-models.json`, `quality-cache-*.json`, transcripts |
| `savings-core` | `db_sv_core_` | ~2.1k | 3 (`pricing`, `savings-counted`) | db `savings_events`, `compression_events`, `session_log`, `archive_*`, `lean_receiver_*` |
| `savings-estimators` | `db_sv_est_` | ~2.4k | 4 (`pricing`, `savings-core`) | db `nudge_events`, `autocompact_receipts`, `mod_*`, `savings_events`; `nudge-resolve.log` |
| `savings-routing` | `db_sv_route_` | ~3.2k | 4 (`pricing`, `savings-core`, `trends`) | db `session_log`, `model_daily`; `baseline_state*.json`, settings; writes `subagent_pool.json` |
| `savings-story` | `db_sv_story_` | ~1.2k | 5 (all `savings-*`) | their results, `rate-limits.json`, install baseline |
| `runway` | `db_runway_` | ~1.1k | 5 (`savings-story`, `savings-routing`) | their results, `rate-limits.json`, `weekly_full_value.json`, `subagent_pool.json` |
| `statusbar-compute` | `db_sbar_` | ~800 | 5 (`savings-story`) | db as `savings-core`, transcript tail, checkpoints; writes through `db_statusbar.go` |

---

## 8. Oracle and verification: live A/B, no stored goldens

Rule (coordinator, 2026-12-06): a unit is verified by comparing the data JSON **live** against Python in CI. No fixtures are recorded or
committed, no golden Go tests are written; fixtures get frozen once, in the cut-over package, before the Python is deleted. What each
unit has: the A/B harness below plus targeted Go unit tests of its own logic. Do not wait on CI between slices; do not loop on a red CI.

### 8.1 Harness: `native/tests/hook_equivalence_dashboard.py`
```
python native/tests/hook_equivalence_dashboard.py <toidx.exe> [--scenario NAME] [--require-all] [--dump DIR]
```
Per scenario (`native/tests/dashboard_scenarios/<name>.py`, auto-discovered, `_`-prefixed files are helpers; it exports
`SCENARIO = {"seed": fn(home, now) -> {"collect", "events"}, "env": {...}, "masks": [...]}`; a unit owner adds files
`<unit>_*.py`, never edits another's):
1. **Seed** one home: `.claude/` (settings, CLAUDE.md, skills, agents, commands, rules, memory dir, `.mcp.json`), `projects/<p>/<sid>.jsonl` +
   `subagents/agent-*.jsonl` timed relative to the frozen clock, `snap/` (`TOKEN_OPTIMIZER_SNAPSHOT_DIR`), config flags. Then Python's REAL writers fill
   `trends.db` (`collect_sessions`, `_log_savings_event`, `_log_compression_event`) in the runner's `prepare` mode.
2. The prepared home is **copied aside**. Python builds in the home; then the home is restored from the copy and Go builds in the same home. Same
   absolute paths, same bytes, same mtimes on both sides, so no path masking is needed and neither side sees the other's writes.
3. **Python side** (`native/tests/dashboard_oracle_run.py build`): freezes `time.time`, `time.time_ns`, `datetime.now/utcnow/today` and `date.today`
   at the scenario's `now` before `measure` is imported, calls `generate_standalone_dashboard(quiet=True, force=True)`, and takes the `data`
   dict that `_sanitize_dashboard_paths` returns (the exact object that is embedded in the page), plus the sha256/size of the page and sidecar.
4. **Go side**: `toidx dashboard-build --out DIR` with the same environment plus `TOIDX_DASHBOARD_NOW=<epoch>` writes `data.json` (the keys of
   the registered units, in the model's order) and `units.json` (`{"units": {id: [paths]}, "failed": {id: reason}}`).
5. **Compare** per unit path (e.g. `snapshot`, `savings.model_routing`): strict equality of the parsed JSON, including key order, `int` vs `float`
   and float repr. Verdicts per unit: `equal`, `DIFF` (first 20 differing paths printed), `FAIL` (Go fallback reason), `pending` (no Go unit yet:
   not an error, so CI is green while the port is partial). `--require-all` (integration pass) turns `pending` into failure and also compares the
   page and sidecar bytes.
6. **Masks**: the clock is frozen, so clock values are compared exactly. A scenario may list `masks` (dotted paths, `*` = any index or key) for
   values that really depend on the machine (process ids, process start times); both sides drop them.

Env both sides get: `PYTHONHASHSEED=0`, `TOKEN_OPTIMIZER_NATIVE_INDEX=0`, `TOKEN_OPTIMIZER_NO_PROC_SCAN=1`, `TOKEN_OPTIMIZER_TURN_PRELOAD_MAX=40`,
`TOKEN_OPTIMIZER_SNAPSHOT_DIR`, `USERPROFILE`/`HOME`, `CLAUDE_PLUGIN_ROOT`, no other `CLAUDE_*`/`TOKEN_OPTIMIZER_*`; cwd is a non-git directory in the
home. CI runners are UTC, so local time is UTC on both sides. `--dump DIR` keeps both `data.json` files and Python's per-unit list of executed
functions (`coverage.json`, `sys.setprofile`) for inspection; never commit them.

### 8.2 How one unit is verified
1. Add scenario files for the unit's branches (`native/tests/dashboard_scenarios/<unit>_*.py`). `coverage.json` shows what a scenario really runs: a
   branch no scenario reaches is unverified, say so in the report.
2. Targeted Go unit tests for the unit's own logic (`go test -run TestDb<Unit> -count=1 .`), with `t.TempDir()` homes built by `dbTestCtx`.
3. CI's dashboard entry prints `<scenario> <unit>: equal`. That line, for every scenario, is "done".

### 8.3 CI matrix entry (`.github/workflows/native.yml`, `hooks` job; the coordinator commits it)
```yaml
          - {hook: "Dashboard build (data model)", script: hook_equivalence_dashboard.py, fixtures: false}
```
The existing step `python native/tests/${{ matrix.script }} native/toidx/dist/toidx.exe` is all it needs (`fixtures: false` skips the record/check
steps). A scenario costs two builds; Python's cold build is the slow half, so the base set stays at 3 scenarios (`base`, `empty_home`,
`api_billed`).

---

## 9. Go foundation API (what units code against)

```go
// db_core.go
type dbUnit struct {
    ID    string                      // "snapshot"
    Keys  []string                    // output paths: "snapshot", or "savings.model_routing" for a fragment
    Deps  []string                    // unit IDs this unit reads through c.Result
    Build func(c *dbCtx) (pyObj, error) // one pyKV per Keys entry, named by the full path
}                                       // ("savings.model_routing"); only "savings." keys may be left out
func dbRegister(u dbUnit)             // call from init(); duplicate ID or key panics at start-up

// db_ctx.go
type dbCtx struct {
    Home, ClaudeDir, SnapshotDir, RuntimeDir, PluginData, TrendsDB, DashboardPath string
    Env      *ptQEnv                  // existing helper (claudeDir, cacheDir, trendsDB, env helpers)
    Now      func() time.Time         // frozen in tests; Loc is the "local" zone
    Loc      *time.Location
    Days     int; Quiet, Force bool
    Deadline time.Time                // zero = none
    Getenv   func(string) string      // never os.Getenv directly (tests override)
    Warn     func(string)             // = print(..., file=sys.stderr)
}
func (c *dbCtx) DB() (*pyDB, error)                   // trends.db read-only, opened once, closed by the build
func (c *dbCtx) Result(id string) (any, error)        // dependency output, built once (memo), deep-copied on read
func (c *dbCtx) Memo(key string, fn func() any) any   // savings.build_memo equivalent (deep-copied per caller)
func (c *dbCtx) Flag(key string, def any) any         // _read_config_flag
func (c *dbCtx) DisplayPath(p string) string          // _display_path (home -> ~)
func (c *dbCtx) Expired() bool                        // hook budget

// db_model.go: the 30-key order, fragment placement table (savings' 58 keys), literals, sanitize.
func dbAssemble(c *dbCtx, parts map[string]any) (pyObj, error)

// db_render.go / db_write.go
func dbRender(assets fs.FS, data pyObj) (string, error)                     // inline + inject
func dbWriteDashboard(c *dbCtx, html, version string) (path string, ok bool)

// db_statusbar.go (extras = poc_commands.status_extras, bucket = the session query: statusbar-compute passes both)
func dbStatusBarWriteCache(c *dbCtx, savings any, reason string, extras pyObj) error   // write_cache
func dbStatusBarReadCache(c *dbCtx) (pyObj, bool)                                      // read_cache + seed_legacy
func dbStatusBarForSession(c *dbCtx, sid string, savings pyObj, bucket dbSBBucket) pyObj
func dbStatusBarAcquire(c *dbCtx) string; dbStatusBarAdopt / dbStatusBarRelease(c, token) bool

// db_build.go
func dbBuild(c *dbCtx, only []string) (*dbBuilt, error)  // Data, Units (id -> paths), Failed (id -> why)
func dbGenerate(c *dbCtx) (path string, err error)        // errDbFallback until every path has a unit
```
Dependencies are built on demand by `c.Result`, so no ordering step exists. Test helper: `dbTestCtx(t)` in `db_test.go`.
CLI: `toidx dashboard-build [--quiet] [--force] [--days N]` (exit 75 = Python has to build). Not wired yet: the hook
budget self-heal (`_arm_dashboard_selfheal_on_timeout`), which belongs to whoever switches the callers over.
Numerics and JSON: use `pyNum`, `pySumN`, `pyRoundN`, `pyDumps`, `pyObj` from `pyn.go` / `pt_json.go`. Fallback: `ptQFail("db_<unit>_<reason>")` abandons the native
build (the orchestrator then runs the Python build, exactly as the hooks do). Templates and assets are embedded from `native/toidx/dbassets/` (a copy of
`skills/token-optimizer/assets/{dashboard.html,*.js,fonts/*.woff2}`; a test compares the copy byte for byte with the plugin's assets until the Python is
deleted, then `dbassets/` becomes canonical).

---

## 10. Known quirks, risks, open decisions

Quirks to carry (seed of the ledger; add as units find more):
- `max(0, x)` / `sum([])` return int `0`; `weekly_full_value`, `meter_*` are `null` when absent; `plan` is `str | None`.
- `write_paths` is a `set` of two `Path`s: write order is undefined, content identical. Go writes DASHBOARD_PATH first.
- The HTML on disk (Windows) has CRLF line endings: the template is read with universal newlines (`\n`) and written in text mode (`\r\n`); the data
  JSON is one line. Go must write CRLF (a string already containing `\r\n` is not expected: the data JSON escapes control characters).
- Sidecar uses the default `json.dumps` separators (`{"version": "5.13.76", "shape": "..."}`), no trailing newline.
- `generated_at` has microseconds (`datetime.now().isoformat()`), naive, local.
- `session_turns` preload: `trends.daily[:7]` newest-first, each day's `session_details` in stored order, budget 40 sessions, files over 8,000,000 bytes skipped,
  `~`-paths expanded; the daemon probe (`_daemon_is_running`) sets the budget to 0 when no env override and `trends.daily` is non-empty.
- Exceptions swallowed to `None`: `trends`, `health`, `coach`, `runway`; to `{"available": False, "tier": "opportunity"}`: `cache_health`.

Risks:
1. **Local time / DST**: Python's Windows CRT `localtime` vs Go's `time.Local`; a zone with DST can differ for past dates. UTC CI hides it. Mitigation: injected zone table (as `compute.go`) plus a DST scenario recorded with a pinned `TZ`-like override on a non-UTC runner. Open decision below.
2. **Process table, daemon probe, git, `where`/PATH lookups** are environment-dependent; the harness stubs them (`NO_PROC_SCAN`, preload env, non-git cwd) and each owner adds a unit-level stub in Go (`dbCtx` function fields).
3. **Fonts and template size**: the page is about 4 MB with `session_turns`; the integration pass compares the page by sha256 and size.
4. **Writers inside readers**: a few reached functions write (`_write_subagent_pool_sidecar`, `_arm_dashboard_selfheal_on_timeout`, `status_headline` pings, `counted_*` backfills when `awaiting_rescore`). Each owner lists them; the default is to port them faithfully (same files), because other readers depend on them.
5. **Python-only data producers**: `_init_trends_db` migrations and `collect_sessions` are C1; until C1 is native the oracle seeds trends.db with Python and Go reads it, which is the real mixed state.
6. **Static graph misses**: dynamic dispatch through facade attribute names built from strings, `getattr`. Each owner greps their unit for `getattr(`, `importlib`, `__import__`, `globals()`.

Decisions needed from the coordinator/user (defaults chosen so work can start):
1. Local time source for Go (default: `time.Local` + injected table for DST tests; alternative: embed Python's zone table like `compute.go` does for parsers).
2. POSIX branches (`_collect_posix_claude_sessions`, systemd/launchd keep-warm, `os.fchmod`): dropped, per the Windows-only fork scope (default).
3. `_arm_dashboard_selfheal_on_timeout` (spawns a detached retry of the build): default is to keep behaviour with the Go binary as the retry target.
4. The HTML line endings on Windows (CRLF, matches Python text mode; default) vs LF.
5. Whether `dbassets/` duplicates the plugin assets (default) or the plugin moves them (needs a Python change, not allowed while the Python is the fallback).

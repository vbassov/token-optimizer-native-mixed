# CLI Reference

`tokopt` below is the plugin's `tokopt/bin/tokopt.exe`: run it from Bash as `"$X"` (SKILL.md Step 0 resolves it).

## Core Commands

- `tokopt report` -- Token overhead report with per-component breakdown
- `tokopt snapshot [label]` -- Save a measurement snapshot
- `tokopt compare` -- Compare before/after snapshots
- `tokopt dashboard [--user] [--coord-path PATH]` -- Generate interactive HTML dashboard (`--user` marks a person-initiated run so the 20s hook budget does not apply on piped stdin)
- `tokopt setup-daemon [--uninstall]` -- Bookmarkable dashboard URL
- `tokopt trends [--days N] [--json]` -- Skill adoption, model mix, overhead over time
- `tokopt health` -- Session hygiene: stale/zombie sessions, version checks

## Quality & Compaction

- `tokopt quality [session-id|current]` -- 7-signal quality score (0-100)
- `tokopt setup-smart-compact [--dry-run|--status|--uninstall]` -- Smart Compaction hooks
- `tokopt compact-capture` -- Internal: checkpoint before compaction
- `tokopt compact-restore` -- Internal: restore after compaction
- `tokopt compact-instructions [--json]` -- Generate project-specific compaction guidance
- `tokopt list-checkpoints` -- List session checkpoints

## Active Compression (v5)

- `tokopt v5 status` -- Show all features with current state
- `tokopt v5 enable|disable <feature>` -- Toggle a feature
- `tokopt v5 info <feature>` -- Full details for one feature
- `tokopt compression-stats [--days N]` -- Measured savings from local telemetry

## Context Tools

- `tokopt git-context [--json]` -- Suggest files based on git state
- `tokopt read-cache-stats --session ID` -- Cache stats for a session
- `tokopt read-cache-clear` -- Clear all caches
- `tokopt attention-score` -- Score CLAUDE.md attention placement
- `tokopt attention-optimize --dry-run` -- Preview optimized section order
- `tokopt memory-review [--json|--apply|--stale-days N]` -- MEMORY.md structural audit

## Model Routing

- `tokopt inject-routing [--dry-run]` -- Inject model routing block into CLAUDE.md
- `tokopt setup-coach-injection [--uninstall]` -- Inject coaching block

## Deterministic Candidates

- `tokopt deterministic-candidates [--days N] [--json] [--budget SECONDS] [--max-sessions N] [--no-cache]` -- Parts of your workflow that could be plain code instead of model calls: repeated tool-call sequences (3+ calls in 3+ sessions), templated subagent launches (5+), polling loops (the same literal command, or a `sleep`-and-recheck pattern, 4+ times with no edit between), parameter sweeps (one normalised command shape run 4+ times over distinct parameters), and passing test/build/lint turns whose reply was short. Local, read-only, no model calls; every figure is "measured on your transcripts". `tokens` and `cost_usd` are what the turns that ran those calls used (whole-turn input including cache reads, plus output; API-equivalent dollars), not what a script would save: moving a step to code removes those turns, so the saving is at most this much. An inline script (`python3 - <<'EOF'`, `python3 -c`, `bash -c`, `node -e`, `ruby -e`, `perl -e`, here-strings) counts as the same command only when its body matches, examples are credential-redacted command shapes, top 10 by tokens. Default window 30 days; the progress line goes to stderr, at most every 2 s, and only when stderr is a terminal; results are cached in the Token Optimizer data dir keyed by the newest transcript. `tokopt coach --json` carries the same block as `deterministic_candidates` (8 s budget, `"partial": true` if it ran out).

## JSONL Toolkit

- `tokopt jsonl-inspect` -- Stats, record counts, largest records
- `tokopt jsonl-trim --dry-run` -- Preview trimming large tool results
- `tokopt jsonl-dedup --dry-run` -- Preview removing duplicate reminders

## Other

- `tokopt savings` -- Cumulative dollar savings report
- `tokopt pilot-report [--json]` -- Weekly pilot report for Slack: capacity since install, all-in savings, routing state, setup trims, nudge follow-through
- `tokopt counted-total [--json]` -- Counted savings since install, with the corrections of the last 90 days
- `tokopt cold-guard status|pool [--json]` / `tokopt cold-guard set off|warn|ask` -- Cold-session guard: mode, choices and cost of cold resumes
- `tokopt autocompact-advice [--json]` -- Recommended auto-compact window, if your history supports one
- `tokopt expand [--list|<tool-use-id>|--search <query>]` -- Retrieve archived tool results, or search by keyword/lineage
- `tokopt skill archive|restore <name>` -- Move a user skill to or from `~/.claude/_backups/`, recording the change
- `tokopt setup-hook --uninstall` -- Remove a SessionEnd tracking hook that an older install wrote to `settings.json`
- `tokopt setup-quality-bar [--uninstall]` -- Terminal status line
- `tokopt plugin-cleanup` -- Detect duplicate skills and archive overlaps
- `tokopt check-hook` -- Check if a SessionEnd tracking hook is installed
- `tokopt recommendations [status|refresh] [--json]` -- The daily-measured usage recommendations record (compact window, subagent cache lifetime): `status` (default) prints it, `refresh` re-measures now in a bounded run. Advice only; never writes either setting (Claude Code)

## Feature Controls

### Read-Cache
- Default ON (warn mode). Disable: `TOKEN_OPTIMIZER_READ_CACHE=0`
- Modes: `TOKEN_OPTIMIZER_READ_CACHE_MODE=warn` (default) or `=block`
- Decisions log: `~/.claude/token-optimizer/read-cache/decisions/`

### Efficiency Grading
Grades: S (90-100), A (80-89), B (70-79), C (55-69), D (40-54), F (0-39).
Shown in status line (`Quality A 82`), dashboard, coach, and CLI.

### .contextignore
Create `.contextignore` in project root or `~/.claude/.contextignore` (global). Uses gitignore-style glob patterns. Hard-blocks regardless of read-cache mode.

To reserve a Keep warm attempt through the CLI, send a JSON receipt on standard input:

```bash
printf '%s' '{"action":"warm-prepare","action_id":"ATTEMPT_ID","session_id":"SESSION_ID","timestamp":UNIX_SECONDS,"transcript_path":"/path/to/SESSION_ID.jsonl","byte_size":FILE_SIZE,"transcript_mtime":FILE_MTIME}' | "$X" mod-action
```

Replace the placeholders with the current transcript's exact file size and modification time, a unique attempt ID, and the current Unix time. The response is JSON. This reserves the booking; the caller must perform the warm request and submit its usage as a `warm` receipt, or send `warm-cancel` if it does not run.

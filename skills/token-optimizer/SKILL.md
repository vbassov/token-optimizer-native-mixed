---
name: token-optimizer
description: Audits a Claude Code setup for context-window waste, fixes it with the user's approval, and measures the saving. Use when context feels tight, sessions degrade, or costs climb.
effort: high
---

# Token Optimizer

Measures where a setup spends its context window, proposes fixes, applies the ones the user approves, and re-measures. The deliverable is a before-and-after the user can verify, with every change backed up. Typical recovery is 5-15% of the window from config cleanup, more when compaction and caching settings are wrong for the way the user works.

Token Optimizer's own skills (`token-optimizer`, `token-coach`, `token-dashboard`, `fleet-auditor`, `resume-checkpoint`) are the measurement layer, so leave them out of every unused-skill, archive or consolidation suggestion, however rarely they run.

## Step 0: resolve `$X`

Each Bash call is a fresh shell, so env vars do not persist between calls: the block ends by echoing the value, and every later command must use the echoed value verbatim. `$X` is the `tokopt` binary of this plugin (or of the newest installed copy):

```bash
# This plugin's copy; else the newest plugin-cache install.
TO_ROOT="${CLAUDE_PLUGIN_ROOT}"; _cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
[ -f "$TO_ROOT/hooks/tokopt-launch.sh" ] || TO_ROOT="$(ls -d "$_cfg"/plugins/cache/*/token-optimizer/*/ 2>/dev/null | sort -V | tail -n 1)"
TO_ROOT="${TO_ROOT%/}"; X="$TO_ROOT/tokopt/bin/tokopt.exe"
if [ ! -x "$X" ]; then
  [ -f "$TO_ROOT/hooks/tokopt-launch.sh" ] || { echo "[Error] Token Optimizer is not installed."; exit 1; }
  bash "$TO_ROOT/hooks/tokopt-launch.sh" "$TO_ROOT"
  echo "[Token Optimizer] The tokopt binary is not downloaded yet. Retry in a minute."; exit 1
fi
# Separate Bash calls do not share shell state: copy this into every later command.
# It prints to stderr so a --json command chained in the same call keeps stdout parseable.
printf 'X=%q\n' "$X" >&2
```

## The audit

Work through these in order and tick each off; a skipped phase stays in the list as `skip: <reason>`.

```
- [ ] 0. Setup            references/phase0-setup.md
- [ ] 1. Parallel audit   references/agent-prompts.md
- [ ] 2. Synthesis        references/agent-prompts.md (Synthesis Agent)
- [ ] 3. Present, then wait for the user's decision   references/presentation-workflow.md
- [ ] 4. Implement the approved changes               references/implementation-playbook.md
- [ ] 5. Verify and report before/after               references/agent-prompts.md (Verification Agent)
```

**0. Setup.** Context window detection, pre-check, backup, the coordination folder (`COORD_PATH`), daemon, smart compaction. Then, only when `"$X" keepwarm-consent-status` returns `should_ask: true`, follow `references/keepwarm-consent.md` exactly; it spends the user's money, so its wording and command order are fixed.

**1. Parallel audit.** Dispatch six agents in one message, each with `COORD_PATH` and its prompt from `references/agent-prompts.md`. They gather and count, so they run on the cheapest capable model; the synthesis is where judgement is spent. A missing output file is a gap to note, not a reason to stop.

| Agent | Writes | Looks at |
|-------|--------|----------|
| CLAUDE.md | `audit/claudemd.md` | Size, duplication, tiering, cache structure |
| MEMORY.md | `audit/memorymd.md` | Size, overlap with CLAUDE.md |
| Skills | `audit/skills.md` | Count, frontmatter overhead, duplicates |
| MCP | `audit/mcp.md` | Deferred tools, broken or unused servers |
| Commands | `audit/commands.md` | Count, menu overhead |
| Settings and advanced | `audit/advanced.md` | Hooks, rules, settings, @imports, cache lifetime, compaction window |

**2. Synthesis.** One agent on the strongest available model reads every audit file and writes `{COORD_PATH}/analysis/optimization-plan.md`. If it fails, present the raw audit files.

**3. Present.** Generate the dashboard and show the findings as the presentation workflow describes, then wait: `"$X" dashboard --user --coord-path "$COORD_PATH"`

**4. Implement.** Only what the user approved, one change at a time, following the playbook (actions 4A-4P: CLAUDE.md, MEMORY.md, skills, file exclusion, MCP, hooks, cache, rules, settings, descriptions, compact instructions, model routing, smart compaction, quality check, version-aware optimizations, smart routing). Templates are in `examples/`. Also offer, with the measured numbers:

- `"$X" recommendations`: the daily-measured usage recommendations (compact window, subagent cache lifetime), each with the user's own numbers and the exact command when the state is `recommend`. Relay those lines verbatim; Token Optimizer recommends, it never sets either key.
- `"$X" subagent-cache status` / `compact-advice`: the single-measurement detail behind each item. Both are estimates from the user's own history; the user decides.
- Repeated work a script could do instead of a model: hand over to `token-coach`, goal e.

**5. Verify.** The verification agent re-measures and computes the saving. Show before and after, then the habits that keep it. If a verification number is worse than the baseline, find which change caused it, restore that file from the backup, and return to step 4.

## Rules for changing a user's setup

These protect work the user cannot easily get back:

- Back up before every change, and show the diff before applying it.
- Archive, never delete, and archive outside the skills directory so the archive does not load.
- Check what depends on a skill, MCP server or deny rule before archiving it, and name the side effect first.
- Prefer a project-level deny rule to a global one.
- Leave the user's own settings values alone unless they approve the specific change.
- Quote measured numbers (tokens and percent of the window). Frame savings as context budget; give dollars only where `tokopt` computed them.

## References

| Need | Read |
|------|------|
| Setup details, Keep-Warm consent | `references/phase0-setup.md`, `references/keepwarm-consent.md` |
| Agent prompts, how tokens flow | `references/agent-prompts.md`, `references/token-flow-architecture.md` |
| Presenting findings | `references/presentation-workflow.md` |
| Implementation steps, checklist | `references/implementation-playbook.md`, `references/optimization-checklist.md`, `examples/` |
| CLI commands, session continuity, errors | `references/cli-reference.md`, `references/session-continuity.md`, `references/error-recovery.md` |

Written for and checked on Claude Opus 5.5 and Sonnet 5.5.

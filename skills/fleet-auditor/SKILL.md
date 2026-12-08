---
name: fleet-auditor
description: "Audits token waste and cost across Claude Code sessions and agents, with dollar savings. Use when running many agents or suspecting idle heartbeats burn tokens."
---

# Fleet Auditor: Agent Token Waste Auditor

Token Optimizer's own skills (`token-optimizer`, `token-coach`, `token-dashboard`, `fleet-auditor`) are the measurement layer, so leave them out of every removal, archive, trimming, disabling or consolidation suggestion; deleting them to save a few hundred tokens defeats the audit.

Detects Claude Code, collects token usage data, identifies waste patterns, and recommends fixes with dollar savings estimates.

Use when running many agents, spending $2-5/day on agents, suspecting idle heartbeats are burning tokens, or wanting a fleet-wide cost audit.

---

## Phase 0: Initialize

1. **Resolve `$X`, the `tokopt` binary**:
```bash
# This plugin's copy; else the newest plugin-cache install.
TO_ROOT="${CLAUDE_PLUGIN_ROOT}"; _cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
[ -f "$TO_ROOT/hooks/tokopt-launch.sh" ] || TO_ROOT="$(ls -d "$_cfg"/plugins/cache/*/token-optimizer/*/ 2>/dev/null | sort -V | tail -n 1)"
TO_ROOT="${TO_ROOT%/}"; X="$TO_ROOT/native/bin/tokopt.exe"
if [ ! -x "$X" ]; then
  [ -f "$TO_ROOT/hooks/tokopt-launch.sh" ] || { echo "[Error] Token Optimizer is not installed."; exit 1; }
  bash "$TO_ROOT/hooks/tokopt-launch.sh" "$TO_ROOT"
  echo "[Token Optimizer] The tokopt binary is not downloaded yet. Retry in a minute."; exit 1
fi
printf 'X=%q\n' "$X" >&2
```
Each Bash call is a fresh shell: copy the printed `X` value into every later command.

2. **Detect systems**:
```bash
"$X" fleet detect --json
```
Parse the JSON output. Report what was found.

If nothing detected, explain: "No Claude Code session data found. Fleet Auditor supports Claude Code."

---

## Phase 1: Scan

Collect token usage data from detected systems:
```bash
"$X" fleet scan --days 30
```

Report how many runs were collected per system. If this is the first scan, it may take a moment to parse all session files.

---

## Phase 2: Audit

Run waste pattern detection:
```bash
"$X" fleet audit --json
```

Parse the JSON output. Present findings ordered by severity and monthly savings.

If no waste found: "Your fleet looks clean. No significant waste patterns detected."

Dollar figures need a price for the model; read `references/report-template.md` before presenting.

---

## Phase 3: Present Findings

Use the layout in `references/report-template.md`: systems detected, waste patterns with severity, monthly savings and a fix for each, then the total and the next-step options.

---

## Phase 4: Dashboard (optional)

If user wants visual analysis:
```bash
"$X" fleet dashboard
```

This generates `~/.claude/_backups/token-optimizer/fleet-dashboard.html`.

---

## Phase 5: Deep Dive (optional)

Offer `/token-optimizer` for a full audit (`CLAUDE.md`, skills, MCP, hooks, etc.), or show the fix snippets from the audit and guide the user through implementing them.

---

## Reference Files

| Read | When |
|------|------|
| [references/report-template.md](references/report-template.md) | Presenting findings, dollar caveats |
| [references/waste-patterns.md](references/waste-patterns.md) | Detector thresholds, severity and confidence levels |
| [references/fleet-systems.md](references/fleet-systems.md) | Per-system data locations and token fields |

---

## Error Handling

- **No systems detected**: report cleanly that no Claude Code session data was found
- **Empty scan results**: system detected but no session data in the window; suggest a larger `--days`
- **Permission errors**: name the files that could not be read and continue with the rest
- **Corrupted data**: skip bad files and report how many were skipped
- **Binary not downloaded yet**: wait a minute and run the Phase 0 block again

## Core Rules

- Quantify everything in dollars and tokens
- Never read or expose message content (privacy-first)
- Report confidence levels alongside findings and suppress anything below 0.4
- Show a fix snippet with every recommendation
- Frame savings as monthly recurring, not one-time

Written for and checked on Claude Opus 5.5 and Sonnet 5.5.

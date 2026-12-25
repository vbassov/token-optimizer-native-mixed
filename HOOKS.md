# Hook Architecture

This document describes Token Optimizer's hook system for security reviewers and pen testers. It covers what hooks fire, what data they access, what they write, and the security boundaries that constrain them.

## Execution Model

```
Host platform tool call
  -> Hook event (PreToolUse, PostToolUse, SessionStart, etc.)
    -> hooks.json starts tokopt/bin/tokopt.exe directly (exec form),
       or through one shell line (SessionStart, Stop, synchronous PreCompact)
      -> tokopt hook --root <plugin> <handler>
        -> Consent check (fail-open, reads config.json)
          -> Handler inside the same binary
            -> Local file write (SQLite / JSON / markdown)
```

**Key properties:**
- The binary exits 0 whatever happens in a handler; the shell-form lines also end with `exit 0`, so a crash there can never continue a turn (Stop) or block compaction (PreCompact)
- Each hook has its own `timeout` in `hooks/hooks.json`
- Without the binary, a shell-form hook only starts `hooks/tokopt-launch.sh` (the background download) and exits; an exec-form hook fails with a non-blocking notice and the tool call goes ahead
- The handler argument in `hooks.json` is a dispatch key that still carries the old script file name; nothing runs that file

## Hook Inventory

| Event | Handler | Purpose | Data Read | Data Written |
|-------|---------|---------|-----------|-------------|
| **PreToolUse[Read]** | read cache | Detect redundant file reads, serve structure maps | Session store SQLite, target file | Session store (file entry, cached content) |
| **PreToolUse[Agent\|Task]** | `checkpoint-trigger --milestone pre-fanout` | Checkpoint before sub-agent fan-out | Session transcript | Checkpoint markdown file |
| **PreCompact** (x3) | `dynamic-compact-instructions` | Generate context-aware compaction instructions | Session transcript, trends.db | Compact instructions (stdout) |
| | `compact-capture --trigger auto` | Capture checkpoint before compaction | Session transcript | Checkpoint markdown + events JSONL |
| | read cache `--clear` | Clear read cache (context is about to compact) | None | Session store (cleared) |
| **SessionStart** (x1) | SessionStart runner | Consolidated dispatcher: ensure-health, forced quality-cache warm, and (on a `compact` start) the short note from the session's own checkpoint, and (on a `compact` or `clear` start) a reset of the session's already-in-context records, then (on a plain start) the flag that tells the status line whether this project has a checkpoint to resume; it prints no pointer | Session transcript, checkpoint files, settings.json, config.json, session store | settings.json (cleanupPeriodDays; subagentPromptCacheTtl only under the `TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H=1` opt-in, when the cached verdict says it pays), config.json (consent backfill), quality-cache-*.json, resumable-*.json, session store (read ledger, delta baselines, command outputs and streaks cleared), stdout injection |
| **StopFailure** | `compact-capture --trigger stop-failure` | Checkpoint on failure | Session transcript | Checkpoint markdown |
| **UserPromptSubmit** (x1) | UserPromptSubmit runner | Consolidated dispatcher: prompt-continuity (an earlier session of this project, only when the prompt asks for one), verbosity steer, quality-cache warn (its transcript scan ends after 3 s) | Session transcript, quality-cache-*.json, checkpoint files, config.json, settings.json | None (stdout injection) |
| **PostToolUse** (x1, consolidated) | PostToolUse runner | Consolidated dispatcher, one process per tool call: bash output compression (Bash), result archiving (Bash, Read, Glob, Grep, Agent, mcp__.*), context-intel scoring (Bash, Read, Grep, Glob, mcp__.*), read-cache invalidation (Edit, Write, MultiEdit, NotebookEdit), throttled quality-cache update | Tool output (stdin), session transcript | Session store (activity log, invalidated entries), tool-archive JSON (credential-redacted), quality-cache-*.json |
| **PostToolUseFailure[Bash]** | PostToolUse runner | Same consolidated dispatcher, failure-event branch (failed Bash output archived, not compressed) | Tool output (stdin) | As PostToolUse |
| **Stop** | Stop runner | Consolidated dispatcher: compact-capture (checkpoint on stop), session-end-flush (deferred metrics), keepwarm-arm | Session transcript | Checkpoint markdown + events JSONL, trends.db (session metrics) |
| **SessionEnd** | Stop runner (async, 60s) | Same consolidated runner, branching on the event name: full session flush (session-end-flush --trigger end --defer) | Session transcript, trends.db | trends.db, dashboard.html, checkpoint |
| **PostCompact** | `quality-cache --force` | Re-warm quality cache after compaction | Session transcript | quality-cache-*.json |
| **CwdChanged** | read cache `--clear` | Clear read cache on directory change | None | Session store (cleared) |

## Security Boundaries

### No Shell Execution

- The only shell line is the static one in `hooks.json`; it never contains hook input
- The binary does not pass hook input to a shell
- **No hook approves a command for you.** On Claude Code, Token Optimizer never returns a permission `allow`. Bash output is compressed after the command has run, so permission prompts, `ask` and `deny` rules and auto mode checks all apply to the exact command Claude sent.

### Path Traversal Protection

- Session IDs are sanitized to `[a-zA-Z0-9_-]` with UUID fallback
- Plugin data directory resolution rejects symlinks and requires all paths to resolve inside the runtime home
- Checkpoint trigger names are sanitized to prevent path injection in filenames

### Consent Gate

The consent check runs in `tokopt hook` before any handler:

1. Read `config.json` from the env-derived config path
2. If `enterprise_consent_shown` is true: proceed
3. If absent but `v5_welcome_shown` is true: backfill consent atomically, proceed
4. If neither flag is present, or the file is missing or unreadable: proceed (fail-open)
5. Only an explicit opt-out (a flag present and false) skips data collection; the hook still exits 0. `consent --reset` writes that opt-out, and it holds until `consent --grant`: seeing the notice again does not grant it

### Data Isolation

- Each hook receives input via stdin (the host platform's hook payload)
- Hooks cannot access other hooks' stdin or intercept each other's output
- File writes are scoped to Token Optimizer's own data directories
- No hook reads or writes to the user's project source code (except reading files for the read cache, which is the host platform's Read tool operation being intercepted)

## What Hooks Modify in Host Platform Config

`ensure-health` (SessionStart) writes to the host platform's `settings.json`:

- `cleanupPeriodDays: 99999` (preserves transcripts for trend analysis; written once, and if you remove or change it, it stays that way)
- `subagentPromptCacheTtl: "1h"` (Claude Code 2.1.243+ only; advise-only by default -- the verdict is a recommendation in `subagent-cache status`/doctor/quick/coach, never a write; only `TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H=1` opts in to the automatic write + its 14-day payoff tripwire, `=0` never; skipped when the user, an env var, or a managed/project/local settings file already answers; the session-start hook only reads a cached verdict, and a detached background scan produces it; `tokopt subagent-cache enable` applies the recommendation, `disable` undoes what Token Optimizer set, finally)

These are the only modifications to host platform configuration. All other writes go to Token Optimizer's own data directories.

## Attack Surface Analysis

**Can hooks exfiltrate data?**
The binary sends none of your data anywhere. Its own network code is the localhost-bound dashboard server and the requests to it. The one outbound request is `hooks/tokopt-launch.sh` downloading the release binary, checked against the SHA-256 in `tokopt/tokopt.lock.json` (`TOKEN_OPTIMIZER_NATIVE_DOWNLOAD=0` turns it off).

**Can hooks execute arbitrary code?**
No. There is no dynamic code loading from external sources.

**Can hooks modify user source code?**
No. Hooks only write to Token Optimizer's own data directories. The read cache reads project files but writes are to session store SQLite, not back to the source.

**Can a malicious actor register rogue hooks?**
The host platform's `settings.json` is user-writable. An attacker with local filesystem access could add malicious hook entries. Token Optimizer does not perform integrity verification on hook registrations. This is a documented limitation (see SECURITY.md).

**Can hook output influence the AI assistant?**
Yes, by design. Several hooks inject content into the conversation via stdout (checkpoint restore, quality warnings, compaction instructions). This content is controlled by Token Optimizer's own code, not by external input. The injected content is derived from locally stored data (checkpoints, quality scores) that was written by previous Token Optimizer hook invocations.

## Desktop status bar

The plugin's `hooks/hooks.json` also names one hooks module under `modules`: `desktop/token-optimizer-desktop/hooks/register.tsx`. It is not a hook runner: it uses Claude Code's mods feature (2.1.287+) to draw a status bar above the prompt in the Claude desktop app. It adds no entries to the hook inventory above and changes nothing for terminal or VS Code sessions. Older Claude Code versions skip the module and run every hook above as before.

- **Install**: comes with the main plugin; nothing extra to install.
- **Reads**: Token Optimizer's local data (its quality cache, the installed-plugins list, and `tokopt status-bar`), the session itself, and the current git branch. No network access of its own.
- **Writes**: no files of its own. `status-bar` keeps a small per-session cache under Token Optimizer's data folder, refreshed in the background, and the plugin keeps its own state in Claude Code (its stored values and a pending Start fresh hand-off). Its three buttons and the **Full dashboard** link (in the unfolded line) act only on a click: Clean up compacts using Token Optimizer's guidance, Start fresh saves a checkpoint and clears after a second click, and Keep warm sends a manual one-click cache refresh that uses a small amount of usage. Full dashboard runs `tokopt dashboard --user` (the same dashboard the `token-dashboard` skill opens) and opens it in your default browser; `--user` marks the run as a person's click, so the 20-second hook budget does not cut off a heavy rebuild.
- **Switch**: Anthropic can turn mods off remotely. When off, the bar does not appear and nothing else changes.
- **Settings**: `TOKEN_OPTIMIZER_STATUS_BAR=0` hides the bar and `TOKEN_OPTIMIZER_STATUS_BAR_ANIMATE=0` keeps Clawd still, set in the `env` block of `~/.claude/settings.json` like the other Token Optimizer switches.

## Generating a Security Report

`tokopt` is `tokopt/bin/tokopt.exe` in the installed plugin folder.

```
tokopt security-report         # human-readable report
tokopt security-report --json  # machine-readable for automated assessment
```

The report covers: installed hooks, their handlers, data store inventory with file permissions, consent status, retention configuration, and credential scanning coverage.

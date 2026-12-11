---
description: Checks running Claude Code sessions, finds zombies, and offers a safe cleanup. Use when sessions feel stuck or many are open.
---

# Session Health Check

Run a session health check and help the user manage running sessions safely.

## Steps

1. Run (each Bash call is a fresh shell: keep the command prefix it prints to stderr for the kill-stale steps below):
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
printf 'Command prefix: %q\n' "$X" >&2
"$X" health
```

2. Present results clearly. For each session show: PID, elapsed time, version, and flags (STALE >24h, ZOMBIE >48h, OUTDATED, HEADLESS, TERMINAL, DESKTOP, UNVERIFIED).

3. If ANY sessions are flagged STALE or ZOMBIE (and are not DESKTOP or UNVERIFIED), ask the user:
   "I found N session(s) that look stale. Want me to show details so you can decide which to terminate?"

4. **Terminate only with the user's explicit confirmation**, because a session that looks stale may be doing real work:
   - Never auto-kill anything. Ask first and wait for confirmation.
   - HEADLESS sessions might be intentional background processes (cron agents, heartbeat monitors, scheduled tasks). Always warn: "This session is headless, it might be a background agent running on purpose. Are you sure you want to terminate it?"
   - DESKTOP sessions are hosted by another program (the Claude desktop app, an IDE, the SDK, a headless `-p` run or a subcommand such as `mcp`) and UNVERIFIED sessions are processes whose identity could not be read. `kill-stale` never terminates either, because process age alone does not show that a conversation is abandoned. A process whose parent chain cannot be fully read, or that has lost its terminal or shell, is also UNVERIFIED and is never killed automatically. Only a session attached to a terminal under a shell is offered for termination. Do not suggest killing the others by PID; point the user to the app itself or the Windows Task Manager.
   - Let the user pick specific PIDs to terminate, or offer "terminate all ZOMBIE-flagged sessions" as a batch option.
   - Always run a dry-run first to preview what would be terminated, then ask for confirmation before running without `--dry-run`.
   - Dry-run: the command prefix from step 1 followed by `kill-stale --dry-run`.
   - If the user says "kill all" or similar, still show the dry-run preview and confirm. No silent kills.

5. If no stale or zombie sessions found, say: "All sessions look healthy. Your oldest is Xh old."

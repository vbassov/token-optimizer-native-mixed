---
description: Show your pilot report: capacity gain, savings since install and the last 7 days.
---

# Pilot report

Run this, and show its output unchanged. Add nothing.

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
"$X" pilot-report
```

---
description: Preview safe savings changes and apply them after approval.
---

# Apply safe savings

Run this Bash block to preview the plan. Keep the command prefix from stderr and the exact `token` from the JSON for the approval step.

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
printf 'Command prefix: %q\n' "$X" >&2
"$X" apply-safe --json
```

If the preview fails, show its error and stop. Use the items where `default_selected` is true or absent. If there are no selected changes, say so and stop. Otherwise show the selected changes, their estimated monthly savings rounded to the nearest cent (mark unpriced items), and any plan advice. Ask in chat once: **Apply these changes? Reply yes to approve this plan.** End the turn and wait for the user's reply.

Run the saved command prefix followed by `apply-safe --yes --token '<exact token from the displayed plan>'` only after the user replies yes to that plan. Stop on any other answer. If the command reports the plan changed, obtain a new preview and approval before applying it.

Report the receipt's item results, including any failures. For any receipt ID returned, give the undo command using the same prefix followed by `apply-safe --undo '<receipt_id>'`, with the actual receipt ID. Leave undo for the user to request.

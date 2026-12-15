# Token Optimizer Desktop

A status bar for the Claude desktop app. It draws above your prompt and shows session quality, context fill, cache countdown, and your 5-hour and weekly limits, with Clawd acting out what the session is doing.

## Install

It ships inside the Token Optimizer plugin (`hooks/hooks.json` names this folder's `hooks/register.tsx` under `modules`), so there is nothing extra to install. This folder keeps its own manifest only so its tests run on their own with `claude plugin test`. `npm run typecheck` and `npm test` cover the pure modules, and `typecheck` also checks `hooks/` and `src/*.tsx` against a stand-in for the engine's types (`tests/shim/claude-code.d.ts`; engine calls are `any` there, the mod's own code is checked) (CI). `npm run typecheck:engine` checks `hooks/` and `tests/engine/` against Claude Code's real plugin API declarations, which only the claude CLI writes, so it runs locally. `npm run test:engine` (`claude plugin test`) runs the engine tests; CI runs it on a pinned CLI version, advisory for now (see `.github/workflows/tests.yml`).

Needs Claude Code 2.1.287 or newer and Anthropic's mods feature. Anthropic can switch mods off remotely; when off, nothing breaks and the bar just does not appear. The terminal keeps its existing status line. VS Code is not supported.

To check it is active, open a Claude desktop session with the Token Optimizer plugin enabled. Look for the Token Optimizer band above the prompt, with Clawd and the cache countdown. If it is absent, check that the plugin is enabled, mods are available, and `TOKEN_OPTIMIZER_STATUS_BAR` is not `0`, then restart the session. The plugin's `hooks/hooks.json` registers `desktop/token-optimizer-desktop/hooks/register.tsx`.

To check booking without using your session, run `<plugin>/tokopt/bin/tokopt.exe mod-action --selftest`. It prints `PASS` or `FAIL` and uses a temporary data directory. Failed action diagnostics are recorded in the Token Optimizer data directory as `mod-actions.log`.

The bar runs `tokopt/bin/tokopt.exe` from the Token Optimizer install. A new install or update downloads it on its first hook; until then the band says it has not been downloaded yet.

## What you get

- One line: small Clawd, the arrow, five marks with hover cards (quality grade, context fill with what the next call costs, cache countdown, 5-hour limit, weekly limit), then the savings in quiet green text and the dashboard link. In a narrow window whole marks wrap onto a second line, never inside a mark.
- A sentence about the most urgent thing, above that line, only when something needs attention: a warning, work in progress, or an outcome. A calm session shows no sentence. The band has no buttons of its own; every action lives on the hover card of its mark.
- The **arrow beside Clawd** unfolds one more line: branch, session time, tool calls, compactions (when any), when the last checkpoint was saved (any kind, or a relevant one from an earlier session), and the tokens Token Optimizer saved you in the last 30 days, the same total the dashboard shows.
- Buttons: **Clean up** (compacts with Token Optimizer's guidance), **Start fresh** (second click saves a checkpoint, clears, and hands it to your first message), **Keep warm** (manual one-click cache refresh, only while the cache is warm, never automatic, uses a small amount of usage).
- **Full dashboard**: a plain text link at the end of the unfolded line, in both band sizes (the folded band does not show it). Clicking it runs `tokopt dashboard`, the same command as the `token-dashboard` skill: it regenerates the dashboard page and opens it in your default browser. While it runs the band says "Opening the dashboard."; if it fails the band says "Could not open the dashboard." for a few seconds and nothing else happens. A second click while it runs is ignored. The link is a Button drawn with the `plain` style (its prop is on the engine's Button allowlist in Claude Code 2.1.287, 2.1.294 and 2.1.296, read from each build's strings; run on 2.1.294 to 2.1.296). The click runs `tokopt dashboard --user`: `--user` marks it as a person's click so the 20-second hook budget does not cut off a heavy rebuild (about 80 seconds cold on a real, heavy history), and the band waits up to 5 minutes. Only this link waits that long: Clean up and Start fresh still give up after 2 minutes.

The cache countdown is an estimate: 1 hour on Claude plans, 5 minutes on the API, measured from the session itself when possible.

## Settings

`TOKEN_OPTIMIZER_STATUS_BAR=0` hides the bar and `TOKEN_OPTIMIZER_STATUS_BAR_ANIMATE=0` keeps Clawd still, set in the `env` block of `~/.claude/settings.json`. `TOKEN_OPTIMIZER_STATUS_BAR_CARDS=0` turns off the hover cards on the marks (a mod cannot delay a hover, so it is all or nothing; the Clean up, Start fresh and Keep warm buttons live on the cards, so they are unreachable from the band while it is off). The green savings text on a calm line shows the figure the dashboard and the terminal status line lead with, what Token Optimizer saved you since install (`Saved $79 since install`); an install without that figure shows the 30-day one instead. `TOKEN_OPTIMIZER_STATUS_BAR_SAVINGS=0` hides the green savings text, in both sizes, and the savings figure on the terminal status line; the dashboard and the savings figures are unchanged. The terminal status line also shows when the prompt cache expires (`TOKEN_OPTIMIZER_STATUS_CACHE=0` hides that). The details row and the terminal status line show the context size and what the next call costs at the session model's rates and the prompt cache's state (`ctx 650k ≈ $0.33/call`), and say when compacting now would cost less over the next 15 minutes at the session's recent pace; `TOKEN_OPTIMIZER_STATUS_TURN_COST=0` hides both. `TOKEN_OPTIMIZER_STATUS_BAR_TIME_FORMAT=24h` (or `12h`) forces the clock used for limit renewal times; unset, they follow your locale.

Under a tool row in the transcript, a dim one-line note says what Token Optimizer did to that call: `✂ structure only · 12.4k tokens kept out` (a Read trimmed to its outline), `↺ already read, unchanged · 6.1k tokens saved` (a re-read it did not repeat), a changed-lines-only read, or `⇣ output compressed · 45k tokens kept out · original kept` (Bash output). A Read that put 20k tokens or more into context and was not trimmed gets `⚠ 28k tokens entered context · each later call ≈ $0.01 more` (the cost at the session model's cache-read rate, left out when it is under half a cent). A folded group of tool calls gets one line, `✂ Token Optimizer: 2 of 3 trimmed · 18.5k tokens kept out`. The hooks write the notes to `tool-notes/<session>.jsonl` in Token Optimizer's data folder; a note only ever shows under the session it was made in. `TOKEN_OPTIMIZER_STATUS_TOOL_NOTES=0` turns the notes off (the rows draw as before); the band is not affected.

A subagent's row in the Background tasks list says what it has cost so far, after the engine's own words: `· opus · $24.86`. The Agent tool row in the transcript gets a line under it the same way (`opus · $24.86`), redrawn every 5 seconds while the agent runs. The model is dim; when the agent has cost more than $10 the model and a `· over $10` are drawn in the caution colour, and so is `· already costs more than the main session` (the main session is the session total less what its agents cost). Nothing is added before the agent's first priced request, or when the engine priced it at another model's rates (it never shows `$0.00`). The figure is the engine's estimate, not the bill. The Agent row finds its agent through `agent.spawn` (the tool row's `tool_use_id` and the spawn's `agentId`), so it works for foreground and background agents alike. `TOKEN_OPTIMIZER_STATUS_AGENT_COST=0` turns this off (rows draw as before); `TOKEN_OPTIMIZER_STATUS_AGENT_WARN_USD=<number>` changes the $10 warning (a positive number; anything else keeps 10).

The `–` button beside the arrow shrinks the band to a slim line (no sentence row, no price after "context", the dashboard link is just `↗`) and `+` brings it back; the arrow still unfolds the details row under it, and the choice is remembered across sessions and restarts. `TOKEN_OPTIMIZER_STATUS_BAR_SIZE=slim` sets the starting size before a choice is stored, and the terminal status line uses the same variable to print one line.

The context mark measures against your own compact window when you set one: `CLAUDE_CODE_AUTO_COMPACT_WINDOW`, `/autocompact`, or the `autoCompactWindow` setting, within Claude Code's 100K-1M bounds and never above the model's window. A window given only with `--autocompact` for one launch is not visible to it.

## Full docs

See the [Token Optimizer README](../../README.md#desktop-status-bar) and the docs site page "Claude desktop app".

To reserve a Keep warm attempt through the CLI, send a JSON receipt on standard input:

```bash
printf '%s' '{"action":"warm-prepare","action_id":"ATTEMPT_ID","session_id":"SESSION_ID","timestamp":UNIX_SECONDS,"transcript_path":"/path/to/SESSION_ID.jsonl","byte_size":FILE_SIZE,"transcript_mtime":FILE_MTIME}' | <plugin>/tokopt/bin/tokopt.exe mod-action
```

Replace the placeholders with the current transcript's exact file size and modification time, a unique attempt ID, and the current Unix time. The response is JSON. This reserves the booking; the caller must perform the warm request and submit its usage as a `warm` receipt, or send `warm-cancel` if it does not run.

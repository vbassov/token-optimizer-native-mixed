<p align="center">
  <img src="skills/token-optimizer/assets/logo.svg" alt="Token Optimizer" width="780">
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Claude%20Code-plugin-e85329" alt="Claude Code plugin">
  <img src="https://img.shields.io/badge/native-Go-00ADD8?logo=go&logoColor=white" alt="Native Go">
  <img src="https://img.shields.io/badge/platform-Windows-lightgrey" alt="Platform">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-PolyForm%20Noncommercial-blue.svg" alt="License: PolyForm Noncommercial"></a>
</p>

# Token Optimizer, native edition

A Claude Code-only edition of [Token Optimizer](https://github.com/alexgreensh/token-optimizer)
by Alex Greenshpun, rewritten in Go.

**Why.** On a large transcript history (3 GB, Windows) the original rebuilds its
dashboard in about 5 minutes, and its background regen is killed at 300 s, so the
dashboard never updates. Every hook also starts a Python interpreter, which costs
1-2 seconds per tool call on Windows.

**What changed.**

- One Go binary, `tokopt` (released for Windows, amd64 and arm64; the fork supports
  Windows only), runs every hook, command and the dashboard server. No Python is needed.
- Hooks are fail-open: without the binary, or on anything it is unsure about, they
  do nothing and your tool call runs as usual.
- Savings are counted conservatively. A tip counts as followed only when you act on
  it (a manual `/compact`, `/clear` or a new session), not when Claude Code compacts
  on its own. A before/after saving is claimed only when two independent ways of
  counting your work agree within 10%; otherwise the dashboard says it cannot tell yet.
- Only the Claude Code plugin is kept (CLI and desktop app, including the desktop
  status bar). Every other runtime's adapters and the original's release tooling
  are removed.
- Claude models only. Claude Cowork, Claude Code cloud and remote hosts are not
  supported.

### Performance

Measured on one Windows 11 machine (12 cores), the original Python plugin 5.13.85
against this edition 6.0.1, each hook run through the exact command `hooks.json`
gives Claude Code (Git Bash included), 2 warm-up runs then the mean of 10
([hyperfine](https://github.com/sharkdp/hyperfine)):

| Hook | Python | Go | Faster |
|---|---:|---:|---:|
| PreToolUse: Read | 1,591 ms | 255 ms | 6.2x |
| PreToolUse: Agent | 2,236 ms | 345 ms | 6.5x |
| PreToolUse: MCP tool | 1,394 ms | 390 ms | 3.6x |
| UserPromptSubmit | 2,164 ms | 332 ms | 6.5x |
| SessionStart | 1,960 ms | 520 ms | 3.8x |
| PostToolUse: small Bash output | 922 ms | 304 ms | 3.0x |
| PostToolUse: large Bash output | 1,261 ms | 472 ms | 2.7x |
| PostToolUse: MCP result | 2,050 ms | 683 ms | 3.0x |
| PreCompact | 1,317-1,908 ms | 381-549 ms | 3.4-4.5x |
| PostCompact | 1,654 ms | 419 ms | 3.9x |
| Stop | 1,333 ms | 572 ms | 2.3x |
| SessionEnd | 2,350 ms | 372 ms | 6.3x |
| **All 19 scenarios, mean** | **1,585 ms** | **408 ms** | **3.9x** |

CPU time drops by the same order (3.4x on average). Most of what remains in the Go
column is starting Git Bash, which every Claude Code hook pays on Windows.

The dashboard on the same 3 GB history: about 5 minutes with the original (its
background rebuild never finished), 61-75 s with 6.0.0, about 7 s warm since 6.0.1.

Everything below the install section is the original project's feature guide.

<h2 align="center">Cut the tokens you waste. Keep the work you'd lose.</h2>

<p align="center"><em>It runs automatically in the background. You keep working as usual. Run the audit when you want the full picture.</em></p>

## The 30-Second Version

Token Optimizer cuts the tokens your AI coding assistant wastes, keeps your work alive across sessions and compactions, and shows you where every dollar went on a live dashboard. **Most of it runs automatically. You install it, run the audit once, and the hooks do the rest.**

**Why not just use Headroom or RTK?** They compress command output, which covers 15-25% of your context. Token Optimizer covers that plus the other 75%: bloated configs, unused skills, stale memory, compaction loss, model misrouting, behavioral waste. Every saving is cache-safe and measured. The dashboard updates after every session, automatically.

## What You Get

**Runs automatically, every session, you do nothing:**

- 🔄 **Smart Compaction**: checkpoints before auto-compact, restores after
- 🗄️ **Session Continuity**: earlier work on request, cold-resume, checkpoint scoring
- 📦 **Active Compression**: 9 features, all on by default (delta diffs, skeletons, bash/search compression, lean-output nudges, quality nudges, loop detection, activity mode, decision extraction)
- 📊 **Quality Scoring**: 7 signals, real-time, letter grades S–F
- 🗃️ **Session Database**: SQLite, 15 tables, full audit trail, zero network
- 🔍 **Progressive Disclosure**: large outputs archived, expand on demand
- 🧠 **Short note after compaction**: the last request, open work, changed files and failed attempts
- 🔀 **Model Routing Nudges**: steers to the right tier for the task

**When you ask for it:**

- 🩺 `/token-optimizer`: full audit with guided fixes
- 📈 `/token-coach`: 30-day trend analysis with specific fixes
- ⚡ `quick`: 10-second health check
- `/token-optimizer:next` shows savings actions ranked from your last 30 days
- `/token-optimizer:apply-safe` previews safe changes for your approval
- 🎯 `route`: the model and effort this task actually needs, before you spend
- 🔧 `doctor`: installation check
- 💰 `savings`: dollar savings report
- 📊 `pilot-report`: weekly Slack-ready savings report
- 📋 `report`: per-component token breakdown
- 🌐 `dashboard`: open the full dashboard
- 📝 `memory-review`: MEMORY.md structural audit
- 📂 `expand`: retrieve archived tool result
- 🔙 `resume-lean`: reopen a cold session

Install, run `/token-optimizer` once, everything else runs automatically.

## A Status Bar Inside the Claude Desktop App

<p align="center">
  <a href="https://token-optimizer.dev/media/token-optimizer-desktop-status-bar.mp4"><img src="https://raw.githubusercontent.com/alexgreensh/token-optimizer/main/docs-site/public/media/token-optimizer-desktop-status-bar.gif" alt="The Token Optimizer status bar inside the Claude desktop app: Clawd reacts to the session while quality, context, cache and usage limits update live" width="720"></a>
  <br><sub>A 30-second preview. <a href="https://token-optimizer.dev/media/token-optimizer-desktop-status-bar.mp4">Watch the full film with sound</a> (50 seconds).</sub>
</p>

Claude Code now lets a plugin add its own piece of interface, called a mod. Token Optimizer uses one to put your session's health right above the prompt: a quality grade, how full the context is, how long the cache stays warm, and both usage limits. One plain sentence tells you what needs attention, and one button fixes it. Clawd, the small orange mascot, acts out what the session is doing, so you can tell at a glance whether Claude is reading, editing, waiting for your OK, or done.

It comes with the plugin, nothing extra to install. [Everything the bar does](#desktop-status-bar).

## Install

In Claude Code (CLI or desktop app), on Windows, with Git Bash:

```
/plugin marketplace add vbassov/token-optimizer-native-mixed
/plugin install token-optimizer@token-optimizer-native-mixed
```

Then in Claude Code: `/token-optimizer`

> **Enable auto-update after installing.** Claude Code ships third-party marketplaces with auto-update off by default. `/plugin` → **Marketplaces** tab → select `token-optimizer-native-mixed` → **Enable auto-update**.
>
> **Desktop app users need one more step.** The desktop app has no `/plugin` dialog, and it starts Claude Code with `DISABLE_AUTOUPDATER=1`, which also turns off plugin auto-update. Toggle auto-update once from `claude` in a terminal, then add `"FORCE_AUTOUPDATE_PLUGINS": "1"` to the `env` block of `~/.claude/settings.json`. Updates then arrive within about 10 minutes of your first message in a session. To update right away instead: `claude plugin marketplace update token-optimizer-native-mixed`, then `claude plugin update token-optimizer@token-optimizer-native-mixed`.
>
> After install, run `/token-optimizer` once to set up hooks. From there, everything runs automatically: compression, checkpoints, quality scoring, dashboard updates.

> **Coming from the original plugin?** Uninstall it first (`/plugin uninstall token-optimizer@alexgreensh-token-optimizer`) so the two do not run the same hooks twice. Its data lives in `~/.claude/plugins/data/token-optimizer-alexgreensh-token-optimizer`; copy that folder to `token-optimizer-token-optimizer-native-mixed` to keep your history and savings ledger.

Updating from 5.x? Read the [6.0.0 notes](CHANGELOG.md#600---2026-12-08) first:
Python is gone and some things were dropped. 6.0.1 fixes the desktop **Full
dashboard** link and rebuilds the dashboard in seconds instead of a minute or more
on a large history.

The native binary needs no setup. The first time the plugin needs it, it
downloads the one for your CPU (amd64 or arm64) from this repo's GitHub releases in the
background and checks its SHA-256 against the hash committed in
`tokopt/tokopt.lock.json`; until then (or with
`TOKEN_OPTIMIZER_NATIVE_DOWNLOAD=0`) the plugin does nothing.
See [PRIVACY.md](PRIVACY.md) and [tokopt/README.md](tokopt/README.md).

### Running `tokopt` yourself

Slash commands and skills call it for you. The commands in this README written as
`tokopt <command>` mean `tokopt\bin\tokopt.exe` in the installed plugin folder
(releases up to 6.0.x kept it in another folder: update scripts of your own
that named the old path).
It is not on your PATH; in PowerShell:

```powershell
$X = (Get-ChildItem "$HOME\.claude\plugins\cache\*\token-optimizer\*\tokopt\bin\tokopt.exe" | Sort-Object LastWriteTime | Select-Object -Last 1).FullName
```

```powershell
& $X doctor | Out-Host
```

Keep `| Out-Host`: `tokopt.exe` is built as a windowless program, which PowerShell
does not wait for unless its output is piped.

<details>
<summary>Uninstall</summary>

Token Optimizer is additive and reversible: uninstalling removes only what it
installed, leaving your own hooks, config, and session data intact. Details in
**[docs/uninstall.md](docs/uninstall.md)**.

```
/plugin uninstall token-optimizer@token-optimizer-native-mixed
```

</details>

## Credits and license

Token Optimizer is by [Alex Greenshpun](https://github.com/alexgreensh/token-optimizer)
(Required Notice: Copyright Alex Greenshpun, https://linkedin.com/in/alexgreensh).
This edition rewrites it in Go (sources in `tokopt/`) and packages it for Claude Code only.
It is distributed under the original's license,
[PolyForm Noncommercial 1.0.0](LICENSE) (with the
[small-business permission](LICENSE-SMALL-BUSINESS.md)): free for noncommercial
use; for commercial licensing contact the original author.

## How It's Different

Most token tools compress command output. That covers 15-25% of your context. The other 75% goes untouched.

**Compression coverage.** Headroom, RTK, and JFrog Boost compress bash and command output. Token Optimizer compresses eight surfaces of the output stack. Status: 🟢 supported, 🟡 partial, 🔴 not supported.

| Compression surface | Token Optimizer | Headroom | RTK | Boost |
|---|---|---|---|---|
| **Bash / command output** (git, tests, lint, build, logs) | 🟢 89 built-in allowlist entries and 25 registered output handlers; 564 → 115 tokens on a pytest run | 🟢 SmartCrusher, CodeCompressor, Kompress-v2 | 🟢 100+ filters | 🟢 Command-aware filters |
| **Search / grep output** | 🟢 Top hits plus a count; 500 lines → 20 | 🔴 | 🔴 | — |
| **Tabular / JSON output** (jq, yq, csvtool, mlr) | 🟢 Value-preserving columnar | 🟢 SmartCrusher | 🔴 | — |
| **File re-reads, delta mode** | 🟢 Diff only; 2,000-token re-read → ~50 | 🔴 | 🔴 | — |
| **File re-reads, structure map** | 🟢 Skeleton of signatures and imports; 720KB → 250 tokens | 🔴 | 🔴 | — |
| **Large tool results** (over 4K chars) | 🟢 Archived to disk, expandable on demand | 🔴 | 🔴 | — |
| **Model output verbosity** | 🟢 Lean-output nudge, cache-safe (savings estimated, not metered) | 🔴 | 🔴 | 🔴 |
| **Structural context** (configs, skills, MCP, memory) | 🟢 Per-component audit, each source scored | 🔴 | 🔴 | 🔴 |

RTK and Boost reach the first surface. Headroom reaches the first and the third. Token Optimizer covers all eight, then keeps going into what happens around compression:

- **Three kinds of waste, not one.** Structural (bloated configs, unused skills, stale memory), runtime (verbose output, re-reads), and behavioral (model misrouting, cache expiry, retry loops). [How each works →](https://alexgreensh.github.io/token-optimizer/features/active-compression/)
- **Savings survive compaction.** Checkpoints before auto-compact, restores after. Without this, compression savings vanish the moment compaction fires.
- **Measures whether it helped.** Before/after token deltas, dollar savings across four pricing tiers, quality scores that track degradation. Not just "we compressed stuff."
- **Zero baseline overhead.** External process, no always-on instructions in your context, no MCP server, no dependencies, no telemetry.

<p align="center">
  <img src="skills/token-optimizer/assets/automated-flow.svg" alt="How Token Optimizer works automatically every session" width="900">
</p>

These ten rows are the ones where Token Optimizer is the only 🟢 in the row: what survives beyond compression, and the waste no compressor looks for. Compression mechanics, cost and safety, and the two rows where we lose are behind the fold.

|  | Token Optimizer | Headroom | RTK | Boost | context-mode | `/context` |
|---|---|---|---|---|---|---|
| Session continuity | 🟢 Progressive checkpoints before compaction + a short note after, earlier work on request, cold-resume | 🔴 | 🔴 | — | 🟡 Session guide only | 🔴 |
| Structural waste audit | 🟢 Deep per-component (CLAUDE.md, skills, MCP, memory) | 🔴 | 🔴 | 🔴 | 🔴 | 🟡 Summary only |
| CLAUDE.md and MEMORY.md health | 🟢 8 auditors + attention-curve scoring | 🔴 | 🔴 | 🔴 | 🔴 | 🔴 |
| Model routing and behavioral coaching | 🟢 12 detectors, subagent cost breakdown, anti-patterns | 🔴 | 🔴 | — | 🔴 | 🟡 Basic suggestions |
| Historical trend analysis | 🟢 30-day trends, quality/cost/cache/duration correlation, model-switch detection | 🔴 | 🔴 | — | 🔴 | 🔴 |
| Context quality scoring | 🟢 7-signal quality score with grades | 🔴 | 🔴 | — | 🔴 | 🟡 Capacity % only |
| Loop and spin detection | 🟢 Catches behavioral loops before they burn | 🔴 | 🔴 | — | 🔴 | 🔴 |
| Measures if compression helped | 🟢 Local telemetry, before/after tokens, dollar savings | 🔴 | 🟡 `rtk gain` (token counts only) | 🟡 `boost report`, vendor-side | 🔴 | 🔴 |
| Fleet-level cross-agent analysis | 🟢 | 🔴 | 🔴 | — | 🔴 | 🔴 |

<details>
<summary><b>Show the remaining 13 rows</b> (compression mechanics; cost, safety and reach; tuning, proof and install)</summary>

|  | Token Optimizer | Headroom | RTK | Boost | context-mode | `/context` |
|---|---|---|---|---|---|---|
| No command rewriting required | 🟢 Hook-wired, fires automatically | 🟢 Transparent proxy | 🟢 Hook-based rewrite | 🟢 `boost init` wires supported agents; terminal use can be prefixed | 🟡 Automatic on hook-capable platforms | N/A Native command |
| Full original recoverable | 🟢 Raw archived before compression, `expand` retrieves it; failures never compressed | 🟢 Reversible retrieval | 🟡 Full output saved on command failure | 🟢 Vendor documents command-output recovery | — | N/A Does not compress |
| Register a custom command filter | 🟢 Custom TOML filters (`command-filters.toml`, additive + exclude, safety-gated) | — | 🟢 Custom TOML filters | 🟢 TOML filters | — | N/A |
| User-tunable configuration | 🟢 `TOKEN_OPTIMIZER_*` environment variables; additive allowlist; `.contextignore` | 🟢 Documented configuration | 🟢 `config.toml` and environment controls | 🟢 Filter TOML | 🟢 Documented configuration | N/A |
| Cache-safe | 🟢 Never modifies existing context prefix | 🟡 Proxy mode rewrites in-flight | 🟢 Pre-shell only | 🟢 Pre-shell only | 🟡 MCP overhead | 🟢 |
| Zero baseline context overhead | 🟢 External process, no context injection | 🔴 Injects instructions | 🟢 Shell-level only | 🟢 Shell-level only | 🔴 MCP server overhead | 🟢 Native |
| Zero runtime dependencies | 🟢 Single Go binary (the optional terminal status line needs Node.js) | 🟡 Python + Rust + optional model | 🟢 Single Rust binary | 🟢 Single binary | 🟡 SQLite adapter required | 🟢 N/A |
| Zero telemetry | 🟢 Nothing leaves the machine | 🟡 `HEADROOM_TELEMETRY` opt-in, off by default | 🟡 Opt-in | 🔴 Collects commands invoked, command arguments, exit codes, duration, CI attributes, IP | 🟡 Varies | 🟢 |
| Multi-platform | 🔴 Claude Code only (CLI, VS Code, Desktop), on Windows | 🟢 Multiple agents | 🟢 15 integrations | 🟡 Several agents | 🟢 17 integrations | 🔴 Claude Code only |
| Per-task model and effort advice | 🟢 `route` sizes the task before you spend | — | — | — | — | — |
| Keep-Warm (cache TTL refresh) | 🟡 Automatic pings off by default; manual desktop refresh available | 🔴 | 🔴 | — | 🔴 | 🔴 |
| End-to-end task-outcome benchmark | 🟡 Controlled A/B on 7 real tasks (output tokens) + measured real-session with/without savings; pass-rate study not yet run | — | — | 🟢 Vendor reports Terminal-Bench 2.0 with the same pass rate and ~12% lower cost | — | N/A |
| Checksum-verified install | 🟢 Binary SHA-256 checked against the hash committed in the repo | — | — | 🔴 Installer verifies neither a checksum nor a signature | — | N/A |

</details>
An em dash means the capability was not verified from first-party material in the 2026-07-26 source audit (Boost's first-party material re-verified 2026-08-26); it is not a claim that the capability is absent. This page scores command-output compression only; JFrog Boost's separately-shipped BoostGraph, a local code-map its agent queries on request, is a different capability and out of scope here. Boost's "pre-shell" and "shell-level" cells are sourced from its documented wrapper form (`boost <command>`); the mechanism `boost init` uses to wire an agent is not described in its first-party material. Token Optimizer's compression claims are tested against real sessions. **[Full benchmark methodology and results →](BENCHMARK.md)**
<p align="center">
  <a href="https://alexgreensh.github.io/token-optimizer/reference/comparison/"><img src="https://img.shields.io/badge/Read%20the%20official%20full%20comparison-in%20our%20docs-0b7285?style=for-the-badge" alt="Read the official full comparison page in our documentation"></a>
</p>

## The Dashboard

Go and templ generate Studio as a self-contained page. **Today** shows savings, spending, session quality and quota readings. **Spend** opens the daily ledger, sessions and individual calls. **What to fix** ranks improvements and prepares a prompt for the selected items. **Settings & Health** shows compression, skills, MCP servers and hooks.

One HTML page, auto-regenerates after every session via the SessionEnd hook, no manual trigger needed. The bookmarkable URL `http://localhost:24842/token-optimizer` is opt-in: it only works after you run `tokopt setup-daemon` to start the local server. Until then, open the file path that `tokopt dashboard --user` prints on the `  Dashboard: ` line.

Use the local server to refresh, request more history, fetch uncached turns or change settings. A standalone file shows the captured data with read-only settings. A dash indicates a missing measurement. The cache percentage is a hit rate over the analysis period. The desktop countdown belongs to the active session.

Bookmark `#today`, `#spend`, `#fix` or `#settings`. Existing `#savings` links open Today.

## What It Saves

> The figures in this section are the original author's snapshot, measured with the
> original's rules. This edition counts more conservatively (see "What changed"
> above), so the same history shows lower, measured figures here, and the
> before/after headline stays hidden until it can be confirmed. The totals here also
> subtract what Token Optimizer's own notes cost in your context, so a period can show
> a net cost instead of a saving ([how it is measured](docs/METHODOLOGY.md)).

**About $597.72 in all-in API-rate-equivalent value, a priced subtotal for the 30-day snapshot ending 2026-11-01.** The components keep their evidence labels:

- **Logged actions: $78.59.** Metered token changes across 4,945 events, valued at API rates.
- **Model routing: $422.88.** Estimated comparison using a frozen pre-tool mix and fixed reference model cards.
- **Repeat reads avoided: $60.69.** Modeled from observed turns until the next real compaction, using known per-turn rates.
- **Other estimates: $35.56.** All eight estimate categories are listed in the [methodology](BENCHMARK.md), including zero-valued categories.

**Pricing is incomplete.** Unpriced repeat-read credits and debits are excluded; the complete net dollar value is unavailable. The four components add up to the total.

The same snapshot's token card shows **24.80M tokens saved** (9,831,072 metered + 14,966,284 estimated), about **8% of spent + saved**: 286.22M spent + 24.80M saved = 311.02M. Its scope is logged tokens plus MCP caps, hint-served reads, verbosity nudges and lean resumes (snapshot taken under v5.13.63 rules; checkpoint restores have since moved to the estimated tier). Modeled repeat-read tokens and routing are outside that token-card total; the dollar subtotal has the broader scope above.

<p align="center">
  <img src="skills/token-optimizer/assets/real-savings.svg" alt="Snapshot 2026-11-01: $597.72 priced API-rate-equivalent subtotal with incomplete pricing; 24.80M tokens saved, about 8% of spent plus saved. Logged actions $78.59, estimated routing $422.88, modeled rereads $60.69, other estimates $35.56." width="900">
</p>

Based on 1,644 main work sessions and 3 delegated sessions. Your dashboard computes the report from your own history; results differ. [Full methodology →](BENCHMARK.md)

<p align="center">
  <img src="skills/token-optimizer/assets/user-profiles.svg" alt="What happens inside a 1M session" width="800">
</p>

## Active Compression

Nine features that actively reduce context, all on by default, all automatic, all toggleable from the dashboard or CLI.

Under the hood, **PreToolUse hooks** intercept every Read call before it enters your context. If the file was already read, only the diff comes back. If it's a code file re-read, a structural skeleton replaces the full content. **PostToolUse hooks** compress CLI command output, archive the full original to disk, and log a compression event to SQLite. Nothing is lost, and everything is retrievable. **You do nothing. The hooks handle it all.**

![Active Compression overview](skills/token-optimizer/assets/active-compression-hero.svg)

| Feature | What it does | Savings |
|---|---|---|
| Delta Mode | Re-reads return only what changed | ~20% on re-reads |
| Structure Map | Unchanged file re-reads return a structural skeleton | ~30% (up to 99% per file) |
| Bash Compression | CLI output condensed to essentials | ~10% |
| Search Compression | grep/web results condensed to top hits + counts | ~15% |
| Lean-Output Nudges | Steers model to concise output when context fills | Estimated 10-15%; not counterfactually measured |
| Quality Nudges | Warns when context quality drops | Prevents compaction loss |
| Loop Detection | Catches retry loops before they burn tokens | Measured per loop |
| Activity Mode | Adapts compaction to your session phase | Prevents decision loss |
| Decision Extraction | Preserves decisions across compactions | Prevents decision drift |

Toggle from the dashboard’s **Settings & Health** section, CLI (`tokopt v5 enable|disable <feature>`), or env vars. The `v5` verb is a legacy command name that controls current features.

[Read how each feature works →](https://alexgreensh.github.io/token-optimizer/features/active-compression/)

<details>
<summary><b>Per-feature details</b></summary>

### Delta Mode

When the AI re-reads a file after editing it, the Read call returns only the diff. 65%+ of Read calls in real sessions are re-reads. A 2,000-token file re-read becomes a 50-token diff.

![Delta Mode: smart re-reads](skills/token-optimizer/assets/delta-mode.svg)

Disable: `TOKEN_OPTIMIZER_READ_CACHE_DELTA=0`

### Structure Map

When Claude re-reads a code file it already saw, the Read call is blocked and replaced with a structural summary: function signatures, class hierarchies, imports. A 720KB Python file (180,000 tokens) becomes a 250-token skeleton.

Disable: `TOKEN_OPTIMIZER_READ_CACHE_MODE=shadow`

### First-Read Skeleton

As of v5.12, the target file is always served in full on the first read; savings come from periphery skeletons (one-hop relationships, PageRank-ordered) injected alongside the target, not from withholding the target itself. This eliminates the re-read flip-flop that demoted cohorts under the old tripwire.

This applies to **code only**. Markdown and other prose are **not** skeletoned on first read (as of v5.11.27): a headings-only outline drops load-bearing prose, so docs always come back complete. A runtime tripwire auto-demotes a code cohort back to measure-only if its live edit-rate climbs.

Disable serving (keep measurement): `TOKEN_OPTIMIZER_FIRST_READ_ACTIVE=0`. Disable entirely: `TOKEN_OPTIMIZER_FIRST_READ_SHADOW=0`. Both are also visible and toggleable via `tokopt v5 status` and the dashboard’s **Settings & Health** section.

### Bash Output Compression

Rewrites common CLI commands to return compressed summaries. Covers lint, log tails, tree, docker pull, long listings, build output, and test runners. A 564-token pytest output becomes 115 tokens.

Build and test commands (gcc, cargo, npm, make, go, mvn, and more) are compressed PostToolUse even when they are not read-only: the command already ran, so the hook collapses repetition in the captured output while preserving every distinct error line, exit status, and summary. The full original is archived behind an expand pointer.

![Bash Output Compression](skills/token-optimizer/assets/bash-compression.svg)

Disable: `TOKEN_OPTIMIZER_BASH_COMPRESS=0`

### Custom Command Filters (TOML)

You can extend the bash-compression allowlist with your own read-only commands
and exclude commands you don't want compressed, via a TOML file at
`~/.claude/token-optimizer/command-filters.toml` (override the path with
`TOKEN_OPTIMIZER_COMMAND_FILTERS`).

```toml
# Add a read-only command to an existing compression handler.
# handler must be one of the built-in pattern names (pytest, lint, ls, etc.).
[filters.add]
my-tests = { command = "cargo test", handler = "pytest" }
my-lint = { command = "ruff check", handler = "lint" }

# Exclude commands from compression (glob patterns supported).
[filters.exclude]
commands = ["git status", "ls -la"]
```

Custom additions are checked when loaded and again when matched. The guard rejects known destructive commands, dangerous wildcard matches, shell substitutions and redirects. Its lists are bounded, so it is not a general shell-safety proof. Built-in detection runs first, so a user `add` extends the set rather than replacing a built-in handler.

### Search Result Compression

Long grep and rg results are grouped by file: each path is written once, with every match in full and in the original order. When that is not enough to shorten the result, or it is over the 30,000 characters Claude Code shows, it lists every file with up to three matches each for the first 20 files and says what was left out. Results of Claude's own Grep tool are grouped the same way; there, the fallback only trims matching lines over 160 characters. The original is saved first, and search output stays whole when the saved copy cannot be read back.

Disable: `TOKEN_OPTIMIZER_BASH_COMPRESS=0` (search compression is part of bash compression; it has no separate switch)

### Rarely Used Tools On Demand

Claude Code sends the full description of its built-in tools with every request. The ones you hardly ever call over 30 days wait behind ToolSearch instead: Claude still sees their names and loads one when it needs it. Only new conversations are affected, and MCP tools and everyday ones (Bash, Read, Edit, Write, Skill) never move. Needs Anthropic's mods feature. The rules are in the [mod's README](desktop/token-optimizer-desktop/README.md#settings).

Disable: `TOKEN_OPTIMIZER_TOOL_LOADING=0`

### Lean-Output Nudges

At 25–74% fill, a lean-output nudge also requires session efficiency below 75. At 75–89% fill, the stronger nudge uses fill alone. At 90% or above, no nudge is injected. Savings are estimated from later output when available, not measured against an observable counterfactual. The nudge is cache-safe: it does not modify the existing prefix.

No on/off switch today (not a `v5` feature). Tune the trigger point with `TOKEN_OPTIMIZER_VERBOSITY_MIN_FILL` (default `25`).

### Quality Nudges

Watches context quality in real time. When the score drops more than 15 points or crosses below 60, an inline note enters the context. Claude sees it on the next turn and surfaces the warning or adjusts behavior. Cooldown of 5 minutes, max 3 per session.

Disable: `TOKEN_OPTIMIZER_QUALITY_NUDGES=0`

### Loop Detection

Catches the AI getting stuck on a retry loop. Compares the last 4 user messages and last 5 tool results for similarity. Fires at confidence ≥0.7, session cap of 2 notes. Savings measured from actual loop turn content.

Also catches the edit-compile-fail cycle: when the same command fails 3 times in a row with different output, a nudge suggests changing approach instead of re-running. Tunable with `TOKEN_OPTIMIZER_FAIL_STREAK_THRESHOLD` (default `3`).

Also catches inline-script repeats: when a command with a heredoc body >= 300 chars has been run 8 times in a session, a nudge suggests saving the script to a file and running that instead, so the body is not re-sent as input tokens every turn. Tunable with `TOKEN_OPTIMIZER_INLINE_SCRIPT_THRESHOLD` (default `8`).

Disable: `TOKEN_OPTIMIZER_LOOP_DETECTION=0`

### UserPromptSubmit Hook

Every prompt fires the `UserPromptSubmit` hook, which runs the per-turn work in one `tokopt` process: earlier work when the prompt asks for it, verbosity steer and quality-cache warn tick.

The prompt waits for this hook, so its transcript scan ends after 3 seconds, and a refresh with more than 32 MiB to read does not start. The last score stays until another hook refreshes it. Change the size with `TOKEN_OPTIMIZER_UPS_SCAN_MAX_BYTES` (`0`: no limit).

Disable the entire `UserPromptSubmit` path: `TOKEN_OPTIMIZER_HOOKS_USERPROMPTSUBMIT=0`. The other hook events (PreToolUse, PostToolUse, SessionStart, Stop, etc.) are unaffected.

### Activity Mode Detection

Classifies your session into one of five modes (code, debug, review, infra, general) using the last 10 tool calls. The mode feeds into compaction guidance so PRESERVE/DROP priorities adapt to what you're doing.

### Decision Extraction

Detects decision statements in real-time from tool outputs and stores them in the session database. At compaction time, these decisions are injected as CRITICAL DECISIONS that the compaction summary must preserve verbatim. Capped at 10 per session.

### Measuring real savings

All compression features log to a local SQLite table. Nothing leaves your machine.

```bash
tokopt compression-stats --days 30
```

</details>

## The Session Database

Everything Token Optimizer does is backed by two local SQLite databases. The data stays on your machine; [PRIVACY.md](PRIVACY.md) lists the few network requests the plugin makes.

<p align="center">
  <img src="skills/token-optimizer/assets/session-database-flow.svg" alt="Session database flow: tool calls compressed, archived, logged to SQLite, retrievable" width="900">
</p>

**Per-session DB** (`~/.claude/token-optimizer/snapshots/session-store/<session>.db`) holds 8 tables tracking file reads, tool outputs, command outputs, cached content, context intel events, activity log, decision log, and hint serves. WAL mode for concurrent read/write from hook processes. 50MB cap per session.

**Trends DB** (`~/.claude/token-optimizer/snapshots/trends.db`) holds 7 tables tracking session history, daily aggregates, skill/model/subagent usage, savings events, and compression events. Indexed by session UUID for O(log n) joins. This is what powers the dashboard, coach mode, and 30-day trend analysis.

Every compression event, every saving, every quality measurement is a row you can query. The dashboard is a read-only view of this data. `tokopt compression-stats` is a SQL query. Your data is your data.

## Progressive Disclosure

Large tool results (>4KB) are archived to disk and replaced with a short preview plus a retrieval pointer. The full output survives compaction. When the model needs it, it pulls the original via `expand`, with no command re-run and no lost output. Calling an MCP tool again always returns fresh data; no repeated call is denied.

Recovery is not compressed a second time. The optimizer's own `tokopt expand <id>` command (including `--session <id>`) and known original-recovery tools pass through without a new archive or dedup replacement. Ordinary memory search and document retrieval keep their existing behavior.

This isn't just storage. The system tracks how many results were archived vs re-expanded, so you can see the net tokens that stayed collapsed. Re-expansions are netted out of the savings total, so you only count what actually stayed compressed.

```bash
tokopt expand --list          # List archived tool results
tokopt expand <tool-use-id>   # Retrieve a specific result
tokopt expand --search <query>  # Search archived results by keyword/lineage
tokopt expand <id> --lines 50:120        # Just lines 50-120 of the archive
tokopt expand <id> --start 4000 --chars 2000  # A 2KB char window
tokopt expand <id> --match "ERROR" --context 3  # Literal-substring context windows
```

`--match` is a literal substring (`grep -F` semantics), not a regex, and line
numbers count `\n` breaks the way `grep -n`/`sed -n` do.

`expand --search` runs a full-text search (FTS5 with a `LIKE` fallback) over
the entire archived response body — not just a prefix — plus tool name,
command, source file path, language, and archive origin. Each hit prints the
key, lineage, capture time, content hash, total length, truncation state, and
a snippet. `expand <key>` still returns the full stored output; the bounded
flags above return only the requested window, print a command for the next
window, and debit re-expansion savings only for the tokens actually returned.

Some MCP tools are *documented* to return large verbatim payloads (source fetchers, doc retrievers) where a metadata preview defeats the point. Allowlist those so their full result reaches context instead of being replaced (it's still archived, so `expand` works). Set a comma-separated list of `fnmatch` globs matched against the full tool name:

`TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_TOOLS="mcp__context7__*,*github_repository_file"`

Default is empty — nothing is exempt unless you opt a tool in.

## Session Continuity

Compression matters, but the most important thing Token Optimizer does is keep your work alive across sessions and compactions, automatically.

When you end a session, Token Optimizer checkpoints your state to SQLite: active task, key decisions, modified files, git branch, recent reads. Ask a new session to go on with earlier work and it gets the matching checkpoint of the same project. You resume with context, not from zero.

**What happens automatically:**

- **Earlier work, only when you ask**: "continue where we left off yesterday", "retoma la sesión anterior" or a session id brings back that session's task, decisions, files and branch, fenced as RECOVERED DATA, never instructions. English, Spanish, Portuguese, Chinese, Japanese and Korean are understood. A bare "continue" means the session you are in once it has work of its own. Only sessions of the same project count, and a new session says nothing by itself: the status line shows `⤸ resumable` when there is something to resume. `TOKEN_OPTIMIZER_PRIOR_SESSION_HINTS=1` also offers sessions on the same topic to prompts that did not ask.
- **Cold-resume-lean**: reopen a stale session without paying the full transcript cost. Token Optimizer reconstructs a lean context from its checkpoint. No LLM call, no full-transcript cold-resume. Token-free reconstruction from SQLite.
- **Hint-follow estimate**: when a continuity hint surfaces file paths and the model subsequently reads one, Token Optimizer estimates an avoided exploratory search. The hint->read pair is observed; the avoided-search size is a fixed estimate, reported in the estimated tier, not the measured total.

```bash
tokopt resume-lean                    # list reopenable cold sessions
tokopt resume-lean <#|session_id> --print  # emit lean context block
```

Compression savings only stick if your session survives compaction. Session continuity is what makes that happen.

## Smart Compaction

Auto-compact rewrites the conversation into a summary. How much useful detail survives depends on the compaction and the restore, not on a fixed percentage: the paired-window event study in `research/arxiv-2611.05306/` measured real sessions and found compaction count alone does not predict recovery quality. What Token Optimizer measures instead is what happens *after* each boundary: whether the restore was delivered, whether tool errors spike, whether the session re-reads unchanged files, repeats failed actions, or falls into loops. This release logs that evidence for calibration and shows a neutral `observing` status on every surface. Missing evidence stays unknown, and compaction count carries no quality penalty.

Token Optimizer checkpoints your session before compaction and adds a **short note** after it, automatically, via hooks. The host's own summary covers most of the session, so the note holds only what a summary may lose, usually in 100 to 400 tokens. The full checkpoint stays on disk and the note names its path.

**Activity mode detection** classifies your session in real time (code, debug, review, infra, general) using the last 10 tool calls. The mode feeds into compaction guidance so PRESERVE/DROP priorities adapt to what you're doing right now, not a generic heuristic.

**Decision extraction** captures decision statements from tool outputs as they happen and stores them in the session DB. At compaction time, these are injected as CRITICAL DECISIONS the summary must preserve verbatim. Capped at 10 per session.

Compression savings only stick if your session survives compaction. Saving tokens on `git status` doesn't help if the next auto-compact wipes out the decision that made you run it.

<p align="center">
  <img src="skills/token-optimizer/assets/quality-nudges-loops.svg" alt="Quality Nudges and Loop Detection in action" width="800">
</p>

<details>
<summary><b>How Smart Compaction works</b></summary>

### Progressive Checkpoints

Captures session state at multiple thresholds: 20%, 35%, 50%, 65%, 80% context fill, plus quality drops below 80, 70, 50, and 40. Also snapshots before agent fan-out and after large edit batches. After a compaction, the note comes from the session's newest checkpoint with real content.

### The note after a compaction

- your last request
- rules found in your messages ("never push without asking"), in English, Spanish or Portuguese; quoted and pasted text is skipped
- open tasks (from TaskCreate, TaskUpdate and TodoWrite)
- the files changed, latest last
- up to three failed commands that no later run solved
- the path of the full checkpoint, with decisions, checks and earlier requests

The text is redacted and marked as recovered data, not instructions. No LLM call.

```bash
tokopt setup-smart-compact    # checkpoint + restore hooks
```

</details>

## Output Tokens: Lean vs Verbose

Output tokens are the most expensive part of your session. They cost 5x more than input tokens on Opus and are billed per generation, not per cache read. A verbose response to a simple question burns dollars you never needed to spend.

Token Optimizer handles this with **lean-output nudges**. At 25–74% fill they also require session efficiency below 75; at 75–89% fill they use fill alone. At 90% or above no nudge is injected. Savings are estimated from later output when available.

**How it works:**

- The nudge is injected as `additionalContext`, never modifying the existing prefix, so your cache stays intact
- It only fires when context is filling up, not when you have plenty of room
- The model still thinks through the problem; it just produces a more concise visible answer
- No on/off switch today; tune the trigger point with `TOKEN_OPTIMIZER_VERBOSITY_MIN_FILL` (default `25`)

This is one of the 9 active compression features, and it's the one that saves on the output side, where tokens cost the most.

## Quality Scoring

The quality score tracks two things: **Resource Health** (how close you are to the degradation cliff) and **Session Efficiency** (whether your tokens are doing useful work). Letter grades from S to F make triage instant.

As context fills, quality drops. MRCR falls from 93% to 76% between 256K and 1M context. Your AI gets measurably dumber as the window fills. The quality score shows you exactly when that happens.

![Real session quality breakdown](skills/token-optimizer/assets/quality-example.svg)

The status bar shifts color as quality degrades: green, yellow, orange, red. When quality drops below 75, session duration appears as a warning. Running subagents show with their model and elapsed time.

![Status Bar Degradation](skills/token-optimizer/assets/status-bar.svg)

```bash
tokopt setup-quality-bar      # one-time install
```

[Read how scoring works →](https://alexgreensh.github.io/token-optimizer/features/quality-signals/)

<details>
<summary><b>Quality score details</b></summary>

| Score | Signals | What it means |
|--------|--------|----------------|
| **Resource Health** | Context fill, absolute waste tokens | How close you are to the degradation cliff |
| **Session Efficiency** | Stale reads, bloated results, decision density, agent efficiency | Whether the session is using tokens well right now |
| **Compaction recovery** | Restore delivery, post-boundary errors, re-reads, repeats, loops (matched 20-call windows) | Whether the session actually recovered after each compaction; count alone carries no weight |

| Grade | Range | Meaning |
|-------|-------|---------|
| **S** | 90-100 | Peak efficiency |
| **A** | 80-89 | Healthy, minor optimization possible |
| **B** | 70-79 | Degradation starting |
| **C** | 55-69 | Significant waste |
| **D** | 40-54 | Serious problems |
| **F** | 0-39 | Context is rotting, immediate action needed |

**Quality bar disappeared?** Running Claude Code's `/statusline` overwrites Token Optimizer's entry. SessionStart auto-restores it. Just start a new session and it's back.

**Want it off for good?**
```bash
tokopt setup-quality-bar --uninstall
```

</details>

## Desktop Status Bar

Using the Claude desktop app? The status bar comes with the Token Optimizer plugin: once it is installed, the bar appears above your prompt. Nothing extra to install.

It needs Claude Code 2.1.287 or newer and Anthropic's mods feature. Anthropic can switch mods off remotely; if that happens nothing breaks, the bar just doesn't appear. The terminal keeps its existing status line. VS Code is not supported. To hide it, add `"TOKEN_OPTIMIZER_STATUS_BAR": "0"` to the `env` block of `~/.claude/settings.json`; `"TOKEN_OPTIMIZER_STATUS_BAR_ANIMATE": "0"` keeps Clawd still.

- **One sentence, one button**: the most urgent thing about your session, with at most one button to act on it.
- **Five marks**: quality grade, context fill, cache countdown, 5-hour limit and weekly limit, each with its label. Hover any mark for a card with the detail.
- **The arrow beside Clawd** unfolds one more line: branch, session time, tool calls, compactions (when there are any), when the last checkpoint was saved (any kind, or a relevant one from an earlier session), and how many tokens Token Optimizer saved you in the last 30 days, the same total the dashboard shows. The last thing on that line is a **Full dashboard** link that regenerates the dashboard and opens it in your browser.
- **Clawd acts out the session**: thinking, reading, typing, subagents, waiting for your permission, writing, compacting, done, stopped, API error, cold cache, napping.
- **Clean up**: compacts with Token Optimizer's guidance.
- **Start fresh**: asks for a second click, then saves a checkpoint, clears, and hands the checkpoint to your first message.
- **Keep warm**: a manual, one-click cache refresh. It is offered only while the cache is still warm, never runs on its own, and uses a small amount of your usage. Afterwards it tells you how many tokens it re-read from the cache.
- **Two sizes**: the `–` button beside the arrow shrinks the band to one line (tiny Clawd, the marks, and whatever needs attention) and `+` brings it back. The arrow still unfolds the details row under it. The choice is remembered across sessions and restarts; `TOKEN_OPTIMIZER_STATUS_BAR_SIZE=slim` sets the starting size and makes the terminal status line print one line too.

Point at the bar and Clawd looks over. The cache countdown is an estimate, because Claude does not publish the exact expiry: 1 hour on Claude plans, 5 minutes on the API, measured from the session itself when possible.

## Coach Mode

```
> /token-coach
```

Tell it your goal. Get back specific, prioritized fixes with exact token savings. It reads 30 days of your session data and surfaces what no single session can show: quality drifting down, sessions getting longer, cache hit rates falling, cost per session climbing.

Every insight is grounded in your actual numbers. "Your short sessions score 68 vs 60 for long ones" hits differently than "consider shorter sessions." Coach Mode also identifies project-level optimization opportunities (skills you never use, MCP servers that load eagerly, CLAUDE.md patterns that break your cache) and teaches you how to fix them so future sessions start leaner.

[Read about Coach Mode →](https://alexgreensh.github.io/token-optimizer/features/token-coach/)

<details>
<summary><b>Coach Mode details</b></summary>

### Historical patterns detected

| Pattern | What it detects |
|---|---|
| Quality drift | Average quality dropping week over week |
| Session duration creep | Sessions getting longer, filling context faster |
| Cache degradation | Cache hit rate falling (and whether model switches cause it) |
| Grade distribution | Too many D-grade sessions piling up |
| Cost awareness | Cost per session climbing, with routing advice |
| Duration-quality correlation | Short sessions scoring higher, suggesting you break up long ones |
| Compression gap | Shadow-only savings far exceeding active compression |
| Model switching | Frequent mid-session model switches invalidating the prompt cache |

### Waste detectors

11 automated detectors analyze your session patterns:

| Detector | What it catches |
|---|---|
| PDF/binary ingestion | Large files consuming context |
| Web search overhead | Too many web results dumped into context |
| Retry churn | Same tool retried 3+ times with errors |
| Tool cascade | 3+ consecutive tool errors |
| Looping | Repeated similar messages |
| Overpowered model | Opus used for simple edits |
| Weak model | Haiku on complex tasks |
| Bad decomposition | Monolithic 500+ word prompts |
| Wasteful thinking | Extended thinking >2x output for small edits |
| Output waste | Verbose responses to simple operations |
| Cache instability | CLAUDE.md patterns that break the prompt cache |

### Keep-Warm

Automatic warm-ups are off until you turn them on, because each one is a small paid request. With no answer saved, none is sent.

```bash
tokopt keepwarm-decide set on     # opt in
tokopt keepwarm-decide status     # state, recent pings and their net
tokopt keepwarm-report            # net savings, spend, tripwire state
tokopt keepwarm-disable           # opt out any time
```

Prefer a button? The [desktop status bar](#desktop-status-bar) has a manual **Keep warm** refresh. It is a separate one-click action and works whether or not the automatic warm-ups are on.

### Subagent prompt cache

Claude Code only. Subagents get a 5-minute prompt cache even on a subscription, so a subagent returned to after five minutes rewrites its whole prefix. On Claude Code 2.1.243+, Token Optimizer measures whether `subagentPromptCacheTtl: "1h"` would pay on your own transcripts -- at least 200 subagent requests in the last 30 days and an estimated saving of at least 1.15x the 1-hour write premium -- and **recommends** it; it never sets the key for you. The recommendation carries your numbers and the exact command, in `subagent-cache status`, `doctor`, `quick`, `coach`, and the audit. Anyone whose subagents run once, or too rarely, gets a neutral verdict instead. The scan reads your transcripts in a background process, never inside session start. `enable` never overrides a value you set, never fights a `CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL` or `FORCE_PROMPT_CACHING_5M` override, and `disable` is final. Under the `=1` opt-in (the only automatic write), a 14-day tripwire (needs at least 200 subagent requests, else "not enough data") reverts a Token Optimizer set if your own transcripts show the 1h write premium costing more than the rewrites it avoids, counting reuse across spawns as well as within one agent.

```bash
tokopt subagent-cache status    # state, the verdict and why, the advice, estimated net
tokopt subagent-cache enable    # take the recommendation, whatever the estimate says
tokopt subagent-cache disable   # undo (only what Token Optimizer set; final)
TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H=1           # opt in to the automatic write + tripwire
TOKEN_OPTIMIZER_SUBAGENT_CACHE_1H=0           # never: opt out permanently
```

### Usage recommendations

Claude Code only. Once a day, Token Optimizer re-measures the two settings your own history can answer -- the auto-compact window and the subagent cache lifetime -- against your last 30 days and writes one `usage_recommendations.json` record in its own data directory. The measurement runs as a detached background process (spawned at session start or when the dashboard collects its data), never inside a hook, and a partial run retries the next day. The record shows in `quick`, `doctor`, `coach`, the audit, and the dashboard's Coach view under "From your own usage". When you act on a recommendation and the measured numbers move, the record says so as a "since you changed it" win -- observational, never causal. Token Optimizer never writes either setting: every command it prints is one you run yourself.

```bash
tokopt recommendations            # the daily record: state, numbers, the exact command
tokopt recommendations --json     # machine-readable
tokopt recommendations refresh    # re-measure now (bounded; locks against a second run)
```

### Fleet Auditor

Scans across Claude Code and custom transcript setups to find idle burns, model misrouting, and config bloat with dollar savings per finding.

### CLAUDE.md Routing Injection

Generate model routing instructions from your actual usage data and inject them into CLAUDE.md. 48-hour staleness guard auto-removes stale advice.

```bash
tokopt inject-routing --dry-run   # Preview
tokopt inject-routing              # Inject
```

</details>

## FAQ

<details>
<summary><b>🔒 Can it degrade my context quality?</b></summary>

No. Structural optimization only removes genuinely unused components. Active Compression controls can be disabled with a single command or env var. The quality scoring system tracks degradation in real time.

</details>

<details>
<summary><b>💾 Does it break the prompt cache?</b></summary>

No. Token Optimizer never touches content already in your context. It works on new content entering your window and on the compaction boundary. Your cache prefix stays intact, which means it saves you money twice: less input per turn, and cheaper cache reads on every turn forward.

</details>

<details>
<summary><b>📡 Does it send any data anywhere?</b></summary>

No analytics, no telemetry endpoint, no product data leaves your machine. Measurement events are local SQLite rows you own. The binary is a plain download from this repo's GitHub releases; [PRIVACY.md](PRIVACY.md) lists the network activity.

</details>

<details>
<summary><b>⚠️ Can it hurt my session?</b></summary>

No. All hooks are non-blocking with fail-open design. If a Token Optimizer hook errors, your command runs normally.

</details>

<details>
<summary><b>📦 Any runtime dependencies?</b></summary>

No Python. The plugin downloads one Go binary on first use. Its hooks and commands run from Git Bash. The optional terminal status line (`tokopt setup-quality-bar`) is a Node.js script, so it needs Node.js.

</details>

<details>
<summary><b>🔐 How is the downloaded binary verified?</b></summary>

Its SHA-256 must match the hash committed in `tokopt/tokopt.lock.json`. A file that does not match is not installed.

</details>

## All Commands

<details>
<summary><b>Show all commands</b></summary>

| Command | What it does | Docs |
|---|---|---|
| `/token-optimizer` | Full audit with 6 parallel agents, guided fixes | [→](https://alexgreensh.github.io/token-optimizer/start/quickstart/) |
| `/token-coach` | 30-day trend analysis, prioritized fixes | [→](https://alexgreensh.github.io/token-optimizer/features/token-coach/) |
| `/token-optimizer:next` | Ranked savings actions | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `/token-optimizer:apply-safe` | Preview and approve safe savings changes | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `quick` | 10-second health check | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `doctor` | Installation check, score out of 10 | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `dashboard` | Open the HTML dashboard | [→](https://alexgreensh.github.io/token-optimizer/features/dashboard/) |
| `savings` | Dollar savings report | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `report` | Per-component token breakdown | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `quality` | Context-quality analysis of live session | [→](https://alexgreensh.github.io/token-optimizer/features/quality-signals/) |
| `trends` | Skill adoption, model mix, overhead over time | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `compression-stats` | Measured savings from active compression | [→](https://alexgreensh.github.io/token-optimizer/features/active-compression/) |
| `memory-review` | MEMORY.md structural audit | [→](https://alexgreensh.github.io/token-optimizer/features/memory-health/) |
| `git-context` | Suggest files for your current diff | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `drift` | Side-by-side comparison vs your last snapshot | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `conversation` | Per-message token and cost breakdown | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `pricing-tier` | View or switch pricing tiers | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `expand` | Retrieve an archived tool result (progressive disclosure) | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |
| `resume-lean` | Reopen a cold session with token-free reconstruction | [→](https://alexgreensh.github.io/token-optimizer/reference/cli/) |

[Full CLI reference →](https://alexgreensh.github.io/token-optimizer/reference/cli/)

</details>

## License

**PolyForm Noncommercial 1.0.0**, plus a written [small business permission](LICENSE-SMALL-BUSINESS.md). Source-available.

### Personal / hobby / research / education?
Go for it. Full source, runs locally, no license purchase needed. That includes your own open-source side projects. What counts is who the work is for, not where it runs: work for your employer is your employer's use, even from home.

### Small business (fewer than 5 people AND under $20k/month revenue)?
No-cost commercial license, in writing: [LICENSE-SMALL-BUSINESS.md](LICENSE-SMALL-BUSINESS.md). Both limits apply to your **whole company** (including any parent or sister companies), not to the team or the number of people using Token Optimizer. A small team inside a larger company needs a commercial license.

### Started personal, now it's turning into a business?
Your past use is totally fine. You get 32 days after you stop qualifying to sort out a commercial license.

### Larger company / commercial use?
Contact [Alex Greenshpun](https://linkedin.com/in/alexgreensh) or me@alexgreenshpun.com. Terms are reasonable and scale with company size.

---

Created by [Alex Greenshpun](https://linkedin.com/in/alexgreensh).

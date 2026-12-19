# `tokopt`

This edition is a Go rewrite of
[alexgreensh/token-optimizer](https://github.com/alexgreensh/token-optimizer)
("upstream" below) for Claude Code on Windows. One binary, `tokopt`, runs every
hook, command and the dashboard server. No Python is needed.

- Sources: `tokopt/` (this folder; Go module
  `github.com/vbassov/token-optimizer-native-mixed/tokopt`). `tokopt/pricerefresh`
  is a separate module: the CI price tool, not part of the binary.
- Binary: `tokopt/bin/tokopt.exe` in the plugin folder (git-ignored; created
  by the bootstrap or a local build). Releases up to 6.0.x installed it in
  another folder (`internal/platform/legacy.go`); SessionStart re-points what they wrote
  (`settings.json` lines, the daemon's Scheduled Task) to this one.
- Built for the Windows GUI subsystem (`-H windowsgui`), so a hook never opens a
  console window. Run it from Git Bash, or pipe it in PowerShell
  (`| Out-Host`), or PowerShell does not wait for it.

## Packages

The root package `main` is the front door and CLI dispatch. The rest is in
`internal/`, one package per area, in a fixed import order (lowest first:
`pyx`, `platform`, leaves, data, features, collect and the dashboard build,
hooks and commands, the dashboard daemon). `arch_test.go` lists the order
and fails on an import that goes up it; each package's `doc.go` says what it
owns.

## Dashboard development

Estudio (A1) is the only dashboard. `internal/dashui` converts analytics results into typed views. The templ components emit the four sections, SVG charts and loaded windows with one shared session ledger. Fonts, styles and interactions are embedded.

Run `just dashboard` or `go generate ./internal/dashui` here after changing the template. Include `dashboard_templ.go` with the source. Regular builds use that file directly. Run `go test ./internal/dashui ./internal/analytics ./internal/dashboard` to check rendering and the API contract.

### Dashboard action coverage

| Inventory | Estudio |
| --- | --- |
| A1–A3 | Refresh, load history and inspect calls. Wait on busy jobs and poll their status. |
| A4–A6 | Toggle features, archive or restore skills, enable or disable settings-managed MCP servers. Environment overrides and other MCP sources are read-only. |
| A7–A8 | Health and token checks, savings on focus and every minute. The daemon reads the latest completed summary during background refresh. The interactive server computes a fresh response. |
| A9–A13 | Focus a ranked fix, edit and copy the prompt with notes, review stale sessions and copy coach or hook commands. |
| A16, A18, A19 | Copy diagnostics, retain the theme and jump to a day. |

The redesign retires the duplicate bulk archive command (A14), coach shortcut (A15), bulk command bar (A17) and unimplemented pricing selector (A20). Fixes below $0.01 or, without a dollar estimate, below 100 tokens are hidden. Unquantified plan items remain available.

A JSON trailer carries the savings summary used by `tokopt next` and the daemon. It excludes the session ledger. Older snapshots remain readable by `next` until regeneration.

## Hooks

Each command in `hooks/hooks.json` runs `tokopt/bin/tokopt.exe hook --root
<plugin root> <target> [args]`. The target is a verb
(`session-start`, `post-tool-use`, `measure`, ...); `internal/platform/hk_targets.go` maps it to
the path of the upstream script it replaced, which stays the internal key. That
path is still accepted as a target, so a hook line an older release copied
into `settings.json` keeps working unchanged.

Most hooks are exec form (`"command"` is the binary, `"args"` its arguments):
Claude Code starts `tokopt.exe` directly, without Git Bash, which halves a
hook's start-up time. Three kinds stay shell form, a Git Bash line ending in
`exit 0`: SessionStart (it bootstraps a missing binary), Stop and the
synchronous PreCompact hooks (an exit code 2 there would continue the turn or
block compaction, and only the shell's `exit 0` masks a crash of the binary).
Code that recognises hook lines reads an exec-form entry as the line it spells
(`platform.HookExecLine`); the script install copies it into `settings.json`
as the shell-form wrapper (`settings.SsHSetScriptEntry`), `exit 0` included.
A Claude Code older than v2.1.139 ignores `"args"` and runs the bare binary:
`tokopt` with no arguments exits 0 silently when it looks like a hook
(`CLAUDE_PLUGIN_ROOT` or `CLAUDE_PROJECT_DIR` set, or stdin a pipe or file), so
those hooks do nothing instead of blocking.

Hooks are fail-open: they exit 0, and on input `tokopt` cannot handle they do
nothing and log the reason under `~/.cache/token-optimizer/native-hook/`
(`front-door-errors.log` for a crash of the front door). Credential redaction is
the exception in the safe direction: when it cannot run, nothing is stored.

When the binary is missing or out of date:

| Situation | What the hook does |
|---|---|
| The host names a removed plugin version | a shell-form hook uses the newest sibling version folder; an exec-form one fails with a non-blocking notice (Claude Code keeps a version in use) |
| No `tokopt/bin/tokopt.exe` | a shell-form hook runs `hooks/tokopt-launch.sh`, which starts the bootstrap in the background, waits up to 6 s for the binary and exits 0; an exec-form hook fails with a non-blocking notice and does no work |
| Installed from other Go sources (`.digest` differs) | `tokopt` starts the bootstrap the same way and exits 0 without doing the hook's work |
| Download fails, wrong hash, no network, no PowerShell, `TOKEN_OPTIMIZER_NATIVE_DOWNLOAD=0` | nothing is installed; every hook keeps doing nothing until a later attempt succeeds |
| Neither binary nor launcher | exits 0 |

So until the first download succeeds (normally seconds after a fresh install,
usually inside the first SessionStart) the hooks are inactive.

## Distribution

No binary is committed: a file of several MB rebuilt on every Go change would
bloat the git history of every install. The plugin ships a hash instead, and
`tokopt/bin/tokopt.exe` is one of:

- a local build (no `tokopt.exe.digest` next to it): always used, never replaced;
- the release binary, installed by `hooks/tokopt-bootstrap.ps1`.

The bootstrap (Windows PowerShell, started hidden) takes the release named in
`tokopt/tokopt.lock.json`, from `<plugin data>/tokopt/bin/<tag>/` or from
`https://github.com/vbassov/token-optimizer-native-mixed/releases/download/<tag>/<asset>`.
Nothing is installed unless its SHA-256 equals the committed one.

The lock also holds a digest of the Go sources (`tokopt source-digest <dir>`;
`tokopt/source-digest.sh [<dir>]` computes the same):

- every `*.go` file at any depth below `tokopt/`, plus `go.mod` and `go.sum`,
  and `default.pgo` (the PGO profile `go build` reads from `tokopt/`) when
  there is one;
- every file under a folder named `dbassets` (what `//go:embed dbassets`
  takes), without `desktop.ini`, `Thumbs.db` and `*~` backups;
- skipped at any depth: names starting with `.` or `_` (the go tool and
  go:embed ignore them); outside `dbassets` also `testdata` folders and folders
  with their own `go.mod` (`pricerefresh`);
- line endings normalized except in `.woff2` fonts and `default.pgo`.

`TestSourceDigestCoversBuild` checks that every file `go list` reports as
compiled or embedded is in that set. The binary is installed with the digest as
its marker and used only while it matches the sources the plugin ships
(`<plugin>/tokopt`), so a binary built from other code never runs, even in the
minutes between a Go change and its release.

Releases are automatic: `.github/workflows/native-release.yml` runs when
`tokopt/**` changes on main (not for `pricerefresh/`, the lock, this README or
`rehearsal.ps1`). It names the release `tokopt-<digest[:12]>`,
builds Windows amd64 and arm64, attaches them with `SHA256SUMS`, and commits the
new lock file to main.

The host updates an installed plugin only when its version changes. So push a Go
change first, wait for the lock commit, and only then bump the version in
`.claude-plugin/`.

## Build (local)

Requires the Go version in `tokopt/go.mod`. From the repo root:

```powershell
cd tokopt; go build -trimpath -ldflags="-s -w -H windowsgui" -o bin/tokopt.exe .
```

A local build always wins over the release binary.

## Taking changes from upstream

Upstream is not followed automatically, and its Python code is not in this
repository. To bring in a change, read it (`git fetch upstream`, then the diff of
`upstream/main`) and port it to the matching Go file. The comment at the top of
a Go file usually names the Python function it replaces.

For how a ported function behaved, read the Python code in the git history:
commit `f5910a6e` is the last one before the cut-over. (The tag `last-python` is
something else: the previous published release, kept as the way back.)

## Specs

The working notes from the port (`*-spec.md`, `handoffs/`, `CUTOVER-PLAN.md`,
`PYTHON-REMOVAL-INVENTORY.md`, the dashboard contract and data shape) were
removed from the tree because installs copy the whole repo. They live in git
history: `git show dc0a5264:docs/archive/native/<file>`. They describe the
Python code at the time; Go comments that name them mean those files.

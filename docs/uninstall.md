# Uninstall

Token Optimizer is additive and reversible. The uninstall removes only
what we installed. Your own hooks, config keys,
and plugin entries are never clobbered. `cleanup` leaves session data and trends
in place by design (they're yours); the section below names the exact commands
to ALSO delete that data if you want a full wipe.

## Claude Code

**Plugin install** (the recommended path):

```
/plugin uninstall token-optimizer@token-optimizer-native-mixed
```

That removes the plugin and its hooks. Claude Code also deletes the plugin's data
folder (`~/.claude/plugins/data/<id>/`); to keep it, uninstall from a shell with
`claude plugin uninstall token-optimizer@token-optimizer-native-mixed --keep-data`.
To also drop the marketplace:

```
/plugin marketplace remove token-optimizer-native-mixed
```

`/plugin uninstall` removes the plugin cache dir but does NOT clean the
plugin's keys in `installed_plugins.json` or `known_marketplaces.json`
(Claude Code ages orphaned entries out on its own schedule), and it can leave
the `statusLine` command in `settings.json` pointing at a script whose plugin
tree has been removed (the status line then goes silently blank). The `cleanup`
command below reconciles both.

### One-command cleanup (run it before `/plugin uninstall`)

The command is part of the plugin, so run it while the plugin is still
installed. In PowerShell:

```powershell
$X = (Get-ChildItem "$HOME\.claude\plugins\cache\*\token-optimizer\*\tokopt\bin\tokopt.exe" | Sort-Object LastWriteTime | Select-Object -Last 1).FullName
```

```powershell
# 1. Preview. Changes nothing, and lists every data path that is retained.
& $X cleanup --dry-run | Out-Host
```

```powershell
# 2. Apply. --confirm is required; a bare `cleanup` refuses and explains why,
#    so a mistyped --dry-run can never perform a real run.
& $X cleanup --confirm | Out-Host
```

Add `--this-install-only` to either form when you deliberately run
side-by-side installs and want only this one removed (it scopes both the file
sweep and the OS scheduler cleanup to the active identity).

`cleanup` orchestrates the three uninstall surfaces in one call:

1. **Daemon**: stops and removes the dashboard daemon across ALL
   `token-optimizer-*` identities (not just the currently-resolved one),
   and unregisters every identity's scheduled task by name. A sibling
   identity's live local HTTP daemon and its `daemon-token` (the CSRF
   secret) would otherwise outlive the uninstall. Files an older version's
   daemon left in the same data dir are swept too.
2. **Host config** (`settings.json`): backs up first, then removes ONLY
   Token Optimizer's own entries (`statusLine`, every Token Optimizer hook in
   every event, and the `compactInstructions` text `setup-smart-compact`
   wrote; if you had your own compact instructions, only our appended
   section is removed), leaving your other hooks and every other settings
   key byte-identical. `cleanupPeriodDays` is kept on purpose: removing it
   would let Claude Code start deleting your session transcripts.
3. **Manifests** (`installed_plugins.json` / `known_marketplaces.json`):
   backs up first, then removes our STALE entries (whose `installPath` no
   longer exists), leaving other plugins' entries byte-identical. Active
   (still-installed) entries of ours are reported but kept.

**`--dry-run` is side-effect-free** (no processes stopped, no files
deleted, no config written) and doubles as **retained-paths disclosure**:
it prints exactly what WOULD be removed and what stays, so you can review
before agreeing to a real cleanup.

**`--this-install-only`** scopes the daemon sweep to the currently-resolved
identity only, for users intentionally running side-by-side installs who
only want this one gone. Host config and manifest cleanup still run
(they are host-level, not identity-scoped).

### What is preserved by design

Session data, compaction checkpoints, trend aggregates, and the quality-bar
cache are NOT removed by `cleanup`. They are yours. The `--dry-run` report
lists every retained path with its on-disk status. To also purge them
(optional, full wipe):

```bash
rm -rf ~/.claude/plugins/data/token-optimizer-*   # all identities' session data
rm -rf ~/.claude/token-optimizer                  # checkpoints, quality caches, config
rm -rf ~/.claude/_backups/token-optimizer         # trends, dashboard, settings backups
rm -rf ~/.cache/token-optimizer                   # cache
rm -f  ~/.claude/.settings.lease                  # advisory settings lease file
```

### Per-component uninstall (granular control)

Undo each opt-in component you enabled. Each `--uninstall` removes ONLY Token
Optimizer's own entries and leaves your other hooks intact (`$X` as above):

```powershell
& $X setup-smart-compact --uninstall | Out-Host
```

```powershell
& $X setup-quality-bar --uninstall | Out-Host
```

```powershell
& $X setup-daemon --uninstall | Out-Host
```

```powershell
& $X setup-coach-injection --uninstall | Out-Host
```

```powershell
& $X setup-hook --uninstall | Out-Host
```

`setup-daemon --uninstall` is identity-sweeping by default (all
`token-optimizer-*` identities). Add `--this-install-only` to clean only
the resolved identity.

### Self-disabling status line

If the plugin tree is **partially** removed (e.g. a manual `rm -rf` that
leaves `statusline.js` on disk and referenced in `settings.json` but deletes
`hooks/hooks.json`), the status line self-disables: it exits quietly
with no output and no stderr spew, so a dangling reference renders as a
blank line instead of a broken-command state. The command string shape is
not changed, so the existing uninstall matcher keeps working.

Scope, stated plainly: the guard covers the partial-removal case **only**.
When `statusline.js` itself is deleted — what `/plugin uninstall` and a full
`rm -rf` actually do — the guard cannot run, because there is no file left to
run it. Claude Code renders a `statusLine` whose command is missing as a
blank status line with no error surfaced (visible only under
`claude --debug`), which is the same end state, but it is the host's
behavior, not ours. The `statusLine` key itself still lingers in your
`settings.json` until it is removed — run `cleanup` (see above)
before uninstalling, or delete the key by hand afterwards.

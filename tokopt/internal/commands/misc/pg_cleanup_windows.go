//go:build windows

package cmdmisc

// pg_cleanup_windows.go: `tokopt cleanup [--dry-run] [--confirm]
// [--this-install-only]`, the port of measure.py cleanup (the flag gate in
// _measure/cli.py, daemon.cleanup and what it calls):
//
//	1   setup_daemon(uninstall=True, latch_optout=False)   DmUninstallDaemon (no sticky opt-out)
//	    + the plist and per-identity daemon-file sweep     PgUnlink
//	2   settings.json: our statusLine, hooks (owned_hooks.cleanup_owner) and
//	    compactInstructions, after a backup                pgRemoveOurEntries
//	2b  subagent_cache_disable                             ledger.McScDisable
//	3   install_reconcile.reconcile_uninstall              pg_reconcile_windows.go
//	    retained-paths disclosure                          pgRetainedPaths
//
// Session data, checkpoints and trends are never touched. Every step is first
// judged read-only; a value the port cannot judge there hands off (exit 75)
// with nothing printed or changed. Past the first change a step the port
// cannot judge is skipped with a WARNING line and left as it was.

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// pgQualityShapes is owned_hooks.QUALITY_SHAPES.
var pgQualityShapes = []func(py, mp string) string{
	func(_, mp string) string { return "python3 '" + mp + "' quality-cache --quiet" },
	func(py, mp string) string {
		return settings.SsHHealSh(py) + " " + settings.SsHHealSh(mp) + " quality-cache --quiet"
	},
}

// pgCleanupOwner is owned_hooks.cleanup_owner(facade): proven ours only.
type pgCleanupOwner struct {
	c       *settings.SsCtx
	base    *settings.SsHHealOwner
	fixed   []string
	starter map[settings.SsHHealCtx]bool
	cache   map[string]map[settings.SsHHealCtx]bool
}

func newPgCleanupOwner(c *settings.SsCtx) *pgCleanupOwner {
	var shapes []func(py, mp string) string
	shapes = append(shapes, settings.SsHHealSessionEndShapes...)
	shapes = append(shapes, mcCompactShapes()...)
	shapes = append(shapes, pgQualityShapes...)
	fixed := append(append([]string{}, settings.SsHHealInstallRoots(c)...), "${CLAUDE_PLUGIN_ROOT}")
	return &pgCleanupOwner{c: c, base: &settings.SsHHealOwner{C: c, Shapes: shapes}, fixed: fixed,
		cache: map[string]map[settings.SsHHealCtx]bool{}}
}

// starterSet is shipped_starter_hooks.STARTER_HOOK_CONTEXTS of the running install.
func (o *pgCleanupOwner) starterSet() map[settings.SsHHealCtx]bool {
	if o.starter != nil {
		return o.starter
	}
	ctxs, ok := pgStarterContexts(filepath.Dir(settings.SsMeasurePy(o.c)))
	if !ok {
		pyx.PtQFail("shipped_starter_hooks unparsed")
	}
	o.starter = map[settings.SsHHealCtx]bool{}
	for _, x := range ctxs {
		o.starter[x] = true
	}
	return o.starter
}

// pgStarterContexts reads the install's own list, and the embedded copy when that
// file cannot be read or parsed.
func pgStarterContexts(scripts string) ([]settings.SsHHealCtx, bool) {
	if src, ok := settings.RpScriptSource(scripts, "shipped_starter_hooks.py", rpStarterHookContextsSrc); ok {
		if ctxs, ok := settings.SsHHealParseContexts(src, "STARTER_HOOK_CONTEXTS"); ok {
			return ctxs, true
		}
	}
	return settings.SsHHealParseContexts(rpStarterHookContextsSrc, "STARTER_HOOK_CONTEXTS")
}

// instantiated is hp.instantiate_contexts(SHIPPED_HOOK_CONTEXTS, roots, _resolve_hook_command).
func (o *pgCleanupOwner) instantiated(roots []string) map[settings.SsHHealCtx]bool {
	uniq := map[string]bool{}
	for _, r := range roots {
		uniq[r] = true
	}
	keys := make([]string, 0, len(uniq))
	for r := range uniq {
		keys = append(keys, r)
	}
	sort.Strings(keys)
	key := strings.Join(keys, "\x00")
	if set, ok := o.cache[key]; ok {
		return set
	}
	set := map[settings.SsHHealCtx]bool{}
	for _, s := range settings.SsHHealShippedContexts(o.c) {
		for _, cmd := range settings.SsHHealInstantiate(s.Cmd, keys) {
			x := s
			x.Cmd = cmd
			set[x] = true
		}
	}
	o.cache[key] = set
	return set
}

// pgCacheRootsNamed is owned_hooks._cache_roots_named(facade, command).
func pgCacheRootsNamed(c *settings.SsCtx, command string) []string {
	cache := filepath.Join(c.Env.ClaudeDir, "plugins", "cache")
	spellings := []string{cache}
	if alt := strings.ReplaceAll(cache, `\`, "/"); alt != cache {
		spellings = append(spellings, alt)
	}
	var roots []string
	for _, sp := range spellings {
		start := 0
		for {
			at := strings.Index(command[start:], sp)
			if at < 0 {
				break
			}
			start += at + len(sp)
			rest := strings.Split(strings.ReplaceAll(command[start:], `\`, "/"), "/")
			if len(rest) <= 3 || rest[0] != "" || rest[2] != "token-optimizer" {
				continue
			}
			version := rest[3]
			for _, stop := range []string{"'", `"`, " ", ";", ")"} {
				version, _, _ = strings.Cut(version, stop)
			}
			if version == "" || version == "." || version == ".." {
				continue
			}
			if rest[1] == ".." || strings.ContainsRune(rest[1], ':') || strings.ContainsRune(version, ':') {
				pyx.PtQFail("cache root pathlib would join differently")
			}
			roots = append(roots, filepath.Join(cache, rest[1], "token-optimizer", version))
		}
	}
	return roots
}

func (o *pgCleanupOwner) owns(event string, group, hook any) bool {
	if o.base.Owns(event, group, hook) {
		return true
	}
	x, ok := settings.SsHHealEntryContext(event, group, hook)
	if !ok {
		return false
	}
	if o.starterSet()[x] {
		return true
	}
	roots := append(append([]string{}, o.fixed...), pgCacheRootsNamed(o.c, x.Cmd)...)
	return o.instantiated(roots)[x]
}

// pgRemoveOurEntries is daemon._remove_our_settings_entries(settings) on a
// copy: the new settings and what was removed (nil, nil for a non-dict).
// The SessionEnd pass Python runs after the hooks sweep
// (_remove_token_optimizer_session_end_hooks) owns a subset of what the sweep
// owns, so it never finds anything left and is not repeated here.
func pgRemoveOurEntries(o *pgCleanupOwner, v any) (pyx.JsonObj, []string) {
	d, isObj := settings.SsDeepCopy(v).(pyx.JsonObj)
	if !isObj {
		return nil, nil
	}
	var removed []string
	if sl, ok := pyx.PtQGet(d, "statusLine", nil).(pyx.JsonObj); ok && settings.SsStatuslineCmdIsOurs(pyx.PtQGet(sl, "command", "")) {
		d = settings.SsObjDel(d, "statusLine")
		removed = append(removed, "statusLine (token-optimizer)")
	}
	if hooks, ok := pyx.PtQGet(d, "hooks", nil).(pyx.JsonObj); ok {
		out := settings.SsObjCopy(hooks)
		for _, ev := range hooks {
			groups, isList := ev.V.([]any)
			if !isList {
				continue
			}
			var newGroups []any
			n := 0
			for _, g := range groups {
				group, isObj := g.(pyx.JsonObj)
				if !isObj {
					newGroups = append(newGroups, g)
					continue
				}
				entries, isList := pyx.PtQGet(group, "hooks", nil).([]any)
				if !isList {
					newGroups = append(newGroups, g)
					continue
				}
				kept := []any{}
				for _, h := range entries {
					if !o.owns(ev.K, group, h) {
						kept = append(kept, h)
					}
				}
				ours := len(entries) - len(kept)
				if ours == 0 {
					newGroups = append(newGroups, g) // the user's group, untouched (even when empty)
					continue
				}
				n += ours
				if len(kept) > 0 {
					newGroups = append(newGroups, quality.JsonObjSet(settings.SsObjCopy(group), "hooks", kept))
				}
			}
			if n > 0 {
				removed = append(removed, pyx.Itoa64(int64(n))+" "+ev.K+" hook(s)")
			}
			if len(newGroups) > 0 {
				out = quality.JsonObjSet(out, ev.K, newGroups)
			} else {
				out = settings.SsObjDel(out, ev.K)
			}
		}
		d = quality.JsonObjSet(d, "hooks", out)
	}
	if text, isStr := pyx.PtQGet(d, "compactInstructions", nil).(string); isStr {
		if user, ours := mcSplitInstructions(text); ours {
			if user != "" {
				d = quality.JsonObjSet(d, "compactInstructions", user)
			} else {
				d = settings.SsObjDel(d, "compactInstructions")
			}
			removed = append(removed, "compactInstructions (token-optimizer)")
		}
	}
	return d, removed
}

type pgRetained struct{ label, path string }

// pgRetainedPaths is daemon._retained_paths().
func pgRetainedPaths(c *settings.SsCtx) []pgRetained {
	var out []pgRetained
	if home, ok := platform.ClaudeHome(); ok {
		base := filepath.Join(home, "plugins", "data")
		var idents []string
		if platform.IsDirFollow(base) {
			entries, _ := os.ReadDir(base)
			for _, e := range entries {
				p := filepath.Join(base, e.Name())
				if strings.HasPrefix(strings.ToLower(e.Name()), pgPluginName+"-") && platform.IsSafeSubdir(p, base) {
					idents = append(idents, p)
				}
			}
		}
		sort.SliceStable(idents, func(i, j int) bool { return filepath.Base(idents[i]) < filepath.Base(idents[j]) })
		for _, ident := range idents {
			name := filepath.Base(ident)
			data := filepath.Join(ident, "data")
			out = append(out, pgRetained{"session data (" + name + ")", data},
				pgRetained{"checkpoints (" + name + ")", filepath.Join(data, "checkpoints")},
				pgRetained{"trends (" + name + ")", filepath.Join(data, "trends")})
		}
	}
	out = append(out, pgRetained{"session data (this install)", c.Snap})
	cp := filepath.Join(c.Env.CacheDir, "checkpoints") // CHECKPOINT_DIR
	listed := false
	for _, r := range out {
		if strings.EqualFold(filepath.Clean(r.path), filepath.Clean(cp)) {
			listed = true
		}
	}
	if !listed {
		out = append(out, pgRetained{"checkpoints (this install)", cp})
	}
	return out
}

// pgCleanupPre is everything step by step judged before the first change.
type pgCleanupPre struct {
	sandboxed bool
	dirs      []string // _daemon_identity_snapshot_dirs(only)
	plist     string
	owner     *pgCleanupOwner
	retained  []pgRetained
}

func pgCleanupPrepare(c *settings.SsCtx, only bool) *pgCleanupPre {
	p := &pgCleanupPre{sandboxed: sessionstart.SsDmnSandboxed(c), owner: newPgCleanupOwner(c)}
	if !p.sandboxed {
		p.dirs = dmIdentityDirs(c, only)
	}
	home, ok := platform.UserHome()
	if !ok {
		pyx.PtQFail("home for the LaunchAgent plist")
	}
	p.plist = filepath.Join(home, "Library", "LaunchAgents", "com.token-optimizer.dashboard.plist")
	settings, _ := settings.SsReadSettingsChecked(c)
	pgRemoveOurEntries(p.owner, settings)
	pgReconcilePlan(c.Env.ClaudeDir)
	ledger.SsSCReadMarker(c)
	p.retained = pgRetainedPaths(c)
	quality.LocalNaive(c.Env, time.Now()) // TZ is refused here, not mid-run
	return p
}

// pgStep runs one step. Past the first change (started) a value the port
// cannot judge prints the warning and leaves the rest of the step undone;
// before it, the whole command still hands off.
func pgStep(c *settings.SsCtx, started bool, warning string, fn func()) {
	if !started {
		fn()
		return
	}
	if platform.CatchSkip(fn) != nil {
		c.Print(warning)
	}
}

func RunCleanup(args []string) int {
	w := checkpoint.PtTextStdout(os.Stdout)
	say := func(s string) { _, _ = io.WriteString(w, s+"\n") }
	// A typo of --dry-run must never run the real thing.
	known := []string{"--dry-run", "--this-install-only", "--confirm"}
	var unknown []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") && !settings.ContainsStr(known, a) {
			unknown = append(unknown, a)
		}
	}
	if len(unknown) > 0 {
		say("[Token Optimizer] Unknown flag(s): " + strings.Join(unknown, ", "))
		say(keepwarm.McCmdText(dbcore.ExFindPluginRoot(), "  Usage: measure.py cleanup [--dry-run] [--confirm] [--this-install-only]"))
		say("  Nothing was changed.")
		return 2
	}
	dry := settings.ContainsStr(args, "--dry-run")
	only := settings.ContainsStr(args, "--this-install-only")
	if !dry && !settings.ContainsStr(args, "--confirm") {
		say("[Token Optimizer] cleanup removes installed components (daemon, statusLine, hooks, manifest entries).")
		say("  Session data, checkpoints, and trends are PRESERVED.")
		say(keepwarm.McCmdText(dbcore.ExFindPluginRoot(), "  Preview first:  measure.py cleanup --dry-run\n"+
			"  Then run:       measure.py cleanup --confirm"))
		say("  Nothing was changed.")
		return 1
	}
	c, ok := keepwarm.DmCLIContext("")
	if !ok {
		return keepwarm.DmExitHandoff
	}
	return pgCleanup(c, dry, only)
}

func pgCleanup(c *settings.SsCtx, dry, only bool) (code int) {
	started := false
	flush := func() {
		_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), c.Out.String())
		_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), c.Err.String())
	}
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(pyx.PtQUnsure); !is {
				panic(r)
			}
			if !started {
				code = keepwarm.DmExitHandoff // nothing printed, nothing changed
				return
			}
			c.Print("  [Error] cleanup stopped at a step this port cannot judge; the steps above ran, nothing after them was changed.")
			flush()
			code = 1
		}
	}()
	pre := pgCleanupPrepare(c, only)

	head := "[Token Optimizer] Cleanup "
	if dry {
		head += "(dry run)"
	}
	c.Print(head)
	c.Print("  " + strings.Repeat("=", 60))
	if only {
		c.Print("  Scope: this install only (--this-install-only)")
	} else {
		c.Print("  Scope: all token-optimizer-* identities")
	}
	c.Print("")

	// 1. Daemon. latch_optout=False: no sticky daemon_disabled flag, so a tidy
	// that keeps Token Optimizer active gets its dashboard self-healed back.
	c.Print("  [1/3] Dashboard daemon")
	started = !dry
	if !pre.sandboxed {
		DmUninstallDaemon(c, only, dry)
		if dry {
			c.Print("  [Token Optimizer] (dry run: sticky opt-out NOT written -- " +
				"the daemon will be reinstalled at next SessionStart. Run " +
				"`setup-daemon --uninstall` without --dry-run to opt out for good.)")
		}
	}
	if !dry {
		_, _ = PgUnlink(pre.plist) // a stray LaunchAgent plist (HOME synced from a Mac)
		if !pre.sandboxed {
			for _, snap := range pre.dirs {
				var gone []string
				for _, name := range []string{hookmisc.SsDmnScriptName, sessionstart.SsDmn2TokenName, sessionstart.SsDmn2HostName,
					hookmisc.SsDmnLauncherName, "dashboard-launcher.sh"} {
					p := filepath.Join(snap, name)
					if removed, _ := PgUnlink(p); removed {
						gone = append(gone, p)
					}
				}
				for _, x := range dmSchtasksXMLs(snap) {
					if removed, _ := PgUnlink(x); removed {
						gone = append(gone, x)
					}
				}
				for _, p := range gone {
					c.Print("  Deleted: " + p)
				}
			}
		}
	}
	c.Print("")

	// 2. settings.json
	c.Print("  [2/3] Host config (settings.json)")
	pgStep(c, started, "    WARNING: settings.json could not be checked natively; entries left in place.", func() {
		pgCleanupSettings(c, pre.owner, dry)
	})
	c.Print("")

	// 2b. Subagent prompt-cache TTL: the same undo as `subagent-cache disable`.
	c.Print("  [2b/3] Subagent cache (subagentPromptCacheTtl)")
	if dry {
		if m := ledger.SsSCReadMarker(c); len(m) > 0 && ledger.SsSCState(m) == "set" {
			c.Print("    Would remove: subagentPromptCacheTtl (set by Token Optimizer)")
		} else {
			c.Print("    Nothing to remove (no marker says Token Optimizer set it)")
		}
	} else {
		pgCleanupSubagent(c)
	}
	c.Print("")

	// 3. Manifests
	c.Print("  [3/3] Plugin manifests (installed_plugins / known_marketplaces)")
	pgStep(c, started, "    WARNING: the plugin manifests could not be checked natively; entries left in place.", func() {
		r := pgReconcilePlan(c.Env.ClaudeDir)
		pgReconcileApply(c, r, dry)
		for _, e := range r.reported {
			tag := " (active, kept)"
			if e.stale {
				tag = " (stale)"
			}
			c.Print("    " + e.file + "::" + e.key + tag)
		}
		for _, wl := range r.warnings {
			c.Print("    " + wl)
		}
		if r.backup != "" {
			c.Print("    Backup: " + r.backup)
		}
		verb := "Removed"
		if dry {
			verb = "Would remove"
		}
		for _, x := range r.removed {
			c.Print("    " + verb + ": " + x)
		}
		if len(r.reported) == 0 {
			c.Print("    No Token Optimizer manifest entries found.")
		}
	})
	c.Print("")

	c.Print("  Retained by design (session data, checkpoints, trends):")
	for _, r := range pre.retained {
		tag := " (absent)"
		if quality.PtQExists(r.path) {
			tag = " (present)"
		}
		c.Print("    " + r.label + ": " + r.path + tag)
	}
	c.Print("")
	if dry {
		c.Print("  Dry run: nothing was modified. Re-run without --dry-run to apply.")
	} else {
		c.Print("  Cleanup complete. Re-enable later with: setup-quality-bar / setup-daemon")
	}
	c.Print("")
	flush()
	return 0
}

// pgCleanupSettings is cleanup's step 2.
func pgCleanupSettings(c *settings.SsCtx, owner *pgCleanupOwner, dry bool) {
	first, _ := settings.SsReadSettingsChecked(c)
	_, entries := pgRemoveOurEntries(owner, first)
	if len(entries) == 0 {
		c.Print("    No Token Optimizer entries found in settings.json.")
		return
	}
	if dry {
		for _, e := range entries {
			c.Print("    Would remove: " + e)
		}
		return
	}
	dir := filepath.Join(c.Env.ClaudeDir, "_backups", "token-optimizer", quality.LocalNaive(c.Env, time.Now()).Format("20060102-150405"))
	backed := ""
	if src := settings.SsSettingsPath(c); platform.IsFileFollow(src) && os.MkdirAll(dir, 0o777) == nil {
		backed = pgBackupFile(src, dir) // _backup_settings_file(dir)
	}
	if backed == "" {
		c.Print("    WARNING: could not back up settings.json; entries left in place.")
		return
	}
	// Re-read under the backup: a failed re-read is "unknown", never "empty".
	freshV, ok := settings.SsReadSettingsChecked(c)
	if _, isObj := freshV.(pyx.JsonObj); !ok || !isObj {
		c.Print("    WARNING: settings.json became unreadable (malformed or permission denied) after the backup; refusing to write.\n" +
			"    Entries left in place. Backup: " + backed)
		return
	}
	fresh, _ := pgRemoveOurEntries(owner, freshV)
	c.Settings.Snapshot = nil // _read_settings_json_checked records no merge snapshot
	wrote := false
	pgStep(c, true, "    WARNING: settings.json could not be written natively; NOTHING was removed. Backup: "+backed, func() {
		wrote = settings.SsMisc2WriteRemovingSet(c, fresh, []string{"statusLine", "compactInstructions"}, true)
		if wrote {
			for _, e := range entries {
				c.Print("    Removed: " + e)
			}
			c.Print("    Backup: " + backed)
		} else {
			c.Print("    WARNING: settings.json is locked by another Token Optimizer process; NOTHING was removed.\n" +
				"    Re-run cleanup in a few seconds (no Claude Code session should be starting). Backup: " + backed)
		}
	})
}

// pgCleanupSubagent is cleanup's step 2b (not a dry run).
func pgCleanupSubagent(c *settings.SsCtx) {
	var r pyx.JsonObj
	unsure := platform.CatchSkip(func() { r = ledger.McScDisable(&keepwarm.McScEnv{C: c}, ledger.McScNow()) }) != nil
	switch {
	case unsure && c.Settings.OsError:
		c.Print("    Nothing to remove (write-refused)") // the refused write's state
	case unsure:
		c.Print(keepwarm.McCmdText(c.Plan.Root, "    WARNING: subagent cache undo could not be checked natively; nothing was changed. "+
			"Check with: measure.py subagent-cache status"))
	case pyx.PtQTruthy(pyx.PtQGet(r, "changed", nil)):
		c.Print("    Removed: subagentPromptCacheTtl (was set by Token Optimizer)")
	case pyx.PtQStr(pyx.PtQGet(r, "state", nil)) == "platform-gap":
		c.Print("    Skipped: not Claude Code")
	default:
		c.Print("    Nothing to remove (" + pyx.PtQStr(pyx.PtQGet(r, "state", nil)) + ")")
	}
}

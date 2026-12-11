//go:build windows

package main

// pg_cleanup_windows.go: `tokopt cleanup [--dry-run] [--confirm]
// [--this-install-only]`, the port of measure.py cleanup (the flag gate in
// _measure/cli.py, daemon.cleanup and what it calls):
//
//	1   setup_daemon(uninstall=True, latch_optout=False)   dmUninstallDaemon (no sticky opt-out)
//	    + the plist and per-identity daemon-file sweep     pgUnlink
//	2   settings.json: our statusLine, hooks (owned_hooks.cleanup_owner) and
//	    compactInstructions, after a backup                pgRemoveOurEntries
//	2b  subagent_cache_disable                             mcScDisable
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// pgQualityShapes is owned_hooks.QUALITY_SHAPES.
var pgQualityShapes = []func(py, mp string) string{
	func(_, mp string) string { return "python3 '" + mp + "' quality-cache --quiet" },
	func(py, mp string) string { return ssHHealSh(py) + " " + ssHHealSh(mp) + " quality-cache --quiet" },
}

// pgCleanupOwner is owned_hooks.cleanup_owner(facade): proven ours only.
type pgCleanupOwner struct {
	c       *ssCtx
	base    *ssHHealOwner
	fixed   []string
	starter map[ssHHealCtx]bool
	cache   map[string]map[ssHHealCtx]bool
}

func newPgCleanupOwner(c *ssCtx) *pgCleanupOwner {
	var shapes []func(py, mp string) string
	shapes = append(shapes, ssHHealSessionEndShapes...)
	shapes = append(shapes, mcCompactShapes()...)
	shapes = append(shapes, pgQualityShapes...)
	fixed := append(append([]string{}, ssHHealInstallRoots(c)...), "${CLAUDE_PLUGIN_ROOT}")
	return &pgCleanupOwner{c: c, base: &ssHHealOwner{c: c, shapes: shapes}, fixed: fixed,
		cache: map[string]map[ssHHealCtx]bool{}}
}

// starterSet is shipped_starter_hooks.STARTER_HOOK_CONTEXTS of the running install.
func (o *pgCleanupOwner) starterSet() map[ssHHealCtx]bool {
	if o.starter != nil {
		return o.starter
	}
	ctxs, ok := pgStarterContexts(filepath.Dir(ssMeasurePy(o.c)))
	if !ok {
		pyx.PtQFail("shipped_starter_hooks unparsed")
	}
	o.starter = map[ssHHealCtx]bool{}
	for _, x := range ctxs {
		o.starter[x] = true
	}
	return o.starter
}

// pgStarterContexts reads the install's own list, and the embedded copy when that
// file cannot be read or parsed.
func pgStarterContexts(scripts string) ([]ssHHealCtx, bool) {
	if src, ok := rpScriptSource(scripts, "shipped_starter_hooks.py", rpStarterHookContextsSrc); ok {
		if ctxs, ok := ssHHealParseContexts(src, "STARTER_HOOK_CONTEXTS"); ok {
			return ctxs, true
		}
	}
	return ssHHealParseContexts(rpStarterHookContextsSrc, "STARTER_HOOK_CONTEXTS")
}

// instantiated is hp.instantiate_contexts(SHIPPED_HOOK_CONTEXTS, roots, _resolve_hook_command).
func (o *pgCleanupOwner) instantiated(roots []string) map[ssHHealCtx]bool {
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
	set := map[ssHHealCtx]bool{}
	for _, s := range ssHHealShippedContexts(o.c) {
		for _, cmd := range ssHHealInstantiate(s.cmd, keys) {
			x := s
			x.cmd = cmd
			set[x] = true
		}
	}
	o.cache[key] = set
	return set
}

// pgCacheRootsNamed is owned_hooks._cache_roots_named(facade, command).
func pgCacheRootsNamed(c *ssCtx, command string) []string {
	cache := filepath.Join(c.env.ClaudeDir, "plugins", "cache")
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
	if o.base.owns(event, group, hook) {
		return true
	}
	x, ok := ssHHealEntryContext(event, group, hook)
	if !ok {
		return false
	}
	if o.starterSet()[x] {
		return true
	}
	roots := append(append([]string{}, o.fixed...), pgCacheRootsNamed(o.c, x.cmd)...)
	return o.instantiated(roots)[x]
}

// pgRemoveOurEntries is daemon._remove_our_settings_entries(settings) on a
// copy: the new settings and what was removed (nil, nil for a non-dict).
// The SessionEnd pass Python runs after the hooks sweep
// (_remove_token_optimizer_session_end_hooks) owns a subset of what the sweep
// owns, so it never finds anything left and is not repeated here.
func pgRemoveOurEntries(o *pgCleanupOwner, v any) (pyx.JsonObj, []string) {
	d, isObj := ssDeepCopy(v).(pyx.JsonObj)
	if !isObj {
		return nil, nil
	}
	var removed []string
	if sl, ok := pyx.PtQGet(d, "statusLine", nil).(pyx.JsonObj); ok && ssStatuslineCmdIsOurs(pyx.PtQGet(sl, "command", "")) {
		d = ssObjDel(d, "statusLine")
		removed = append(removed, "statusLine (token-optimizer)")
	}
	if hooks, ok := pyx.PtQGet(d, "hooks", nil).(pyx.JsonObj); ok {
		out := ssObjCopy(hooks)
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
					newGroups = append(newGroups, quality.JsonObjSet(ssObjCopy(group), "hooks", kept))
				}
			}
			if n > 0 {
				removed = append(removed, pyx.Itoa64(int64(n))+" "+ev.K+" hook(s)")
			}
			if len(newGroups) > 0 {
				out = quality.JsonObjSet(out, ev.K, newGroups)
			} else {
				out = ssObjDel(out, ev.K)
			}
		}
		d = quality.JsonObjSet(d, "hooks", out)
	}
	if text, isStr := pyx.PtQGet(d, "compactInstructions", nil).(string); isStr {
		if user, ours := mcSplitInstructions(text); ours {
			if user != "" {
				d = quality.JsonObjSet(d, "compactInstructions", user)
			} else {
				d = ssObjDel(d, "compactInstructions")
			}
			removed = append(removed, "compactInstructions (token-optimizer)")
		}
	}
	return d, removed
}

type pgRetained struct{ label, path string }

// pgRetainedPaths is daemon._retained_paths().
func pgRetainedPaths(c *ssCtx) []pgRetained {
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
	out = append(out, pgRetained{"session data (this install)", c.snap})
	cp := filepath.Join(c.env.CacheDir, "checkpoints") // CHECKPOINT_DIR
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

func pgCleanupPrepare(c *ssCtx, only bool) *pgCleanupPre {
	p := &pgCleanupPre{sandboxed: ssDmnSandboxed(c), owner: newPgCleanupOwner(c)}
	if !p.sandboxed {
		p.dirs = dmIdentityDirs(c, only)
	}
	home, ok := platform.UserHome()
	if !ok {
		pyx.PtQFail("home for the LaunchAgent plist")
	}
	p.plist = filepath.Join(home, "Library", "LaunchAgents", "com.token-optimizer.dashboard.plist")
	settings, _ := ssReadSettingsChecked(c)
	pgRemoveOurEntries(p.owner, settings)
	pgReconcilePlan(c.env.ClaudeDir)
	ssSCReadMarker(c)
	p.retained = pgRetainedPaths(c)
	quality.LocalNaive(c.env, time.Now()) // TZ is refused here, not mid-run
	return p
}

// pgStep runs one step. Past the first change (started) a value the port
// cannot judge prints the warning and leaves the rest of the step undone;
// before it, the whole command still hands off.
func pgStep(c *ssCtx, started bool, warning string, fn func()) {
	if !started {
		fn()
		return
	}
	if platform.CatchSkip(fn) != nil {
		c.Print(warning)
	}
}

func runCleanup(args []string) int {
	w := ptTextStdout(os.Stdout)
	say := func(s string) { _, _ = io.WriteString(w, s+"\n") }
	// A typo of --dry-run must never run the real thing.
	known := []string{"--dry-run", "--this-install-only", "--confirm"}
	var unknown []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") && !containsStr(known, a) {
			unknown = append(unknown, a)
		}
	}
	if len(unknown) > 0 {
		say("[Token Optimizer] Unknown flag(s): " + strings.Join(unknown, ", "))
		say(mcCmdText(dbcore.ExFindPluginRoot(), "  Usage: measure.py cleanup [--dry-run] [--confirm] [--this-install-only]"))
		say("  Nothing was changed.")
		return 2
	}
	dry := containsStr(args, "--dry-run")
	only := containsStr(args, "--this-install-only")
	if !dry && !containsStr(args, "--confirm") {
		say("[Token Optimizer] cleanup removes installed components (daemon, statusLine, hooks, manifest entries).")
		say("  Session data, checkpoints, and trends are PRESERVED.")
		say(mcCmdText(dbcore.ExFindPluginRoot(), "  Preview first:  measure.py cleanup --dry-run\n"+
			"  Then run:       measure.py cleanup --confirm"))
		say("  Nothing was changed.")
		return 1
	}
	c, ok := dmCLIContext("")
	if !ok {
		return dmExitHandoff
	}
	return pgCleanup(c, dry, only)
}

func pgCleanup(c *ssCtx, dry, only bool) (code int) {
	started := false
	flush := func() {
		_, _ = io.WriteString(ptTextStdout(os.Stdout), c.out.String())
		_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String())
	}
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(pyx.PtQUnsure); !is {
				panic(r)
			}
			if !started {
				code = dmExitHandoff // nothing printed, nothing changed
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
		dmUninstallDaemon(c, only, dry)
		if dry {
			c.Print("  [Token Optimizer] (dry run: sticky opt-out NOT written -- " +
				"the daemon will be reinstalled at next SessionStart. Run " +
				"`setup-daemon --uninstall` without --dry-run to opt out for good.)")
		}
	}
	if !dry {
		_, _ = pgUnlink(pre.plist) // a stray LaunchAgent plist (HOME synced from a Mac)
		if !pre.sandboxed {
			for _, snap := range pre.dirs {
				var gone []string
				for _, name := range []string{ssDmnScriptName, ssDmn2TokenName, ssDmn2HostName,
					ssDmnLauncherName, "dashboard-launcher.sh"} {
					p := filepath.Join(snap, name)
					if removed, _ := pgUnlink(p); removed {
						gone = append(gone, p)
					}
				}
				for _, x := range dmSchtasksXMLs(snap) {
					if removed, _ := pgUnlink(x); removed {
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
		if m := ssSCReadMarker(c); len(m) > 0 && ssSCState(m) == "set" {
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
		r := pgReconcilePlan(c.env.ClaudeDir)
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
func pgCleanupSettings(c *ssCtx, owner *pgCleanupOwner, dry bool) {
	first, _ := ssReadSettingsChecked(c)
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
	dir := filepath.Join(c.env.ClaudeDir, "_backups", "token-optimizer", quality.LocalNaive(c.env, time.Now()).Format("20060102-150405"))
	backed := ""
	if src := ssSettingsPath(c); platform.IsFileFollow(src) && os.MkdirAll(dir, 0o777) == nil {
		backed = pgBackupFile(src, dir) // _backup_settings_file(dir)
	}
	if backed == "" {
		c.Print("    WARNING: could not back up settings.json; entries left in place.")
		return
	}
	// Re-read under the backup: a failed re-read is "unknown", never "empty".
	freshV, ok := ssReadSettingsChecked(c)
	if _, isObj := freshV.(pyx.JsonObj); !ok || !isObj {
		c.Print("    WARNING: settings.json became unreadable (malformed or permission denied) after the backup; refusing to write.\n" +
			"    Entries left in place. Backup: " + backed)
		return
	}
	fresh, _ := pgRemoveOurEntries(owner, freshV)
	c.settings.snapshot = nil // _read_settings_json_checked records no merge snapshot
	wrote := false
	pgStep(c, true, "    WARNING: settings.json could not be written natively; NOTHING was removed. Backup: "+backed, func() {
		wrote = ssMisc2WriteRemovingSet(c, fresh, []string{"statusLine", "compactInstructions"}, true)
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
func pgCleanupSubagent(c *ssCtx) {
	var r pyx.JsonObj
	unsure := platform.CatchSkip(func() { r = mcScDisable(&mcScEnv{c: c}, mcScNow()) }) != nil
	switch {
	case unsure && c.settings.osError:
		c.Print("    Nothing to remove (write-refused)") // the refused write's state
	case unsure:
		c.Print(mcCmdText(c.plan.root, "    WARNING: subagent cache undo could not be checked natively; nothing was changed. "+
			"Check with: measure.py subagent-cache status"))
	case pyx.PtQTruthy(pyx.PtQGet(r, "changed", nil)):
		c.Print("    Removed: subagentPromptCacheTtl (was set by Token Optimizer)")
	case pyx.PtQStr(pyx.PtQGet(r, "state", nil)) == "platform-gap":
		c.Print("    Skipped: not Claude Code")
	default:
		c.Print("    Nothing to remove (" + pyx.PtQStr(pyx.PtQGet(r, "state", nil)) + ")")
	}
}

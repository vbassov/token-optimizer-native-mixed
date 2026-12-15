//go:build windows

package sessionstart

// ss_eh_misc_windows.go: the housekeeping blocks of run_ensure_health
// (skills/token-optimizer/scripts/_measure/lifecycle.py), registered with
// ssEHRegister:
//
//	subagent_cache   cache_policy._subagent_cache_session_start_lines   (ss_eh_misc_subagent_windows.go)
//	recs_fresh       cache_policy._recs_ensure_fresh                    (ss_eh_misc_subagent_windows.go)
//	baseline         audit._auto_capture_pristine_baseline (+ structural_ledger.session_start_tick)
//	dashboard_stale  the dashboard staleness check + _spawn_detached_dashboard_selfheal (ss_eh_misc_dashboard_windows.go)
//	sweep_leases     quality_archive.maybe_sweep_stale_leases            (ss_eh_misc_sweep_windows.go)
//	vscode           lifecycle._ensure_vscode_extension
//	win_welcome      the v52_windows_welcome_shown notice
//	v5_welcome       v5_welcome_shown + lifecycle._show_v5_welcome (to stderr)
//	data_migration   the CLAUDE_PLUGIN_DATA .migrated copy
//	tmp_cleanup      .settings-*.json and .checkpoint-*.md temp files older than an hour
//	prune            quality-cache-* (keep 10, 7 days) and read-cache/decisions/*.jsonl
//	autoupdate_nudge the first-run auto-update tip
//
// Every block is fail-open like its Python try/except. The steady state is
// native; what is not (the structural-ledger tick, the pristine baseline
// capture, the opted-in subagent-cache automation, a due VS Code extension
// check) hands off with ptQFail before this port writes anything.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

func init() {
	settings.SsEHRegister("subagent_cache", ssEHSubagentCache)
	settings.SsEHRegister("recs_fresh", analytics.SsEHRecsFresh)
	settings.SsEHRegister("baseline", ssEHBaseline)
	settings.SsEHRegister("dashboard_stale", ssEHDashboardStale)
	settings.SsEHRegister("sweep_leases", ssEHSweepLeases)
	settings.SsEHRegister("vscode", ssEHVSCode)
	settings.SsEHRegister("win_welcome", ssEHWinWelcome)
	settings.SsEHRegister("v5_welcome", ssEHV5Welcome)
	settings.SsEHRegister("data_migration", ssEHDataMigration)
	settings.SsEHRegister("tmp_cleanup", ssEHTmpCleanup)
	settings.SsEHRegister("prune", ssEHPrune)
	settings.SsEHRegister("autoupdate_nudge", ssEHAutoupdateNudge)
}

// ssMiscWhich is shutil.which(name) != None.
var ssMiscWhich = ssWinWhich

// ssMiscTouch is Path.touch(): create the file or refresh its times.
func ssMiscTouch(p string) error {
	now := time.Now()
	if err := os.Chtimes(p, now, now); err == nil {
		return nil
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	return f.Close()
}

// ssMiscRemoveFile is os.unlink: never removes a directory.
func ssMiscRemoveFile(p string) bool {
	if st, err := os.Lstat(p); err == nil && st.IsDir() {
		return false
	}
	return os.Remove(p) == nil
}

// MiscGlob is Path(dir).glob(prefix + "*" + suffix) on Windows (case
// insensitive), in os.scandir order. A missing directory yields nothing.
func MiscGlob(dir, prefix, suffix string) []string {
	entries, err := settings.PtReadDirUnsorted(dir)
	if err != nil {
		return nil
	}
	lp, ls := strings.ToLower(prefix), strings.ToLower(suffix)
	var out []string
	for _, e := range entries {
		n := strings.ToLower(e.Name())
		if len(n) >= len(lp)+len(ls) && strings.HasPrefix(n, lp) && strings.HasSuffix(n, ls) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// ssEHWinWelcome is the v5.2.0 Windows notice (stderr), shown once.
func ssEHWinWelcome(c *settings.SsCtx) {
	if pyx.PtQTruthy(c.ReadConfigFlag("v52_windows_welcome_shown", false)) {
		return
	}
	selfcheck := "python3 \"" + DmnMeasurePy(c) + "\""
	if dbcore.RpScriptGone(c.Plan.Root, "measure.py") {
		selfcheck = settings.PtShellPath(settings.RpBinPath(c.Plan.Root))
	}
	c.Warn("  [Token Optimizer v5.2.0] Windows support is now live.\n" +
		"  v5.1.0 hooks ran via POSIX shell and failed silently on Windows;\n" +
		"  v5.2.0 uses a cross-platform wrapper so everything now works.\n" +
		"  Verify with: " + selfcheck + " health-selfcheck\n")
	c.WriteConfigFlag("v52_windows_welcome_shown", true)
}

// ssEHV5Welcome is the v5 first-run welcome (redirected to stderr), shown once.
func ssEHV5Welcome(c *settings.SsCtx) {
	if c.Lean || pyx.PtQTruthy(c.ReadConfigFlag("v5_welcome_shown", false)) {
		return
	}
	c.Warn(V5WelcomeText(c))
	c.WriteConfigFlag("v5_welcome_shown", true)
}

// ssEHAutoupdateNudge is the first-run auto-update tip for marketplace installs.
func ssEHAutoupdateNudge(c *settings.SsCtx) {
	alreadyShown := c.ReadConfigFlag("autoupdate_nudge_shown", false)
	qbDisabled := c.ReadConfigFlag("quality_bar_disabled", false)
	if !c.Lean && settings.SsIsRunningFromPluginCache(c) && !pyx.PtQTruthy(alreadyShown) && !pyx.PtQTruthy(qbDisabled) {
		c.Print(pyx.Dumps(pyx.Dict{{K: "systemMessage",
			V: "  [Token Optimizer] First-run tip: enable auto-update for this marketplace\n" +
				"  so you get bug fixes automatically. In Claude Code:\n\n" +
				"      /plugin  ->  Marketplaces  ->  alexgreensh-token-optimizer\n" +
				"               ->  Enable auto-update"}}, true, false))
		c.WriteConfigFlag("autoupdate_nudge_shown", true)
	}
}

// ssEHDataMigration is the one-time copy of the legacy data into the plugin
// data dir, marked by <plugin data>/.migrated.
func ssEHDataMigration(c *settings.SsCtx) {
	target, ok := platform.PluginDataDir()
	if !ok {
		pyx.Fail("plugin data dir this port cannot resolve")
	}
	if target == "" {
		return
	}
	marker := filepath.Join(target, ".migrated")
	if settings.SsMiscExists(marker) {
		return
	}
	cfgDir := filepath.Dir(quality.ConfigPath(c.Env))
	if os.MkdirAll(c.Snap, 0o777) != nil || os.MkdirAll(cfgDir, 0o777) != nil {
		return
	}
	pairs := [][2]string{
		{filepath.Join(c.Home, "_backups", "token-optimizer"), c.Snap},
		{filepath.Join(c.Home, "token-optimizer"), cfgDir},
	}
	for _, p := range pairs {
		if !platform.IsDirFollow(p[0]) {
			continue
		}
		entries, err := settings.PtReadDirUnsorted(p[0])
		if err != nil {
			return // iterdir's OSError leaves the outer try: no marker
		}
		for _, e := range entries {
			src := filepath.Join(p[0], e.Name())
			dst := filepath.Join(p[1], e.Name())
			if platform.IsFileFollow(src) && !settings.SsMiscExists(dst) {
				ssMiscCopy2(src, dst)
			}
		}
	}
	_ = ssMiscTouch(marker)
}

// ssMiscCopy2 is shutil.copy2 (content, then mode and times); errors ignored.
func ssMiscCopy2(src, dst string) {
	in, err := os.Open(src)
	if err != nil {
		return
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o666)
	if err != nil {
		return
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); cerr != nil || err != nil {
		return
	}
	st, err := os.Stat(src)
	if err != nil {
		return
	}
	atime := st.ModTime()
	if d, ok := st.Sys().(*syscall.Win32FileAttributeData); ok {
		atime = time.Unix(0, d.LastAccessTime.Nanoseconds())
	}
	_ = os.Chtimes(dst, atime, st.ModTime())
	_ = os.Chmod(dst, st.Mode().Perm())
}

// ssEHTmpCleanup removes orphaned settings / checkpoint temp files (> 1 h).
func ssEHTmpCleanup(c *settings.SsCtx) {
	for _, dir := range [][3]string{
		{c.Home, ".settings-", ".json"},
		{filepath.Join(c.Env.CacheDir, "checkpoints"), ".checkpoint-", ".md"},
	} {
		for _, f := range MiscGlob(dir[0], dir[1], dir[2]) {
			st, err := os.Stat(f)
			if err != nil {
				continue
			}
			if analytics.SsMiscNowS()-hookmisc.SsMiscMtime(st) > 3600 {
				ssMiscRemoveFile(f)
			}
		}
	}
}

// ssEHPrune keeps the 10 newest quality caches and drops older ones past 7
// days, and drops read-cache decision logs past 7 days.
func ssEHPrune(c *settings.SsCtx) {
	cutoff := analytics.SsMiscNowS() - 7*86400
	func() {
		files := MiscGlob(c.Env.CacheDir, "quality-cache-", ".json")
		mt := make([]float64, len(files))
		for i, f := range files {
			st, err := os.Stat(f)
			if err != nil {
				return // the sort key's OSError: nothing is pruned
			}
			mt[i] = hookmisc.SsMiscMtime(st)
		}
		idx := make([]int, len(files))
		for i := range idx {
			idx[i] = i
		}
		ssMiscStableSortDesc(idx, mt)
		for _, i := range idx[min(10, len(idx)):] {
			if st, err := os.Stat(files[i]); err == nil && hookmisc.SsMiscMtime(st) < cutoff {
				ssMiscRemoveFile(files[i])
			}
		}
	}()
	decisions := filepath.Join(c.Snap, "read-cache", "decisions")
	if platform.IsDirFollow(decisions) {
		for _, f := range MiscGlob(decisions, "", ".jsonl") {
			if st, err := os.Stat(f); err == nil && hookmisc.SsMiscMtime(st) < cutoff {
				ssMiscRemoveFile(f)
			}
		}
	}
	// The desktop tool notes (<snap>/tool-notes/<session>.jsonl and a rotated .1) age out the same way.
	notes := filepath.Join(c.Snap, "tool-notes")
	if platform.IsDirFollow(notes) {
		for _, ext := range []string{".jsonl", ".jsonl.1"} {
			for _, f := range MiscGlob(notes, "", ext) {
				if st, err := os.Stat(f); err == nil && hookmisc.SsMiscMtime(st) < cutoff {
					ssMiscRemoveFile(f)
				}
			}
		}
	}
}

// ssMiscStableSortDesc is sorted(..., key=mtime, reverse=True) (stable).
func ssMiscStableSortDesc(idx []int, key []float64) {
	for i := 1; i < len(idx); i++ {
		for j := i; j > 0 && key[idx[j]] > key[idx[j-1]]; j-- {
			idx[j], idx[j-1] = idx[j-1], idx[j]
		}
	}
}

// ssEHVSCode is _ensure_vscode_extension(): a no-op unless the hook runs in
// a VS Code-family terminal with an editor CLI on PATH and the 24 h throttle
// is due. The due check itself (`<cli> --list-extensions`, maybe
// `--install-extension`) is ssMisc2VSCodeDue (ss_misc2_vscode_windows.go).
func ssEHVSCode(c *settings.SsCtx) {
	if pyx.PtQTruthy(c.ReadConfigFlag("vscode_ext_disabled", false)) {
		return
	}
	if !ssVSCodeCLIPresent(c) {
		return
	}
	last := c.ReadConfigFlag("vscode_ext_last_check", int64(0))
	if f, ok := quality.PtQFloatOrZero(last); ok && analytics.SsMiscNowS()-f < 86400 {
		return
	}
	ssMisc2VSCodeDue(c)
}

// ssVSCodeCLIPresent is `_detect_vscode_family_cli()[1] is not None`.
func ssVSCodeCLIPresent(c *settings.SsCtx) bool {
	term, _ := c.Env.Getenv("TERM_PROGRAM")
	inVSCode := term == "vscode"
	if !inVSCode {
		for _, kv := range ledger.SsMiscBaseEnv(c) {
			k, _, _ := strings.Cut(kv, "=")
			if strings.HasPrefix(strings.ToUpper(k), "VSCODE_") {
				inVSCode = true
				break
			}
		}
	}
	if !inVSCode {
		return false
	}
	lower := func(k string) string {
		v, _ := c.Env.Getenv(k)
		return pyx.HookLower(v)
	}
	bundle := lower("__CFBundleIdentifier")
	ipc := lower("VSCODE_IPC_HOOK") + lower("VSCODE_GIT_ASKPASS_MAIN")
	var preferred []string
	switch {
	case strings.Contains(bundle, "cursor") || strings.Contains(ipc, "cursor"):
		preferred = []string{"cursor"}
	case strings.Contains(bundle, "windsurf") || strings.Contains(bundle, "exafunction") || strings.Contains(ipc, "windsurf"):
		preferred = []string{"windsurf"}
	case strings.Contains(bundle, "vscodium") || strings.Contains(ipc, "codium"):
		preferred = []string{"codium"}
	}
	for _, name := range append(preferred, "code", "code-insiders", "cursor", "windsurf", "codium") {
		if ssMiscWhich(c, name) {
			return true
		}
	}
	return false
}

// ssEHBaseline is `_auto_capture_pristine_baseline()`: the structural-ledger
// tick (throttled to 6 h), then the one-time snapshot_before.json. Both
// measure the whole setup (measure_components, ss_struct_*).
func ssEHBaseline(c *settings.SsCtx) {
	if ssStructuralTickDue(c) {
		settings.SsStructTick(c)
	}
	if settings.SsMiscExists(filepath.Join(c.Snap, "snapshot_before.json")) {
		return
	}
	settings.SsStructCaptureReport(c)
}

// ssStructuralTickDue is structural_ledger.session_start_tick's throttle:
// true when it would call tick() (and so measure_components()).
func ssStructuralTickDue(c *settings.SsCtx) bool {
	last, has, ok := settings.SsStructuralLastEpoch(filepath.Join(c.Snap, "prefix_history.jsonl"))
	if !ok {
		return false // an exception inside session_start_tick: None, no tick
	}
	haveBase := settings.SsMiscExists(filepath.Join(c.Snap, "structural_baseline.json"))
	if haveBase && has && analytics.SsMiscNowS()-last < settings.SsStructuralIntervalS {
		return false
	}
	return true
}

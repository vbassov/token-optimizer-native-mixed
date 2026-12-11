//go:build windows

package sessionstart

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

func DshPrint(s string) { _, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), s+"\n") }

// DshResolveChoice is dashboard_history.resolve_days(choice, TRENDS_DB);
// nil is load(RUNTIME_DIR) first.
func DshResolveChoice(c *dbcore.DbCtx, choice any) int {
	switch v := choice.(type) {
	case nil:
		return analytics.DbLoadDays(c)
	case int64:
		return int(v)
	}
	return analytics.DbAllDays(c)
}

// DshGenerate is generate_standalone_dashboard on the dashboard-build units:
// the page path, "" for Python's None, analytics.ErrDbFallback (wrapped) for a hand-off.
// arm runs where Python arms the self-heal of a hook run (after the throttle).
func DshGenerate(c *dbcore.DbCtx, arm func()) (string, error) {
	if missing := c.Registry().Missing(); len(missing) > 0 {
		return "", fmt.Errorf("%w: not ported yet: %s", analytics.ErrDbFallback, strings.Join(missing, ", "))
	}
	var path string
	err := analytics.DbRecover(func() (err error) {
		path, err = dshGeneratePage(c, arm)
		return err
	})
	return path, err
}

func DshFallback(err error) error {
	if errors.Is(err, analytics.ErrDbFallback) {
		return err
	}
	return fmt.Errorf("%w: %v", analytics.ErrDbFallback, err)
}

func dshGeneratePage(c *dbcore.DbCtx, arm func()) (string, error) {
	analytics.DbResolveDays(c)
	if analytics.DbThrottled(c) {
		return c.DashboardPath, nil
	}
	if arm != nil {
		arm()
	}
	version, err := dbcore.DbVersion(c)
	if err != nil {
		return "", DshFallback(err)
	}
	if analytics.DbOnDiskIsNewer(c.DashboardPath, version) {
		if !c.Quiet {
			DshPrint("  [Token Optimizer] Skipping dashboard write: the on-disk dashboard was written by a newer version than this build (v" + version + ").")
		}
		return c.DashboardPath, nil
	}
	built, err := analytics.DbBuild(c, nil)
	if err != nil {
		return "", DshFallback(err)
	}
	if len(built.Failed) > 0 {
		return "", DshFallback(errors.New(DshFailures(built)))
	}
	html, err := analytics.DbRender(analytics.DbAssets(), built.Data)
	if err != nil {
		return "", DshFallback(err)
	}
	remote := ""
	if !c.Quiet {
		// hint_python() and _display_path(Path(__file__).resolve()); unsure before the write
		// Once measure.py is gone the hint names tokopt, and measure.py is never resolved.
		if dbcore.RpScriptGone(c.PluginRoot, "measure.py") {
			remote = c.DisplayPath(settings.RpBinPath(c.PluginRoot)) + " dashboard --serve"
		} else {
			remote = "python " + c.DisplayPath(settings.SsMeasurePy(&settings.SsCtx{Plan: settings.HookPlan{Root: c.PluginRoot}})) + " dashboard --serve"
		}
		plan, _ := dbcore.DbGet(built.Data, "plan")
		lines := []string{"  Measuring current token overhead...", "  Collecting usage trends...",
			"  Checking session health...", "  Generating auto-recommendations..."}
		if n := DshRecCount(plan); n > 0 {
			lines = append(lines, fmt.Sprintf("  Found %d auto-recommendations", n))
		}
		lines = append(lines, "  Generating coach data...", "  Analyzing context quality...",
			"  Collecting management data...", "  Collecting per-turn data for recent sessions...")
		DshPrint(strings.Join(lines, "\n"))
	}
	path, ok := analytics.DbWriteDashboard(c, html, version)
	if !ok {
		if !c.Quiet {
			DshPrint("  [Error] Failed to write dashboard to any path")
		}
		return "", nil
	}
	if !c.Quiet {
		DshPrint("  Dashboard: " + c.DashboardPath)
		DshPrint("  Local:  " + FaAsURI(c.DashboardPath))
		DshPrint("  Remote: " + remote)
	}
	return path, nil
}

func DshFailures(built *analytics.DbBuilt) string {
	reasons := make([]string, 0, len(built.Failed))
	for _, why := range built.Failed {
		reasons = append(reasons, why)
	}
	sortStrings(reasons)
	return strings.Join(reasons, "; ")
}

// DshRecCount is the rec_count of generate_auto_recommendations: one
// "- [ ] " item per recommendation, each after a blank line.
func DshRecCount(plan any) int {
	s, _ := plan.(string)
	return strings.Count(s, "\n\n- [ ] ")
}

// DshSpawnSelfheal is _spawn_detached_dashboard_selfheal(days=days, force=True)
// as the armed callback runs it: claim, then the detached unbounded child
// (this binary), the launch marker naming the child.
func DshSpawnSelfheal(c *dbcore.DbCtx, days int) {
	defer func() { _ = recover() }() // the callback's `except Exception: pass`
	sc := &settings.SsCtx{In: map[string]any{}, Now: time.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	exe, err := os.Executable()
	if err != nil || !hookmisc.SsDashClaim(sc) {
		return
	}
	argv := []string{exe, "dashboard", "--quiet", "--days", strconv.Itoa(days), "--force"}
	env := os.Environ()
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_INTERACTIVE", "1")
	env = platform.SetEnv(env, "TOKEN_OPTIMIZER_DASHBOARD_SELFHEAL", "1")
	env = platform.UnsetEnv(env, "TOKEN_OPTIMIZER_HOOK")
	marker := filepath.Join(c.SnapshotDir, hookmisc.SsDashHealLock)
	me := strconv.Itoa(os.Getpid())
	pid, err := hookmisc.SsMiscSpawnFlags(argv, env, "", uint32(quality.PtQDetachedProcess|quality.PtQCreateNoWindow), nil)
	if err != nil {
		if data, rerr := os.ReadFile(marker); rerr == nil && pyx.StripSpace(string(data)) == me {
			_ = os.Remove(marker)
		}
		analytics.StLogSpawnFailure(c.SnapshotDir, "dashboard self-heal spawn failed: OSError: "+err.Error())
		return
	}
	hookmisc.SsDashReplacePid(marker, me, strconv.Itoa(pid))
}

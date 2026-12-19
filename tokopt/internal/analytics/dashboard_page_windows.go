package analytics

// dashboard_page_windows.go: generate_standalone_dashboard over the
// dashboard-build units: resolve the days, honour the throttle and a newer
// page on disk, build, render and write the page. Both `tokopt dashboard` and
// SessionStart's dashboard refresh call DshGenerate.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

func sortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

func DshPrint(s string) { _, _ = io.WriteString(platform.TextStdout(os.Stdout), s+"\n") }

// DshResolveChoice is dashboard_history.resolve_days(choice, TRENDS_DB);
// nil is load(RUNTIME_DIR) first.
func DshResolveChoice(c *dbcore.Ctx, choice any) int {
	switch v := choice.(type) {
	case nil:
		return DbLoadDays(c)
	case int64:
		return int(v)
	}
	return DbAllDays(c)
}

// DshGenerate is generate_standalone_dashboard on the dashboard-build units:
// the page path, "" for Python's None, analytics.ErrDbFallback (wrapped) for a hand-off.
// arm runs where Python arms the self-heal of a hook run (after the throttle).
func DshGenerate(c *dbcore.Ctx, arm func()) (string, error) {
	if missing := c.Registry().Missing(); len(missing) > 0 {
		return "", fmt.Errorf("%w: not ported yet: %s", ErrDbFallback, strings.Join(missing, ", "))
	}
	var path string
	err := DbRecover(func() (err error) {
		path, err = dshGeneratePage(c, arm)
		return err
	})
	return path, err
}

func DshFallback(err error) error {
	if errors.Is(err, ErrDbFallback) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrDbFallback, err)
}

func dshGeneratePage(c *dbcore.Ctx, arm func()) (string, error) {
	DbResolveDays(c)
	if DbThrottled(c) {
		return c.DashboardPath, nil
	}
	if arm != nil {
		arm()
	}
	version, err := dbcore.Version(c)
	if err != nil {
		return "", DshFallback(err)
	}
	if DbOnDiskIsNewer(c.DashboardPath, version) {
		if !c.Quiet {
			DshPrint("  [Token Optimizer] Skipping dashboard write: the on-disk dashboard was written by a newer version than this build (v" + version + ").")
		}
		return c.DashboardPath, nil
	}
	c.PageOnly = true
	built, err := DbBuild(c, nil)
	if err != nil {
		return "", DshFallback(err)
	}
	if len(built.Failed) > 0 {
		return "", DshFallback(errors.New(DshFailures(built)))
	}
	html, err := DbRender(DbAssets(), built.Data)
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
	path, ok := DbWriteDashboard(c, html, version)
	if !ok {
		if !c.Quiet {
			DshPrint("  [Error] Failed to write dashboard to any path")
		}
		return "", nil
	}
	if !c.Quiet {
		DshPrint("  Dashboard: " + c.DashboardPath)
		DshPrint("  Local:  " + platform.FaAsURI(c.DashboardPath))
		DshPrint("  Remote: " + remote)
	}
	return path, nil
}

func DshFailures(built *DbBuilt) string {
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

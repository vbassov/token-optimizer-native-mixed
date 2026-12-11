//go:build windows

package sessionstart

// ss_dashboard_ensure_windows.go: daemon._ensure_dashboard_file, the first
// dashboard.html a daemon installer needs, built by the native generator.

import (
	"os"
	"path/filepath"
	"time"

	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// ssDmn2EnsureDashboardFile is _ensure_dashboard_file(to_stderr=True): false
// when there is still no page.
func ssDmn2EnsureDashboardFile(c *settings.SsCtx) bool {
	if ssDmn2DashboardExists(c) {
		return true
	}
	c.Warn("  Generating initial dashboard...\n")
	if err := ssDashGenerate(c); err != nil {
		c.Warn("[Token Optimizer] dashboard generation failed: " + err.Error() + "\n")
	}
	if ssDmn2DashboardExists(c) {
		return true
	}
	c.Warn(keepwarm.McCmdText(c.Plan.Root, "[Error] Could not generate dashboard. Run 'measure.py dashboard' first.\n"))
	return false
}

// ssDashGenerate is generate_standalone_dashboard(quiet=True) in this process:
// the persisted history window, and under a hook deadline a detached rebuild
// armed just before the deadline ends the process. A test replaces it.
var ssDashGenerate = func(c *settings.SsCtx) error {
	now, err := dbcore.DbClock(os.Getenv)
	if err != nil {
		return err
	}
	return analytics.DbRecover(func() error {
		d, err := dbcore.DbNewCtx(now)
		if err != nil {
			return err
		}
		if c.Plan.Root != "" {
			d.PluginRoot = c.Plan.Root
		}
		d.SnapshotDir = c.Snap
		d.TrendsDB = filepath.Join(c.Snap, "trends.db")
		d.DashboardPath = filepath.Join(c.Snap, ssDmn2DashboardName)
		prev := platform.PtPluginRoot
		platform.PtPluginRoot = d.PluginRoot // the reused collect ports read it
		defer func() { platform.PtPluginRoot = prev }()

		days := analytics.DshResolveChoice(d, nil)
		d.Days, d.Quiet = days, true
		var arm func()
		if c.Dl != nil {
			var timer *time.Timer
			defer func() {
				if timer != nil {
					timer.Stop()
				}
			}()
			arm = func() {
				wait := time.Duration(max(0, c.Dl.Remaining()-1) * float64(time.Second))
				timer = time.AfterFunc(wait, func() { hookmisc.DshSpawnSelfheal(d, days) })
			}
		}
		_, err = analytics.DshGenerate(d, arm)
		return err
	})
}

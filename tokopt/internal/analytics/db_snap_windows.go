//go:build windows

package analytics

// db_snap_windows.go: the snapshot card (unit "snapshot"). Mirrors the
// snapshot block of generate_standalone_dashboard
// (skills/token-optimizer/scripts/_measure/dashboard.py): measure_components,
// calculate_totals, get_session_baselines(5), detect_calibration_gap and
// detect_context_window. The measurement itself is the SessionStart port of
// audit._build_snapshot (ss_struct_measure_windows.go, ss_struct_mcp_windows.go,
// ss_struct_capture_windows.go: audit.py measure_components,
// count_mcp_tools_and_servers, _scan_plugin_skills_and_commands,
// _get_frontmatter_description_length, _detect_imports, calculate_totals,
// detect_calibration_gap; runtime.py get_session_baselines,
// find_projects_dir); the window is the quality scorer's
// (pt_quality_window.go: audit.detect_context_window).
//
// None of these calls sits in a try block of the generator: an exception
// they let escape aborts Python's build, so the unit hands off.
//
// Other units read components / totals / context_window from
// c.Result("snapshot") -> {"snapshot": {...}}.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "snapshot", Keys: []string{"snapshot"}, Build: dbSnapBuild})
}

func dbSnapBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	if c.PluginRoot == "" {
		pyx.PtQFail("db_snap_plugin_root_unknown") // _is_plugin_installed resolves measure.__file__
	}
	sc := &settings.SsCtx{In: map[string]any{}, Now: c.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	defer func() { dbSnapForwardWarnings(c, sc) }()

	var (
		comps     pyx.JsonObj
		baselines []any
	)
	if settings.SsStructCatch(func() {
		m := settings.NewSSStructM(sc)
		if m == nil {
			settings.SsStructRaiseNow("Path.cwd() raised")
		}
		comps = m.Measure()
		baselines = settings.SsStructSessionBaselines(m, 5)
	}) {
		pyx.PtQFail("db_snap_measure_raised")
	}
	totals := settings.SsStructTotals(comps)
	calibration := settings.SsStructCalibration(totals, baselines)
	window, source := quality.DetectContextWindow(c.Env)
	return pyx.JsonObj{{K: "snapshot", V: pyx.JsonObj{
		{K: "components", V: comps},
		{K: "totals", V: totals},
		{K: "session_baselines", V: baselines},
		{K: "calibration", V: calibration},
		{K: "context_window", V: window},
		{K: "context_source", V: source},
	}}}, nil
}

// dbSnapForwardWarnings hands what the measurement wrote to sys.stderr (the
// find_projects_dir mtime-guess warning) to the build's stderr.
func dbSnapForwardWarnings(c *dbcore.DbCtx, sc *settings.SsCtx) {
	if c.Warn == nil {
		return
	}
	for _, line := range strings.Split(strings.TrimRight(sc.Err.String(), "\n"), "\n") {
		if line != "" {
			c.Warn(line)
		}
	}
}

package analytics

// db_cli.go: `tokopt dashboard-build`.
//
//	tokopt dashboard-build [--quiet] [--force] [--days N]
//	    writes the page, like `measure.py dashboard`. Exit 75: not (fully)
//	    ported here, the caller runs the Python build.
//	tokopt dashboard-build --out DIR [--days N]
//	    A/B mode: writes DIR/data.json (the keys the registered units deliver)
//	    and DIR/units.json; no page is written.

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const dbExitFallback = 75

func RunDashboardBuild(args []string) int {
	fl := flag.NewFlagSet("dashboard-build", flag.ContinueOnError)
	out := fl.String("out", "", "write data.json and units.json here instead of the page")
	days := fl.Int("days", 0, "history window (default: the persisted one)")
	quiet := fl.Bool("quiet", false, "")
	force := fl.Bool("force", false, "ignore the 60 s throttle")
	if err := fl.Parse(args); err != nil || fl.NArg() != 0 || *days < 0 {
		return 2
	}
	now, err := dbcore.DbClock(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dashboard-build:", err)
		return 2
	}
	var c *dbcore.DbCtx
	if err := DbRecover(func() (err error) {
		c, err = dbcore.DbNewCtx(now)
		return err
	}); err != nil {
		fmt.Fprintln(os.Stderr, "dashboard-build:", err)
		return dbExitFallback
	}
	c.Days, c.Quiet, c.Force = *days, *quiet, *force
	platform.PtPluginRoot = c.PluginRoot // the reused hook and collect ports read it (prices.json, plugin files)
	if *out != "" {
		if err := dbDump(c, *out); err != nil {
			fmt.Fprintln(os.Stderr, "dashboard-build:", err)
			return 1
		}
		return 0
	}
	path, err := dbGenerate(c)
	switch {
	case errors.Is(err, ErrDbFallback):
		fmt.Fprintln(os.Stderr, "dashboard-build:", err)
		return dbExitFallback
	case err != nil:
		fmt.Fprintln(os.Stderr, "dashboard-build:", err)
		return 1
	}
	if !*quiet {
		fmt.Println("  Dashboard:", path)
	}
	return 0
}

// dbDump is the A/B mode (the Python-era harness hook_equivalence_dashboard.py,
// in git history: `git show a4a4ad61^:native/tests/hook_equivalence_dashboard.py`).
func dbDump(c *dbcore.DbCtx, dir string) error {
	built, err := DbBuild(c, nil)
	if err != nil {
		return err
	}
	var data, report string
	if err := DbRecover(func() error {
		data = pyx.JsonDumps(built.Data, true, false)
		units, failed := map[string]any{}, map[string]any{}
		for id, keys := range built.Units {
			units[id] = keys
		}
		for id, why := range built.Failed {
			failed[id] = why
		}
		report = pyx.JsonDumps(pyx.JsonObj{{K: "units", V: units}, {K: "failed", V: failed}}, true, true)
		return nil
	}); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "data.json"), []byte(data), 0o666); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "units.json"), []byte(report), 0o666)
}

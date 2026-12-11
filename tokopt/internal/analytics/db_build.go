package main

// db_build.go: generate_standalone_dashboard. Runs the registered units,
// assembles the data model, renders and writes the page. While a model path has
// no unit the page is NOT written: the caller runs the Python build.

import (
	"errors"
	"fmt"
	"os"
	"runtime/pprof"
	"slices"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// errDbFallback marks a build Python has to do instead.
var errDbFallback = errors.New("dashboard: Python has to build")

type dbBuilt struct {
	Data   pyx.JsonObj
	Units  map[string][]string // unit id -> model paths it delivered
	Failed map[string]string   // unit id -> reason
}

// dbCallOrder is the order generate_standalone_dashboard calls the producers.
// It matters: trends upgrades and backfills trends.db, and the later sections
// read the upgraded rows. Keys not listed are computed last.
var dbCallOrder = []string{
	"snapshot", "trends", "health", "plan", "coach", "quality", "hooks", "manage", "session_turns",
	"ttl_period_summary", "memory_review", "savings", "cache_health", "runway",
}

// buildOrder lists the units by the earliest producer call they stand for.
func buildOrder(r *dbcore.DbRegistry) []string {
	rank := func(id string) int {
		best := len(dbCallOrder)
		for _, key := range r.Units[id].Keys {
			top, _, _ := strings.Cut(key, ".")
			if i := slices.Index(dbCallOrder, top); i >= 0 {
				best = min(best, i)
			}
		}
		return best
	}
	ids := r.Ids()
	slices.SortStableFunc(ids, func(a, b string) int { return rank(a) - rank(b) })
	return ids
}

// dbBuild runs the units (all of them, or `only` and their dependencies) and
// assembles whatever succeeded.
func dbBuild(c *dbcore.DbCtx, only []string) (*dbBuilt, error) {
	defer c.Close()
	root := transcript.CacheRoot(c.SnapshotDir)
	if ledger.DbBuildFileCache == nil {
		fc := dbOpenFileCache(root)
		ledger.DbBuildFileCache = fc
		defer func() { ledger.DbBuildFileCache = nil; dbFileCacheClose(fc) }()
	}
	// The build is never a hook: it can spend the seconds that deleting the
	// old file-per-entry caches and the old cache folder takes (in the
	// background, resumed next time when the process ends first).
	transcript.LegacyCacheOnce.Do(func() {
		go func() {
			transcript.RemoveLegacyCacheDirs(root)
			if c.SnapshotDir != "" {
				transcript.CacheRemoveLegacy(c.SnapshotDir, time.Now())
			}
		}()
	})
	// The compute cache's migration from the old layout and its maintenance
	// (size cap, rows of deleted transcripts, free pages) run here, never in a
	// hook.
	if start := time.Now(); transcript.ComputeMigrateOld(root) > 0 &&
		os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_TIMING") == "1" {
		fmt.Fprintf(os.Stderr, "timing compute-cache-migrate %.2fs\n", time.Since(start).Seconds())
	}
	defer func() {
		start := time.Now()
		transcript.ComputeCacheMaintain()
		if os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_TIMING") == "1" {
			fmt.Fprintf(os.Stderr, "timing compute-cache-maintain %.2fs\n", time.Since(start).Seconds())
		}
	}()
	if p := os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_CPUPROFILE"); p != "" {
		if f, err := os.Create(p); err == nil && pprof.StartCPUProfile(f) == nil {
			defer func() { pprof.StopCPUProfile(); f.Close() }()
		}
	}
	ids := only
	if len(ids) == 0 {
		ids = buildOrder(c.Registry())
	}
	if err := dbRecover(func() error { dbResolveDays(c); return nil }); err != nil {
		return nil, err
	}
	built := &dbBuilt{Units: map[string][]string{}, Failed: map[string]string{}}
	parts := map[string]any{}
	for _, id := range ids {
		r := c.Run(id)
		if r.Err != nil {
			built.Failed[id] = r.Err.Error()
			continue
		}
		for _, kv := range r.Out {
			parts[kv.K] = dbcore.DbCopy(kv.V)
		}
		built.Units[id] = append([]string{}, c.Registry().Units[id].Keys...)
	}
	if err := dbRecover(func() (err error) {
		built.Data, err = dbcore.DbAssemble(c, parts)
		return err
	}); err != nil {
		return nil, err
	}
	for _, k := range dbcore.DbFoundationKeys {
		if _, ok := dbcore.DbGet(built.Data, k); ok {
			built.Units[dbcore.DbFoundationID] = append(built.Units[dbcore.DbFoundationID], k)
		}
	}
	return built, nil
}

// dbRecover turns a pyx.PtQFail (or a crash) into an error.
func dbRecover(fn func() error) (err error) {
	defer func() {
		switch p := recover().(type) {
		case nil:
		case pyx.PtQUnsure:
			err = fmt.Errorf("%w: %s", errDbFallback, p.Why)
		default:
			err = fmt.Errorf("%w: panic: %v", errDbFallback, p)
		}
	}()
	return fn()
}

// dbGenerate returns the page path. errDbFallback (wrapped) asks for the Python
// build; any other error means no page, as Python's None.
func dbGenerate(c *dbcore.DbCtx) (string, error) {
	if missing := c.Registry().Missing(); len(missing) > 0 {
		return "", fmt.Errorf("%w: not ported yet: %s", errDbFallback, strings.Join(missing, ", "))
	}
	var path string
	err := dbRecover(func() (err error) {
		path, err = dbGeneratePage(c)
		return err
	})
	return path, err
}

// dbResolveDays is `if days is None`.
func dbResolveDays(c *dbcore.DbCtx) {
	if c.Days == 0 {
		c.Days = dbLoadDays(c)
	}
}

func dbGeneratePage(c *dbcore.DbCtx) (string, error) {
	dbResolveDays(c)
	if dbThrottled(c) {
		return c.DashboardPath, nil
	}
	version, err := dbcore.DbVersion(c)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errDbFallback, err)
	}
	if dbOnDiskIsNewer(c.DashboardPath, version) {
		if !c.Quiet {
			fmt.Printf("  [Token Optimizer] Skipping dashboard write: the on-disk dashboard was written by a newer version than this build (v%s).\n", version)
		}
		return c.DashboardPath, nil
	}
	built, err := dbBuild(c, nil)
	if err != nil {
		return "", err
	}
	if len(built.Failed) > 0 {
		reasons := make([]string, 0, len(built.Failed))
		for _, why := range built.Failed {
			reasons = append(reasons, why)
		}
		slices.Sort(reasons)
		return "", fmt.Errorf("%w: %s", errDbFallback, strings.Join(reasons, "; "))
	}
	html, err := dbRender(dbAssets(), built.Data)
	if err != nil {
		return "", err
	}
	if c.Expired() {
		return "", errors.New("dashboard: hook budget spent before the write")
	}
	path, ok := dbWriteDashboard(c, html, version)
	if !ok {
		return "", errors.New("dashboard: failed to write to any path")
	}
	return path, nil
}

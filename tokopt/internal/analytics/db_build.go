package analytics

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

// ErrDbFallback marks a build Python has to do instead.
var ErrDbFallback = errors.New("dashboard: Python has to build")

type DbBuilt struct {
	Data   pyx.Dict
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

// BuildOrder lists the units by the earliest producer call they stand for.
func BuildOrder(r *dbcore.Registry) []string {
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

// DbBuild runs the units (all of them, or `only` and their dependencies) and
// assembles whatever succeeded.
func DbBuild(c *dbcore.Ctx, only []string) (*DbBuilt, error) {
	defer c.Close()
	root := transcript.CacheRoot(c.SnapshotDir)
	if ledger.DbBuildFileCache == nil {
		fc := DbOpenFileCache(root)
		ledger.DbBuildFileCache = fc
		defer func() { ledger.DbBuildFileCache = nil; DbFileCacheClose(fc) }()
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
	// The build's stores share short transactions (committed before the
	// maintenance above runs).
	defer transcript.ComputeCacheBatch()()
	if p := os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_CPUPROFILE"); p != "" {
		if f, err := os.Create(p); err == nil && pprof.StartCPUProfile(f) == nil {
			defer func() { pprof.StopCPUProfile(); f.Close() }()
		}
	}
	ids := only
	if len(ids) == 0 {
		ids = BuildOrder(c.Registry())
	}
	if err := DbRecover(func() error { DbResolveDays(c); return nil }); err != nil {
		return nil, err
	}
	built := &DbBuilt{Units: map[string][]string{}, Failed: map[string]string{}}
	parts := map[string]any{}
	for _, id := range ids {
		if c.PageOnly && (id == "small-memory" || id == "small-ttl") {
			continue
		}
		r := c.Run(id)
		if r.Err != nil {
			built.Failed[id] = r.Err.Error()
			continue
		}
		for _, kv := range r.Out {
			parts[kv.K] = dbcore.Copy(kv.V)
		}
		built.Units[id] = append([]string{}, c.Registry().Units[id].Keys...)
	}
	if err := DbRecover(func() (err error) {
		built.Data, err = dbcore.Assemble(c, parts)
		return err
	}); err != nil {
		return nil, err
	}
	for _, k := range dbcore.FoundationKeys {
		if _, ok := dbcore.DbGet(built.Data, k); ok {
			built.Units[dbcore.FoundationID] = append(built.Units[dbcore.FoundationID], k)
		}
	}
	return built, nil
}

// DbRecover turns a pyx.Fail (or a crash) into an error.
func DbRecover(fn func() error) (err error) {
	defer func() {
		switch p := recover().(type) {
		case nil:
		case pyx.Unsure:
			err = fmt.Errorf("%w: %s", ErrDbFallback, p.Why)
		default:
			err = fmt.Errorf("%w: panic: %v", ErrDbFallback, p)
		}
	}()
	return fn()
}

// dbGenerate returns the page path. ErrDbFallback (wrapped) asks for the Python
// build; any other error means no page, as Python's None.
func dbGenerate(c *dbcore.Ctx) (string, error) {
	if missing := c.Registry().Missing(); len(missing) > 0 {
		return "", fmt.Errorf("%w: not ported yet: %s", ErrDbFallback, strings.Join(missing, ", "))
	}
	var path string
	err := DbRecover(func() (err error) {
		path, err = dbGeneratePage(c)
		return err
	})
	return path, err
}

// DbResolveDays is `if days is None`.
func DbResolveDays(c *dbcore.Ctx) {
	if c.Days == 0 {
		c.Days = DbLoadDays(c)
	}
}

func dbGeneratePage(c *dbcore.Ctx) (string, error) {
	DbResolveDays(c)
	if DbThrottled(c) {
		return c.DashboardPath, nil
	}
	version, err := dbcore.Version(c)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDbFallback, err)
	}
	if DbOnDiskIsNewer(c.DashboardPath, version) {
		if !c.Quiet {
			fmt.Printf("  [Token Optimizer] Skipping dashboard write: the on-disk dashboard was written by a newer version than this build (v%s).\n", version)
		}
		return c.DashboardPath, nil
	}
	c.PageOnly = true
	built, err := DbBuild(c, nil)
	if err != nil {
		return "", err
	}
	if len(built.Failed) > 0 {
		reasons := make([]string, 0, len(built.Failed))
		for _, why := range built.Failed {
			reasons = append(reasons, why)
		}
		slices.Sort(reasons)
		return "", fmt.Errorf("%w: %s", ErrDbFallback, strings.Join(reasons, "; "))
	}
	html, err := DbRender(DbAssets(), built.Data)
	if err != nil {
		return "", err
	}
	if c.Expired() {
		return "", errors.New("dashboard: hook budget spent before the write")
	}
	path, ok := DbWriteDashboard(c, html, version)
	if !ok {
		return "", errors.New("dashboard: failed to write to any path")
	}
	return path, nil
}

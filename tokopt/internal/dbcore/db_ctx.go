package dbcore

// db_ctx.go: what a dashboard unit may read(paths, clock, environment,
// trends.db, other units' results). Units never call os.Getenv or time.Now:
// the A/B harness and the tests pin both.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type Ctx struct {
	PageOnly                     bool // Skip legacy report-only work when rendering HTML.
	Home, ClaudeDir, SnapshotDir string
	RuntimeDir                   string // measure.RUNTIME_DIR (Claude Code: the claude dir)
	PluginData                   string // "" = None
	PluginRoot                   string // the installed plugin (version, assets); "" = unknown
	TrendsDB, DashboardPath      string

	Env      *platform.Env
	Now      func() time.Time
	Loc      *time.Location // Python's "local" zone
	Days     int            // history window; 0 until the build resolves it (dashboard-history.json)
	SavDays  int64          // days of _dashboard_savings_data; 0 = 30 (pilot-report asks for less)
	Quiet    bool
	Force    bool
	Deadline time.Time // zero = no hook budget
	Getenv   func(string) string
	Warn     func(string) // print(..., file=sys.stderr)

	reg       *Registry
	results   map[string]*dbResult
	building  map[string]bool
	depth     int            // nesting of run(), for TOKEN_OPTIMIZER_DASHBOARD_TIMING
	MemoStore map[string]any `json:"-"`
	db        *platform.SQLDB
}

// savDays is the days _dashboard_savings_data passes down (30 in the dashboard build).
func (c *Ctx) SavingsDays() int64 {
	if c.SavDays > 0 {
		return c.SavDays
	}
	return 30
}

type dbResult struct {
	Out pyx.Dict `json:"-"`
	Err error    `json:"-"`
}

// NewCtx resolves the paths of this process the way measure.py does at import.
func NewCtx(now func() time.Time) (*Ctx, error) {
	env, ok := quality.PtQualityEnvLive(now())
	if !ok {
		return nil, errors.New("db_ctx: remote host or unresolvable claude dir")
	}
	home, ok := platform.UserHome()
	if !ok {
		return nil, errors.New("db_ctx: no home directory")
	}
	snap, ok := platform.SnapshotDir()
	if !ok {
		return nil, errors.New("db_ctx: snapshot dir")
	}
	pluginData, ok := platform.PluginDataDir()
	if !ok {
		return nil, errors.New("db_ctx: plugin data dir")
	}
	// CLAUDE_PLUGIN_ROOT wins when set; without it (the scheduled task, a
	// command run by hand) the plugin tree the binary lives in, as the other
	// commands find it.
	root := ""
	if v := pyx.StripSpace(os.Getenv("CLAUDE_PLUGIN_ROOT")); v != "" {
		if r, ok := platform.PathOverride(v); ok {
			root = r
		}
	} else {
		root = platform.ExFindPluginRoot()
	}
	return &Ctx{
		Home:          home,
		ClaudeDir:     env.ClaudeDir,
		SnapshotDir:   snap,
		RuntimeDir:    env.ClaudeDir,
		PluginData:    pluginData,
		PluginRoot:    root,
		TrendsDB:      filepath.Join(snap, "trends.db"),
		DashboardPath: filepath.Join(snap, "dashboard.html"),
		Env:           env,
		Now:           now,
		Loc:           time.Local,
		Getenv:        os.Getenv,
		Warn:          func(s string) { fmt.Fprintln(os.Stderr, s) },
	}, nil
}

func (c *Ctx) Registry() *Registry {
	if c.reg == nil {
		c.reg = dbUnits
	}
	return c.reg
}

// DB is trends.db, read-only, opened once per build. The build never creates it.
func (c *Ctx) DB() (*platform.SQLDB, error) {
	if c.db != nil {
		return c.db, nil
	}
	// _SQLITE_BUSY_TIMEOUT of the Python readers is 5 s.
	db, ok := platform.SQLConnectRO(c.TrendsDB, 5*time.Second)
	if !ok {
		return nil, errors.New("trends.db is missing or unreadable")
	}
	// A read-only connection: session_activity is read from one table copy
	// (store.ColEnsureActivityView).
	db.Activity.Materialize = true
	c.db = db
	return db, nil
}

func (c *Ctx) Close() {
	c.db.Close()
	c.db = nil
}

// Result is another unit's output (built once, copied on every read). A dependency
// must be listed in the caller's Deps.
func (c *Ctx) Result(id string) (any, error) {
	r := c.Run(id)
	if r.Err != nil {
		return nil, r.Err
	}
	return Copy(r.Out), nil
}

// run builds a unit once. A pyx.Fail (or any other panic) inside it becomes the
// unit's error: the caller then falls back to the Python build.
func (c *Ctx) Run(id string) *dbResult {
	if r, ok := c.results[id]; ok {
		return r
	}
	if c.results == nil {
		c.results, c.building = map[string]*dbResult{}, map[string]bool{}
	}
	u, known := c.Registry().Units[id]
	switch {
	case !known:
		return &dbResult{Err: fmt.Errorf("db_%s: unit not ported", id)}
	case c.building[id]:
		return &dbResult{Err: fmt.Errorf("db_%s: dependency cycle", id)}
	}
	c.building[id] = true
	defer delete(c.building, id)
	if os.Getenv("TOKEN_OPTIMIZER_DASHBOARD_TIMING") == "1" {
		start := time.Now()
		c.depth++
		defer func() {
			c.depth--
			fmt.Fprintf(os.Stderr, "timing %s%s %.2fs\n", strings.Repeat("  ", c.depth), id, time.Since(start).Seconds())
		}()
	}
	r := &dbResult{}
	func() {
		defer func() {
			switch p := recover().(type) {
			case nil:
			case pyx.Unsure:
				r.Err = fmt.Errorf("db_%s: %s", id, p.Why)
			default:
				r.Err = fmt.Errorf("db_%s: panic: %v", id, p)
			}
		}()
		if c.Expired() {
			r.Err = fmt.Errorf("db_%s: hook budget spent", id)
			return
		}
		r.Out, r.Err = u.Build(c)
		if r.Err == nil {
			r.Err = dbCheckOutput(u, r.Out)
		}
	}()
	c.results[id] = r
	return r
}

func dbCheckOutput(u Unit, out pyx.Dict) error {
	seen := map[string]bool{}
	for _, kv := range out {
		if !InList(u.Keys, kv.K) || seen[kv.K] {
			return fmt.Errorf("db_%s: unexpected or repeated output %q", u.ID, kv.K)
		}
		seen[kv.K] = true
	}
	for _, k := range u.Keys {
		if !seen[k] && !strings.HasPrefix(k, "savings.") {
			return fmt.Errorf("db_%s: output %q missing", u.ID, k)
		}
	}
	return nil
}

// Memo is savings.build_memo: one computation per build, a private copy per caller.
func (c *Ctx) Memo(key string, fn func() any) any {
	v, ok := c.MemoStore[key]
	if !ok {
		v = fn()
		if c.MemoStore == nil {
			c.MemoStore = map[string]any{}
		}
		c.MemoStore[key] = v
	}
	return Copy(v)
}

// Flag is _read_config_flag(key, default).
func (c *Ctx) Flag(key string, def any) any { return quality.ReadConfigFlag(c.Env, key, def) }

// DisplayPath is _display_path: the home directory prefix becomes "~".
func (c *Ctx) DisplayPath(p string) string {
	switch {
	case p == c.Home:
		return "~"
	case strings.HasPrefix(p, c.Home+string(os.PathSeparator)):
		return "~" + p[len(c.Home):]
	}
	return p
}

// Expired reports that the hook budget is spent: stop without writing.
func (c *Ctx) Expired() bool { return !c.Deadline.IsZero() && !c.Now().Before(c.Deadline) }

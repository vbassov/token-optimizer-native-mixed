package store

import (
	"io"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

// ColHandoff is the panic value of ColFail.
type ColHandoff struct{ Why string }

// ColFail abandons the native run; Python's `measure.py collect` takes over.
func ColFail(why string) {
	pyx.AvWhy = why
	panic(ColHandoff{why})
}

// ColDBError is raised by steps for a database error Python would let
// propagate (an uncaught sqlite3.Error). A locked/busy one ends the run
// quietly like _dispatch_collect; any other hands off, so Python raises it.
type ColDBError struct{ Err error }

func ColDBFail(err error) { panic(ColDBError{err}) }

// ColEnv is everything collect reads besides the transcripts and the DB.
type ColEnv struct {
	*platform.Env // lookup (os.environ), claudeDir (measure.CLAUDE_DIR), now

	Home       string // measure.HOME (the user's home directory)
	SnapDir    string // measure.SNAPSHOT_DIR
	TrendsPath string // measure.TRENDS_DB
	CacheRoot  string // native_index._cache_root(): projections and compute caches

	Days    int    // --days (default 90)
	Quiet   bool   // --quiet / -q
	Rebuild bool   // --rebuild
	Drain   string // "" hook path, "inline", "full" (_collect_drain_mode)
	Worker  bool   // --worker: the session-end flush worker calls collect_sessions directly (no spool drain, no 20 s deadline)

	Out  io.Writer       // stdout (nothing is written when Quiet)
	Warn func(string)    // stderr diagnostics
	DB   *platform.SqlDB // the open trends.db connection once ColStepInit has run
	T0   time.Time       `json:"-"` // monotonic origin for time.monotonic()

	// Test hooks: unit tests replace what would spawn or touch the real machine.
	Spawn func(argv []string, env []string) bool

	// colCtdSessionPath's glob fallback, memoized for the run: the project
	// folders holding each lower-cased file name, and per session name the
	// transcript found ("" = none).
	CtdProjIndex map[string][]string `json:"-"`
	CtdGlobMemo  map[string]string   `json:"-"`
}

// getenv is os.environ.get(key).
func (e *ColEnv) LookupEnv(key string) (string, bool) {
	if e.Lookup == nil {
		return "", false
	}
	return e.Lookup(key)
}

func (e *ColEnv) Warning(s string) {
	if e.Warn != nil {
		e.Warn(s)
	}
}

// ColCacheRoot is the cache folder of the snapshot dir (cache_root_windows.go).
func ColCacheRoot(e *ColEnv) string { return transcript.CacheRoot(e.SnapDir) }

// P1: _init_trends_db() -> the connection (WAL, schema, every migration done).
var ColStepInit = func(e *ColEnv) *platform.SqlDB { ColFail("unported_init_trends_db"); return nil }

// P3: _rebuild_aggregate_tables(conn) (no commit inside).
var ColStepAggregates = func(e *ColEnv) { ColFail("unported_rebuild_aggregate_tables") }

package platform

// env.go: Env, the process environment a hook or command runs with (lookup,
// Claude dir, clock, cwd), and the context-window record read from the
// quality cache.

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Env is what the scorer reads besides quality_data: the process
// environment and the files measure.py resolves at import.
type Env struct {
	Lookup    func(string) (string, bool) `json:"-"` // os.environ.get
	ClaudeDir string                      `json:"-"` // measure.CLAUDE_DIR (runtime_env.claude_home())
	CacheDir  string                      `json:"-"` // measure.QUALITY_CACHE_DIR (local host: CLAUDE_DIR/token-optimizer)
	TrendsDB  func() (string, bool)       `json:"-"` // measure.TRENDS_DB (SNAPSHOT_DIR/trends.db); ok=false: unresolvable
	Cwd       string                      `json:"-"` // Path.cwd() ("" when it raises)
	Now       time.Time                   `json:"-"` // time.time()

	CtxWin    *CtxWindow `json:"-"` // detect_context_window's module cache
	CtxWinSrc string     `json:"-"`

	RedactStatus func() `json:"-"` // the first redaction of the process writes redact-patterns-status.json (nil: nothing to do)
	// ScanUntil ends a transcript scan of the quality score that is still running
	// at that time (zero: no limit). Only a hook the user waits for sets it.
	ScanUntil time.Time `json:"-"`

	SkipRedactGuard bool `json:"-"` // tests: do not look at the real custom-redaction files
}

type CtxWindow struct {
	Size int64 `json:"-"`
}

// ScanStopped reports that the time of a bounded transcript scan is over.
func (e *Env) ScanStopped() bool {
	return !e.ScanUntil.IsZero() && time.Now().After(e.ScanUntil)
}

// Getenv is os.environ.get(key). Windows hands Go UTF-16 with lone surrogates
// as U+FFFD where Python keeps the surrogate: such a value is refused.
func (e *Env) Getenv(key string) (string, bool) {
	v, ok := e.Lookup(key)
	if ok && strings.ContainsRune(v, utf8.RuneError) {
		pyx.Fail("environment value with U+FFFD")
	}
	return v, ok
}

// ReadJSONQuiet is ReadJSONOrSkip without the hand-off: a file over
// JSONFileMax or JSON this port cannot judge comes back in State, for a
// caller that only peeks and lets the real read decide.
func ReadJSONQuiet(path string, sig bool) jsonFile {
	return ReadJSONFile(path, JSONFileOpts{MaxBytes: JSONFileMax, stripBOM: sig, shared: true})
}

// ReadJSONOrSkip is open(path, encoding="utf-8" or "utf-8-sig") + json.load
// (ReadJSONFile, fsx_json.go, through a shared-delete handle that never
// blocks a writer's replace); a file over JSONFileMax or JSON this port
// cannot judge is skipped.
func ReadJSONOrSkip(path string, sig bool) jsonFile {
	f := ReadJSONQuiet(path, sig)
	switch f.State {
	case jsonFileTooBig:
		pyx.Fail("JSON file too large")
	case JsonFileUnsure:
		pyx.Fail("JSON this port cannot judge")
	}
	return f
}

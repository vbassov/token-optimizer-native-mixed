//go:build windows

package desktop

// dk_mod_windows.go: `tokopt mod-action`, the port of `measure.py mod-action`
// (_measure/mod_action_booking.main / record and mod_action_diagnostics.log).
// One JSON event on stdin is booked: keep-warm spend rows (warm,
// warm-prepare, warm-cancel, warm-unproved: dk_mod_warm_windows.go with the
// ledger / lock helpers of dk_mod_kw_windows.go), a verified manual
// compaction (clean, clean-first: dk_mod_clean_windows.go) or a Start fresh
// estimate (fresh: dk_mod_fresh_windows.go). The result is printed as compact
// JSON; exit 0 when it is ok, else 1.
//
// Exit 75 (keepwarm.DmExitHandoff) before anything is printed or written where this
// port cannot be sure to match Python: bytes that are not UTF-8 or lone
// surrogates inside an event string, very deep JSON, a trends.db the native
// _init_trends_db cannot create or migrate, and the value shapes named at the
// pyx.Fail calls. An auto warm-prepare runs
// keepwarm_auto.decide (dk_kw_policy_windows.go). Python exceptions inside
// record() are dbcore.DkModExc panics, caught where Python's `except Exception` is.

import (
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dkModMaxChars      = 65536                   // read(65537): more is "receipt too large"
	dkModStdinLimit    = 4*(dkModMaxChars+1) + 2 // enough bytes to tell
	dkModLogMax        = 65536                   // mod_action_diagnostics.MAX_BYTES
	dkModMaxTranscript = 128 * 1024 * 1024       // the 128 MiB transcript bound
	dkModSource        = "claude-code-mod"
)

var dkModIDRe = pyx.LazyRe(`^[A-Za-z0-9._-]{1,128}$`)

// dkModUsageKeys is mod_action_booking._USAGE.
var dkModUsageKeys = [4]string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"}

// dkModCatch is `except Exception as exc: return {'ok': False, 'reason':
// 'receipt-unavailable', 'exception_class': type(exc).__name__}` (deferred).
func dkModCatch(res *pyx.Dict) {
	if r := recover(); r != nil {
		x, ok := r.(dbcore.DkModExc)
		if !ok {
			panic(r)
		}
		*res = pyx.Dict{{K: "ok", V: false}, {K: "reason", V: "receipt-unavailable"}, {K: "exception_class", V: x.Class}}
	}
}

func dkModFail(reason string) pyx.Dict {
	return pyx.Dict{{K: "ok", V: false}, {K: "reason", V: reason}}
}

func RunModAction(args []string) (code int) {
	if settings.ContainsStr(args, "--selftest") {
		return cmdmisc.UcModSelftest()
	}
	defer func() {
		if r := recover(); r != nil {
			code = keepwarm.AvNoPort(keepwarm.McPanicWhy(r)) // every hand-off panic, and anything unexpected
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, dkModStdinLimit))
	if err != nil {
		return keepwarm.AvNoPort("stdin that does not read (" + err.Error() + ")")
	}
	e, ok := keepwarm.NewColEnvLive(time.Now())
	if !ok {
		return keepwarm.AvNoPort(keepwarm.McEnvWhy())
	}
	c := &keepwarm.DkModCtx{E: e, Snap: e.SnapDir}

	var event any
	var result pyx.Dict
	var diag pyx.Dict // the diagnostic event's log line
	tooLarge := len(raw) >= dkModStdinLimit
	// Bytes that are not UTF-8 are one character each in Python (UTF-8 mode
	// reads stdin with surrogateescape) and one U+FFFD each here, so the size
	// check and a JSON syntax error come out the same. Only a document that
	// parses keeps them, as lone surrogates inside a string: not reproduced.
	notUTF8 := !tooLarge && !utf8.Valid(raw)
	text := keepwarm.DkModUniversal(string(raw)) // text-mode stdin: universal newlines
	if tooLarge || utf8.RuneCountInString(text) > dkModMaxChars {
		result = dkModFail("invalid-receipt")
	} else {
		// quality.ColTSLoads: an int over 4300 digits is the ValueError main() catches.
		v, jerr := quality.ColTSLoads(text)
		switch {
		case notUTF8 && jerr != pyx.ErrPyJSONDecode:
			return keepwarm.AvNoPort("stdin bytes that are not UTF-8 inside a JSON string (Python keeps them as surrogate escapes)")
		case jerr == pyx.ErrPyJSONUnsure:
			return keepwarm.AvNoPort("event JSON nested deeper than this port reads")
		case jerr == nil && quality.ColTSHasSurrogate(v):
			return keepwarm.AvNoPort("a lone surrogate escape in the event (kept as a surrogate in a Python str)")
		case jerr != nil:
			result = dkModFail("invalid-receipt")
		default:
			event = v
			if o, isD := v.(pyx.Dict); isD && keepwarm.DkModStrIs(pyx.DictGetOr(o, "action", nil), "diagnostic") {
				reason := pyx.DictGetOr(o, "reason", "failed")
				switch reason.(type) {
				case []any, pyx.Dict:
					pyx.Fail("a diagnostic reason that is a list or dict (str() is its repr)")
				}
				diag = pyx.Dict{{K: "action", V: "fork"}, {K: "reason", V: keepwarm.DkModHead(pyx.Str(reason), 200)}}
				result = pyx.Dict{{K: "ok", V: true}}
			} else {
				result = record(c, v)
			}
		}
	}
	okV := pyx.DictGetOr(result, "ok", nil)
	var b strings.Builder
	codemap.DumpsCompact(&b, result)
	b.WriteString("\n")
	if diag != nil {
		dkModCtxLog(c, diag)
	}
	if okV != true || keepwarm.DkModStrIs(pyx.DictGetOr(result, "reason", nil), "receipt-unavailable") {
		var action any
		if o, isD := event.(pyx.Dict); isD {
			action = pyx.DictGetOr(o, "action", nil)
		}
		dkModCtxLog(c, append(pyx.Dict{{K: "action", V: action}}, result...))
	}
	_, _ = io.WriteString(platform.TextStdout(os.Stdout), b.String())
	if okV == true {
		return 0
	}
	return 1
}

// log is mod_action_diagnostics.log(SNAPSHOT_DIR, details): OSError is
// swallowed; past MAX_BYTES the file restarts with this line.
func dkModCtxLog(c *keepwarm.DkModCtx, details pyx.Dict) {
	if os.MkdirAll(c.Snap, 0o777) != nil {
		return
	}
	var b strings.Builder
	codemap.DumpsCompact(&b, append(pyx.Dict{{K: "timestamp", V: platform.Now()}}, details...))
	line := b.String()
	path := filepath.Join(c.Snap, "mod-actions.log")
	platform.RotateLog(path, platform.PtLogCapDiagnostic)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return
	}
	if st.Size()+int64(len(line)+1) > dkModLogMax {
		_ = f.Close()
		g, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			return
		}
		_, _ = g.WriteString(line + "\r\n")
		_ = g.Close()
		return
	}
	_, _ = f.WriteString(line + "\r\n")
	_ = f.Close()
}

// record is mod_action_booking.record(facade, event).
func record(c *keepwarm.DkModCtx, event any) (res pyx.Dict) {
	o, isD := event.(pyx.Dict)
	var action any
	if isD {
		action = pyx.DictGetOr(o, "action", nil)
	}
	if isD && keepwarm.DkModStrIs(action, "fresh") {
		return fresh(c, o)
	}
	if isD && (keepwarm.DkModStrIs(action, "clean") || keepwarm.DkModStrIs(action, "clean-first")) {
		return clean(c, o)
	}
	defer dkModCatch(&res)
	act, _ := action.(string)
	if !isD || (act != "warm" && act != "warm-prepare" && act != "warm-cancel" && act != "warm-unproved") {
		return dkModFail("unsupported-action")
	}
	for _, k := range []string{"auto", "proof"} {
		if v, has := pyx.DictGet(o, k); has {
			if _, isB := v.(bool); !isB {
				return dkModFail("invalid-auto-proof")
			}
		}
	}
	sid, ident, when := dkModIdentity(o)
	switch act {
	case "warm-unproved":
		return warmUnproved(c, sid, ident, when)
	case "warm-prepare":
		return warmPrepare(c, o, sid, ident, when)
	case "warm-cancel":
		return warmCancel(c, o, sid, ident, when)
	}
	return warmBook(c, o, sid, ident, when)
}

// dkModIdentity is mod_action_booking._identity(event).
func dkModIdentity(o pyx.Dict) (string, string, float64) {
	sid, ok1 := dkModID(pyx.DictGetOr(o, "session_id", nil))
	ident, ok2 := dkModID(pyx.DictGetOr(o, "action_id", nil))
	if !ok1 || !ok2 {
		keepwarm.DkModRaise("ValueError")
	}
	tv, has := pyx.DictGet(o, "timestamp")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	when := keepwarm.DkModFloat(tv)
	if !keepwarm.DkModFinite64(when) || when <= 0 {
		keepwarm.DkModRaise("ValueError")
	}
	return sid, ident, when
}

// dkModFlags is {key: event[key] for key in ('auto', 'proof') if key in event}.
func dkModFlags(o pyx.Dict) pyx.Dict {
	var out pyx.Dict
	for _, k := range []string{"auto", "proof"} {
		if v, has := pyx.DictGet(o, k); has {
			out = append(out, pyx.DictItem{K: k, V: v})
		}
	}
	return out
}

// ---- trends.db and pricing ------------------------------------------------------

// ensureReady is _init_trends_db(): a missing or older trends.db is created
// or migrated natively. "" when it completed; else type(exc).__name__ of what
// _init_trends_db raises in Python too (remembered: one attempt per call).
// It hands off only when the port cannot tell.
func ensureReady(c *keepwarm.DkModCtx) string {
	if c.Ready || c.InitErr != "" {
		return c.InitErr
	}
	ok, class := store.TrendsReadyClass(c.E.Env, "a trends.db the native _init_trends_db cannot create or migrate", store.TrendsAnyErr)
	if ok {
		c.Ready = true
		return ""
	}
	c.InitErr = class
	return class
}

// connect is _init_trends_db() on a database it leaves as is.
func connect(c *keepwarm.DkModCtx) *platform.SQLDB {
	if class := ensureReady(c); class != "" {
		keepwarm.DkModRaise(class)
	}
	db, err := store.ColConnectTrendsErr(c.E.TrendsPath)
	keepwarm.DkModDB(err)
	return db
}

// ---- sqlite ------------------------------------------------------------------

func dkModExec(db *platform.SQLDB, sql string, args ...any) int64 {
	n, err := db.Exec(sql, args...)
	keepwarm.DkModDB(err)
	return n
}

func dkModQuery(db *platform.SQLDB, sql string, args ...any) [][]any {
	rows, err := db.Query(sql, args...)
	keepwarm.DkModDB(err)
	return rows
}

// dkModGuard is `except Exception: conn.rollback(); raise` plus
// `finally: conn.close()` (deferred).
func dkModGuard(db *platform.SQLDB) {
	if r := recover(); r != nil {
		_ = db.Rollback()
		db.Close()
		panic(r)
	}
	db.Close()
}

// ---- OS errors -----------------------------------------------------------------

// ---- values ------------------------------------------------------------------

// dkModID is isinstance(v, str) and _ID.fullmatch(v).
func dkModID(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && dkModIDRe().MatchString(s)
}

// dkModPyGT is a > b for max(): numbers only, anything else raises TypeError.
func dkModPyGT(a, b any) bool {
	na, okA := keepwarm.DkModNumOf(a)
	nb, okB := keepwarm.DkModNumOf(b)
	if !okA || !okB {
		keepwarm.DkModRaise("TypeError")
	}
	c, ordered := keepwarm.DkModCmpN(na, nb)
	return ordered && c > 0
}

// ---- text and paths ------------------------------------------------------------

// ---- datetime ------------------------------------------------------------------

// dkModSplitStamp is fromtimestamp's (seconds, microseconds), half-even.
func dkModSplitStamp(t float64) (int64, int64) {
	sec, frac := math.Modf(t)
	us := math.RoundToEven(frac * 1e6)
	if us >= 1e6 {
		sec++
		us -= 1e6
	} else if us < 0 {
		sec--
		us += 1e6
	}
	return int64(sec), int64(us)
}

// dkModLocalISO is datetime.fromtimestamp(t).isoformat() (local, naive):
// the UCRT's localtime_s fields (platform.MtWall) plus the microseconds. Timestamps the
// C runtime may refuse hand off.
func dkModLocalISO(t float64) string {
	if !(t > 3*86400 && t < 3e10) {
		pyx.Fail("fromtimestamp outside the range this port reproduces")
	}
	sec, us := dkModSplitStamp(t)
	tz, set := os.LookupEnv("TZ")
	return pyx.PyNowISO(time.Unix(platform.MtWall(sec, tz, set), us*1000).UTC())
}

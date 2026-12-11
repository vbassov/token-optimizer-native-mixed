//go:build windows

package main

// dk_mod_windows.go: `tokopt mod-action`, the port of `measure.py mod-action`
// (_measure/mod_action_booking.main / record and mod_action_diagnostics.log).
// One JSON event on stdin is booked: keep-warm spend rows (warm,
// warm-prepare, warm-cancel, warm-unproved: dk_mod_warm_windows.go with the
// ledger / lock helpers of dk_mod_kw_windows.go), a verified manual
// compaction (clean, clean-first: dk_mod_clean_windows.go) or a Start fresh
// estimate (fresh: dk_mod_fresh_windows.go). The result is printed as compact
// JSON; exit 0 when it is ok, else 1.
//
// Exit 75 (dmExitHandoff) before anything is printed or written where this
// port cannot be sure to match Python: bytes that are not UTF-8 or lone
// surrogates inside an event string, very deep JSON, a trends.db the native
// _init_trends_db cannot create or migrate, and the value shapes named at the
// ptQFail calls. An auto warm-prepare runs
// keepwarm_auto.decide (dk_kw_policy_windows.go). Python exceptions inside
// record() are dkModExc panics, caught where Python's `except Exception` is.

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

const (
	dkModMaxChars      = 65536                   // read(65537): more is "receipt too large"
	dkModStdinLimit    = 4*(dkModMaxChars+1) + 2 // enough bytes to tell
	dkModLogMax        = 65536                   // mod_action_diagnostics.MAX_BYTES
	dkModMaxTranscript = 128 * 1024 * 1024       // the 128 MiB transcript bound
	dkModSource        = "claude-code-mod"
)

var dkModIDRe = lazyRe(`^[A-Za-z0-9._-]{1,128}$`)

// dkModUsageKeys is mod_action_booking._USAGE.
var dkModUsageKeys = [4]string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"}

// dkModExc is a Python exception (its class name) raised inside record().
type dkModExc struct{ class string }

func dkModRaise(class string) { panic(dkModExc{class}) }

// dkModTry runs fn as `try: ... except Exception as exc:`: the class of the
// dkModExc fn raised, "" when it returned. Hand-offs and every other panic go on.
func dkModTry(fn func()) string {
	if x, raised := catchAs[dkModExc](fn); raised {
		return x.class
	}
	return ""
}

// dkModTryOnly is dkModTry for `except (classes...)`: a dkModExc of another
// class goes on as it was raised.
func dkModTryOnly(fn func(), classes ...string) string {
	return dkModTryIf(fn, func(class string) bool { return containsStr(classes, class) })
}

// dkModTryIf is dkModTry for the classes caught says it catches.
func dkModTryIf(fn func(), caught func(class string) bool) string {
	class := dkModTry(fn)
	if class != "" && !caught(class) {
		panic(dkModExc{class})
	}
	return class
}

// dkModCatch is `except Exception as exc: return {'ok': False, 'reason':
// 'receipt-unavailable', 'exception_class': type(exc).__name__}` (deferred).
func dkModCatch(res *jsonObj) {
	if r := recover(); r != nil {
		x, ok := r.(dkModExc)
		if !ok {
			panic(r)
		}
		*res = jsonObj{{"ok", false}, {"reason", "receipt-unavailable"}, {"exception_class", x.class}}
	}
}

func dkModFail(reason string) jsonObj { return jsonObj{{"ok", false}, {"reason", reason}} }

// dkModCtx is the facade the booking modules use.
type dkModCtx struct {
	e      *colEnv
	snap   string    // SNAPSHOT_DIR
	prices colPrices // PRICING_TIERS (lazy)
	tierN  string    // _load_pricing_tier() (lazy)
	ready  bool      // trends.db checked: _init_trends_db would change nothing
	// initErr: the class _init_trends_db raised (it raises the same again).
	initErr string
}

func runModAction(args []string) (code int) {
	if containsStr(args, "--selftest") {
		return ucModSelftest()
	}
	defer func() {
		if r := recover(); r != nil {
			code = avNoPort(mcPanicWhy(r)) // every hand-off panic, and anything unexpected
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, dkModStdinLimit))
	if err != nil {
		return avNoPort("stdin that does not read (" + err.Error() + ")")
	}
	e, ok := newColEnvLive(time.Now())
	if !ok {
		return avNoPort(mcEnvWhy())
	}
	c := &dkModCtx{e: e, snap: e.SnapDir}

	var event any
	var result jsonObj
	var diag jsonObj // the diagnostic event's log line
	tooLarge := len(raw) >= dkModStdinLimit
	// Bytes that are not UTF-8 are one character each in Python (UTF-8 mode
	// reads stdin with surrogateescape) and one U+FFFD each here, so the size
	// check and a JSON syntax error come out the same. Only a document that
	// parses keeps them, as lone surrogates inside a string: not reproduced.
	notUTF8 := !tooLarge && !utf8.Valid(raw)
	text := dkModUniversal(string(raw)) // text-mode stdin: universal newlines
	if tooLarge || utf8.RuneCountInString(text) > dkModMaxChars {
		result = dkModFail("invalid-receipt")
	} else {
		// colTSLoads: an int over 4300 digits is the ValueError main() catches.
		v, jerr := colTSLoads(text)
		switch {
		case notUTF8 && jerr != errPyJSONDecode:
			return avNoPort("stdin bytes that are not UTF-8 inside a JSON string (Python keeps them as surrogate escapes)")
		case jerr == errPyJSONUnsure:
			return avNoPort("event JSON nested deeper than this port reads")
		case jerr == nil && colTSHasSurrogate(v):
			return avNoPort("a lone surrogate escape in the event (kept as a surrogate in a Python str)")
		case jerr != nil:
			result = dkModFail("invalid-receipt")
		default:
			event = v
			if o, isD := v.(jsonObj); isD && dkModStrIs(ptQGet(o, "action", nil), "diagnostic") {
				reason := ptQGet(o, "reason", "failed")
				switch reason.(type) {
				case []any, jsonObj:
					ptQFail("a diagnostic reason that is a list or dict (str() is its repr)")
				}
				diag = jsonObj{{"action", "fork"}, {"reason", dkModHead(ptQStr(reason), 200)}}
				result = jsonObj{{"ok", true}}
			} else {
				result = record(c, v)
			}
		}
	}
	okV := ptQGet(result, "ok", nil)
	var b strings.Builder
	cmDumpsCompact(&b, result)
	b.WriteString("\n")
	if diag != nil {
		dkModCtxLog(c, diag)
	}
	if okV != true || dkModStrIs(ptQGet(result, "reason", nil), "receipt-unavailable") {
		var action any
		if o, isD := event.(jsonObj); isD {
			action = ptQGet(o, "action", nil)
		}
		dkModCtxLog(c, append(jsonObj{{"action", action}}, result...))
	}
	_, _ = io.WriteString(ptTextStdout(os.Stdout), b.String())
	if okV == true {
		return 0
	}
	return 1
}

// log is mod_action_diagnostics.log(SNAPSHOT_DIR, details): OSError is
// swallowed; past MAX_BYTES the file restarts with this line.
func dkModCtxLog(c *dkModCtx, details jsonObj) {
	if os.MkdirAll(c.snap, 0o777) != nil {
		return
	}
	var b strings.Builder
	cmDumpsCompact(&b, append(jsonObj{{"timestamp", ptNow()}}, details...))
	line := b.String()
	path := filepath.Join(c.snap, "mod-actions.log")
	ptRotateLog(path, ptLogCapDiagnostic)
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
func record(c *dkModCtx, event any) (res jsonObj) {
	o, isD := event.(jsonObj)
	var action any
	if isD {
		action = ptQGet(o, "action", nil)
	}
	if isD && dkModStrIs(action, "fresh") {
		return fresh(c, o)
	}
	if isD && (dkModStrIs(action, "clean") || dkModStrIs(action, "clean-first")) {
		return clean(c, o)
	}
	defer dkModCatch(&res)
	act, _ := action.(string)
	if !isD || (act != "warm" && act != "warm-prepare" && act != "warm-cancel" && act != "warm-unproved") {
		return dkModFail("unsupported-action")
	}
	for _, k := range []string{"auto", "proof"} {
		if v, has := jsonObjGet(o, k); has {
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
func dkModIdentity(o jsonObj) (string, string, float64) {
	sid, ok1 := dkModID(ptQGet(o, "session_id", nil))
	ident, ok2 := dkModID(ptQGet(o, "action_id", nil))
	if !ok1 || !ok2 {
		dkModRaise("ValueError")
	}
	tv, has := jsonObjGet(o, "timestamp")
	if !has {
		dkModRaise("KeyError")
	}
	when := dkModFloat(tv)
	if !dkModFinite64(when) || when <= 0 {
		dkModRaise("ValueError")
	}
	return sid, ident, when
}

// dkModFlags is {key: event[key] for key in ('auto', 'proof') if key in event}.
func dkModFlags(o jsonObj) jsonObj {
	var out jsonObj
	for _, k := range []string{"auto", "proof"} {
		if v, has := jsonObjGet(o, k); has {
			out = append(out, jsonKV{k, v})
		}
	}
	return out
}

// ---- trends.db and pricing ------------------------------------------------------

// ensureReady is _init_trends_db(): a missing or older trends.db is created
// or migrated natively. "" when it completed; else type(exc).__name__ of what
// _init_trends_db raises in Python too (remembered: one attempt per call).
// It hands off only when the port cannot tell.
func ensureReady(c *dkModCtx) string {
	if c.ready || c.initErr != "" {
		return c.initErr
	}
	ok, class := trendsReadyClass(c.e.ptQEnv, "a trends.db the native _init_trends_db cannot create or migrate", trendsAnyErr)
	if ok {
		c.ready = true
		return ""
	}
	c.initErr = class
	return class
}

// connect is _init_trends_db() on a database it leaves as is.
func connect(c *dkModCtx) *sqlDB {
	if class := ensureReady(c); class != "" {
		dkModRaise(class)
	}
	db, err := colConnectTrendsErr(c.e.TrendsPath)
	dkModDB(err)
	return db
}

func (c *dkModCtx) allPrices() colPrices {
	if c.prices == nil {
		c.prices = colLoadPrices(c.e)
	}
	return c.prices
}

func (c *dkModCtx) tierName() string {
	if c.tierN == "" {
		c.tierN = pricingTier(c.e.ptQEnv)
	}
	return c.tierN
}

// card is the rate card _get_model_cost / _is_priced_model use for model.
func (c *dkModCtx) card(model string) *priceCard { return c.allPrices().card(model, c.tierName()) }

// modelStr is a model value for the pricing helpers: ok=false when it is
// falsy (no card); a truthy non-str raises inside .lower(): not reproduced.
func dkModModelStr(m any) (string, bool) {
	if !ptQTruthy(m) {
		return "", false
	}
	s, ok := m.(string)
	if !ok {
		ptQFail("model id of an unusual type")
	}
	return s, true
}

// isPriced is facade._is_priced_model(model).
func (c *dkModCtx) isPriced(m any) bool {
	s, ok := dkModModelStr(m)
	return ok && c.card(s).Priced
}

// cost is _get_model_cost(model, inp, out, cr, cc, cache_create_1h=cc1h,
// cache_create_5m=cc5m, per_request=True).
func (c *dkModCtx) cost(m any, inp, out, cr, cc, cc1h, cc5m int64) float64 {
	s, ok := dkModModelStr(m)
	if !ok {
		return 0.0
	}
	return modelCost(c.card(s), buckets{inp: inp, out: out, cr: cr, cc: cc, cc1h: cc1h, cc5m: cc5m}, true, true)
}

// ---- sqlite ------------------------------------------------------------------

// dkModDB raises a sqlite3 error as its Python class.
func dkModDB(err error) {
	if err == nil {
		return
	}
	var pe *sqlError
	if errors.As(err, &pe) {
		dkModRaise(pe.class)
	}
	ptQFail("database error this port does not classify")
}

func dkModExec(db *sqlDB, sql string, args ...any) int64 {
	n, err := db.exec(sql, args...)
	dkModDB(err)
	return n
}

func dkModQuery(db *sqlDB, sql string, args ...any) [][]any {
	rows, err := db.query(sql, args...)
	dkModDB(err)
	return rows
}

// dkModGuard is `except Exception: conn.rollback(); raise` plus
// `finally: conn.close()` (deferred).
func dkModGuard(db *sqlDB) {
	if r := recover(); r != nil {
		_ = db.rollback()
		db.close()
		panic(r)
	}
	db.close()
}

// ---- OS errors -----------------------------------------------------------------

// dkModOSClass is the OSError subclass Python raises for err (from its
// Windows error code, as winerror_to_errno maps it).
func dkModOSClass(err error) (string, bool) {
	var en syscall.Errno
	if errors.As(err, &en) {
		switch uintptr(en) {
		case 2, 3, 15, 53, 67, 161, 206:
			return "FileNotFoundError", true
		case 5, 19, 32, 33:
			return "PermissionError", true
		case 80, 183:
			return "FileExistsError", true
		case 267:
			return "NotADirectoryError", true
		case 123:
			return "OSError", true
		}
		return "", false
	}
	if errors.Is(err, fs.ErrExist) {
		return "FileExistsError", true
	}
	return "", false
}

// dkModRaiseOS raises err as Python would. late: something was written
// already, so an unclassified error is raised as plain OSError instead of
// handing off.
func dkModRaiseOS(err error, late bool) {
	cls, ok := dkModOSClass(err)
	if !ok {
		if !late {
			ptQFail("an OS error this port does not classify")
		}
		cls = "OSError"
	}
	dkModRaise(cls)
}

// ---- values ------------------------------------------------------------------

func dkModStrIs(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// dkModID is isinstance(v, str) and _ID.fullmatch(v).
func dkModID(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && dkModIDRe().MatchString(s)
}

// dkModOr is `a or b`.
func dkModOr(a, b any) any {
	if ptQTruthy(a) {
		return a
	}
	return b
}

func dkModFinite64(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// dkModFloat is float(v), raising TypeError / ValueError.
func dkModFloat(v any) float64 {
	f, st := pyFloatAny(v)
	switch st {
	case pyFloatTypeError:
		dkModRaise("TypeError")
	case pyFloatValueError:
		dkModRaise("ValueError")
	}
	return f
}

// dkModPyInt is v when type(v) is int (bool excluded). Ints beyond 2**53
// hand off: their float conversions and sums are not reproduced.
func dkModPyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case json.Number:
		if !pyNumberIsInt(x) {
			return 0, false
		}
		n, ok := new(big.Int).SetString(string(x), 10)
		if !ok {
			ptQFail("an int literal this port cannot read")
		}
		if n.BitLen() > 53 {
			ptQFail("int beyond 2**53")
		}
		return n.Int64(), true
	}
	return 0, false
}

// dkModTruncFloat is int(f) for a float.
func dkModTruncFloat(f float64) int64 {
	if math.IsNaN(f) {
		dkModRaise("ValueError")
	}
	if math.IsInf(f, 0) {
		dkModRaise("OverflowError")
	}
	if math.Abs(f) >= 9.2e18 {
		ptQFail("int() beyond int64")
	}
	return int64(f)
}

// dkModIntOf is int(v).
func dkModIntOf(v any) int64 {
	switch x := v.(type) {
	case bool:
		if x {
			return 1
		}
		return 0
	case int64:
		return x
	case json.Number:
		if pyNumberIsInt(x) {
			n, ok := new(big.Int).SetString(string(x), 10)
			if !ok || !n.IsInt64() {
				ptQFail("int beyond int64")
			}
			return n.Int64()
		}
		return dkModTruncFloat(pyFloatOf(x))
	case float64:
		return dkModTruncFloat(x)
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure {
			ptQFail("int() of an unusual str")
		}
		if !valid {
			dkModRaise("ValueError")
		}
		return n
	case nil, []any, jsonObj:
		dkModRaise("TypeError")
	}
	ptQFail("int() of an unexpected type")
	return 0
}

// dkModN is a Python number: exact for ints (bool included), float otherwise.
type dkModN struct {
	r   *big.Rat
	f   float64
	isF bool
}

func dkModNumOf(v any) (dkModN, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return dkModN{r: big.NewRat(1, 1)}, true
		}
		return dkModN{r: new(big.Rat)}, true
	case int:
		return dkModN{r: new(big.Rat).SetInt64(int64(x))}, true
	case int64:
		return dkModN{r: new(big.Rat).SetInt64(x)}, true
	case float64:
		return dkModN{f: x, isF: true}, true
	case *big.Int:
		return dkModN{r: new(big.Rat).SetInt(x)}, true
	case jsonRaw:
		z, ok := new(big.Int).SetString(string(x), 10)
		if !ok {
			ptQFail("a raw value that is not an int")
		}
		return dkModN{r: new(big.Rat).SetInt(z)}, true
	case json.Number:
		if pyNumberIsInt(x) {
			z, ok := new(big.Int).SetString(string(x), 10)
			if !ok {
				ptQFail("an int literal this port cannot read")
			}
			return dkModN{r: new(big.Rat).SetInt(z)}, true
		}
		return dkModN{f: pyFloatOf(x), isF: true}, true
	}
	return dkModN{}, false
}

// dkModCmpN compares a and b (-1, 0, 1); ok=false when unordered (NaN).
func dkModCmpN(a, b dkModN) (int, bool) {
	switch {
	case a.isF && b.isF:
		if math.IsNaN(a.f) || math.IsNaN(b.f) {
			return 0, false
		}
		switch {
		case a.f < b.f:
			return -1, true
		case a.f > b.f:
			return 1, true
		}
		return 0, true
	case a.isF:
		c, ok := dkModCmpN(b, a)
		return -c, ok
	case b.isF:
		switch {
		case math.IsNaN(b.f):
			return 0, false
		case math.IsInf(b.f, 1):
			return -1, true
		case math.IsInf(b.f, -1):
			return 1, true
		}
		return a.r.Cmp(new(big.Rat).SetFloat64(b.f)), true
	}
	return a.r.Cmp(b.r), true
}

// dkModFloatN is float(n) (ints beyond 2**53 hand off).
func dkModFloatN(n dkModN) float64 {
	if n.isF {
		return n.f
	}
	if !n.r.IsInt() || n.r.Num().BitLen() > 53 {
		ptQFail("int beyond 2**53 in float arithmetic")
	}
	return float64(n.r.Num().Int64())
}

// dkModEq is Python == on decoded JSON values.
func dkModEq(a, b any) bool {
	if na, ok := dkModNumOf(a); ok {
		nb, ok := dkModNumOf(b)
		if !ok {
			return false
		}
		c, ordered := dkModCmpN(na, nb)
		return ordered && c == 0
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !dkModEq(x[i], y[i]) {
				return false
			}
		}
		return true
	case jsonObj:
		y, ok := b.(jsonObj)
		if !ok || len(x) != len(y) {
			return false
		}
		for _, kv := range x {
			w, has := jsonObjGet(y, kv.k)
			if !has || !dkModEq(kv.v, w) {
				return false
			}
		}
		return true
	}
	return false
}

// dkModPyGT is a > b for max(): numbers only, anything else raises TypeError.
func dkModPyGT(a, b any) bool {
	na, okA := dkModNumOf(a)
	nb, okB := dkModNumOf(b)
	if !okA || !okB {
		dkModRaise("TypeError")
	}
	c, ordered := dkModCmpN(na, nb)
	return ordered && c > 0
}

// dkModFinite is false when json.dumps(v, allow_nan=False) raises.
func dkModFinite(v any) bool {
	switch x := v.(type) {
	case float64:
		return dkModFinite64(x)
	case json.Number:
		return pyNumberIsInt(x) || dkModFinite64(pyFloatOf(x))
	case []any:
		for _, e := range x {
			if !dkModFinite(e) {
				return false
			}
		}
	case jsonObj:
		for _, kv := range x {
			if !dkModFinite(kv.v) {
				return false
			}
		}
	}
	return true
}

// dkModHead is s[:n] (code points).
func dkModHead(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// ---- text and paths ------------------------------------------------------------

// dkModUniversal is text-mode reading's newline translation.
func dkModUniversal(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// dkModTextLines is `for line in open(path, encoding='utf-8')` over decoded
// text: lines keep their "\n".
func dkModTextLines(s string) []string {
	parts := strings.SplitAfter(dkModUniversal(s), "\n")
	if n := len(parts); n > 0 && parts[n-1] == "" {
		parts = parts[:n-1]
	}
	return parts
}

// dkModPath is a WindowsPath: str() and .name.
type dkModPath struct{ str, name string }

// dkModPathOf is Path(s) on Windows: "/" becomes "\", empty and "."
// components drop. UNC / device paths and NUL characters hand off.
func dkModPathOf(s string) dkModPath {
	if strings.ContainsRune(s, 0) {
		ptQFail("NUL in a path")
	}
	t := strings.ReplaceAll(s, "/", `\`)
	if strings.HasPrefix(t, `\\`) {
		ptQFail("UNC or device path")
	}
	drive := ""
	if len(t) >= 2 && t[1] == ':' {
		ch := t[0]
		if !(ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z') {
			ptQFail("unusual drive")
		}
		drive, t = t[:2], t[2:]
	}
	root := ""
	if strings.HasPrefix(t, `\`) {
		root = `\`
	}
	var parts []string
	for _, p := range strings.Split(t, `\`) {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	out := drive + root + strings.Join(parts, `\`)
	if out == "" {
		out = "."
	}
	name := ""
	if len(parts) > 0 {
		name = parts[len(parts)-1]
	}
	return dkModPath{str: out, name: name}
}

// dkModTranscriptPath is Path(transcript_path) for the mod-action records:
// dkModPathOf, plus UNC paths (`\\server\share\...`, PureWindowsPath's
// drive and root). Device paths still hand off.
func dkModTranscriptPath(s string) dkModPath {
	t := strings.ReplaceAll(s, "/", `\`)
	if !strings.HasPrefix(t, `\\`) || strings.ContainsRune(s, 0) {
		return dkModPathOf(s)
	}
	drive, rest, ok := mtUNCDrive(t)
	if !ok {
		ptQFail("device path or incomplete UNC path")
	}
	var parts []string
	for _, p := range strings.Split(rest, `\`) {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	name := ""
	if len(parts) > 0 {
		name = parts[len(parts)-1]
	}
	return dkModPath{str: drive + `\` + strings.Join(parts, `\`), name: name}
}

// dkModMtime is st_mtime (seconds + nanoseconds * 1e-9, unfused).
func dkModMtime(st os.FileInfo) float64 {
	t := st.ModTime()
	return float64(t.Unix()) + float64(float64(t.Nanosecond())*1e-9)
}

// dkModFileID is (st_dev, st_ino) of path as os.stat reports them.
func dkModFileID(path string) (*big.Int, *big.Int) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		ptQFail("path the Windows API cannot take")
	}
	h, err := windows.CreateFile(p16, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		ptQFail("file identity unavailable")
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	dev, ino, _, ok := ptQFstat(f)
	if !ok {
		ptQFail("file identity unavailable")
	}
	return dev, ino
}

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
// the UCRT's localtime_s fields (mtWall) plus the microseconds. Timestamps the
// C runtime may refuse hand off.
func dkModLocalISO(t float64) string {
	if !(t > 3*86400 && t < 3e10) {
		ptQFail("fromtimestamp outside the range this port reproduces")
	}
	sec, us := dkModSplitStamp(t)
	tz, set := os.LookupEnv("TZ")
	return ptPyNowISO(time.Unix(mtWall(sec, tz, set), us*1000).UTC())
}

// dkModCRTLocal is the UCRT's _localtime64_s(sec) without TZ (tzset from
// GetTimeZoneInformation, localtime.cpp / tzset.cpp _isindst), for sec past
// the first three days: the local wall time, as seconds since the epoch read
// as UTC. The UCRT applies the current DST rule to every year.
func dkModCRTLocal(sec int64, tzi *syscall.Timezoneinformation) int64 {
	timezone := int64(tzi.Bias) * 60
	if tzi.StandardDate.Month != 0 {
		timezone += int64(tzi.StandardBias) * 60
	}
	daylight := tzi.DaylightDate.Month != 0 && tzi.DaylightBias != 0
	dstbias := int64(0)
	if daylight {
		dstbias = int64(tzi.DaylightBias-tzi.StandardBias) * 60
	}
	ltime := sec - timezone
	if daylight && dkModCRTIsDST(time.Unix(ltime, 0).UTC(), tzi, dstbias) {
		ltime -= dstbias
	}
	return ltime
}

var (
	dkModCRTDays   = [13]int{-1, 30, 58, 89, 119, 150, 180, 211, 242, 272, 303, 333, 364}
	dkModCRTLpDays = [13]int{-1, 30, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334, 365}
)

// dkModCRTIsDST is _isindst_nolock for tb, the standard local time.
func dkModCRTIsDST(tb time.Time, tzi *syscall.Timezoneinformation, dstbias int64) bool {
	year := tb.Year() - 1900 // tm_year
	leap := func(yr int) bool { return yr%4 == 0 && yr%100 != 0 || (yr+1900)%400 == 0 }
	days := func(i int) int {
		if leap(year) {
			return dkModCRTLpDays[i]
		}
		return dkModCRTDays[i]
	}
	const msPerDay = 24 * 60 * 60 * 1000
	cvt := func(st syscall.Systemtime) (yd, ms int) {
		month := int(st.Month)
		if st.Year == 0 { // day in month: wDay is the week (5 = last)
			yd = 1 + days(month-1)
			elapsedLeap := (year-1)/4 - (year-1)/100 + (year+299)/400 - 17
			monthdow := (yd + (year-70)*365 + elapsedLeap + 4) % 7
			week, dow := int(st.Day), int(st.DayOfWeek)
			if monthdow <= dow {
				yd += (dow - monthdow) + (week-1)*7
			} else {
				yd += (dow - monthdow) + week*7
			}
			if week == 5 && yd > days(month) {
				yd -= 7
			}
		} else {
			yd = days(month-1) + int(st.Day)
		}
		ms = int(st.Milliseconds) + 1000*(int(st.Second)+60*(int(st.Minute)+60*int(st.Hour)))
		return
	}
	startYD, startMS := cvt(tzi.DaylightDate)
	endYD, endMS := cvt(tzi.StandardDate)
	endMS += int(dstbias) * 1000 // the end is given in daylight time
	if endMS < 0 {
		endMS += msPerDay
		endYD--
	} else if endMS >= msPerDay {
		endMS -= msPerDay
		endYD++
	}
	yday := tb.YearDay() - 1
	if startYD < endYD {
		if yday < startYD || yday > endYD {
			return false
		}
		if yday > startYD && yday < endYD {
			return true
		}
	} else {
		if yday < endYD || yday > startYD {
			return true
		}
		if yday > endYD && yday < startYD {
			return false
		}
	}
	ms := 1000 * (tb.Second() + 60*tb.Minute() + 3600*tb.Hour())
	if yday == startYD {
		return ms >= startMS
	}
	return ms < endMS
}

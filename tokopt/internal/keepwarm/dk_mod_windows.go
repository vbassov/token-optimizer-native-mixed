//go:build windows

package keepwarm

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
	"io/fs"
	"math"
	"math/big"
	"os"
	"strings"
	"syscall"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
	"golang.org/x/sys/windows"
)

func DkModRaise(class string) { panic(dbcore.DkModExc{Class: class}) }

// DkModTry runs fn as `try: ... except Exception as exc:`: the class of the
// dbcore.DkModExc fn raised, "" when it returned. Hand-offs and every other panic go on.
func DkModTry(fn func()) string {
	if x, raised := platform.CatchAs[dbcore.DkModExc](fn); raised {
		return x.Class
	}
	return ""
}

// dkModTryOnly is DkModTry for `except (classes...)`: a dbcore.DkModExc of another
// class goes on as it was raised.
func dkModTryOnly(fn func(), classes ...string) string {
	return dkModTryIf(fn, func(class string) bool { return settings.ContainsStr(classes, class) })
}

// dkModTryIf is DkModTry for the classes caught says it catches.
func dkModTryIf(fn func(), caught func(class string) bool) string {
	class := DkModTry(fn)
	if class != "" && !caught(class) {
		panic(dbcore.DkModExc{Class: class})
	}
	return class
}

// DkModCtx is the facade the booking modules use.
type DkModCtx struct {
	E      *store.ColEnv
	Snap   string           // SNAPSHOT_DIR
	prices prices.ColPrices // PRICING_TIERS (lazy)
	tierN  string           // _load_pricing_tier() (lazy)
	Ready  bool             // trends.db checked: _init_trends_db would change nothing
	// initErr: the class _init_trends_db raised (it raises the same again).
	InitErr string
}

func (c *DkModCtx) AllPrices() prices.ColPrices {
	if c.prices == nil {
		c.prices = prices.ColLoadPrices(c.E)
	}
	return c.prices
}

func (c *DkModCtx) TierName() string {
	if c.tierN == "" {
		c.tierN = quality.PricingTier(c.E.Env)
	}
	return c.tierN
}

// card is the rate card _get_model_cost / _is_priced_model use for model.
func (c *DkModCtx) Card(model string) *transcript.PriceCard {
	return c.AllPrices().Card(model, c.TierName())
}

// modelStr is a model value for the pricing helpers: ok=false when it is
// falsy (no card); a truthy non-str raises inside .lower(): not reproduced.
func dkModModelStr(m any) (string, bool) {
	if !pyx.PtQTruthy(m) {
		return "", false
	}
	s, ok := m.(string)
	if !ok {
		pyx.PtQFail("model id of an unusual type")
	}
	return s, true
}

// isPriced is facade._is_priced_model(model).
func (c *DkModCtx) IsPriced(m any) bool {
	s, ok := dkModModelStr(m)
	return ok && c.Card(s).Priced
}

// cost is _get_model_cost(model, inp, out, cr, cc, cache_create_1h=cc1h,
// cache_create_5m=cc5m, per_request=True).
func (c *DkModCtx) Cost(m any, inp, out, cr, cc, cc1h, cc5m int64) float64 {
	s, ok := dkModModelStr(m)
	if !ok {
		return 0.0
	}
	return transcript.ModelCost(c.Card(s), transcript.Buckets{Inp: inp, Out: out, Cr: cr, Cc: cc, Cc1h: cc1h, Cc5m: cc5m}, true, true)
}

// DkModDB raises a sqlite3 error as its Python class.
func DkModDB(err error) {
	if err == nil {
		return
	}
	var pe *platform.SqlError
	if errors.As(err, &pe) {
		DkModRaise(pe.Class)
	}
	pyx.PtQFail("database error this port does not classify")
}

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

// DkModRaiseOS raises err as Python would. late: something was written
// already, so an unclassified error is raised as plain OSError instead of
// handing off.
func DkModRaiseOS(err error, late bool) {
	cls, ok := dkModOSClass(err)
	if !ok {
		if !late {
			pyx.PtQFail("an OS error this port does not classify")
		}
		cls = "OSError"
	}
	DkModRaise(cls)
}

func DkModStrIs(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// DkModOr is `a or b`.
func DkModOr(a, b any) any {
	if pyx.PtQTruthy(a) {
		return a
	}
	return b
}

func DkModFinite64(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// DkModFloat is float(v), raising TypeError / ValueError.
func DkModFloat(v any) float64 {
	f, st := pyx.FloatAny(v)
	switch st {
	case pyx.FloatTypeError:
		DkModRaise("TypeError")
	case pyx.FloatValueError:
		DkModRaise("ValueError")
	}
	return f
}

// DkModPyInt is v when type(v) is int (bool excluded). Ints beyond 2**53
// hand off: their float conversions and sums are not reproduced.
func DkModPyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case json.Number:
		if !pyx.NumberIsInt(x) {
			return 0, false
		}
		n, ok := new(big.Int).SetString(string(x), 10)
		if !ok {
			pyx.PtQFail("an int literal this port cannot read")
		}
		if n.BitLen() > 53 {
			pyx.PtQFail("int beyond 2**53")
		}
		return n.Int64(), true
	}
	return 0, false
}

// DkModTruncFloat is int(f) for a float.
func DkModTruncFloat(f float64) int64 {
	if math.IsNaN(f) {
		DkModRaise("ValueError")
	}
	if math.IsInf(f, 0) {
		DkModRaise("OverflowError")
	}
	if math.Abs(f) >= 9.2e18 {
		pyx.PtQFail("int() beyond int64")
	}
	return int64(f)
}

// DkModIntOf is int(v).
func DkModIntOf(v any) int64 {
	switch x := v.(type) {
	case bool:
		if x {
			return 1
		}
		return 0
	case int64:
		return x
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, ok := new(big.Int).SetString(string(x), 10)
			if !ok || !n.IsInt64() {
				pyx.PtQFail("int beyond int64")
			}
			return n.Int64()
		}
		return DkModTruncFloat(pyx.FloatOf(x))
	case float64:
		return DkModTruncFloat(x)
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.PtQFail("int() of an unusual str")
		}
		if !valid {
			DkModRaise("ValueError")
		}
		return n
	case nil, []any, pyx.JsonObj:
		DkModRaise("TypeError")
	}
	pyx.PtQFail("int() of an unexpected type")
	return 0
}

// DkModN is a Python number: exact for ints (bool included), float otherwise.
type DkModN struct {
	R   *big.Rat
	F   float64
	IsF bool
}

func DkModNumOf(v any) (DkModN, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return DkModN{R: big.NewRat(1, 1)}, true
		}
		return DkModN{R: new(big.Rat)}, true
	case int:
		return DkModN{R: new(big.Rat).SetInt64(int64(x))}, true
	case int64:
		return DkModN{R: new(big.Rat).SetInt64(x)}, true
	case float64:
		return DkModN{F: x, IsF: true}, true
	case *big.Int:
		return DkModN{R: new(big.Rat).SetInt(x)}, true
	case pyx.JsonRaw:
		z, ok := new(big.Int).SetString(string(x), 10)
		if !ok {
			pyx.PtQFail("a raw value that is not an int")
		}
		return DkModN{R: new(big.Rat).SetInt(z)}, true
	case json.Number:
		if pyx.NumberIsInt(x) {
			z, ok := new(big.Int).SetString(string(x), 10)
			if !ok {
				pyx.PtQFail("an int literal this port cannot read")
			}
			return DkModN{R: new(big.Rat).SetInt(z)}, true
		}
		return DkModN{F: pyx.FloatOf(x), IsF: true}, true
	}
	return DkModN{}, false
}

// DkModCmpN compares a and b (-1, 0, 1); ok=false when unordered (NaN).
func DkModCmpN(a, b DkModN) (int, bool) {
	switch {
	case a.IsF && b.IsF:
		if math.IsNaN(a.F) || math.IsNaN(b.F) {
			return 0, false
		}
		switch {
		case a.F < b.F:
			return -1, true
		case a.F > b.F:
			return 1, true
		}
		return 0, true
	case a.IsF:
		c, ok := DkModCmpN(b, a)
		return -c, ok
	case b.IsF:
		switch {
		case math.IsNaN(b.F):
			return 0, false
		case math.IsInf(b.F, 1):
			return -1, true
		case math.IsInf(b.F, -1):
			return 1, true
		}
		return a.R.Cmp(new(big.Rat).SetFloat64(b.F)), true
	}
	return a.R.Cmp(b.R), true
}

// dkModFloatN is float(n) (ints beyond 2**53 hand off).
func dkModFloatN(n DkModN) float64 {
	if n.IsF {
		return n.F
	}
	if !n.R.IsInt() || n.R.Num().BitLen() > 53 {
		pyx.PtQFail("int beyond 2**53 in float arithmetic")
	}
	return float64(n.R.Num().Int64())
}

// DkModEq is Python == on decoded JSON values.
func DkModEq(a, b any) bool {
	if na, ok := DkModNumOf(a); ok {
		nb, ok := DkModNumOf(b)
		if !ok {
			return false
		}
		c, ordered := DkModCmpN(na, nb)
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
			if !DkModEq(x[i], y[i]) {
				return false
			}
		}
		return true
	case pyx.JsonObj:
		y, ok := b.(pyx.JsonObj)
		if !ok || len(x) != len(y) {
			return false
		}
		for _, kv := range x {
			w, has := pyx.JsonObjGet(y, kv.K)
			if !has || !DkModEq(kv.V, w) {
				return false
			}
		}
		return true
	}
	return false
}

// dkModFinite is false when json.dumps(v, allow_nan=False) raises.
func dkModFinite(v any) bool {
	switch x := v.(type) {
	case float64:
		return DkModFinite64(x)
	case json.Number:
		return pyx.NumberIsInt(x) || DkModFinite64(pyx.FloatOf(x))
	case []any:
		for _, e := range x {
			if !dkModFinite(e) {
				return false
			}
		}
	case pyx.JsonObj:
		for _, kv := range x {
			if !dkModFinite(kv.V) {
				return false
			}
		}
	}
	return true
}

// DkModHead is s[:n] (code points).
func DkModHead(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// DkModUniversal is text-mode reading's newline translation.
func DkModUniversal(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// DkModTextLines is `for line in open(path, encoding='utf-8')` over decoded
// text: lines keep their "\n".
func DkModTextLines(s string) []string {
	parts := strings.SplitAfter(DkModUniversal(s), "\n")
	if n := len(parts); n > 0 && parts[n-1] == "" {
		parts = parts[:n-1]
	}
	return parts
}

// DkModPath is a WindowsPath: str() and .name.
type DkModPath struct{ Str, Name string }

// DkModPathOf is Path(s) on Windows: "/" becomes "\", empty and "."
// components drop. UNC / device paths and NUL characters hand off.
func DkModPathOf(s string) DkModPath {
	if strings.ContainsRune(s, 0) {
		pyx.PtQFail("NUL in a path")
	}
	t := strings.ReplaceAll(s, "/", `\`)
	if strings.HasPrefix(t, `\\`) {
		pyx.PtQFail("UNC or device path")
	}
	drive := ""
	if len(t) >= 2 && t[1] == ':' {
		ch := t[0]
		if !(ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z') {
			pyx.PtQFail("unusual drive")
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
	return DkModPath{Str: out, Name: name}
}

// DkModTranscriptPath is Path(transcript_path) for the mod-action records:
// DkModPathOf, plus UNC paths (`\\server\share\...`, PureWindowsPath's
// drive and root). Device paths still hand off.
func DkModTranscriptPath(s string) DkModPath {
	t := strings.ReplaceAll(s, "/", `\`)
	if !strings.HasPrefix(t, `\\`) || strings.ContainsRune(s, 0) {
		return DkModPathOf(s)
	}
	drive, rest, ok := MtUNCDrive(t)
	if !ok {
		pyx.PtQFail("device path or incomplete UNC path")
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
	return DkModPath{Str: drive + `\` + strings.Join(parts, `\`), Name: name}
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
		pyx.PtQFail("path the Windows API cannot take")
	}
	h, err := windows.CreateFile(p16, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		pyx.PtQFail("file identity unavailable")
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	dev, ino, _, ok := quality.PtQFstat(f)
	if !ok {
		pyx.PtQFail("file identity unavailable")
	}
	return dev, ino
}

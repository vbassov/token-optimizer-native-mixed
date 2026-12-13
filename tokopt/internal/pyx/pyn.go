package pyx

// pyn.go: Python numeric semantics for the ported quality scorer
// (skills/token-optimizer/scripts/_measure/quality_archive.py
// compute_quality_score, quality_continuity.continuity and audit.py's window
// helpers), whose result is written with json.dump, so every number must keep
// its Python type and its exact float value.
//
// A Num is a Python int or float. The operations keep Python's result type:
// int op int stays int (except "/", which is always a float), any float
// operand makes a float, round(int, n) returns the int unchanged, max/min
// return the chosen operand as it is (max(0, 0.0) is the int 0), sum() starts
// from the int 0 and, once a float shows up, adds the rest with CPython 3.12+'s
// Neumaier compensation. Float arithmetic is done one IEEE operation at a time
// (explicit float64 conversions keep the compiler from fusing a multiply-add).
//
// Whatever this port cannot reproduce exactly (an int that overflows int64 or
// is too large to convert to float exactly, a division by zero that raises in
// Python, a ** whose true value lies too close to a rounding midpoint, a str
// that int()/float() might read differently) panics with Unsure; the
// scorer's entry point recovers it as ok=false and the caller hands the tick
// to Python.

import (
	"encoding/json"
	"math"
	"math/big"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// Unsure is the panic value of a hand-off inside the quality scorer.
type Unsure struct{ Why string }

func Fail(why string) {
	SetWhy(why)
	panic(Unsure{why})
}

// Num is a Python int (isF false) or float.
type Num struct {
	I   int64   `json:"-"`
	F   float64 `json:"-"`
	IsF bool    `json:"-"`
}

func I(i int64) Num    { return Num{I: i} }
func Fl(f float64) Num { return Num{F: f, IsF: true} }

const ExactInt = 1 << 53

// float is float(n). Ints beyond 2**53 are refused: their mixed-type
// comparisons and true divisions are exact in Python, not in float64.
func (n Num) Float() float64 {
	if n.IsF {
		return n.F
	}
	if n.I > ExactInt || n.I < -ExactInt {
		Fail("int beyond 2**53")
	}
	return float64(n.I)
}

// value is the number for Dumps (int64 or float64).
func (n Num) Value() any {
	if n.IsF {
		return n.F
	}
	return n.I
}

// truthy is bool(n).
func (n Num) Truthy() bool {
	if n.IsF {
		return n.F != 0 // NaN is truthy
	}
	return n.I != 0
}

// str is str(n) (also what an f-string prints).
func (n Num) Str() string {
	if n.IsF {
		return FloatStr(n.F)
	}
	return strconv.FormatInt(n.I, 10)
}

func AddN(a, b Num) Num {
	if !a.IsF && !b.IsF {
		s := a.I + b.I
		if (b.I > 0 && s < a.I) || (b.I < 0 && s > a.I) {
			Fail("int overflow")
		}
		return I(s)
	}
	return Fl(float64(a.Float() + b.Float()))
}

func SubN(a, b Num) Num {
	if !a.IsF && !b.IsF {
		s := a.I - b.I
		if (b.I < 0 && s < a.I) || (b.I > 0 && s > a.I) {
			Fail("int overflow")
		}
		return I(s)
	}
	return Fl(float64(a.Float() - b.Float()))
}

func MulN(a, b Num) Num {
	if !a.IsF && !b.IsF {
		if a.I == 0 || b.I == 0 {
			return I(0)
		}
		p := a.I * b.I
		if p/b.I != a.I || (a.I == -1 && b.I == math.MinInt64) || (b.I == -1 && a.I == math.MinInt64) {
			Fail("int overflow")
		}
		return I(p)
	}
	return Fl(float64(a.Float() * b.Float()))
}

// DivN is a / b (true division: always a float; division by zero raises).
func DivN(a, b Num) Num {
	bf := b.Float()
	if bf == 0 {
		Fail("ZeroDivisionError")
	}
	return Fl(float64(a.Float() / bf))
}

func AbsN(a Num) Num {
	if a.IsF {
		return Fl(math.Abs(a.F))
	}
	if a.I == math.MinInt64 {
		Fail("int overflow")
	}
	if a.I < 0 {
		return I(-a.I)
	}
	return a
}

// Comparisons: exact for ints, IEEE for floats (NaN compares false).
func LT(a, b Num) bool {
	if !a.IsF && !b.IsF {
		return a.I < b.I
	}
	return a.Float() < b.Float()
}

func GT(a, b Num) bool { return LT(b, a) }

func LE(a, b Num) bool {
	if !a.IsF && !b.IsF {
		return a.I <= b.I
	}
	return a.Float() <= b.Float()
}

func GE(a, b Num) bool { return LE(b, a) }

// MaxN is max(a, b): b only when b > a (so ties and NaN keep a).
func MaxN(a, b Num) Num {
	if GT(b, a) {
		return b
	}
	return a
}

// MinN is min(a, b): b only when b < a.
func MinN(a, b Num) Num {
	if LT(b, a) {
		return b
	}
	return a
}

// RoundN is round(a, nd): an int comes back unchanged; a float is rounded
// correctly (half to even on its exact binary value), like CPython's
// dtoa-based float.__round__.
func RoundN(a Num, nd int) Num {
	if !a.IsF {
		return a
	}
	if math.IsInf(a.F, 0) || math.IsNaN(a.F) {
		Fail("round of a non-finite float")
	}
	v, err := strconv.ParseFloat(strconv.FormatFloat(a.F, 'f', nd, 64), 64)
	if err != nil {
		Fail("round")
	}
	return Fl(v)
}

// Round0 is round(a) (no ndigits): an int, half to even.
func Round0(a Num) int64 {
	if !a.IsF {
		return a.I
	}
	r := math.RoundToEven(a.F)
	if math.IsNaN(r) || r >= 9.2e18 || r <= -9.2e18 {
		Fail("round of a float outside int64")
	}
	return int64(r)
}

// TruncInt is int(f) of a finite float (truncation toward zero).
func TruncInt(f float64) int64 {
	t := math.Trunc(f)
	if math.IsNaN(t) || t >= 9.2e18 || t <= -9.2e18 {
		Fail("int() of a float outside int64")
	}
	return int64(t)
}

// SumN is sum(items) with the default start 0 (CPython 3.12+): ints are
// added exactly; the first float switches to float addition and every later
// item is added with Neumaier's compensation, folded in at the end when it is
// finite and non-zero.
func SumN(items ...Num) Num {
	acc := I(0)
	k := 0
	for ; k < len(items) && !items[k].IsF; k++ {
		acc = AddN(acc, items[k])
	}
	if k == len(items) {
		return acc
	}
	hi := AddN(acc, items[k]).F
	lo := 0.0
	for _, it := range items[k+1:] {
		x := it.Float()
		t := hi + x
		if math.Abs(hi) >= math.Abs(x) {
			lo += float64(hi-t) + x
		} else {
			lo += float64(x-t) + hi
		}
		hi = t
	}
	if lo != 0 && !math.IsInf(lo, 0) && !math.IsNaN(lo) {
		return Fl(hi + lo)
	}
	return Fl(hi)
}

// SliceTailStart is the start index of lst[-n:] for len(lst) == length.
func SliceTailStart(length int, n int64) int {
	start := -n
	if start < 0 {
		start += int64(length)
		if start < 0 {
			start = 0
		}
	}
	if start > int64(length) {
		start = int64(length)
	}
	return int(start)
}

// ---- str() / format() -------------------------------------------------------

// FormatG is format(f, "g"): 6 significant digits, trailing zeros and a
// bare point removed, scientific notation when the exponent is < -4 or >= 6.
func FormatG(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case f == 0:
		if math.Signbit(f) {
			return "-0"
		}
		return "0"
	}
	e := strconv.FormatFloat(f, 'e', 5, 64)
	mant, expS, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expS)
	trim := func(s string) string {
		if strings.Contains(s, ".") {
			s = strings.TrimRight(s, "0")
			s = strings.TrimSuffix(s, ".")
		}
		return s
	}
	if exp < -4 || exp >= 6 {
		sign := "+"
		if exp < 0 {
			sign, exp = "-", -exp
		}
		es := strconv.Itoa(exp)
		if len(es) < 2 {
			es = "0" + es
		}
		return trim(mant) + "e" + sign + es
	}
	return trim(strconv.FormatFloat(f, 'f', 5-exp, 64))
}

// ReprStr is repr(s). str.isprintable() is unicode.IsPrint for the
// characters CPython 3.12 knows; invalid UTF-8 is refused.
func ReprStr(s string) string {
	if !utf8.ValidString(s) {
		Fail("repr of text that is not UTF-8")
	}
	q := byte('\'')
	if strings.IndexByte(s, '\'') >= 0 && strings.IndexByte(s, '"') < 0 {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	hex := func(prefix string, r rune, width int) {
		b.WriteString(prefix)
		for shift := (width - 1) * 4; shift >= 0; shift -= 4 {
			b.WriteByte(HexDigits[(r>>shift)&0xF])
		}
	}
	for _, c := range s {
		switch {
		case c == rune(q) || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c < 0x20 || c == 0x7f:
			hex(`\x`, c, 2)
		case c < 0x80 || unicode.IsPrint(c) && !NewerThanPython(c):
			b.WriteRune(c)
		case c < 0x100:
			hex(`\x`, c, 2)
		case c < 0x10000:
			hex(`\u`, c, 4)
		default:
			hex(`\U`, c, 8)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// ---- int() / float() of a str or a JSON value ----------------------------------

func PtQASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// IntStr is int(s) for a str: valid=false where Python raises ValueError,
// sure=false where this port cannot tell (non-ASCII digits or spaces left
// after strip, a value outside int64).
func IntStr(s string) (v int64, valid, sure bool) {
	s = StripSpace(s)
	if !PtQASCII(s) {
		return 0, false, false
	}
	body := s
	if body != "" && (body[0] == '+' || body[0] == '-') {
		body = body[1:]
	}
	if body == "" || body[0] == '_' || body[len(body)-1] == '_' || strings.Contains(body, "__") {
		return 0, false, true
	}
	for i := 0; i < len(body); i++ {
		if c := body[i]; c != '_' && (c < '0' || c > '9') {
			return 0, false, true
		}
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
	if err != nil {
		return 0, true, false // out of int64 range: valid in Python
	}
	return n, true, true
}

var ptQFloatRe = LazyPy(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`, 0)

// ParseFloatStr is float(s) for a str (valid=false: ValueError; sure=false:
// non-ASCII or underscores, which this port does not judge).
func ParseFloatStr(s string) (f float64, valid, sure bool) {
	s = StripSpace(s)
	if !PtQASCII(s) || strings.Contains(s, "_") {
		return 0, false, false
	}
	low := strings.ToLower(s)
	body := strings.TrimLeft(low, "+-")
	if len(low)-len(body) <= 1 {
		neg := strings.HasPrefix(low, "-")
		switch body {
		case "inf", "infinity":
			if neg {
				return math.Inf(-1), true, true
			}
			return math.Inf(1), true, true
		case "nan":
			return math.NaN(), true, true
		}
	}
	if ReMatch(ptQFloatRe(), s) == nil {
		return 0, false, true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
			return 0, false, false
		}
	}
	return v, true, true
}

// Results of FloatAny.
const (
	FloatOK = iota
	FloatTypeError
	FloatValueError
)

// FloatAny is float(v) for a decoded JSON value (Loads types plus
// Go ints): its value, or which exception Python raises. An OverflowError
// (an int too large for a float) or a str this port cannot judge panics.
func FloatAny(v any) (float64, int) {
	switch x := v.(type) {
	case nil, []any, Dict, map[string]any:
		return 0, FloatTypeError
	case bool:
		if x {
			return 1, FloatOK
		}
		return 0, FloatOK
	case int:
		return I(int64(x)).Float(), FloatOK
	case int64:
		return I(x).Float(), FloatOK
	case float64:
		return x, FloatOK
	case json.Number:
		if NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				Fail("float() of a huge int")
			}
			return I(n).Float(), FloatOK
		}
		return FloatOf(x), FloatOK
	case string:
		f, valid, sure := ParseFloatStr(x)
		if !sure {
			Fail("float() of an unusual str")
		}
		if !valid {
			return 0, FloatValueError
		}
		return f, FloatOK
	}
	Fail("float() of an unexpected type")
	return 0, 0
}

// NumOf is v as a Python number when isinstance(v, (int, float)) holds
// (bool counts as the int 0/1); ok=false for any other type. Ints outside
// int64 panic (their arithmetic is not reproduced).
func NumOf(v any) (Num, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return I(1), true
		}
		return I(0), true
	case int:
		return I(int64(x)), true
	case int64:
		return I(x), true
	case float64:
		return Fl(x), true
	case Num:
		return x, true
	case json.Number:
		if NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				Fail("int outside int64")
			}
			return I(n), true
		}
		return Fl(FloatOf(x)), true
	}
	return Num{}, false
}

// MustNum is NumOf for a value Python does arithmetic on: anything that
// is not a number would raise (TypeError) and crash the scorer.
func MustNum(v any) Num {
	n, ok := NumOf(v)
	if !ok {
		Fail("arithmetic on a non-number")
	}
	return n
}

// PtQTruthy is bool(v) for the values the scorer handles.
func PtQTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case Num:
		return x.Truthy()
	case json.Number:
		return PyTruthy(x)
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case Dict:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	Fail("truth value of an unexpected type")
	return false
}

// Str is str(v) for a scalar (containers panic: their repr is not ported).
func Str(v any) string {
	switch x := v.(type) {
	case float64:
		return FloatStr(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case Num:
		return x.Str()
	}
	s, ok := StrScalar(v)
	if !ok {
		Fail("str() of a container")
	}
	return s
}

// ---- pow ------------------------------------------------------------------------

// PyPow is x ** y for floats, x > 0, as CPython computes it (the C library
// pow, not Go's math.Pow, which differs in the last bit for most inputs): the
// correctly rounded value. When the true value lies within ptPowMargin ulp of
// a rounding midpoint the C library may pick the other neighbour, so that
// case is refused.
func PyPow(x, y float64) float64 {
	switch {
	case y == 0 || x == 1:
		return 1
	case !(x > 0) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0):
		Fail("pow outside the supported domain")
	}
	if y == 1 {
		return x
	}
	f, margin := ptPowCR(x, y)
	if margin < ptPowMargin {
		Fail("pow too close to a rounding midpoint")
	}
	return f
}

// ptPowMargin is how far (in ulps) the true value of x ** y must lie from the
// midpoint between two floats before this port trusts the C library to round
// it the same way. Measured against CPython 3.15 / UCRT pow on 67,000 inputs
// (0.9 ** y and (c / 200000) ** 1.3): it disagreed with the correctly rounded
// value 31 times, always within 0.0019 ulp of a midpoint. 0.01 keeps a 5x
// margin and hands off about 2% of exponents.
const ptPowMargin = 0.01

// ptPowCR is the correctly rounded x ** y (x > 0) and the distance, in ulps,
// of the true value from the nearest rounding midpoint (0.5 when the true
// value is a float).
func ptPowCR(x, y float64) (float64, float64) {
	z := ptBigLog(x)
	z.Mul(z, ptBF(y))
	res := ptBigExp(z)
	f, _ := res.Float64()
	if f == 0 || math.IsInf(f, 0) || f < 0x1p-1022 || f > 0x1p1000 {
		Fail("pow result out of the normal range")
	}
	nb := math.Nextafter(f, math.Inf(-1))
	if res.Cmp(ptBF(f)) > 0 {
		nb = math.Nextafter(f, math.Inf(1))
	}
	mid := ptBF(f)
	mid.Add(mid, ptBF(nb))
	mid.SetMantExp(mid, -1)
	dist := ptBF(0).Sub(res, mid)
	dist.Abs(dist)
	ulp := ptBF(0).Sub(ptBF(nb), ptBF(f))
	ulp.Abs(ulp)
	margin, _ := dist.Quo(dist, ulp).Float64()
	return f, margin
}

const ptPowPrec = 384

func ptBF(x float64) *big.Float { return new(big.Float).SetPrec(ptPowPrec).SetFloat64(x) }

func ptBigInt(n int64) *big.Float { return new(big.Float).SetPrec(ptPowPrec).SetInt64(n) }

// ptBigAtanh sums atanh(s) = s + s^3/3 + s^5/5 + ... for |s| <= 1/3.
func ptBigAtanh(s *big.Float) *big.Float {
	sum := new(big.Float).SetPrec(ptPowPrec).Set(s)
	if s.Sign() == 0 {
		return sum
	}
	s2 := new(big.Float).SetPrec(ptPowPrec).Mul(s, s)
	pw := new(big.Float).SetPrec(ptPowPrec).Set(s)
	for k := int64(1); k < 4000; k++ {
		pw.Mul(pw, s2)
		t := new(big.Float).SetPrec(ptPowPrec).Quo(pw, ptBigInt(2*k+1))
		sum.Add(sum, t)
		if t.Sign() == 0 || t.MantExp(nil) < sum.MantExp(nil)-ptPowPrec-8 {
			break
		}
	}
	return sum
}

var ptBigLn2 = sync.OnceValue(func() *big.Float {
	third := new(big.Float).SetPrec(ptPowPrec).Quo(ptBigInt(1), ptBigInt(3))
	r := ptBigAtanh(third)
	return r.Mul(r, ptBigInt(2))
})

// ptBigLog is ln(x) for a positive finite float, to about ptPowPrec bits.
func ptBigLog(x float64) *big.Float {
	m, e := math.Frexp(x) // x = m * 2**e, 0.5 <= m < 1
	if m < math.Sqrt2/2 {
		m *= 2
		e--
	}
	mf := ptBF(m)
	num := new(big.Float).SetPrec(ptPowPrec).Sub(mf, ptBigInt(1))
	den := new(big.Float).SetPrec(ptPowPrec).Add(mf, ptBigInt(1))
	r := ptBigAtanh(num.Quo(num, den))
	r.Mul(r, ptBigInt(2))
	l2 := new(big.Float).SetPrec(ptPowPrec).Mul(ptBigLn2(), ptBigInt(int64(e)))
	return r.Add(r, l2)
}

// ptBigExp is e**z for |z| < 2**20.
func ptBigExp(z *big.Float) *big.Float {
	qf, _ := new(big.Float).SetPrec(ptPowPrec).Quo(z, ptBigLn2()).Float64()
	if math.Abs(qf) > 1<<20 {
		Fail("exp argument out of range")
	}
	k := math.Round(qf)
	r := new(big.Float).SetPrec(ptPowPrec).Mul(ptBigLn2(), ptBF(k))
	r.Sub(z, r)
	const halvings = 24
	r.SetMantExp(r, -halvings)
	sum := ptBigInt(1)
	term := ptBigInt(1)
	for n := int64(1); n < 400; n++ {
		term.Mul(term, r)
		term.Quo(term, ptBigInt(n))
		sum.Add(sum, term)
		if term.Sign() == 0 || term.MantExp(nil) < -ptPowPrec-8 {
			break
		}
	}
	for range halvings {
		sum.Mul(sum, sum)
	}
	return sum.SetMantExp(sum, int(k))
}

// avWhy is the reason of the latest hand-off (Fail, ColFail, AvNoPort): Why
// reads it, SetWhy sets it. Atomic: the dashboard daemon and the parallel
// scans run goroutines that may set or read it at once.
var avWhy atomic.Pointer[string]

// Why is the reason of the latest hand-off ("" when none).
func Why() string {
	if p := avWhy.Load(); p != nil {
		return *p
	}
	return ""
}

// SetWhy makes why the reason of the latest hand-off, except inside Quiet on
// the calling goroutine.
func SetWhy(why string) {
	if whyQuiet.Load() > 0 && inQuiet() {
		return
	}
	avWhy.Store(&why)
}

// whyQuiet counts the Quiet calls running: while it is 0 SetWhy looks no
// further.
var whyQuiet atomic.Int64

// Quiet runs fn with its hand-off reasons kept local to it: a Fail or ColFail
// inside fn (on this goroutine) panics as before but leaves the process-wide
// reason alone; the reason travels in the panic value. Worker goroutines run
// their work under Quiet (a warm-up whose failure is dropped, a scan whose
// panic the caller raises again), so a reason is set only by the goroutine
// that recovers the panic and acts on it, where the serial code would have.
func Quiet(fn func()) {
	whyQuiet.Add(1)
	defer whyQuiet.Add(-1)
	quietFrame(fn)
}

// quietFrame marks the stack of a Quiet call: inQuiet looks for its frame.
//
//go:noinline
func quietFrame(fn func()) { fn() }

var quietName = runtime.FuncForPC(reflect.ValueOf(quietFrame).Pointer()).Name()

// inQuiet says whether the calling goroutine runs inside Quiet (a frame of
// quietFrame on its stack). Only a hand-off asks, so walking the stack is
// cheap enough.
func inQuiet() bool {
	var pcs [64]uintptr
	for skip := 2; ; {
		n := runtime.Callers(skip, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])
		for {
			f, more := frames.Next()
			if f.Function == quietName {
				return true
			}
			if !more {
				break
			}
		}
		if n < len(pcs) {
			return false
		}
		skip += n
	}
}

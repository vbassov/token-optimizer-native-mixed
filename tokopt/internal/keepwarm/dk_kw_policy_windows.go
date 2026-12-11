//go:build windows

package keepwarm

// dk_kw_policy_windows.go: the keep-warm policy of `measure.py
// keepwarm-decide`: keepwarm_auto.decide / health_block / _cap_counts /
// _failed_attempts / _trip_reason / _read_history, keepwarm_economics.
// verified_summary with cache_policy.keepwarm_spend_summary, and the gates
// they read: keepwarm_tripwire_mode, keepwarm_billing_mode, keepwarm_consent,
// _keepwarm_llm_ping_disabled and keepwarm_safety.headless_disabled (the
// preference checks and the installation-wide proof latch).
//
// Python exceptions are dbcore.DkModExc panics; decide and health_block catch them
// where Python's `except Exception` is.

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	DkKwMaxPause      = 2       // MAX_PER_PAUSE
	DkKwMaxSessionDay = 4       // MAX_PER_SESSION_DAY
	DkKwMaxDay        = 8       // MAX_PER_DAY
	dkKwMargin        = 3       // MARGIN
	dkKwDay           = 86400   // DAY
	DkKwLifetime      = 3600    // CACHE_LIFETIME
	dkKwMinContext    = 100_000 // MIN_CONTEXT
	DkKwHeadlessStop  = "Headless keep-warm stopped for this installation: a warm-up failed the cache proof."
)

// dkKwBuckets is BUCKETS.
var dkKwBuckets = [3]int64{3300, 6900, 10500}

// dkKwOff is keepwarm_auto.OFF (and the kill switch's off words).
func dkKwOff(s string) bool {
	switch s {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

func (c *DkModCtx) Env(key string) (string, bool) { return c.E.LookupEnv(key) }

// ---- values --------------------------------------------------------------------

// dkKwTuple is a Python tuple (only hashed, never printed).
type dkKwTuple []any

// DkKwKey is a canonical string for a hashable value: equal keys for values
// Python's set / dict treat as equal (1 == 1.0 == True). Unhashable values
// raise TypeError; NaN (equal only to itself) hands off.
func DkKwKey(v any) string {
	wrap := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	floatKey := func(f float64) string {
		switch {
		case math.IsNaN(f):
			pyx.PtQFail("NaN as a set member")
		case math.IsInf(f, 0):
			return "f" + strconv.FormatFloat(f, 'g', -1, 64)
		case f == math.Trunc(f):
			n, _ := new(big.Float).SetFloat64(f).Int(nil)
			return "i" + n.String()
		}
		return "f" + strconv.FormatFloat(f, 'g', -1, 64)
	}
	switch x := v.(type) {
	case nil:
		return "N"
	case bool:
		if x {
			return "i1"
		}
		return "i0"
	case string:
		return "s" + x
	case []byte:
		return "b" + string(x)
	case int64:
		return "i" + strconv.FormatInt(x, 10)
	case float64:
		return floatKey(x)
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, ok := new(big.Int).SetString(string(x), 10)
			if !ok {
				pyx.PtQFail("an int literal this port cannot read")
			}
			return "i" + n.String()
		}
		return floatKey(pyx.FloatOf(x))
	case dkKwTuple:
		var b strings.Builder
		b.WriteString("t")
		for _, e := range x {
			b.WriteString(wrap(DkKwKey(e)))
		}
		return b.String()
	case []any, pyx.JsonObj:
		DkModRaise("TypeError")
	}
	pyx.PtQFail("hash of an unexpected type")
	return ""
}

// dkKwArith is v as the right operand of float arithmetic (now - v).
func dkKwArith(v any) float64 {
	switch x := v.(type) {
	case bool:
		if x {
			return 1
		}
		return 0
	case int64:
		return float64(x)
	case float64:
		return x
	case json.Number:
		if !pyx.NumberIsInt(x) {
			return pyx.FloatOf(x)
		}
		n, ok := new(big.Int).SetString(string(x), 10)
		if !ok {
			pyx.PtQFail("an int literal this port cannot read")
		}
		f, _ := new(big.Float).SetInt(n).Float64()
		if math.IsInf(f, 0) {
			DkModRaise("OverflowError")
		}
		return f
	}
	DkModRaise("TypeError")
	return 0
}

// dkKwCmp is a <=> b for Python numbers (exact across int and float);
// anything else raises TypeError. ordered=false when a NaN is involved.
func dkKwCmp(a, b any) (int, bool) {
	na, okA := DkModNumOf(a)
	nb, okB := DkModNumOf(b)
	if !okA || !okB {
		DkModRaise("TypeError")
	}
	return DkModCmpN(na, nb)
}

func dkKwLT(a, b any) bool { c, ok := dkKwCmp(a, b); return ok && c < 0 }
func dkKwLE(a, b any) bool { c, ok := dkKwCmp(a, b); return ok && c <= 0 }
func dkKwGE(a, b any) bool { c, ok := dkKwCmp(a, b); return ok && c >= 0 }

// dkKwIsNum is type(v) in (int, float) (bool excluded).
func dkKwIsNum(v any) bool {
	switch v.(type) {
	case int64, float64, json.Number:
		return true
	}
	return false
}

// DkKwGet is row[key] (KeyError when missing).
func DkKwGet(o pyx.JsonObj, key string) any {
	v, has := pyx.JsonObjGet(o, key)
	if !has {
		DkModRaise("KeyError")
	}
	return v
}

// ---- caps and attempts --------------------------------------------------------------

// dkKwCaps is _caps(pause, session, day).
func dkKwCaps(pause, session, day int64) pyx.JsonObj {
	return pyx.JsonObj{{K: "pause_left", V: max(0, DkKwMaxPause-pause)}, {K: "session_day_left", V: max(0, DkKwMaxSessionDay-session)},
		{K: "day_left", V: max(0, DkKwMaxDay-day)}}
}

// dkKwAutoRows is _auto_rows(rows).
func dkKwAutoRows(rows []pyx.JsonObj) []pyx.JsonObj {
	var out []pyx.JsonObj
	for _, r := range rows {
		src := pyx.PtQGet(r, "source", nil)
		if (DkModStrIs(src, "claude-code-mod") || DkModStrIs(src, "keepwarm-headless")) &&
			DkModStrIs(pyx.PtQGet(r, "action", nil), "warm") && pyx.PtQGet(r, "auto", nil) == true {
			out = append(out, r)
		}
	}
	return out
}

// dkKwAttemptID is _attempt_id(row).
func dkKwAttemptID(r pyx.JsonObj) any {
	if v := pyx.PtQGet(r, "action_id", nil); pyx.PtQTruthy(v) {
		return v
	}
	if v := pyx.PtQGet(r, "attempt_key", nil); pyx.PtQTruthy(v) {
		return v
	}
	return dkKwTuple{pyx.PtQGet(r, "session_id", nil), pyx.PtQGet(r, "ts", nil)}
}

// DkKwCapCounts is _cap_counts(rows, session_id, pause_start, now).
func DkKwCapCounts(rows []pyx.JsonObj, sid any, pauseStart, now float64) pyx.JsonObj {
	cancelled := map[string]bool{}
	for _, r := range rows {
		if DkModStrIs(pyx.PtQGet(r, "status", nil), "cancelled") {
			cancelled[DkKwKey(dkKwAttemptID(r))] = true
		}
	}
	type attempt struct {
		sid any
		ts  float64
	}
	attempts := map[string]attempt{}
	for _, r := range dkKwAutoRows(rows) {
		k := DkKwKey(dkKwAttemptID(r))
		if cancelled[k] {
			continue
		}
		switch st, _ := pyx.PtQGet(r, "status", nil).(string); st {
		case "firing", "ok", "error", "timeout":
		default:
			continue
		}
		ts := DkModFloat(DkKwGet(r, "ts"))
		if a, has := attempts[k]; !has || ts < a.ts {
			attempts[k] = attempt{pyx.PtQGet(r, "session_id", nil), ts}
		}
	}
	var pause, session, day int64
	for _, a := range attempts {
		if DkModEq(a.sid, sid) && pauseStart <= a.ts && a.ts <= now {
			pause++
		}
		if DkModEq(a.sid, sid) && now-dkKwDay <= a.ts && a.ts <= now {
			session++
		}
		if now-dkKwDay <= a.ts && a.ts <= now {
			day++
		}
	}
	return dkKwCaps(pause, session, day)
}

// dkKwFailed is len(_failed_attempts(rows, now, days, session_id)); anySid
// is session_id None.
func dkKwFailed(rows []pyx.JsonObj, now float64, days int64, sid any, anySid bool) int {
	seen := map[string]bool{}
	for _, r := range dkKwAutoRows(rows) {
		if pyx.PtQGet(r, "proof", nil) != false {
			continue
		}
		ts := DkModFloat(DkKwGet(r, "ts"))
		if !(now-float64(days*dkKwDay) <= ts && ts <= now) {
			continue
		}
		if !anySid && !DkModEq(pyx.PtQGet(r, "session_id", nil), sid) {
			continue
		}
		seen[DkKwKey(dkKwAttemptID(r))] = true
	}
	return len(seen)
}

// ---- spend accounting -----------------------------------------------------------

// dkKwFloatOr0 is float(v or 0) with TypeError / ValueError read as 0.0.
func dkKwFloatOr0(v any) float64 {
	if !pyx.PtQTruthy(v) {
		return 0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		return 0
	}
	return f
}

// dkKwRound6 is round(f, 6) (a non-finite float comes back unchanged).
func dkKwRound6(f float64) float64 {
	if !DkModFinite64(f) {
		return f
	}
	return pyx.RoundN(pyx.Fl(f), 6).F
}

// dkKwIntOr0 is `int(v)` with TypeError / ValueError read as 0.
func dkKwIntOr0(v any) (n int64) {
	dkModTryOnly(func() { n = DkModIntOf(v) }, "TypeError", "ValueError")
	return n
}

// kwPingCostEst is facade._keepwarm_ping_cost_est(prefix, model) for any
// prefix / model value.
func (c *DkModCtx) kwPingCostEst(prefix, model any) float64 {
	m := ""
	if pyx.PtQTruthy(model) {
		s, ok := model.(string)
		if !ok {
			pyx.PtQFail("model id of an unusual type")
		}
		m = s
	}
	return c.PingCostEst(dkKwIntOr0(prefix), m)
}

// kwSpendSummary is keepwarm_spend_summary(days, now, rows): the ping count
// and net_usd (the rest of the summary is not read here).
func (c *DkModCtx) kwSpendSummary(rows []pyx.JsonObj, days int64, now float64) (int64, float64) {
	cutoff := now - float64(float64(days)*86400.0)
	outcomes := map[string][]float64{}
	for _, r := range rows {
		switch st, _ := pyx.PtQGet(r, "status", nil).(string); st {
		case "ok", "error", "timeout", "cancelled":
			k := DkKwKey(dkKwTuple{DkModOr(pyx.PtQGet(r, "session_id", nil), "unknown"), pyx.PtQGet(r, "action_id", nil)})
			outcomes[k] = append(outcomes[k], dkKwFloatOr0(pyx.PtQGet(r, "ts", int64(0))))
		}
	}
	spend, realized := 0.0, 0.0
	var pings int64
	seenRealized, seenLoss := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		ts := dkKwFloatOr0(pyx.PtQGet(r, "ts", int64(0)))
		if ts < cutoff {
			continue
		}
		st, _ := pyx.PtQGet(r, "status", nil).(string) // "" (no branch) for a non-str status
		sid := DkModOr(pyx.PtQGet(r, "session_id", nil), "unknown")
		switch st {
		case "ok", "error", "timeout":
			cost := DkModFloat(DkModOr(pyx.PtQGet(r, "cost_usd", 0.0), 0.0))
			if cost <= 0 && pyx.PtQTruthy(pyx.PtQGet(r, "prefix_proxy", nil)) {
				cost = c.kwPingCostEst(pyx.PtQGet(r, "prefix_proxy", nil), pyx.PtQGet(r, "model", nil))
			}
			spend += cost
			pings++
			DkKwKey(sid) // per_session.setdefault(sid, ...)
		case "firing":
			k := DkKwKey(dkKwTuple{sid, pyx.PtQGet(r, "action_id", nil)})
			claimed := false
			for i, t := range outcomes[k] {
				if t >= ts-0.001 {
					outcomes[k] = append(outcomes[k][:i:i], outcomes[k][i+1:]...)
					claimed = true
					break
				}
			}
			if !claimed {
				spend += DkModFloat(DkModOr(pyx.PtQGet(r, "est_cost_usd", 0.0), 0.0))
				pings++
				DkKwKey(sid)
			}
		case "realized":
			if key := pyx.PtQGet(r, "pause_key", nil); key != nil {
				k := DkKwKey(key)
				if seenRealized[k] {
					continue
				}
				seenRealized[k] = true
			}
			realized += DkModFloat(DkModOr(pyx.PtQGet(r, "realized_usd", 0.0), 0.0))
			DkKwKey(sid)
		case "loss":
			if key := pyx.PtQGet(r, "pause_key", nil); key != nil {
				k := DkKwKey(key)
				if seenLoss[k] {
					continue
				}
				seenLoss[k] = true
			}
		}
	}
	return pings, dkKwRound6(realized - spend)
}

// kwVerifiedSummary is keepwarm_economics.verified_summary(facade, days, now).
func (c *DkModCtx) kwVerifiedSummary(days int64, now float64) (int64, float64) {
	db, ok := platform.SqlConnectRO(c.E.TrendsPath, 150*time.Millisecond)
	if !ok {
		DkModRaise("OperationalError")
	}
	res, err := db.Query("SELECT pause_key FROM savings_events WHERE event_type = 'keepwarm_estimated' AND pause_key IS NOT NULL")
	db.Close()
	DkModDB(err)
	keys := map[string]bool{}
	for _, row := range res {
		keys[DkKwKey(row[0])] = true
	}
	var rows []pyx.JsonObj
	for _, r := range c.LoadLedgerRows() {
		if !DkModStrIs(pyx.PtQGet(r, "status", nil), "realized") || keys[DkKwKey(pyx.PtQGet(r, "pause_key", nil))] {
			rows = append(rows, r)
		}
	}
	return c.kwSpendSummary(rows, days, now)
}

// ---- gates ---------------------------------------------------------------------

// kwTripwireMode is keepwarm_tripwire_mode().
func (c *DkModCtx) KwTripwireMode() string {
	path := filepath.Join(c.Snap, "keepwarm_tripwire.json")
	if _, err := os.Stat(path); err != nil {
		if cls, _ := dkModOSClass(err); cls == "FileNotFoundError" || cls == "NotADirectoryError" || cls == "OSError" {
			return "sustain" // Path.exists() is False
		}
		return "off"
	}
	f := platform.PtQReadJSON(path, false)
	if f.State != platform.JsonFileOK {
		return "off"
	}
	o, isD := f.V.(pyx.JsonObj)
	if !isD {
		return "off"
	}
	mode, _ := pyx.PtQGet(o, "mode", nil).(string)
	if mode != "sustain" && mode != "probe-only" && mode != "off" {
		return "off"
	}
	switch pyx.PtQGet(o, "strikes", int64(0)).(type) {
	case int64, float64, json.Number, bool:
	default:
		return "off"
	}
	return mode
}

// kwTripReason is _trip_reason(facade, now, summary): have=false computes
// the summary.
func (c *DkModCtx) kwTripReason(now float64, have bool, pings int64, net float64) string {
	if c.KwTripwireMode() == "off" {
		return "tripwire"
	}
	if !have {
		pings, net = c.kwVerifiedSummary(7, now)
	}
	if pings >= 5 && net < 0 {
		return "tripwire"
	}
	return ""
}

// kwLLMPingDisabled is _keepwarm_llm_ping_disabled(os.environ).
func (c *DkModCtx) KwLLMPingDisabled() bool {
	low := func(s string) string { return strings.ToLower(pyx.StripSpace(s)) }
	kw, ok := c.Env("TOKEN_OPTIMIZER_KEEPWARM")
	if !ok {
		kw = "1"
	}
	disable, _ := c.Env("TOKEN_OPTIMIZER_KEEPWARM_DISABLE")
	if dkKwOff(low(kw)) {
		return true
	}
	switch low(disable) {
	case "1", "true", "yes", "on":
		return true
	}
	old, set := c.Env("TOKEN_OPTIMIZER_KEEPWARM_ALLOW_LLM_PING")
	return set && dkKwOff(low(old))
}

// kwEnabled is keepwarm_auto._enabled(facade).
func (c *DkModCtx) KwEnabled() bool {
	return quality.ReadConfigFlag(c.E.Env, "keepwarm_auto", false) == true && !c.KwLLMPingDisabled()
}

// dkKwJSONSaysAPI is _keepwarm_json_says_api(path): "api", "subscription" or "".
func dkKwJSONSaysAPI(path string) string {
	f := platform.PtQReadJSON(path, false)
	if f.State != platform.JsonFileOK {
		return ""
	}
	cfg, isD := f.V.(pyx.JsonObj)
	if !isD {
		return ""
	}
	for _, k := range []string{"apiKeyHelper", "primaryApiKey"} {
		if s, isS := pyx.PtQGet(cfg, k, nil).(string); isS && pyx.StripSpace(s) != "" {
			return "api"
		}
	}
	if custom, isD := pyx.PtQGet(cfg, "customApiKeyResponses", nil).(pyx.JsonObj); isD {
		if approved, isL := pyx.PtQGet(custom, "approved", nil).([]any); isL && len(approved) > 0 {
			return "api"
		}
	}
	if oauth, isD := pyx.PtQGet(cfg, "oauthAccount", nil).(pyx.JsonObj); isD && len(oauth) > 0 {
		return "subscription"
	}
	return ""
}

// kwBillingMode is keepwarm_billing_mode(): "api" or "subscription".
func (c *DkModCtx) KwBillingMode() string {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if v, ok := c.Env(k); ok && pyx.StripSpace(v) != "" {
			return "api"
		}
	}
	if dkKwJSONSaysAPI(filepath.Join(c.E.Home, ".claude.json")) == "api" {
		return "api"
	}
	if dkKwJSONSaysAPI(filepath.Join(c.E.ClaudeDir, "settings.json")) == "api" {
		return "api"
	}
	return "subscription"
}

// kwConsent is keepwarm_consent().
func (c *DkModCtx) KwConsent() string {
	v := quality.ReadConfigFlag(c.E.Env, "v5_keepwarm", nil)
	if b, isB := v.(bool); isB {
		if b {
			return "enabled"
		}
		return "declined"
	}
	if s, isS := quality.ReadConfigFlag(c.E.Env, "keepwarm_consent", "unasked").(string); isS {
		switch s {
		case "unasked", "asked", "declined", "enabled":
			return s
		}
	}
	return "unasked"
}

// kwPreferenceDisabled is keepwarm_safety._headless_preference_disabled(facade, os.environ).
func (c *DkModCtx) kwPreferenceDisabled() string {
	if v, _ := c.Env("TOKEN_OPTIMIZER_KEEPWARM_PING"); v != "" {
		return "ping-process"
	}
	if c.KwLLMPingDisabled() {
		return "kill-switch"
	}
	hl, ok := c.Env("TOKEN_OPTIMIZER_KEEPWARM_HEADLESS")
	if !ok {
		hl = "on"
	}
	if dkKwOff(strings.ToLower(pyx.StripSpace(hl))) || quality.ReadConfigFlag(c.E.Env, "keepwarm_auto", nil) == false {
		return "settings-disabled"
	}
	if c.KwConsent() == "declined" {
		return "consent-declined"
	}
	return ""
}

func (c *DkModCtx) KwLatchPath() string { return filepath.Join(c.Snap, "keepwarm-headless-unproved") }

// kwLatchReason is keepwarm_safety._headless_latch_reason(facade) ("" = None).
// Python's open() reports no winerror, so no read is retried.
func (c *DkModCtx) kwLatchReason() string {
	path := c.KwLatchPath()
	if platform.IsSymlink(path) {
		return "headless-proof"
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		return "accounting-unavailable"
	}
	text, rerr, bad := dkKwReadChars(f, 128)
	_ = f.Close()
	if rerr != nil {
		return "accounting-unavailable"
	}
	if bad {
		return "headless-proof" // UnicodeError
	}
	fields := strings.FieldsFunc(text, pyx.IsPySpace)
	if len(fields) > 0 && fields[0] == "pending" {
		st, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return ""
			}
			return "accounting-unavailable"
		}
		if age := platform.PtNow() - dkModMtime(st); 0 <= age && age < 200 {
			return "headless-busy"
		}
	}
	return "headless-proof"
}

// dkKwReadChars is a text-mode stream.read(n): up to n characters after
// universal-newline translation, decoded as UTF-8 in 8192-byte chunks;
// bad=true where the decoder raises.
func dkKwReadChars(f *os.File, n int) (string, error, bool) {
	var pending []byte
	var out []rune
	buf := make([]byte, 8192)
	eof := false
	for !eof && utf8.RuneCountInString(DkModUniversal(string(out))) <= n {
		k, err := f.Read(buf)
		pending = append(pending, buf[:k]...)
		if err == io.EOF {
			eof = true
		} else if err != nil {
			return "", err, false
		}
		for len(pending) > 0 {
			r, size := utf8.DecodeRune(pending)
			if r == utf8.RuneError && size <= 1 {
				if !eof && !utf8.FullRune(pending) {
					break // an incomplete sequence at the chunk end
				}
				return "", nil, true
			}
			out = append(out, r)
			pending = pending[size:]
		}
	}
	text := DkModUniversal(string(out))
	if r := []rune(text); len(r) > n {
		text = string(r[:n])
	}
	return text, nil, false
}

// kwHeadlessDisabled is keepwarm_safety.headless_disabled(facade) ("" = None).
func (c *DkModCtx) KwHeadlessDisabled() string {
	if r := c.kwPreferenceDisabled(); r != "" {
		return r
	}
	return c.kwLatchReason()
}

// kwReadHistory is keepwarm_auto._read_history(facade): {} on a read or
// decode error.
func (c *DkModCtx) KwReadHistory() any {
	f := platform.PtQReadJSON(filepath.Join(c.Snap, "keepwarm_return_history.json"), false)
	if f.State != platform.JsonFileOK {
		return pyx.JsonObj{}
	}
	return f.V
}

// dkKwDictGet is d.get(key, def) where d must be a dict (else AttributeError).
func dkKwDictGet(d any, key string, def any) any {
	o, isD := d.(pyx.JsonObj)
	if !isD {
		DkModRaise("AttributeError")
	}
	return pyx.PtQGet(o, key, def)
}

// ---- decide ----------------------------------------------------------------------

// DkKwIn is decide()'s arguments.
type DkKwIn struct {
	Sid        any
	Ctx        any
	Idle       float64
	Model      any
	Lifetime   int64
	Five, Week any
	Now        float64
	Headless   bool
	Rows       []pyx.JsonObj
	HaveRows   bool // rows is not None
}

// kwDecide is keepwarm_auto.decide(facade, ...).
func (c *DkModCtx) KwDecide(in DkKwIn) (res pyx.JsonObj) {
	out := pyx.JsonObj{{K: "action", V: "stop"}, {K: "reason", V: "error"}, {K: "p_return", V: 0.0}, {K: "ping_cost_usd", V: 0.0},
		{K: "avoided_usd", V: 0.0}, {K: "caps", V: dkKwCaps(0, 0, 0)}}
	// except Exception: the result built so far, with reason "error"
	if DkModTry(func() { res = c.kwDecideRun(in, &out) }) != "" {
		return DkModSet(out, "reason", "error")
	}
	return res
}

// kwDecideRun is decide's try block; *outp is the result it builds (as it
// stands when an exception escapes).
func (c *DkModCtx) kwDecideRun(in DkKwIn, outp *pyx.JsonObj) pyx.JsonObj {
	out := *outp
	defer func() { *outp = out }()
	stop := func(reason string) pyx.JsonObj { return DkModSet(out, "reason", reason) }
	now := in.Now
	if in.Headless {
		if reason := c.KwHeadlessDisabled(); reason != "" {
			return stop(reason)
		}
	} else if !c.KwEnabled() {
		return stop("off")
	}
	if trip := c.kwTripReason(now, false, 0, 0); trip != "" {
		return stop(trip)
	}
	if in.Lifetime != DkKwLifetime {
		return stop("lifetime")
	}
	if dkKwLT(in.Ctx, int64(dkKwMinContext)) {
		return stop("small")
	}
	if !c.IsPriced(in.Model) {
		return stop("unpriced")
	}
	for _, pct := range []any{in.Five, in.Week} {
		if pct == nil {
			continue
		}
		if !dkKwIsNum(pct) || !DkModFinite64(dkKwArith(pct)) || dkKwLT(pct, int64(0)) {
			return stop("meters-unknown")
		}
	}
	if (in.Five != nil && dkKwGE(in.Five, int64(80))) || (in.Week != nil && dkKwGE(in.Week, int64(90))) {
		return stop("limits")
	}
	if (in.Five == nil || in.Week == nil) && c.KwBillingMode() != "api" {
		return stop("meters-unknown")
	}
	if !DkModFinite64(in.Idle) || in.Idle < 0 {
		return out
	}
	rows := in.Rows
	if !in.HaveRows {
		var reason string
		if rows, reason = c.ReadLedgerStrict(); reason != "" {
			return stop(reason)
		}
	}
	for _, r := range dkKwAutoRows(rows) {
		if stamp := DkModFloat(DkKwGet(r, "ts")); !DkModFinite64(stamp) || stamp > now {
			return stop("accounting-unavailable")
		}
	}
	caps := DkKwCapCounts(rows, in.Sid, now-in.Idle, now)
	out = DkModSet(out, "caps", caps)
	for i, reason := range []string{"cap-pause", "cap-session", "cap-day"} {
		if caps[i].V.(int64) == 0 {
			return stop(reason)
		}
	}
	if dkKwFailed(rows, now, 1, in.Sid, false) > 0 {
		return stop("failed-proof")
	}
	history := c.KwReadHistory()
	if age := now - dkKwArith(dkKwDictGet(history, "built_at", int64(0))); !(0 <= age && age <= 7*dkKwDay) {
		return stop("no-history")
	}
	bucket := dkKwBuckets[0]
	for _, b := range dkKwBuckets[1:] {
		if math.Abs(float64(b)-in.Idle) < math.Abs(float64(bucket)-in.Idle) {
			bucket = b
		}
	}
	counts := dkKwDictGet(dkKwDictGet(history, "buckets", pyx.JsonObj{}), strconv.FormatInt(bucket, 10), pyx.JsonObj{})
	atRisk, okA := DkModPyInt(dkKwDictGet(counts, "at_risk", nil))
	returned, okR := DkModPyInt(dkKwDictGet(counts, "returned", nil))
	if !okA || !okR || atRisk < 20 || returned < 0 || returned > atRisk {
		return stop("no-history")
	}
	probability := float64(returned) / float64(atRisk+10)
	ctx, isInt := DkModPyInt(in.Ctx)
	if !isInt {
		pyx.PtQFail("decide() with a context that is not an int")
	}
	model := in.Model.(string) // _is_priced_model accepted it
	ping := c.PingCostEst(ctx, model)
	if full := c.Cost(model, 1000, 0, ctx, 0, 0, 0); full > ping {
		ping = full
	}
	avoided := c.Cost(model, 0, 0, 0, ctx, ctx, 0) - c.Cost(model, 0, 0, ctx, 0, 0, 0)
	if !DkModFinite64(ping) || ping <= 0 || !DkModFinite64(avoided) || avoided <= 0 {
		return out
	}
	out = DkModSet(out, "p_return", probability)
	out = DkModSet(out, "ping_cost_usd", ping)
	out = DkModSet(out, "avoided_usd", avoided)
	if float64(probability*avoided) < float64(dkKwMargin*ping) {
		return stop("not-worth-it")
	}
	out = DkModSet(out, "action", "ping")
	return stop("due")
}

// ---- health ----------------------------------------------------------------------

// kwHealth is keepwarm_auto.health_block(facade).
func (c *DkModCtx) kwHealth() pyx.JsonObj {
	cfg := pyx.JsonObj{{K: "state", V: "off"}, {K: "reason", V: "off"}, {K: "pings_7d", V: int64(0)}, {K: "proof_failed_7d", V: int64(0)},
		{K: "net_usd_7d", V: nil}, {K: "caps", V: dkKwCaps(0, 0, 0)}}
	if DkModTry(func() { c.kwHealthRun(&cfg) }) != "" {
		// except Exception: the block built so far, stopped for accounting
		state := pyx.PtQGet(cfg, "state", nil)
		if DkModStrIs(state, "on") {
			state = "stopped"
		}
		cfg = DkModSet(DkModSet(cfg, "reason", "accounting-unavailable"), "state", state)
		if DkModStrIs(pyx.PtQGet(cfg, "headless_state", nil), "on") {
			cfg = DkModSet(DkModSet(cfg, "headless_state", "stopped"), "headless_reason", "accounting-unavailable")
		}
	}
	return cfg
}

// kwHealthRun is health_block's try block: it fills *cfgp.
func (c *DkModCtx) kwHealthRun(cfgp *pyx.JsonObj) {
	cfg := *cfgp
	defer func() { *cfgp = cfg }()
	enabled := c.KwEnabled()
	headless := c.KwHeadlessDisabled()
	state, reason := "off", "off"
	if enabled {
		state, reason = "on", "enabled"
	}
	hstate := "off"
	var hreason any = headless
	switch headless {
	case "":
		hstate, hreason = "on", nil
	case "headless-proof":
		hstate = "stopped"
	}
	cfg = DkModSet(DkModSet(DkModSet(DkModSet(cfg, "state", state), "reason", reason), "headless_state", hstate),
		"headless_reason", hreason)
	now := platform.PtNow()
	rows := c.LoadLedgerRows()
	pings, net := c.kwVerifiedSummary(7, now)
	failed := dkKwFailed(rows, now, 7, nil, true)
	caps := DkKwCapCounts(rows, nil, now, now)
	cfg = DkModSet(DkModSet(DkModSet(DkModSet(cfg, "pings_7d", pings), "net_usd_7d", net), "proof_failed_7d", int64(failed)),
		"caps", caps)
	if trip := c.kwTripReason(now, true, pings, net); trip != "" {
		st := "off"
		if enabled {
			st = "stopped"
		}
		cfg = DkModSet(DkModSet(cfg, "state", st), "reason", trip)
		if hstate == "on" {
			cfg = DkModSet(DkModSet(cfg, "headless_state", "stopped"), "headless_reason", trip)
		}
	}
}

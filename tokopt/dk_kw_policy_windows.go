//go:build windows

package main

// dk_kw_policy_windows.go: the keep-warm policy of `measure.py
// keepwarm-decide`: keepwarm_auto.decide / health_block / _cap_counts /
// _failed_attempts / _trip_reason / _read_history, keepwarm_economics.
// verified_summary with cache_policy.keepwarm_spend_summary, and the gates
// they read: keepwarm_tripwire_mode, keepwarm_billing_mode, keepwarm_consent,
// _keepwarm_llm_ping_disabled and keepwarm_safety.headless_disabled (the
// preference checks and the installation-wide proof latch).
//
// Python exceptions are dkModExc panics; decide and health_block catch them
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
)

const (
	dkKwMaxPause      = 2       // MAX_PER_PAUSE
	dkKwMaxSessionDay = 4       // MAX_PER_SESSION_DAY
	dkKwMaxDay        = 8       // MAX_PER_DAY
	dkKwMargin        = 3       // MARGIN
	dkKwDay           = 86400   // DAY
	dkKwLifetime      = 3600    // CACHE_LIFETIME
	dkKwMinContext    = 100_000 // MIN_CONTEXT
	dkKwHeadlessStop  = "Headless keep-warm stopped for this installation: a warm-up failed the cache proof."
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

func (c *dkModCtx) env(key string) (string, bool) { return c.e.getenv(key) }

// ---- values --------------------------------------------------------------------

// dkKwTuple is a Python tuple (only hashed, never printed).
type dkKwTuple []any

// dkKwKey is a canonical string for a hashable value: equal keys for values
// Python's set / dict treat as equal (1 == 1.0 == True). Unhashable values
// raise TypeError; NaN (equal only to itself) hands off.
func dkKwKey(v any) string {
	wrap := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	floatKey := func(f float64) string {
		switch {
		case math.IsNaN(f):
			ptQFail("NaN as a set member")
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
		if pyNumberIsInt(x) {
			n, ok := new(big.Int).SetString(string(x), 10)
			if !ok {
				ptQFail("an int literal this port cannot read")
			}
			return "i" + n.String()
		}
		return floatKey(pyFloatOf(x))
	case dkKwTuple:
		var b strings.Builder
		b.WriteString("t")
		for _, e := range x {
			b.WriteString(wrap(dkKwKey(e)))
		}
		return b.String()
	case []any, jsonObj:
		dkModRaise("TypeError")
	}
	ptQFail("hash of an unexpected type")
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
		if !pyNumberIsInt(x) {
			return pyFloatOf(x)
		}
		n, ok := new(big.Int).SetString(string(x), 10)
		if !ok {
			ptQFail("an int literal this port cannot read")
		}
		f, _ := new(big.Float).SetInt(n).Float64()
		if math.IsInf(f, 0) {
			dkModRaise("OverflowError")
		}
		return f
	}
	dkModRaise("TypeError")
	return 0
}

// dkKwCmp is a <=> b for Python numbers (exact across int and float);
// anything else raises TypeError. ordered=false when a NaN is involved.
func dkKwCmp(a, b any) (int, bool) {
	na, okA := dkModNumOf(a)
	nb, okB := dkModNumOf(b)
	if !okA || !okB {
		dkModRaise("TypeError")
	}
	return dkModCmpN(na, nb)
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

// dkKwGet is row[key] (KeyError when missing).
func dkKwGet(o jsonObj, key string) any {
	v, has := jsonObjGet(o, key)
	if !has {
		dkModRaise("KeyError")
	}
	return v
}

// ---- caps and attempts --------------------------------------------------------------

// dkKwCaps is _caps(pause, session, day).
func dkKwCaps(pause, session, day int64) jsonObj {
	return jsonObj{{"pause_left", max(0, dkKwMaxPause-pause)}, {"session_day_left", max(0, dkKwMaxSessionDay-session)},
		{"day_left", max(0, dkKwMaxDay-day)}}
}

// dkKwAutoRows is _auto_rows(rows).
func dkKwAutoRows(rows []jsonObj) []jsonObj {
	var out []jsonObj
	for _, r := range rows {
		src := ptQGet(r, "source", nil)
		if (dkModStrIs(src, "claude-code-mod") || dkModStrIs(src, "keepwarm-headless")) &&
			dkModStrIs(ptQGet(r, "action", nil), "warm") && ptQGet(r, "auto", nil) == true {
			out = append(out, r)
		}
	}
	return out
}

// dkKwAttemptID is _attempt_id(row).
func dkKwAttemptID(r jsonObj) any {
	if v := ptQGet(r, "action_id", nil); ptQTruthy(v) {
		return v
	}
	if v := ptQGet(r, "attempt_key", nil); ptQTruthy(v) {
		return v
	}
	return dkKwTuple{ptQGet(r, "session_id", nil), ptQGet(r, "ts", nil)}
}

// dkKwCapCounts is _cap_counts(rows, session_id, pause_start, now).
func dkKwCapCounts(rows []jsonObj, sid any, pauseStart, now float64) jsonObj {
	cancelled := map[string]bool{}
	for _, r := range rows {
		if dkModStrIs(ptQGet(r, "status", nil), "cancelled") {
			cancelled[dkKwKey(dkKwAttemptID(r))] = true
		}
	}
	type attempt struct {
		sid any
		ts  float64
	}
	attempts := map[string]attempt{}
	for _, r := range dkKwAutoRows(rows) {
		k := dkKwKey(dkKwAttemptID(r))
		if cancelled[k] {
			continue
		}
		switch st, _ := ptQGet(r, "status", nil).(string); st {
		case "firing", "ok", "error", "timeout":
		default:
			continue
		}
		ts := dkModFloat(dkKwGet(r, "ts"))
		if a, has := attempts[k]; !has || ts < a.ts {
			attempts[k] = attempt{ptQGet(r, "session_id", nil), ts}
		}
	}
	var pause, session, day int64
	for _, a := range attempts {
		if dkModEq(a.sid, sid) && pauseStart <= a.ts && a.ts <= now {
			pause++
		}
		if dkModEq(a.sid, sid) && now-dkKwDay <= a.ts && a.ts <= now {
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
func dkKwFailed(rows []jsonObj, now float64, days int64, sid any, anySid bool) int {
	seen := map[string]bool{}
	for _, r := range dkKwAutoRows(rows) {
		if ptQGet(r, "proof", nil) != false {
			continue
		}
		ts := dkModFloat(dkKwGet(r, "ts"))
		if !(now-float64(days*dkKwDay) <= ts && ts <= now) {
			continue
		}
		if !anySid && !dkModEq(ptQGet(r, "session_id", nil), sid) {
			continue
		}
		seen[dkKwKey(dkKwAttemptID(r))] = true
	}
	return len(seen)
}

// ---- spend accounting -----------------------------------------------------------

// dkKwFloatOr0 is float(v or 0) with TypeError / ValueError read as 0.0.
func dkKwFloatOr0(v any) float64 {
	if !ptQTruthy(v) {
		return 0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		return 0
	}
	return f
}

// dkKwRound6 is round(f, 6) (a non-finite float comes back unchanged).
func dkKwRound6(f float64) float64 {
	if !dkModFinite64(f) {
		return f
	}
	return pyRoundN(pyFl(f), 6).f
}

// dkKwIntOr0 is `int(v)` with TypeError / ValueError read as 0.
func dkKwIntOr0(v any) (n int64) {
	dkModTryOnly(func() { n = dkModIntOf(v) }, "TypeError", "ValueError")
	return n
}

// kwPingCostEst is facade._keepwarm_ping_cost_est(prefix, model) for any
// prefix / model value.
func (c *dkModCtx) kwPingCostEst(prefix, model any) float64 {
	m := ""
	if ptQTruthy(model) {
		s, ok := model.(string)
		if !ok {
			ptQFail("model id of an unusual type")
		}
		m = s
	}
	return c.pingCostEst(dkKwIntOr0(prefix), m)
}

// kwSpendSummary is keepwarm_spend_summary(days, now, rows): the ping count
// and net_usd (the rest of the summary is not read here).
func (c *dkModCtx) kwSpendSummary(rows []jsonObj, days int64, now float64) (int64, float64) {
	cutoff := now - float64(float64(days)*86400.0)
	outcomes := map[string][]float64{}
	for _, r := range rows {
		switch st, _ := ptQGet(r, "status", nil).(string); st {
		case "ok", "error", "timeout", "cancelled":
			k := dkKwKey(dkKwTuple{dkModOr(ptQGet(r, "session_id", nil), "unknown"), ptQGet(r, "action_id", nil)})
			outcomes[k] = append(outcomes[k], dkKwFloatOr0(ptQGet(r, "ts", int64(0))))
		}
	}
	spend, realized := 0.0, 0.0
	var pings int64
	seenRealized, seenLoss := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		ts := dkKwFloatOr0(ptQGet(r, "ts", int64(0)))
		if ts < cutoff {
			continue
		}
		st, _ := ptQGet(r, "status", nil).(string) // "" (no branch) for a non-str status
		sid := dkModOr(ptQGet(r, "session_id", nil), "unknown")
		switch st {
		case "ok", "error", "timeout":
			cost := dkModFloat(dkModOr(ptQGet(r, "cost_usd", 0.0), 0.0))
			if cost <= 0 && ptQTruthy(ptQGet(r, "prefix_proxy", nil)) {
				cost = c.kwPingCostEst(ptQGet(r, "prefix_proxy", nil), ptQGet(r, "model", nil))
			}
			spend += cost
			pings++
			dkKwKey(sid) // per_session.setdefault(sid, ...)
		case "firing":
			k := dkKwKey(dkKwTuple{sid, ptQGet(r, "action_id", nil)})
			claimed := false
			for i, t := range outcomes[k] {
				if t >= ts-0.001 {
					outcomes[k] = append(outcomes[k][:i:i], outcomes[k][i+1:]...)
					claimed = true
					break
				}
			}
			if !claimed {
				spend += dkModFloat(dkModOr(ptQGet(r, "est_cost_usd", 0.0), 0.0))
				pings++
				dkKwKey(sid)
			}
		case "realized":
			if key := ptQGet(r, "pause_key", nil); key != nil {
				k := dkKwKey(key)
				if seenRealized[k] {
					continue
				}
				seenRealized[k] = true
			}
			realized += dkModFloat(dkModOr(ptQGet(r, "realized_usd", 0.0), 0.0))
			dkKwKey(sid)
		case "loss":
			if key := ptQGet(r, "pause_key", nil); key != nil {
				k := dkKwKey(key)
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
func (c *dkModCtx) kwVerifiedSummary(days int64, now float64) (int64, float64) {
	db, ok := sqlConnectRO(c.e.TrendsPath, 150*time.Millisecond)
	if !ok {
		dkModRaise("OperationalError")
	}
	res, err := db.query("SELECT pause_key FROM savings_events WHERE event_type = 'keepwarm_estimated' AND pause_key IS NOT NULL")
	db.close()
	dkModDB(err)
	keys := map[string]bool{}
	for _, row := range res {
		keys[dkKwKey(row[0])] = true
	}
	var rows []jsonObj
	for _, r := range c.loadLedgerRows() {
		if !dkModStrIs(ptQGet(r, "status", nil), "realized") || keys[dkKwKey(ptQGet(r, "pause_key", nil))] {
			rows = append(rows, r)
		}
	}
	return c.kwSpendSummary(rows, days, now)
}

// ---- gates ---------------------------------------------------------------------

// kwTripwireMode is keepwarm_tripwire_mode().
func (c *dkModCtx) kwTripwireMode() string {
	path := filepath.Join(c.snap, "keepwarm_tripwire.json")
	if _, err := os.Stat(path); err != nil {
		if cls, _ := dkModOSClass(err); cls == "FileNotFoundError" || cls == "NotADirectoryError" || cls == "OSError" {
			return "sustain" // Path.exists() is False
		}
		return "off"
	}
	f := ptQReadJSON(path, false)
	if f.state != jsonFileOK {
		return "off"
	}
	o, isD := f.v.(jsonObj)
	if !isD {
		return "off"
	}
	mode, _ := ptQGet(o, "mode", nil).(string)
	if mode != "sustain" && mode != "probe-only" && mode != "off" {
		return "off"
	}
	switch ptQGet(o, "strikes", int64(0)).(type) {
	case int64, float64, json.Number, bool:
	default:
		return "off"
	}
	return mode
}

// kwTripReason is _trip_reason(facade, now, summary): have=false computes
// the summary.
func (c *dkModCtx) kwTripReason(now float64, have bool, pings int64, net float64) string {
	if c.kwTripwireMode() == "off" {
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
func (c *dkModCtx) kwLLMPingDisabled() bool {
	low := func(s string) string { return strings.ToLower(stripSpace(s)) }
	kw, ok := c.env("TOKEN_OPTIMIZER_KEEPWARM")
	if !ok {
		kw = "1"
	}
	disable, _ := c.env("TOKEN_OPTIMIZER_KEEPWARM_DISABLE")
	if dkKwOff(low(kw)) {
		return true
	}
	switch low(disable) {
	case "1", "true", "yes", "on":
		return true
	}
	old, set := c.env("TOKEN_OPTIMIZER_KEEPWARM_ALLOW_LLM_PING")
	return set && dkKwOff(low(old))
}

// kwEnabled is keepwarm_auto._enabled(facade).
func (c *dkModCtx) kwEnabled() bool {
	return readConfigFlag(c.e.ptQEnv, "keepwarm_auto", false) == true && !c.kwLLMPingDisabled()
}

// dkKwJSONSaysAPI is _keepwarm_json_says_api(path): "api", "subscription" or "".
func dkKwJSONSaysAPI(path string) string {
	f := ptQReadJSON(path, false)
	if f.state != jsonFileOK {
		return ""
	}
	cfg, isD := f.v.(jsonObj)
	if !isD {
		return ""
	}
	for _, k := range []string{"apiKeyHelper", "primaryApiKey"} {
		if s, isS := ptQGet(cfg, k, nil).(string); isS && stripSpace(s) != "" {
			return "api"
		}
	}
	if custom, isD := ptQGet(cfg, "customApiKeyResponses", nil).(jsonObj); isD {
		if approved, isL := ptQGet(custom, "approved", nil).([]any); isL && len(approved) > 0 {
			return "api"
		}
	}
	if oauth, isD := ptQGet(cfg, "oauthAccount", nil).(jsonObj); isD && len(oauth) > 0 {
		return "subscription"
	}
	return ""
}

// kwBillingMode is keepwarm_billing_mode(): "api" or "subscription".
func (c *dkModCtx) kwBillingMode() string {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if v, ok := c.env(k); ok && stripSpace(v) != "" {
			return "api"
		}
	}
	if dkKwJSONSaysAPI(filepath.Join(c.e.Home, ".claude.json")) == "api" {
		return "api"
	}
	if dkKwJSONSaysAPI(filepath.Join(c.e.claudeDir, "settings.json")) == "api" {
		return "api"
	}
	return "subscription"
}

// kwConsent is keepwarm_consent().
func (c *dkModCtx) kwConsent() string {
	v := readConfigFlag(c.e.ptQEnv, "v5_keepwarm", nil)
	if b, isB := v.(bool); isB {
		if b {
			return "enabled"
		}
		return "declined"
	}
	if s, isS := readConfigFlag(c.e.ptQEnv, "keepwarm_consent", "unasked").(string); isS {
		switch s {
		case "unasked", "asked", "declined", "enabled":
			return s
		}
	}
	return "unasked"
}

// kwPreferenceDisabled is keepwarm_safety._headless_preference_disabled(facade, os.environ).
func (c *dkModCtx) kwPreferenceDisabled() string {
	if v, _ := c.env("TOKEN_OPTIMIZER_KEEPWARM_PING"); v != "" {
		return "ping-process"
	}
	if c.kwLLMPingDisabled() {
		return "kill-switch"
	}
	hl, ok := c.env("TOKEN_OPTIMIZER_KEEPWARM_HEADLESS")
	if !ok {
		hl = "on"
	}
	if dkKwOff(strings.ToLower(stripSpace(hl))) || readConfigFlag(c.e.ptQEnv, "keepwarm_auto", nil) == false {
		return "settings-disabled"
	}
	if c.kwConsent() == "declined" {
		return "consent-declined"
	}
	return ""
}

func (c *dkModCtx) kwLatchPath() string { return filepath.Join(c.snap, "keepwarm-headless-unproved") }

// kwLatchReason is keepwarm_safety._headless_latch_reason(facade) ("" = None).
// Python's open() reports no winerror, so no read is retried.
func (c *dkModCtx) kwLatchReason() string {
	path := c.kwLatchPath()
	if isSymlink(path) {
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
	fields := strings.FieldsFunc(text, isPySpace)
	if len(fields) > 0 && fields[0] == "pending" {
		st, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return ""
			}
			return "accounting-unavailable"
		}
		if age := ptNow() - dkModMtime(st); 0 <= age && age < 200 {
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
	for !eof && utf8.RuneCountInString(dkModUniversal(string(out))) <= n {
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
	text := dkModUniversal(string(out))
	if r := []rune(text); len(r) > n {
		text = string(r[:n])
	}
	return text, nil, false
}

// kwHeadlessDisabled is keepwarm_safety.headless_disabled(facade) ("" = None).
func (c *dkModCtx) kwHeadlessDisabled() string {
	if r := c.kwPreferenceDisabled(); r != "" {
		return r
	}
	return c.kwLatchReason()
}

// kwReadHistory is keepwarm_auto._read_history(facade): {} on a read or
// decode error.
func (c *dkModCtx) kwReadHistory() any {
	f := ptQReadJSON(filepath.Join(c.snap, "keepwarm_return_history.json"), false)
	if f.state != jsonFileOK {
		return jsonObj{}
	}
	return f.v
}

// dkKwDictGet is d.get(key, def) where d must be a dict (else AttributeError).
func dkKwDictGet(d any, key string, def any) any {
	o, isD := d.(jsonObj)
	if !isD {
		dkModRaise("AttributeError")
	}
	return ptQGet(o, key, def)
}

// ---- decide ----------------------------------------------------------------------

// dkKwIn is decide()'s arguments.
type dkKwIn struct {
	sid        any
	ctx        any
	idle       float64
	model      any
	lifetime   int64
	five, week any
	now        float64
	headless   bool
	rows       []jsonObj
	haveRows   bool // rows is not None
}

// kwDecide is keepwarm_auto.decide(facade, ...).
func (c *dkModCtx) kwDecide(in dkKwIn) (res jsonObj) {
	out := jsonObj{{"action", "stop"}, {"reason", "error"}, {"p_return", 0.0}, {"ping_cost_usd", 0.0},
		{"avoided_usd", 0.0}, {"caps", dkKwCaps(0, 0, 0)}}
	// except Exception: the result built so far, with reason "error"
	if dkModTry(func() { res = c.kwDecideRun(in, &out) }) != "" {
		return dkModSet(out, "reason", "error")
	}
	return res
}

// kwDecideRun is decide's try block; *outp is the result it builds (as it
// stands when an exception escapes).
func (c *dkModCtx) kwDecideRun(in dkKwIn, outp *jsonObj) jsonObj {
	out := *outp
	defer func() { *outp = out }()
	stop := func(reason string) jsonObj { return dkModSet(out, "reason", reason) }
	now := in.now
	if in.headless {
		if reason := c.kwHeadlessDisabled(); reason != "" {
			return stop(reason)
		}
	} else if !c.kwEnabled() {
		return stop("off")
	}
	if trip := c.kwTripReason(now, false, 0, 0); trip != "" {
		return stop(trip)
	}
	if in.lifetime != dkKwLifetime {
		return stop("lifetime")
	}
	if dkKwLT(in.ctx, int64(dkKwMinContext)) {
		return stop("small")
	}
	if !c.isPriced(in.model) {
		return stop("unpriced")
	}
	for _, pct := range []any{in.five, in.week} {
		if pct == nil {
			continue
		}
		if !dkKwIsNum(pct) || !dkModFinite64(dkKwArith(pct)) || dkKwLT(pct, int64(0)) {
			return stop("meters-unknown")
		}
	}
	if (in.five != nil && dkKwGE(in.five, int64(80))) || (in.week != nil && dkKwGE(in.week, int64(90))) {
		return stop("limits")
	}
	if (in.five == nil || in.week == nil) && c.kwBillingMode() != "api" {
		return stop("meters-unknown")
	}
	if !dkModFinite64(in.idle) || in.idle < 0 {
		return out
	}
	rows := in.rows
	if !in.haveRows {
		var reason string
		if rows, reason = c.readLedgerStrict(); reason != "" {
			return stop(reason)
		}
	}
	for _, r := range dkKwAutoRows(rows) {
		if stamp := dkModFloat(dkKwGet(r, "ts")); !dkModFinite64(stamp) || stamp > now {
			return stop("accounting-unavailable")
		}
	}
	caps := dkKwCapCounts(rows, in.sid, now-in.idle, now)
	out = dkModSet(out, "caps", caps)
	for i, reason := range []string{"cap-pause", "cap-session", "cap-day"} {
		if caps[i].v.(int64) == 0 {
			return stop(reason)
		}
	}
	if dkKwFailed(rows, now, 1, in.sid, false) > 0 {
		return stop("failed-proof")
	}
	history := c.kwReadHistory()
	if age := now - dkKwArith(dkKwDictGet(history, "built_at", int64(0))); !(0 <= age && age <= 7*dkKwDay) {
		return stop("no-history")
	}
	bucket := dkKwBuckets[0]
	for _, b := range dkKwBuckets[1:] {
		if math.Abs(float64(b)-in.idle) < math.Abs(float64(bucket)-in.idle) {
			bucket = b
		}
	}
	counts := dkKwDictGet(dkKwDictGet(history, "buckets", jsonObj{}), strconv.FormatInt(bucket, 10), jsonObj{})
	atRisk, okA := dkModPyInt(dkKwDictGet(counts, "at_risk", nil))
	returned, okR := dkModPyInt(dkKwDictGet(counts, "returned", nil))
	if !okA || !okR || atRisk < 20 || returned < 0 || returned > atRisk {
		return stop("no-history")
	}
	probability := float64(returned) / float64(atRisk+10)
	ctx, isInt := dkModPyInt(in.ctx)
	if !isInt {
		ptQFail("decide() with a context that is not an int")
	}
	model := in.model.(string) // _is_priced_model accepted it
	ping := c.pingCostEst(ctx, model)
	if full := c.cost(model, 1000, 0, ctx, 0, 0, 0); full > ping {
		ping = full
	}
	avoided := c.cost(model, 0, 0, 0, ctx, ctx, 0) - c.cost(model, 0, 0, ctx, 0, 0, 0)
	if !dkModFinite64(ping) || ping <= 0 || !dkModFinite64(avoided) || avoided <= 0 {
		return out
	}
	out = dkModSet(out, "p_return", probability)
	out = dkModSet(out, "ping_cost_usd", ping)
	out = dkModSet(out, "avoided_usd", avoided)
	if float64(probability*avoided) < float64(dkKwMargin*ping) {
		return stop("not-worth-it")
	}
	out = dkModSet(out, "action", "ping")
	return stop("due")
}

// ---- health ----------------------------------------------------------------------

// kwHealth is keepwarm_auto.health_block(facade).
func (c *dkModCtx) kwHealth() jsonObj {
	cfg := jsonObj{{"state", "off"}, {"reason", "off"}, {"pings_7d", int64(0)}, {"proof_failed_7d", int64(0)},
		{"net_usd_7d", nil}, {"caps", dkKwCaps(0, 0, 0)}}
	if dkModTry(func() { c.kwHealthRun(&cfg) }) != "" {
		// except Exception: the block built so far, stopped for accounting
		state := ptQGet(cfg, "state", nil)
		if dkModStrIs(state, "on") {
			state = "stopped"
		}
		cfg = dkModSet(dkModSet(cfg, "reason", "accounting-unavailable"), "state", state)
		if dkModStrIs(ptQGet(cfg, "headless_state", nil), "on") {
			cfg = dkModSet(dkModSet(cfg, "headless_state", "stopped"), "headless_reason", "accounting-unavailable")
		}
	}
	return cfg
}

// kwHealthRun is health_block's try block: it fills *cfgp.
func (c *dkModCtx) kwHealthRun(cfgp *jsonObj) {
	cfg := *cfgp
	defer func() { *cfgp = cfg }()
	enabled := c.kwEnabled()
	headless := c.kwHeadlessDisabled()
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
	cfg = dkModSet(dkModSet(dkModSet(dkModSet(cfg, "state", state), "reason", reason), "headless_state", hstate),
		"headless_reason", hreason)
	now := ptNow()
	rows := c.loadLedgerRows()
	pings, net := c.kwVerifiedSummary(7, now)
	failed := dkKwFailed(rows, now, 7, nil, true)
	caps := dkKwCapCounts(rows, nil, now, now)
	cfg = dkModSet(dkModSet(dkModSet(dkModSet(cfg, "pings_7d", pings), "net_usd_7d", net), "proof_failed_7d", int64(failed)),
		"caps", caps)
	if trip := c.kwTripReason(now, true, pings, net); trip != "" {
		st := "off"
		if enabled {
			st = "stopped"
		}
		cfg = dkModSet(dkModSet(cfg, "state", st), "reason", trip)
		if hstate == "on" {
			cfg = dkModSet(dkModSet(cfg, "headless_state", "stopped"), "headless_reason", trip)
		}
	}
}

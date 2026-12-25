package keepwarm

// db_cache_keepwarm.go: the keep-warm parts of the dashboard's cache_health card (unit "cache",
// see db_cache_windows.go): cache_health["keepwarm"] and cache_health["keepwarm_auto"].
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/cache_policy.py keepwarm_cache_health_block (Windows: the platform-gap tile; the
//	  keepwarm_report it builds first is read-only and discarded there, so it is not ported),
//	  _keepwarm_llm_ping_disabled, keepwarm_consent, keepwarm_tripwire_mode,
//	  _valid_keepwarm_tripwire_payload, _keepwarm_load_ledger_rows, keepwarm_spend_summary
//	  (the pings and net_usd it returns), _keepwarm_ping_cost_est, _keepwarm_model_norm
//	_measure/keepwarm_auto.py health_block, _enabled, _caps, _auto_rows, _attempt_id, _cap_counts,
//	  _failed_attempts, _trip_reason, read_ledger(strict=False), retry_accounting_read
//	_measure/keepwarm_economics.py verified_summary, claim_outcome
//	_measure/keepwarm_safety.py headless_disabled, _headless_preference_disabled,
//	  _headless_latch_reason (the POSIX owner check is not reached on Windows)
//	measure.py _KEEPWARM_* constants, _KEEPWARM_INPUT_USD_PER_TOKEN /
//	  _KEEPWARM_CACHE_READ_USD_PER_TOKEN (_keepwarm_derive_pricing: the anthropic cards)

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func DbCacheThrow(why string) { panic(dbcore.CacheRaise{Why: why}) }

// DbCacheTry runs fn as a `try: ... except Exception:` block: raised reports a dbcore.CacheRaise.
func DbCacheTry(fn func()) (raised bool) {
	_, raised = platform.CatchAs[dbcore.CacheRaise](fn)
	return raised
}

// DbCacheUniversalNewlines is text-mode reading's newline translation.
func DbCacheUniversalNewlines(s string) string {
	if strings.Contains(s, "\r") {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
	}
	return s
}

// DbCacheKeepwarmBlock is keepwarm_cache_health_block(days=30) on Windows.
func DbCacheKeepwarmBlock() pyx.Dict {
	return pyx.Dict{{K: "state", V: "platform-gap"}, {K: "runtime", V: "claude"}, {K: "platform", V: "Windows"},
		{K: "note", V: "Keep-warm is unavailable on Windows."}}
}

// keepwarm_auto caps.
const (
	dbCacheMaxPerPause      = 2
	dbCacheMaxPerSessionDay = 4
	dbCacheMaxPerDay        = 8
	dbCacheDay              = 86400
)

// dbCacheCaps is keepwarm_auto._caps(pause, session, day).
func dbCacheCaps(pause, session, day int64) pyx.Dict {
	left := func(limit, n int64) int64 { return max(0, limit-n) }
	return pyx.Dict{{K: "pause_left", V: left(dbCacheMaxPerPause, pause)},
		{K: "session_day_left", V: left(dbCacheMaxPerSessionDay, session)},
		{K: "day_left", V: left(dbCacheMaxPerDay, day)}}
}

// DbCacheKeepwarmAuto mirrors keepwarm_auto.health_block(facade).
func DbCacheKeepwarmAuto(c *dbcore.Ctx) pyx.Dict {
	cfg := pyx.Dict{{K: "state", V: "off"}, {K: "reason", V: "off"}, {K: "pings_7d", V: int64(0)}, {K: "proof_failed_7d", V: int64(0)},
		{K: "net_usd_7d", V: nil}, {K: "caps", V: dbCacheCaps(0, 0, 0)}}
	set := func(k string, v any) { dbcore.PricingSetKey(&cfg, k, v) }
	if DbCacheTry(func() {
		enabled := dbCacheKWEnabled(c)
		headless := DbCacheHeadlessDisabled(c)
		state, reason := "off", "off"
		if enabled {
			state, reason = "on", "enabled"
		}
		hs := "off"
		switch headless {
		case "":
			hs = "on"
		case "headless-proof":
			hs = "stopped"
		}
		var hr any
		if headless != "" {
			hr = headless
		}
		set("state", state)
		set("reason", reason)
		set("headless_state", hs)
		set("headless_reason", hr)
		now := dbcore.Epoch(c.Now())
		rows := DbCacheLedgerRows(c)
		pings, net := dbCacheVerifiedSummary(c, rows, 7, now)
		failed := dbCacheFailedAttempts(rows, now, 7)
		caps := dbCacheCapCounts(rows, now)
		set("pings_7d", pings)
		set("net_usd_7d", net)
		set("proof_failed_7d", failed)
		set("caps", caps)
		if trip := dbCacheTripReason(c, pings, net); trip != "" {
			st := "off"
			if enabled {
				st = "stopped"
			}
			set("state", st)
			set("reason", trip)
			if pyx.DictGetOr(cfg, "headless_state", nil) == "on" {
				set("headless_state", "stopped")
				set("headless_reason", trip)
			}
		}
	}) {
		set("reason", "accounting-unavailable")
		if pyx.DictGetOr(cfg, "state", nil) == "on" {
			set("state", "stopped")
		}
		if pyx.DictGetOr(cfg, "headless_state", nil) == "on" {
			set("headless_state", "stopped")
			set("headless_reason", "accounting-unavailable")
		}
	}
	return cfg
}

// ---- flags and environment ----------------------------------------------------------------

func dbCacheOffWord(s string) bool {
	switch strings.ToLower(pyx.StripSpace(s)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// dbCacheLLMPingDisabled is cache_policy._keepwarm_llm_ping_disabled(os.environ). An unset
// variable and an empty one decide the same way, so Getenv's "" stands for both.
func dbCacheLLMPingDisabled(c *dbcore.Ctx) bool {
	if dbCacheOffWord(c.Getenv("TOKEN_OPTIMIZER_KEEPWARM")) {
		return true
	}
	switch strings.ToLower(pyx.StripSpace(c.Getenv("TOKEN_OPTIMIZER_KEEPWARM_DISABLE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return dbCacheOffWord(c.Getenv("TOKEN_OPTIMIZER_KEEPWARM_ALLOW_LLM_PING"))
}

// dbCacheKWEnabled is keepwarm_auto._enabled(facade).
func dbCacheKWEnabled(c *dbcore.Ctx) bool {
	return c.Flag("keepwarm_auto", false) == true && !dbCacheLLMPingDisabled(c)
}

// dbCacheConsent is cache_policy.keepwarm_consent().
func dbCacheConsent(c *dbcore.Ctx) string {
	if b, ok := c.Flag("v5_keepwarm", nil).(bool); ok {
		if b {
			return "enabled"
		}
		return "declined"
	}
	if s, ok := c.Flag("keepwarm_consent", "unasked").(string); ok {
		switch s {
		case "unasked", "asked", "declined", "enabled":
			return s
		}
	}
	return "unasked"
}

// DbCacheHeadlessDisabled is DkModCtx.KwHeadlessDisabled for a dashboard context.
func DbCacheHeadlessDisabled(c *dbcore.Ctx) string {
	if c.Getenv("TOKEN_OPTIMIZER_KEEPWARM_PING") != "" {
		return "ping-process"
	}
	if dbCacheLLMPingDisabled(c) {
		return "kill-switch"
	}
	if dbCacheOffWord(c.Getenv("TOKEN_OPTIMIZER_KEEPWARM_HEADLESS")) || c.Flag("keepwarm_auto", nil) == false {
		return "settings-disabled"
	}
	switch dbCacheConsent(c) {
	case "declined":
		return "consent-declined"
	case "enabled":
	default:
		if c.Flag("keepwarm_auto", nil) != true {
			return "settings-disabled"
		}
	}
	return dbCacheLatchReason(c)
}

// dbCacheLockedErr is keepwarm_auto.accounting_error(exc) == "ledger-locked": a Windows sharing
// (32) or lock (33) violation.
func dbCacheLockedErr(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == 32 || errno == 33)
}

// dbCacheLatchReason is keepwarm_safety._headless_latch_reason(facade) on Windows ("" = None).
func dbCacheLatchReason(c *dbcore.Ctx) string {
	path := filepath.Join(c.SnapshotDir, "keepwarm-headless-unproved")
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "headless-proof"
	}
	var data []byte
	var err error
	for attempt := 0; attempt < 3; attempt++ { // retry_accounting_read
		if fi, serr := os.Stat(path); serr == nil && fi.IsDir() {
			return "accounting-unavailable" // open() of a directory: PermissionError
		}
		data, err = os.ReadFile(path)
		if err == nil || !dbCacheLockedErr(err) || attempt == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	switch {
	case err != nil && os.IsNotExist(err):
		return ""
	case err != nil && dbCacheLockedErr(err):
		return "headless-busy"
	case err != nil:
		return "accounting-unavailable"
	}
	// stream.read(128): the first chunk (8 KiB) is decoded strictly.
	if len(data) > 8192 {
		pyx.Fail("db_cache_latch_large")
	}
	if !utf8.Valid(data) {
		return "headless-proof" // UnicodeError
	}
	text := []rune(DbCacheUniversalNewlines(string(data)))
	if len(text) > 128 {
		text = text[:128]
	}
	state := pyx.SplitSpace(string(text))
	if len(state) > 0 && state[0] == "pending" {
		fi, err := os.Stat(path)
		switch {
		case err != nil && os.IsNotExist(err):
			return ""
		case err != nil && dbCacheLockedErr(err):
			return "headless-busy"
		case err != nil:
			return "accounting-unavailable"
		}
		if age := float64(dbcore.Epoch(c.Now()) - ColStatMtime(fi)); age >= 0 && age < 200 {
			return "headless-busy"
		}
	}
	return "headless-proof"
}

// ---- the ledger ----------------------------------------------------------------------------

// DbCacheLedgerRows is cache_policy._keepwarm_load_ledger_rows(): the dict rows of
// SNAPSHOT_DIR/keepwarm_ledger.jsonl (read_ledger(strict=False)); [] on any OSError.
func DbCacheLedgerRows(c *dbcore.Ctx) []pyx.Dict {
	path := filepath.Join(c.SnapshotDir, "keepwarm_ledger.jsonl")
	var text string
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		text, err = codemap.ReadText(path)
		if err == nil || !dbCacheLockedErr(err) {
			break
		}
		if attempt < 2 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err != nil {
		return nil
	}
	var rows []pyx.Dict
	for _, line := range strings.SplitAfter(text, "\n") {
		if pyx.StripSpace(line) == "" {
			continue
		}
		v, err := pyx.Loads(line)
		if err == pyx.ErrPyJSONUnsure {
			pyx.Fail("db_cache_ledger_json_unsure")
		}
		if row, ok := v.(pyx.Dict); err == nil && ok {
			rows = append(rows, row)
		}
	}
	return rows
}

// DbCacheHashKey is a stand-in for hash()/== of a hashable Python value (a set member or dict
// key): equal values (1 == 1.0 == True) share a key, different types never collide. An
// unhashable value (list, dict) raises TypeError.
func DbCacheHashKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "z"
	case string:
		return "s" + x
	case []byte:
		return "b" + string(x)
	case []any, pyx.Dict, map[string]any:
		DbCacheThrow("unhashable")
	}
	n, ok := pyx.NumOf(v)
	if !ok {
		pyx.Fail("db_cache_hash_of_unexpected_type")
	}
	if !n.IsF {
		return "n" + strconv.FormatInt(n.I, 10)
	}
	switch {
	case n.F != n.F:
		pyx.Fail("db_cache_hash_of_nan") // NaN is only equal to itself by identity
	case n.F == 0:
		return "n0"
	case n.F == math.Trunc(n.F) && !math.IsInf(n.F, 0):
		return "n" + strconv.FormatFloat(n.F, 'f', 0, 64)
	}
	return "f" + strconv.FormatFloat(n.F, 'g', -1, 64)
}

// DbCacheTupleKey is DbCacheHashKey for a tuple of values.
func DbCacheTupleKey(items ...any) string {
	k := "t" + strconv.Itoa(len(items))
	for _, it := range items {
		h := DbCacheHashKey(it)
		k += "|" + strconv.Itoa(len(h)) + ":" + h
	}
	return k
}

// DbCacheStatus is row.get("status").
func DbCacheStatus(row pyx.Dict) any { return pyx.DictGetOr(row, "status", nil) }

// dbCacheAutoRow is a row of keepwarm_auto._auto_rows(rows).
func dbCacheAutoRow(row pyx.Dict) bool {
	src := pyx.DictGetOr(row, "source", nil)
	return (src == "claude-code-mod" || src == "keepwarm-headless") &&
		pyx.DictGetOr(row, "action", nil) == "warm" && pyx.DictGetOr(row, "auto", nil) == true
}

// dbCacheAttemptID is the hash key of keepwarm_auto._attempt_id(row).
func dbCacheAttemptID(row pyx.Dict) string {
	if v := pyx.DictGetOr(row, "action_id", nil); pyx.PtQTruthy(v) {
		return DbCacheHashKey(v)
	}
	if v := pyx.DictGetOr(row, "attempt_key", nil); pyx.PtQTruthy(v) {
		return DbCacheHashKey(v)
	}
	return DbCacheTupleKey(pyx.DictGetOr(row, "session_id", nil), pyx.DictGetOr(row, "ts", nil))
}

// dbCacheRowTS is float(row['ts']) (KeyError, TypeError and ValueError raise).
func dbCacheRowTS(row pyx.Dict) float64 {
	v, has := pyx.DictGet(row, "ts")
	if !has {
		DbCacheThrow("KeyError: ts")
	}
	f, code := pyx.FloatAny(v)
	if code != pyx.FloatOK {
		DbCacheThrow("float(ts)")
	}
	return f
}

// dbCacheFailedAttempts is len(keepwarm_auto._failed_attempts(rows, now, days)).
func dbCacheFailedAttempts(rows []pyx.Dict, now float64, days int64) int64 {
	lo := float64(now - float64(days*dbCacheDay))
	ids := map[string]bool{}
	for _, row := range rows {
		if !dbCacheAutoRow(row) || pyx.DictGetOr(row, "proof", nil) != false {
			continue
		}
		if ts := dbCacheRowTS(row); !(lo <= ts && ts <= now) {
			continue
		}
		ids[dbCacheAttemptID(row)] = true
	}
	return int64(len(ids))
}

// dbCacheCapCounts is keepwarm_auto._cap_counts(rows, None, now, now).
func dbCacheCapCounts(rows []pyx.Dict, now float64) pyx.Dict {
	cancelled := map[string]bool{}
	for _, row := range rows {
		if DbCacheStatus(row) == "cancelled" {
			cancelled[dbCacheAttemptID(row)] = true
		}
	}
	type attempt struct {
		sidNone bool
		ts      float64
	}
	attempts := map[string]attempt{}
	for _, row := range rows {
		if !dbCacheAutoRow(row) {
			continue
		}
		id := dbCacheAttemptID(row)
		st := DbCacheStatus(row)
		if cancelled[id] || !(st == "firing" || st == "ok" || st == "error" || st == "timeout") {
			continue
		}
		ts := dbCacheRowTS(row)
		if a, ok := attempts[id]; !ok || ts < a.ts {
			attempts[id] = attempt{pyx.DictGetOr(row, "session_id", nil) == nil, ts}
		}
	}
	dayAgo := float64(now - dbCacheDay)
	var pause, session, day int64
	for _, a := range attempts {
		if a.sidNone && now <= a.ts && a.ts <= now {
			pause++
		}
		if a.sidNone && dayAgo <= a.ts && a.ts <= now {
			session++
		}
		if dayAgo <= a.ts && a.ts <= now {
			day++
		}
	}
	return dbCacheCaps(pause, session, day)
}

// ---- spend ---------------------------------------------------------------------------------

// dbCacheVerifiedSummary is keepwarm_economics.verified_summary(facade, days, now): pings and
// net_usd of keepwarm_spend_summary over the ledger rows, a realized row only when trends.db
// holds its keepwarm_estimated pause_key. rows is the ledger as already read.
func dbCacheVerifiedSummary(c *dbcore.Ctx, rows []pyx.Dict, days int64, now float64) (int64, float64) {
	db, err := c.DB()
	if err != nil {
		DbCacheThrow("trends.db")
	}
	res, err := db.Query("SELECT pause_key FROM savings_events WHERE event_type = 'keepwarm_estimated' AND pause_key IS NOT NULL")
	if err != nil {
		DbCacheThrow("savings_events")
	}
	keys := map[string]bool{}
	for _, r := range res {
		keys[DbCacheHashKey(r[0])] = true
	}
	var kept []pyx.Dict
	for _, row := range rows {
		if DbCacheStatus(row) != "realized" || keys[DbCacheHashKey(pyx.DictGetOr(row, "pause_key", nil))] {
			kept = append(kept, row)
		}
	}
	return dbCacheSpendSummary(c, kept, days, now)
}

// DbCacheFloatOr0 is float(v or 0.0): ok=false where float() raises.
func DbCacheFloatOr0(v any) (float64, bool) {
	if !pyx.PtQTruthy(v) {
		return 0, true
	}
	f, code := pyx.FloatAny(v)
	return f, code == pyx.FloatOK
}

// DbCacheMustFloatOr0 is float(v or 0.0) outside a try.
func DbCacheMustFloatOr0(v any) float64 {
	f, ok := DbCacheFloatOr0(v)
	if !ok {
		DbCacheThrow("float()")
	}
	return f
}

// dbCacheSpendSummary is cache_policy.keepwarm_spend_summary(days, now, rows): its "pings" and
// "net_usd" (the per-session table is built only for the exceptions it can raise).
func dbCacheSpendSummary(c *dbcore.Ctx, rows []pyx.Dict, days int64, now float64) (int64, float64) {
	cutoff := float64(now - float64(float64(days)*86400.0))
	tsOf := func(r pyx.Dict) float64 {
		f, ok := DbCacheFloatOr0(pyx.DictGetOr(r, "ts", int64(0)))
		if !ok {
			return 0.0
		}
		return f
	}
	sidOf := func(r pyx.Dict) any {
		if v := pyx.DictGetOr(r, "session_id", nil); pyx.PtQTruthy(v) {
			return v
		}
		return "unknown"
	}
	outcomes := map[string][]float64{}
	for _, r := range rows {
		switch DbCacheStatus(r) {
		case "ok", "error", "timeout", "cancelled":
			ots := tsOf(r)
			k := DbCacheTupleKey(sidOf(r), pyx.DictGetOr(r, "action_id", nil))
			outcomes[k] = append(outcomes[k], ots)
		}
	}
	spend, realized := 0.0, 0.0
	var pings int64
	seenRealized, seenLoss := map[string]bool{}, map[string]bool{}
	for _, r := range rows {
		ts := tsOf(r)
		if ts < cutoff {
			continue
		}
		st := DbCacheStatus(r)
		sid := sidOf(r)
		switch st {
		case "ok", "error", "timeout":
			cost := DbCacheMustFloatOr0(pyx.DictGetOr(r, "cost_usd", 0.0))
			if cost <= 0 && pyx.PtQTruthy(pyx.DictGetOr(r, "prefix_proxy", nil)) {
				cost = DbCachePingCostEst(c, pyx.DictGetOr(r, "prefix_proxy", nil), pyx.DictGetOr(r, "model", nil))
			}
			spend = float64(spend + cost)
			pings++
			DbCacheHashKey(sid) // per_session.setdefault(sid, ...)
		case "firing":
			k := DbCacheTupleKey(sid, pyx.DictGetOr(r, "action_id", nil))
			sib := outcomes[k]
			claimed := false
			for i, at := range sib { // keepwarm_economics.claim_outcome
				if at >= float64(ts-0.001) {
					outcomes[k] = append(sib[:i:i], sib[i+1:]...)
					claimed = true
					break
				}
			}
			if !claimed {
				est := DbCacheMustFloatOr0(pyx.DictGetOr(r, "est_cost_usd", 0.0))
				spend = float64(spend + est)
				pings++
				DbCacheHashKey(sid)
			}
		case "realized", "loss":
			seen := seenRealized
			if st == "loss" {
				seen = seenLoss
			}
			if key := pyx.DictGetOr(r, "pause_key", nil); key != nil {
				h := DbCacheHashKey(key)
				if seen[h] {
					continue
				}
				seen[h] = true
			}
			if st == "realized" {
				realized = float64(realized + DbCacheMustFloatOr0(pyx.DictGetOr(r, "realized_usd", 0.0)))
				DbCacheHashKey(sid)
			}
		}
	}
	diff := float64(realized - spend)
	if math.IsInf(diff, 0) || diff != diff {
		pyx.Fail("db_cache_spend_not_finite") // round() keeps it; json.dumps writes Infinity / NaN
	}
	return pings, pyx.RoundN(pyx.Fl(diff), 6).F
}

// DbCachePingCostEst is cache_policy._keepwarm_ping_cost_est(prefix_tokens, model): the per-token
// rates come from the anthropic tier's cards (_keepwarm_derive_pricing), keyed by
// _keepwarm_model_norm(model).
func DbCachePingCostEst(c *dbcore.Ctx, prefixTokens, model any) float64 {
	cards := dbcore.PricingTierData(c, "anthropic").Models
	key := "sonnet"
	if pyx.PtQTruthy(model) {
		s, ok := model.(string)
		if !ok {
			pyx.Fail("db_cache_ping_model_not_str")
		}
		if n, ok := prices.ColNormalizeModelName(s); ok {
			if _, priced := cards[n]; priced {
				key = n
			}
		}
	}
	card, ok := cards[key]
	if !ok {
		pyx.Fail("db_cache_ping_no_sonnet_card")
	}
	readRate := float64(card["cache_read"] / 1_000_000)
	inputRate := float64(card["input"] / 1_000_000)
	prefix, ok := dbcore.PricingIntStrict(prefixTokens)
	if !ok {
		prefix = 0
	}
	prefix = max(0, prefix)
	read := pyx.MulN(pyx.MulN(pyx.I(prefix), pyx.Fl(readRate)), pyx.Fl(1.05)).F
	return float64(read + float64(1000*inputRate))
}

// ---- tripwire --------------------------------------------------------------------------------

// dbCacheTripwireMode is cache_policy.keepwarm_tripwire_mode(): "sustain" without a sidecar,
// "off" for one that does not parse or validate.
func dbCacheTripwireMode(c *dbcore.Ctx) string {
	path := filepath.Join(c.SnapshotDir, "keepwarm_tripwire.json")
	if _, err := os.Stat(path); err != nil {
		return "sustain"
	}
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return "off"
	}
	v, err := pyx.Loads(DbCacheUniversalNewlines(string(data)))
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("db_cache_tripwire_json_unsure")
	}
	d, ok := v.(pyx.Dict)
	if err != nil || !ok {
		return "off"
	}
	mode, _ := pyx.DictGetOr(d, "mode", nil).(string)
	switch mode {
	case "sustain", "probe-only", "off":
	default:
		return "off"
	}
	if _, isNum := pyx.NumOf(pyx.DictGetOr(d, "strikes", int64(0))); !isNum {
		return "off"
	}
	return mode
}

// dbCacheTripReason is keepwarm_auto._trip_reason(facade, now, summary) ("" = None).
func dbCacheTripReason(c *dbcore.Ctx, pings int64, net float64) string {
	if dbCacheTripwireMode(c) == "off" {
		return "tripwire"
	}
	if pings >= 5 && net < 0 {
		return "tripwire"
	}
	return ""
}

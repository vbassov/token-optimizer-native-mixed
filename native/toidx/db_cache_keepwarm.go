package main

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
)

// dbCacheRaise is an exception Python raises (and a caller up the stack catches).
type dbCacheRaise struct{ why string }

func dbCacheThrow(why string) { panic(dbCacheRaise{why}) }

// dbCacheTry runs fn as a `try: ... except Exception:` block: raised reports a dbCacheRaise.
func dbCacheTry(fn func()) (raised bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dbCacheRaise); ok {
				raised = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return false
}

// dbCacheUniversalNewlines is text-mode reading's newline translation.
func dbCacheUniversalNewlines(s string) string {
	if strings.Contains(s, "\r") {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
	}
	return s
}

// dbCacheKeepwarmBlock is keepwarm_cache_health_block(days=30) on Windows.
func dbCacheKeepwarmBlock() jsonObj {
	return jsonObj{{"state", "platform-gap"}, {"runtime", "claude"}, {"platform", "Windows"},
		{"note", "Keep-warm is unavailable on Windows."}}
}

// keepwarm_auto caps.
const (
	dbCacheMaxPerPause      = 2
	dbCacheMaxPerSessionDay = 4
	dbCacheMaxPerDay        = 8
	dbCacheDay              = 86400
)

// dbCacheCaps is keepwarm_auto._caps(pause, session, day).
func dbCacheCaps(pause, session, day int64) jsonObj {
	left := func(limit, n int64) int64 { return max(0, limit-n) }
	return jsonObj{{"pause_left", left(dbCacheMaxPerPause, pause)},
		{"session_day_left", left(dbCacheMaxPerSessionDay, session)},
		{"day_left", left(dbCacheMaxPerDay, day)}}
}

// dbCacheKeepwarmAuto mirrors keepwarm_auto.health_block(facade).
func dbCacheKeepwarmAuto(c *dbCtx) jsonObj {
	cfg := jsonObj{{"state", "off"}, {"reason", "off"}, {"pings_7d", int64(0)}, {"proof_failed_7d", int64(0)},
		{"net_usd_7d", nil}, {"caps", dbCacheCaps(0, 0, 0)}}
	set := func(k string, v any) { dbPricingSetKey(&cfg, k, v) }
	if dbCacheTry(func() {
		enabled := dbCacheKWEnabled(c)
		headless := dbCacheHeadlessDisabled(c)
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
		now := dbEpoch(c.Now())
		rows := dbCacheLedgerRows(c)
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
			if ptQGet(cfg, "headless_state", nil) == "on" {
				set("headless_state", "stopped")
				set("headless_reason", trip)
			}
		}
	}) {
		set("reason", "accounting-unavailable")
		if ptQGet(cfg, "state", nil) == "on" {
			set("state", "stopped")
		}
		if ptQGet(cfg, "headless_state", nil) == "on" {
			set("headless_state", "stopped")
			set("headless_reason", "accounting-unavailable")
		}
	}
	return cfg
}

// ---- flags and environment ----------------------------------------------------------------

func dbCacheOffWord(s string) bool {
	switch strings.ToLower(stripSpace(s)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// dbCacheLLMPingDisabled is cache_policy._keepwarm_llm_ping_disabled(os.environ). An unset
// variable and an empty one decide the same way, so Getenv's "" stands for both.
func dbCacheLLMPingDisabled(c *dbCtx) bool {
	if dbCacheOffWord(c.Getenv("TOKEN_OPTIMIZER_KEEPWARM")) {
		return true
	}
	switch strings.ToLower(stripSpace(c.Getenv("TOKEN_OPTIMIZER_KEEPWARM_DISABLE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return dbCacheOffWord(c.Getenv("TOKEN_OPTIMIZER_KEEPWARM_ALLOW_LLM_PING"))
}

// dbCacheKWEnabled is keepwarm_auto._enabled(facade).
func dbCacheKWEnabled(c *dbCtx) bool {
	return c.Flag("keepwarm_auto", false) == true && !dbCacheLLMPingDisabled(c)
}

// dbCacheConsent is cache_policy.keepwarm_consent().
func dbCacheConsent(c *dbCtx) string {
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

// dbCacheHeadlessDisabled is keepwarm_safety.headless_disabled(facade) ("" = None).
func dbCacheHeadlessDisabled(c *dbCtx) string {
	if c.Getenv("TOKEN_OPTIMIZER_KEEPWARM_PING") != "" {
		return "ping-process"
	}
	if dbCacheLLMPingDisabled(c) {
		return "kill-switch"
	}
	if dbCacheOffWord(c.Getenv("TOKEN_OPTIMIZER_KEEPWARM_HEADLESS")) || c.Flag("keepwarm_auto", nil) == false {
		return "settings-disabled"
	}
	if dbCacheConsent(c) == "declined" {
		return "consent-declined"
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
func dbCacheLatchReason(c *dbCtx) string {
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
		ptQFail("db_cache_latch_large")
	}
	if !utf8.Valid(data) {
		return "headless-proof" // UnicodeError
	}
	text := []rune(dbCacheUniversalNewlines(string(data)))
	if len(text) > 128 {
		text = text[:128]
	}
	state := splitSpace(string(text))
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
		if age := float64(dbEpoch(c.Now()) - colStatMtime(fi)); age >= 0 && age < 200 {
			return "headless-busy"
		}
	}
	return "headless-proof"
}

// ---- the ledger ----------------------------------------------------------------------------

// dbCacheLedgerRows is cache_policy._keepwarm_load_ledger_rows(): the dict rows of
// SNAPSHOT_DIR/keepwarm_ledger.jsonl (read_ledger(strict=False)); [] on any OSError.
func dbCacheLedgerRows(c *dbCtx) []jsonObj {
	path := filepath.Join(c.SnapshotDir, "keepwarm_ledger.jsonl")
	var text string
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		text, err = cmReadText(path)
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
	var rows []jsonObj
	for _, line := range strings.SplitAfter(text, "\n") {
		if stripSpace(line) == "" {
			continue
		}
		v, err := jsonLoads(line)
		if err == errPyJSONUnsure {
			ptQFail("db_cache_ledger_json_unsure")
		}
		if row, ok := v.(jsonObj); err == nil && ok {
			rows = append(rows, row)
		}
	}
	return rows
}

// dbCacheHashKey is a stand-in for hash()/== of a hashable Python value (a set member or dict
// key): equal values (1 == 1.0 == True) share a key, different types never collide. An
// unhashable value (list, dict) raises TypeError.
func dbCacheHashKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "z"
	case string:
		return "s" + x
	case []byte:
		return "b" + string(x)
	case []any, jsonObj, map[string]any:
		dbCacheThrow("unhashable")
	}
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("db_cache_hash_of_unexpected_type")
	}
	if !n.isF {
		return "n" + strconv.FormatInt(n.i, 10)
	}
	switch {
	case n.f != n.f:
		ptQFail("db_cache_hash_of_nan") // NaN is only equal to itself by identity
	case n.f == 0:
		return "n0"
	case n.f == math.Trunc(n.f) && !math.IsInf(n.f, 0):
		return "n" + strconv.FormatFloat(n.f, 'f', 0, 64)
	}
	return "f" + strconv.FormatFloat(n.f, 'g', -1, 64)
}

// dbCacheTupleKey is dbCacheHashKey for a tuple of values.
func dbCacheTupleKey(items ...any) string {
	k := "t" + strconv.Itoa(len(items))
	for _, it := range items {
		h := dbCacheHashKey(it)
		k += "|" + strconv.Itoa(len(h)) + ":" + h
	}
	return k
}

// dbCacheStatus is row.get("status").
func dbCacheStatus(row jsonObj) any { return ptQGet(row, "status", nil) }

// dbCacheAutoRow is a row of keepwarm_auto._auto_rows(rows).
func dbCacheAutoRow(row jsonObj) bool {
	src := ptQGet(row, "source", nil)
	return (src == "claude-code-mod" || src == "keepwarm-headless") &&
		ptQGet(row, "action", nil) == "warm" && ptQGet(row, "auto", nil) == true
}

// dbCacheAttemptID is the hash key of keepwarm_auto._attempt_id(row).
func dbCacheAttemptID(row jsonObj) string {
	if v := ptQGet(row, "action_id", nil); ptQTruthy(v) {
		return dbCacheHashKey(v)
	}
	if v := ptQGet(row, "attempt_key", nil); ptQTruthy(v) {
		return dbCacheHashKey(v)
	}
	return dbCacheTupleKey(ptQGet(row, "session_id", nil), ptQGet(row, "ts", nil))
}

// dbCacheRowTS is float(row['ts']) (KeyError, TypeError and ValueError raise).
func dbCacheRowTS(row jsonObj) float64 {
	v, has := jsonObjGet(row, "ts")
	if !has {
		dbCacheThrow("KeyError: ts")
	}
	f, code := pyFloatAny(v)
	if code != pyFloatOK {
		dbCacheThrow("float(ts)")
	}
	return f
}

// dbCacheFailedAttempts is len(keepwarm_auto._failed_attempts(rows, now, days)).
func dbCacheFailedAttempts(rows []jsonObj, now float64, days int64) int64 {
	lo := float64(now - float64(days*dbCacheDay))
	ids := map[string]bool{}
	for _, row := range rows {
		if !dbCacheAutoRow(row) || ptQGet(row, "proof", nil) != false {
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
func dbCacheCapCounts(rows []jsonObj, now float64) jsonObj {
	cancelled := map[string]bool{}
	for _, row := range rows {
		if dbCacheStatus(row) == "cancelled" {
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
		st := dbCacheStatus(row)
		if cancelled[id] || !(st == "firing" || st == "ok" || st == "error" || st == "timeout") {
			continue
		}
		ts := dbCacheRowTS(row)
		if a, ok := attempts[id]; !ok || ts < a.ts {
			attempts[id] = attempt{ptQGet(row, "session_id", nil) == nil, ts}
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
func dbCacheVerifiedSummary(c *dbCtx, rows []jsonObj, days int64, now float64) (int64, float64) {
	db, err := c.DB()
	if err != nil {
		dbCacheThrow("trends.db")
	}
	res, err := db.query("SELECT pause_key FROM savings_events WHERE event_type = 'keepwarm_estimated' AND pause_key IS NOT NULL")
	if err != nil {
		dbCacheThrow("savings_events")
	}
	keys := map[string]bool{}
	for _, r := range res {
		keys[dbCacheHashKey(r[0])] = true
	}
	var kept []jsonObj
	for _, row := range rows {
		if dbCacheStatus(row) != "realized" || keys[dbCacheHashKey(ptQGet(row, "pause_key", nil))] {
			kept = append(kept, row)
		}
	}
	return dbCacheSpendSummary(c, kept, days, now)
}

// dbCacheFloatOr0 is float(v or 0.0): ok=false where float() raises.
func dbCacheFloatOr0(v any) (float64, bool) {
	if !ptQTruthy(v) {
		return 0, true
	}
	f, code := pyFloatAny(v)
	return f, code == pyFloatOK
}

// dbCacheMustFloatOr0 is float(v or 0.0) outside a try.
func dbCacheMustFloatOr0(v any) float64 {
	f, ok := dbCacheFloatOr0(v)
	if !ok {
		dbCacheThrow("float()")
	}
	return f
}

// dbCacheSpendSummary is cache_policy.keepwarm_spend_summary(days, now, rows): its "pings" and
// "net_usd" (the per-session table is built only for the exceptions it can raise).
func dbCacheSpendSummary(c *dbCtx, rows []jsonObj, days int64, now float64) (int64, float64) {
	cutoff := float64(now - float64(float64(days)*86400.0))
	tsOf := func(r jsonObj) float64 {
		f, ok := dbCacheFloatOr0(ptQGet(r, "ts", int64(0)))
		if !ok {
			return 0.0
		}
		return f
	}
	sidOf := func(r jsonObj) any {
		if v := ptQGet(r, "session_id", nil); ptQTruthy(v) {
			return v
		}
		return "unknown"
	}
	outcomes := map[string][]float64{}
	for _, r := range rows {
		switch dbCacheStatus(r) {
		case "ok", "error", "timeout", "cancelled":
			ots := tsOf(r)
			k := dbCacheTupleKey(sidOf(r), ptQGet(r, "action_id", nil))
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
		st := dbCacheStatus(r)
		sid := sidOf(r)
		switch st {
		case "ok", "error", "timeout":
			cost := dbCacheMustFloatOr0(ptQGet(r, "cost_usd", 0.0))
			if cost <= 0 && ptQTruthy(ptQGet(r, "prefix_proxy", nil)) {
				cost = dbCachePingCostEst(c, ptQGet(r, "prefix_proxy", nil), ptQGet(r, "model", nil))
			}
			spend = float64(spend + cost)
			pings++
			dbCacheHashKey(sid) // per_session.setdefault(sid, ...)
		case "firing":
			k := dbCacheTupleKey(sid, ptQGet(r, "action_id", nil))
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
				est := dbCacheMustFloatOr0(ptQGet(r, "est_cost_usd", 0.0))
				spend = float64(spend + est)
				pings++
				dbCacheHashKey(sid)
			}
		case "realized", "loss":
			seen := seenRealized
			if st == "loss" {
				seen = seenLoss
			}
			if key := ptQGet(r, "pause_key", nil); key != nil {
				h := dbCacheHashKey(key)
				if seen[h] {
					continue
				}
				seen[h] = true
			}
			if st == "realized" {
				realized = float64(realized + dbCacheMustFloatOr0(ptQGet(r, "realized_usd", 0.0)))
				dbCacheHashKey(sid)
			}
		}
	}
	diff := float64(realized - spend)
	if math.IsInf(diff, 0) || diff != diff {
		ptQFail("db_cache_spend_not_finite") // round() keeps it; json.dumps writes Infinity / NaN
	}
	return pings, pyRoundN(pyFl(diff), 6).f
}

// dbCachePingCostEst is cache_policy._keepwarm_ping_cost_est(prefix_tokens, model): the per-token
// rates come from the anthropic tier's cards (_keepwarm_derive_pricing), keyed by
// _keepwarm_model_norm(model).
func dbCachePingCostEst(c *dbCtx, prefixTokens, model any) float64 {
	cards := dbPricingTierData(c, "anthropic").models
	key := "sonnet"
	if ptQTruthy(model) {
		s, ok := model.(string)
		if !ok {
			ptQFail("db_cache_ping_model_not_str")
		}
		if n, ok := colNormalizeModelName(s); ok {
			if _, priced := cards[n]; priced {
				key = n
			}
		}
	}
	card, ok := cards[key]
	if !ok {
		ptQFail("db_cache_ping_no_sonnet_card")
	}
	readRate := float64(card["cache_read"] / 1_000_000)
	inputRate := float64(card["input"] / 1_000_000)
	prefix, ok := dbPricingIntStrict(prefixTokens)
	if !ok {
		prefix = 0
	}
	prefix = max(0, prefix)
	read := pyMulN(pyMulN(pyI(prefix), pyFl(readRate)), pyFl(1.05)).f
	return float64(read + float64(1000*inputRate))
}

// ---- tripwire --------------------------------------------------------------------------------

// dbCacheTripwireMode is cache_policy.keepwarm_tripwire_mode(): "sustain" without a sidecar,
// "off" for one that does not parse or validate.
func dbCacheTripwireMode(c *dbCtx) string {
	path := filepath.Join(c.SnapshotDir, "keepwarm_tripwire.json")
	if _, err := os.Stat(path); err != nil {
		return "sustain"
	}
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return "off"
	}
	v, err := jsonLoads(dbCacheUniversalNewlines(string(data)))
	if err == errPyJSONUnsure {
		ptQFail("db_cache_tripwire_json_unsure")
	}
	d, ok := v.(jsonObj)
	if err != nil || !ok {
		return "off"
	}
	mode, _ := ptQGet(d, "mode", nil).(string)
	switch mode {
	case "sustain", "probe-only", "off":
	default:
		return "off"
	}
	if _, isNum := ptQNumOf(ptQGet(d, "strikes", int64(0))); !isNum {
		return "off"
	}
	return mode
}

// dbCacheTripReason is keepwarm_auto._trip_reason(facade, now, summary) ("" = None).
func dbCacheTripReason(c *dbCtx, pings int64, net float64) string {
	if dbCacheTripwireMode(c) == "off" {
		return "tripwire"
	}
	if pings >= 5 && net < 0 {
		return "tripwire"
	}
	return ""
}

//go:build windows

package main

// db_effect_windows.go: the typical-session effect card of the savings payload (unit
// "savings-effect", native/dashboard-contract.md 7.2): savings.session_effect, as
// headline.attach(savings_data, days=30) sets it inside _dashboard_savings_data.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	headline.attach (the session_effect half)  dbEffectBuild
//	session_effect.summary                     dbEffectSummary
//	session_effect.compute / _counted_excluded / _day_traffic / _share / _percentile
//	                                            dbEffectCompute and helpers
//	session_effect._ensure_cache / _evidence   dbEffectEvidence
//	session_effect.scan_transcript / _injection_text / _tokens
//	                                            dbEffectScan (transcript_stream.binary_lines'
//	                                            raw reader for files up to LARGE_BYTES)
//	session_best.verified_best                 dbEffectVerifiedBest
//
// Reused: _init_trends_db (colInitTrendsDB, on its own writable connection as Python
// opens one), _ensure_counted_views (colEnsureCountedViews), _cost_from_model_breakdown
// (dbPricingCostFromBreakdown), _counted_session_path / _counted_walk_transcript
// (colCtdSessionPath / colCtdWalk), transcript_stream.needs_resume (colTSNeedsResume),
// token_estimate.estimate_tokens_from_bytes (colTailTokensFromBytes).
//
// Writes what Python writes: _init_trends_db's create/migrate, the TEMP counted views and
// the to_session_evidence scan cache (table created if missing, one row per newly scanned
// transcript). The scan runs serially: evidence_parallel only takes over from the measure.py
// CLI entry point with 256+ unscanned transcripts and returns the same scans.
//
// A Python exception that escapes compute is attach's {"available": False, "reason":
// <class>}: dbEffectRaise carries the class there.

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"unicode/utf8"
)

func init() {
	dbRegister(dbUnit{ID: "savings-effect", Keys: []string{"savings.session_effect"}, Build: dbEffectBuild})
}

const (
	dbEffectScannerVersion = 4
	dbEffectDefaultBudget  = 20.0 // DEFAULT_SCAN_BUDGET_S
)

func dbEffectBuild(c *dbCtx) (jsonObj, error) {
	defer dbEffectGuard()
	// _dashboard_savings_data computes the merged view first, and its keep-warm detector books
	// savings_events rows that put their sessions in the logged_no_ledger class.
	if ssStructExists(c.TrendsDB) {
		dbSvEstMerged(c, c.savDays(), "")
	}
	return jsonObj{{"savings.session_effect", dbEffectAttach(c, int(c.savDays()))}}, nil
}

// dbEffectGuard turns a hand-off of the reused collect code into ptQFail.
func dbEffectGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_effect_" + colReasonSlug(r.why))
	case fallbackErr:
		ptQFail("db_effect_" + colReasonSlug(r.reason))
	case colDBError:
		ptQFail("db_effect_db_error")
	default:
		panic(r)
	}
}

// ---- Python exceptions ------------------------------------------------------------------

// dbEffectRaise is a Python exception of the named class on its way to attach's except.
type dbEffectRaise struct{ class string }

func dbEffectThrow(class string) { panic(dbEffectRaise{class}) }

// dbEffectDBFail raises the sqlite3 error class of err (anything else hands off).
func dbEffectDBFail(err error) {
	if pe := colDBErr(err); pe != nil {
		dbEffectThrow(pe.class)
	}
	ptQFail("db_effect_db_error")
}

func dbEffectQuery(db *sqlDB, q string, args ...any) [][]any {
	rows, err := db.query(q, args...)
	if err != nil {
		dbEffectDBFail(err)
	}
	return rows
}

// dbEffectAttach is the session_effect half of headline.attach: summary(days), or
// {"available": False, "reason": type(err).__name__} for an exception.
func dbEffectAttach(c *dbCtx, days int) (res jsonObj) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if x, ok := r.(dbEffectRaise); ok {
			res = jsonObj{{"available", false}, {"reason", x.class}}
			return
		}
		panic(r)
	}()
	return dbEffectSummary(c, days)
}

// ---- summary ----------------------------------------------------------------------------

// dbEffectSummary mirrors session_effect.summary(days): the window ending now (naive local).
func dbEffectSummary(c *dbCtx, days int) jsonObj {
	if !ssStructExists(c.TrendsDB) {
		return jsonObj{{"available", false}, {"reason", "counted ledger is Claude Code only"}}
	}
	nowUS := dbSmallNaive(c).UnixMicro()
	n := int64(max(1, days))
	start, end := colCtdISO(nowUS-n*86_400_000_000), colCtdISO(nowUS)
	budget := dbEffectDefaultBudget
	if s := c.Getenv("TOKEN_OPTIMIZER_EFFECT_SCAN_BUDGET_S"); s != "" {
		f, valid, sure := pyParseFloatStr(s)
		if !sure {
			ptQFail("db_effect_scan_budget_str")
		}
		if valid {
			budget = f
		}
	}
	e := *dbDetectColEnv(c)
	e.DB = nil
	var db *sqlDB
	func() {
		defer func() {
			if r := recover(); r != nil {
				if x, ok := r.(colDBError); ok {
					dbEffectDBFail(x.err)
				}
				panic(r)
			}
		}()
		db = colInitTrendsDB(&e)
	}()
	defer func() {
		db.close()
		e.DB = nil
	}()
	return dbEffectCompute(c, &e, db, start, end, budget)
}

// ---- value helpers ----------------------------------------------------------------------

// dbEffectInt is session_effect._int(value): int(float(value or 0)), 0 on any error.
func dbEffectInt(v any) int64 {
	if b, ok := v.([]byte); ok {
		if len(b) == 0 {
			return 0
		}
		ptQFail("db_effect_int_of_blob") // float(bytes) parses
	}
	if !ptQTruthy(v) {
		return 0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	if math.Abs(f) >= 9.2e18 {
		ptQFail("db_effect_int_huge")
	}
	return pyTruncInt(f)
}

// dbEffectFloat is float(v or 0.0); its TypeError / ValueError propagate.
func dbEffectFloat(v any) float64 {
	if b, ok := v.([]byte); ok {
		if len(b) == 0 {
			return 0
		}
		ptQFail("db_effect_float_of_blob")
	}
	if !ptQTruthy(v) {
		return 0
	}
	f, st := pyFloatAny(v)
	switch st {
	case pyFloatTypeError:
		dbEffectThrow("TypeError")
	case pyFloatValueError:
		dbEffectThrow("ValueError")
	}
	return f
}

// dbEffectEqInt is `v == n` for a stored value and an int.
func dbEffectEqInt(v any, n int64) bool {
	switch x := v.(type) {
	case int64:
		return x == n
	case float64:
		return x == float64(n)
	}
	return false
}

// dbEffectEqFloat is `v == f` for a stored value and a float.
func dbEffectEqFloat(v any, f float64) bool {
	switch x := v.(type) {
	case int64:
		return float64(x) == f
	case float64:
		return x == f
	}
	return false
}

// dbEffectStrKey is a session_uuid / jsonl_path the port only handles as a str (other
// types would hash and compare by Python's own rules).
func dbEffectStrKey(v any, what string) string {
	s, ok := v.(string)
	if !ok {
		ptQFail("db_effect_" + what + "_type")
	}
	return s
}

// dbEffectShare is _share(num, den): round(num / den, 6), None when den <= 0.
func dbEffectShare(num, den pyNum) any {
	if !(den.float() > 0) {
		return nil
	}
	return pyRoundN(pyDivN(num, den), 6).float()
}

// dbEffectPercentile is _percentile(values, num, den) on a sorted list.
func dbEffectPercentile(values []float64, num, den int) any {
	if len(values) == 0 {
		return nil
	}
	return values[min(len(values)-1, (num*len(values))/den)]
}

// dbEffectLoads is json.loads(line) of a raw transcript line: ok=false is the ValueError
// the scanner catches.
func dbEffectLoads(line []byte) (any, bool) {
	if (len(line) > 0 && line[0] == 0) || (len(line) > 1 && line[1] == 0) {
		ptQFail("db_effect_json_encoding_sniff") // json.detect_encoding picks UTF-16/32
	}
	line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf")) // bytes input: utf-8-sig
	v, err := jsonLoads(string(line))
	if err != nil {
		if errors.Is(err, errPyJSONUnsure) {
			ptQFail("db_effect_json")
		}
		return nil, false
	}
	return v, true
}

func dbEffectIsStr(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// ---- compute ----------------------------------------------------------------------------

type dbEffectSaved struct {
	tok, rr int64
	usd     float64
}

type dbEffectSession struct {
	path           string // "" = None / falsy
	input, traffic int64
	usd            float64
	side           bool
}

// dbEffectCompute mirrors session_effect.compute(conn, start_ts, end_ts, scan_budget_s,
// price=_cost_from_model_breakdown, facade).
func dbEffectCompute(c *dbCtx, e *colEnv, db *sqlDB, startTS, endTS string, budget float64) jsonObj {
	startDay, endDay := startTS[:10], endTS[:10]
	names := map[string]bool{}
	for _, r := range dbEffectQuery(db, "SELECT name FROM sqlite_master WHERE type='table'") {
		if s, ok := r[0].(string); ok {
			names[s] = true
		}
	}
	if !names["counted_reread"] || !names["session_log"] {
		return jsonObj{{"available", false}, {"reason", "counted ledger or session log missing"}}
	}
	excluded := dbEffectExcluded(db)

	saved := map[string]*dbEffectSaved{}
	var savedOrder []string
	var rateTok, rateRR int64
	var rateUSD, rateRRUSD float64
	for _, r := range dbEffectQuery(db, "SELECT event_key, session_uuid, tokens, oneshot_usd, reread_tokens, reread_usd "+
		"FROM counted_reread WHERE event_ts >= ? AND event_ts <= ? AND session_uuid IS NOT NULL", startTS, endTS) {
		if k, ok := r[0].(string); ok && excluded[k] {
			continue
		}
		su := dbEffectStrKey(r[1], "session_uuid")
		s, ok := saved[su]
		if !ok {
			s = &dbEffectSaved{}
			saved[su] = s
			savedOrder = append(savedOrder, su)
		}
		tok, rr := dbEffectInt(r[2]), dbEffectInt(r[4])
		s.tok += tok
		s.rr += rr
		one, rru := dbEffectFloat(r[3]), dbEffectFloat(r[5])
		s.usd += one + rru
		if tok > 0 {
			rateTok += tok
			rateUSD += one
		}
		rateRR += rr
		rateRRUSD += rru
	}

	logged := map[string]bool{}
	for _, t := range []string{"savings_events", "compression_events"} {
		if !names[t] {
			continue
		}
		for _, r := range dbEffectQuery(db, "SELECT DISTINCT session_uuid FROM "+t+" WHERE timestamp >= ? AND timestamp <= ? "+
			"AND session_uuid IS NOT NULL", startTS, endTS) {
			if s, ok := r[0].(string); ok {
				logged[s] = true // other types never equal a str session
			}
		}
	}
	cloud := map[string]bool{}
	for _, t := range []string{"savings_events", "compression_events"} {
		if !names[t] || !dbEffectColumns(db, t)["origin"] {
			continue
		}
		for _, r := range dbEffectQuery(db, "SELECT DISTINCT session_uuid FROM "+t+" WHERE origin = 'transcript_backfill' "+
			"AND session_uuid IS NOT NULL") {
			if s, ok := r[0].(string); ok {
				cloud[s] = true
			}
		}
	}

	cols := dbEffectColumns(db, "session_log")
	parent, daily, side := "NULL", "NULL", "0"
	if cols["parent_daily_usage_json"] {
		parent = "parent_daily_usage_json"
	}
	if cols["daily_usage_json"] {
		daily = "daily_usage_json"
	}
	if cols["is_sidechain"] {
		side = "COALESCE(is_sidechain,0)"
	}
	sessions := map[string]*dbEffectSession{}
	var order []string
	for _, r := range dbEffectQuery(db, "SELECT session_uuid, jsonl_path, input_tokens, "+parent+", "+daily+", "+side+" FROM session_log") {
		if !dbPricingSQLTruthy(r[0]) {
			continue
		}
		su := dbEffectStrKey(r[0], "session_uuid")
		cur, ok := sessions[su]
		if !ok {
			cur = &dbEffectSession{side: true}
			sessions[su] = cur
			order = append(order, su)
		}
		cur.input = max(cur.input, dbEffectInt(r[2]))
		if dbPricingSQLTruthy(r[5]) {
			continue
		}
		tokens, usd := dbEffectDayTraffic(c, dbEffectUsage(r[3], r[4]), startDay, endDay)
		cur.traffic += tokens
		cur.usd += usd
		cur.side = false
		if cur.path == "" && dbPricingSQLTruthy(r[1]) {
			cur.path = dbEffectStrKey(r[1], "jsonl_path")
		}
	}

	var window []string
	var paths []string
	for _, su := range order {
		v := sessions[su]
		if _, has := saved[su]; !v.side && (v.traffic > 0 || has) {
			window = append(window, su)
			if v.path != "" {
				paths = append(paths, v.path)
			}
		}
	}
	inWindow := map[string]bool{}
	for _, su := range window {
		inWindow[su] = true
	}
	evidence := dbEffectEvidence(c, e, db, paths, budget)

	classes := []string{"ledger", "logged_no_ledger", "ran_unlogged", "not_ran", "unknown"}
	type covT struct{ sessions, traffic int64 }
	cov := map[string]*covT{}
	for _, k := range classes {
		cov[k] = &covT{}
	}
	var fSessions, fTraffic, fSavedTok, fOH, fOHRR int64
	var fActual, fSavedUSD float64
	var ohInj, ohInjTok, ohRR, ohRestore, ohScanned, ohExp, ohExpRR int64
	sessionOverhead := map[string]int64{}
	for _, su := range window {
		v := sessions[su]
		var ev *dbEffectEv
		if v.path != "" {
			ev = evidence[v.path]
		}
		_, inSaved := saved[su]
		var cls string
		switch {
		case inSaved:
			cls = "ledger"
		case logged[su]:
			cls = "logged_no_ledger"
		case ev == nil:
			cls = "unknown"
		case ptQTruthy(ev.markers):
			cls = "ran_unlogged"
		default:
			cls = "not_ran"
		}
		cov[cls].sessions++
		cov[cls].traffic += v.traffic
		var inj, rr, exp, expRR int64
		if ev != nil {
			inj, rr, exp, expRR = dbEffectOverhead(ev, startDay, endDay)
			ohScanned++
			ohInj += dbEffectInt(ev.injections)
			ohRestore += dbEffectInt(ev.restore)
		}
		if cls == "ledger" || cls == "logged_no_ledger" || cls == "ran_unlogged" {
			s := saved[su]
			if s == nil {
				s = &dbEffectSaved{}
			}
			fSessions++
			fTraffic += v.traffic
			fActual += v.usd
			fSavedTok += s.tok + s.rr
			fSavedUSD += s.usd
			fOH += inj
			fOHRR += rr
			ohInjTok += inj
			ohRR += rr
			ohExp += exp
			ohExpRR += expRR
		}
		sessionOverhead[su] = inj + rr
	}

	// Per session: every session with counted rows and input (sidechains included).
	var wSaved, wDen int64
	var gross, net []float64
	type place struct{ g, n []float64 }
	places := map[string]*place{"local": {}, "cloud": {}}
	type rankedT struct {
		share float64
		su    string
	}
	var localRanked []rankedT
	for _, su := range savedOrder {
		sv := saved[su]
		var inp int64
		if s, ok := sessions[su]; ok {
			inp = s.input
		}
		if inp <= 0 {
			continue
		}
		s := sv.tok + sv.rr
		den := float64(inp + s)
		if den == 0 {
			dbEffectThrow("ZeroDivisionError")
		}
		g := float64(s) / den
		nt := float64(s-sessionOverhead[su]) / den
		gross = append(gross, g)
		net = append(net, nt)
		key := "local"
		if cloud[su] {
			key = "cloud"
		}
		places[key].g = append(places[key].g, g)
		places[key].n = append(places[key].n, nt)
		if !cloud[su] {
			localRanked = append(localRanked, rankedT{nt, su})
		}
		wSaved += s
		wDen += inp + s
	}
	sort.Float64s(gross)
	sort.Float64s(net)
	byPlace := jsonObj{}
	for _, key := range []string{"local", "cloud"} {
		p := places[key]
		sort.Float64s(p.g)
		sort.Float64s(p.n)
		byPlace = append(byPlace, jsonKV{key, jsonObj{{"sessions", int64(len(p.g))}, {"median", dbEffectPercentile(p.g, 1, 2)},
			{"p75", dbEffectPercentile(p.g, 3, 4)}, {"net_median", dbEffectPercentile(p.n, 1, 2)},
			{"net_p75", dbEffectPercentile(p.n, 3, 4)}}})
	}
	sort.SliceStable(localRanked, func(i, j int) bool {
		a, b := localRanked[i], localRanked[j]
		if a.share != b.share {
			return a.share > b.share
		}
		return a.su > b.su
	})
	ranked := make([]string, len(localRanked))
	shares := make([]float64, len(localRanked))
	for i, r := range localRanked {
		ranked[i], shares[i] = r.su, r.share
	}
	local := byPlace[0].v.(jsonObj)
	byPlace[0].v = append(local, jsonKV{"best", dbEffectVerifiedBest(e, db, ranked, shares)})
	byPlace = append(byPlace, jsonKV{"basis", "cloud = the session's ledger rows were rebuilt from its transcript " +
		"(origin transcript_backfill: hooks ran elsewhere); local = logged on this machine"})

	oneRate, rrRate := 0.0, 0.0
	if rateTok > 0 {
		oneRate = rateUSD / float64(rateTok)
	}
	if rateRR > 0 {
		rrRate = rateRRUSD / float64(rateRR)
	}
	ohUSD := float64(ohInjTok)*oneRate + float64(ohRR)*rrRate
	fleetOHUSD := float64(fOH)*oneRate + float64(fOHRR)*rrRate
	fleetOH := fOH + fOHRR
	var totalTraffic, totalSessions int64
	for _, k := range classes {
		totalTraffic += cov[k].traffic
		totalSessions += cov[k].sessions
	}
	classesObj := jsonObj{}
	shareOf := map[string]any{}
	for _, k := range classes {
		shareOf[k] = dbEffectShare(pyI(cov[k].traffic), pyI(totalTraffic))
		classesObj = append(classesObj, jsonKV{k, jsonObj{{"sessions", cov[k].sessions},
			{"traffic_tokens", cov[k].traffic}, {"traffic_share", shareOf[k]}}})
	}
	ran := []string{"ledger", "logged_no_ledger", "ran_unlogged"}
	var ranSessions, ranTraffic int64
	for _, k := range ran {
		ranSessions += cov[k].sessions
		ranTraffic += cov[k].traffic
	}
	var ledgerTraffic, ledgerSaved int64
	for _, su := range savedOrder {
		if inWindow[su] {
			ledgerTraffic += sessions[su].traffic
			ledgerSaved += saved[su].tok + saved[su].rr
		}
	}
	haveCost := fActual > 0
	var actual, costShare, costShareNet any
	if haveCost {
		actual = pyRoundN(pyFl(fActual), 4).float()
		costShare = dbEffectShare(pyFl(fSavedUSD), pyFl(fActual+fSavedUSD))
		costShareNet = dbEffectShare(pyFl(fSavedUSD-fleetOHUSD), pyFl(fActual+fSavedUSD))
	}
	var maxG, maxN any
	if len(gross) > 0 {
		maxG = gross[len(gross)-1]
	}
	if len(net) > 0 {
		maxN = net[len(net)-1]
	}
	return jsonObj{
		{"available", true},
		{"window", jsonObj{{"start", startTS}, {"end", endTS}}},
		{"per_session", jsonObj{
			{"sessions", int64(len(gross))},
			{"median", dbEffectPercentile(gross, 1, 2)}, {"p75", dbEffectPercentile(gross, 3, 4)},
			{"p90", dbEffectPercentile(gross, 9, 10)}, {"max", maxG},
			{"net_median", dbEffectPercentile(net, 1, 2)}, {"net_p75", dbEffectPercentile(net, 3, 4)},
			{"net_p90", dbEffectPercentile(net, 9, 10)},
			{"net_max", maxN},
			{"by_place", byPlace},
			{"basis", "per session: (removed + rereads) / (session input incl. cache + removed + rereads), " +
				"counted ledger rows in the window; net subtracts TO injections and their rereads"},
			{"tier", "measured"},
		}},
		{"coverage", jsonObj{
			{"sessions", totalSessions}, {"traffic_tokens", totalTraffic}, {"classes", classesObj},
			{"ran_sessions", ranSessions},
			{"ran_traffic_share", dbEffectShare(pyI(ranTraffic), pyI(totalTraffic))},
			{"ledger_traffic_share", shareOf["ledger"]},
			{"ran_no_ledger_sessions", cov["logged_no_ledger"].sessions + cov["ran_unlogged"].sessions},
			{"unknown_sessions", cov["unknown"].sessions},
			{"evidence", "ledger rows, logged events, or a \"[Token Optimizer\" hook injection in the transcript"},
		}},
		{"fleet", jsonObj{
			{"sessions", fSessions}, {"traffic_tokens", fTraffic},
			{"saved_tokens", fSavedTok}, {"saved_usd", pyRoundN(pyFl(fSavedUSD), 4).float()},
			{"actual_usd", actual},
			{"token_share", dbEffectShare(pyI(fSavedTok), pyI(fTraffic+fSavedTok))},
			{"token_share_net", dbEffectShare(pyI(fSavedTok-fleetOH), pyI(fTraffic+fSavedTok))},
			{"cost_share", costShare},
			{"cost_share_net", costShareNet},
			{"ledger_token_share", dbEffectShare(pyI(ledgerSaved), pyI(ledgerTraffic+ledgerSaved))},
			{"ledger_token_share_session_input", dbEffectShare(pyI(wSaved), pyI(wDen))},
			{"token_tier", "measured"}, {"cost_tier", "estimated"},
			{"basis", "sessions where TO ran; traffic = fresh input, cache writes, cache reads and output " +
				"on the window days; cost = API-equivalent dollars, a proxy for limit weighting"},
		}},
		{"overhead", jsonObj{
			{"injections", ohInj}, {"injected_tokens", ohInjTok},
			{"reread_tokens", ohRR}, {"usd", pyRoundN(pyFl(ohUSD), 4).float()},
			{"expand_tokens", ohExp}, {"expand_reread_tokens", ohExpRR},
			{"expand_usd", pyRoundN(pyFl(float64(ohExp)*oneRate+float64(ohExpRR)*rrRate), 6).float()},
			{"restore_tokens_not_netted", ohRestore},
			{"sessions_scanned", ohScanned}, {"tier", "estimated"},
			{"basis", "hook additionalContext starting with \"[Token Optimizer\", priced at the counted " +
				"ledger's own average one-shot and reread rates"},
		}},
	}
}

// dbEffectColumns is {row[1] for row in PRAGMA table_info(table)}.
func dbEffectColumns(db *sqlDB, table string) map[string]bool {
	out := map[string]bool{}
	for _, r := range dbEffectQuery(db, "PRAGMA table_info("+table+")") {
		if s, ok := r[1].(string); ok {
			out[s] = true
		}
	}
	return out
}

// dbEffectExcluded is _counted_excluded(conn, facade): event keys the counted views drop
// (whatever was read before an exception stays).
func dbEffectExcluded(db *sqlDB) map[string]bool {
	out := map[string]bool{}
	if !colEnsureCountedViews(db) {
		return out
	}
	for _, t := range [][2]string{{"se", "savings_events"}, {"ce", "compression_events"}} {
		rows, err := db.query("SELECT '" + t[0] + ":'||id FROM main." + t[1] + " EXCEPT SELECT '" + t[0] + ":'||id FROM counted_" + t[1])
		if err != nil {
			if colDBErr(err) == nil {
				ptQFail("db_effect_excluded_query")
			}
			return out
		}
		for _, r := range rows {
			if s, ok := r[0].(string); ok {
				out[s] = true
			}
		}
	}
	return out
}

// dbEffectUsage is json.loads(own if own is not None else merged or 'null'), None on
// TypeError / ValueError.
func dbEffectUsage(own, merged any) any {
	raw := own
	if own == nil {
		raw = merged
		if !dbPricingSQLTruthy(merged) {
			raw = "null"
		}
	}
	switch x := raw.(type) {
	case string:
		v, err := jsonLoads(x)
		if err != nil {
			if errors.Is(err, errPyJSONUnsure) {
				ptQFail("db_effect_usage_json")
			}
			return nil
		}
		return v
	case []byte:
		ptQFail("db_effect_usage_blob") // json.loads(bytes) decodes it
	}
	return nil // a number: TypeError
}

// dbEffectDayTraffic is _day_traffic(usage, start_day, end_day, price): parent tokens and
// dollars on the window's days.
func dbEffectDayTraffic(c *dbCtx, usage any, startDay, endDay string) (int64, float64) {
	u, ok := usage.(jsonObj)
	if !ok {
		return 0, 0.0
	}
	var tokens int64
	usd := 0.0
	for _, kv := range u {
		models, ok := kv.v.(jsonObj)
		if !(startDay <= kv.k && kv.k <= endDay) || !ok {
			continue
		}
		for _, m := range models {
			bucket, ok := m.v.(jsonObj)
			if !ok {
				continue
			}
			for _, k := range []string{"fresh_input", "cache_create", "cache_read", "output"} {
				tokens += max(0, dbEffectInt(ptQGet(bucket, k, nil)))
			}
		}
		usd += dbPricingCostFromBreakdown(c, models, "", nil, nil)
	}
	return tokens, usd
}

// dbEffectOverhead is compute's overhead(path) for a scanned (or cached) transcript.
func dbEffectOverhead(ev *dbEffectEv, startDay, endDay string) (inj, rr, exp, expRR int64) {
	if !ptQTruthy(ev.days) {
		return
	}
	days, ok := ev.days.(jsonObj)
	if !ok {
		dbEffectThrow("AttributeError") // .items() of a non-dict
	}
	for _, kv := range days {
		pair, ok := kv.v.([]any)
		if !(startDay <= kv.k && kv.k <= endDay) || !ok || len(pair) < 2 {
			continue
		}
		inj += dbEffectInt(pair[0])
		rr += dbEffectInt(pair[1])
		if len(pair) >= 4 {
			exp += dbEffectInt(pair[2])
			expRR += dbEffectInt(pair[3])
		}
	}
	return
}

// ---- session_best.verified_best -----------------------------------------------------------

// dbEffectVerifiedBest mirrors session_best.verified_best(conn, facade, ranked); ranked is
// already sorted best first.
func dbEffectVerifiedBest(e *colEnv, db *sqlDB, ranked []string, shares []float64) any {
	filtered := false
	for i, su := range ranked {
		path, ok := colCtdSessionPath(e, db, su)
		if !ok {
			return nil
		}
		turns := colCtdWalk(path, false).turns
		var peak int64
		havePeak := false
		for _, t := range turns {
			if !t.hasPrompt {
				continue // no cache tuple
			}
			v := t.cc[0] + t.cc[3]
			if !havePeak || v > peak {
				peak, havePeak = v, true
			}
		}
		if !filtered && (len(turns) < 20 || peak < 50000) {
			filtered = true
		}
		if !filtered || len(turns) >= 20 {
			return jsonObj{{"net_max", shares[i]}, {"filtered", filtered},
				{"turns", int64(len(turns))}, {"context_tokens", peak}}
		}
	}
	return nil
}

// ---- _evidence -------------------------------------------------------------------------------

// dbEffectEv is one transcript's evidence: a scan, or a cached row's raw values.
type dbEffectEv struct {
	markers, injections, restore, days any
}

// dbEffectEvidence mirrors _evidence(conn, paths, budget_s): cached rows per (size, mtime,
// scanner version), new or changed transcripts scanned until the budget runs out.
func dbEffectEvidence(c *dbCtx, e *colEnv, db *sqlDB, paths []string, budget float64) map[string]*dbEffectEv {
	cached := map[string][]any{}
	_, err := db.exec("CREATE TABLE IF NOT EXISTS to_session_evidence (" +
		"jsonl_path TEXT PRIMARY KEY, size INTEGER, mtime REAL, " +
		"scanner_version INTEGER, markers INTEGER, injections INTEGER, " +
		"restore_tokens INTEGER, days_json TEXT, scanned_at TEXT)")
	writable := err == nil
	if err != nil && colDBErr(err) == nil {
		ptQFail("db_effect_cache_create")
	}
	if writable {
		rows, err := db.query("SELECT jsonl_path, size, mtime, scanner_version, markers, " +
			"injections, restore_tokens, days_json FROM to_session_evidence")
		if err != nil && colDBErr(err) == nil {
			ptQFail("db_effect_cache_read")
		}
		for _, r := range rows {
			if s, ok := r[0].(string); ok {
				cached[s] = r[1:]
			}
		}
	}
	out := map[string]*dbEffectEv{}
	type pend struct {
		path  string
		size  int64
		mtime float64
	}
	var pending []pend
	deadline := e.monotonic() + budget
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		size, mtime := st.Size(), colStatMtime(st)
		if row, ok := cached[p]; ok && dbEffectEqInt(row[0], size) && dbEffectEqFloat(row[1], mtime) &&
			dbEffectEqInt(row[2], dbEffectScannerVersion) && !colTSNeedsResume(p) {
			if days, ok := dbEffectCachedDays(row[6]); ok {
				out[p] = &dbEffectEv{row[3], row[4], row[5], days}
				continue
			}
		}
		pending = append(pending, pend{p, size, mtime})
	}
	for _, pd := range pending {
		if e.monotonic() > deadline {
			break
		}
		scan := dbEffectScan(pd.path)
		if scan == nil {
			continue
		}
		days := scan.daysObj()
		out[pd.path] = &dbEffectEv{scan.markers, scan.injections, scan.restore, days}
		if writable && !colTSNeedsResume(pd.path) {
			_, err := db.exec("INSERT OR REPLACE INTO to_session_evidence VALUES (?,?,?,?,?,?,?,?,?)",
				pd.path, pd.size, pd.mtime, int64(dbEffectScannerVersion), scan.markers, scan.injections,
				scan.restore, jsonDumps(days, true, false), dbSmallNaive(c).Format("2006-01-02T15:04:05"))
			if err != nil {
				if colDBErr(err) == nil {
					ptQFail("db_effect_cache_insert")
				}
				writable = false
			}
		}
	}
	if writable {
		_ = db.commit()
	}
	return out
}

// dbEffectCachedDays is json.loads(row[6] or '{}'): ok=false is the ValueError that sends
// the transcript back to the scan queue.
func dbEffectCachedDays(v any) (any, bool) {
	switch x := v.(type) {
	case []byte:
		if len(x) > 0 {
			ptQFail("db_effect_cached_days_blob")
		}
		return jsonObj{}, true
	case string:
		if x == "" {
			return jsonObj{}, true
		}
		d, err := jsonLoads(x)
		if err != nil {
			if errors.Is(err, errPyJSONUnsure) {
				ptQFail("db_effect_cached_days_json")
			}
			return nil, false
		}
		return d, true
	}
	if !ptQTruthy(v) {
		return jsonObj{}, true
	}
	dbEffectThrow("TypeError") // json.loads(<number>)
	return nil, false
}

// ---- scan_transcript --------------------------------------------------------------------------

const dbEffectWS = `[ \t\n\r\f\v]` // \s of a bytes pattern

// dbEffectUWS is \s of a str pattern (str.isspace()).
const dbEffectUWS = `[\t\n\v\f\r \x1c-\x1f\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]`

var (
	dbEffectTSRe        = lazyRe(`"timestamp"` + dbEffectWS + `*:` + dbEffectWS + `*"([0-9]{4}-[0-9]{2}-[0-9]{2})`)
	dbEffectRequestRe   = lazyRe(`"requestId"` + dbEffectWS + `*:` + dbEffectWS + `*"([^"]+)"`)
	dbEffectMessageRe   = lazyRe(`"message"` + dbEffectWS + `*:` + dbEffectWS + `*\{[^{}]*?"id"` + dbEffectWS + `*:` + dbEffectWS + `*"([^"]+)"`)
	dbEffectAssistantRe = lazyRe(`"type"` + dbEffectWS + `*:` + dbEffectWS + `*"assistant"`)
	// $ of the Python pattern also matches before a final "\n", which \s already covers.
	// Python knows only measure.py; the binary's pointers count too.
	dbEffectExpandRe = lazyRe(`(?:(?:^|[ /])measure\.py|(?:^|[ /\\"'])(?:tokopt|toidx)(?:\.exe)?)["']?` + dbEffectUWS + `+(?:--runtime` + dbEffectUWS +
		`+[A-Za-z0-9_-]+` + dbEffectUWS + `+)?expand` + dbEffectUWS + `+[A-Za-z0-9_-]+(?:` + dbEffectUWS + `|\z)`)
)

var dbEffectRestorePrefixes = []string{"[Token Optimizer] Post-compact recovery",
	"[Token Optimizer] Cross-session checkpoint", "[Token Optimizer] Cold-resume lean"}

type dbEffectScanOut struct {
	markers, injections, restore int64
	dayOrder                     []string
	days                         map[string]*[4]int64
}

func (s *dbEffectScanOut) add(day string, i int, n int64) {
	d, ok := s.days[day]
	if !ok {
		d = &[4]int64{}
		s.days[day] = d
		s.dayOrder = append(s.dayOrder, day)
	}
	d[i] += n
}

func (s *dbEffectScanOut) daysObj() jsonObj {
	out := make(jsonObj, 0, len(s.dayOrder))
	for _, day := range s.dayOrder {
		d := s.days[day]
		out = append(out, jsonKV{day, []any{d[0], d[1], d[2], d[3]}})
	}
	return out
}

// dbEffectScan mirrors scan_transcript(path): nil when the transcript cannot be opened.
func dbEffectScan(path string) *dbEffectScanOut {
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	out := &dbEffectScanOut{days: map[string]*[4]int64{}}
	var active, unseen, activeExp, unseenExp int64
	seen := map[string]bool{}
	expandSeen := map[string]bool{}
	day := ""
	if st.Size() > largeBytes {
		// binary_lines reads it through transcript_stream's index (records(raw=True)) while
		// the scan iterates: an index error there is an OSError that propagates.
		r, err := colTSOpenRaw(path)
		if err != nil {
			ptQFail("db_effect_transcript_read")
		}
		defer r.Close()
		if colTSEachLine(r, func(line []byte) {
			dbEffectScanLine(line, out, seen, expandSeen, &day, &active, &unseen, &activeExp, &unseenExp)
		}) != nil {
			ptQFail("db_effect_transcript_read")
		}
		return out
	}
	if st.IsDir() {
		return nil // open(dir) raises PermissionError
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<20)
	for {
		raw, rerr := br.ReadBytes('\n')
		if rerr != nil && rerr != io.EOF {
			ptQFail("db_effect_transcript_read") // OSError mid-file propagates in Python
		}
		if len(raw) == 0 {
			break
		}
		eof := rerr == io.EOF
		if len(raw) > lineBytes {
			if eof {
				break
			}
			continue
		}
		line := raw
		if !utf8.Valid(line) {
			line = []byte(cmDecodeUTF8Replace(line))
		}
		dbEffectScanLine(line, out, seen, expandSeen, &day, &active, &unseen, &activeExp, &unseenExp)
		if eof {
			break
		}
	}
	return out
}

// dbEffectScanLine is one line of scan_transcript's loop.
func dbEffectScanLine(line []byte, out *dbEffectScanOut, seen, expandSeen map[string]bool, dayP *string,
	activeP, unseenP, activeExpP, unseenExpP *int64) {
	marker := []byte("[Token Optimizer")
	day := *dayP
	active, unseen, activeExp, unseenExp := *activeP, *unseenP, *activeExpP, *unseenExpP
	defer func() {
		*dayP = day
		*activeP, *unseenP, *activeExpP, *unseenExpP = active, unseen, activeExp, unseenExp
	}()
	{
		if m := dbEffectTSRe().FindSubmatch(line); m != nil {
			day = string(m[1])
		}
		switch {
		case bytes.Contains(line, []byte(`"compact_boundary"`)):
			active, unseen, activeExp, unseenExp = 0, 0, 0, 0
		case bytes.Contains(line, marker) && bytes.Contains(line, []byte(`"attachment"`)):
			text, ok := dbEffectInjection(line)
			if !ok {
				break
			}
			out.markers++
			if !bytes.Contains(line, []byte(`"hook_additional_context"`)) {
				break // shown to the user, not sent to the model
			}
			tokens := colTailTokensFromBytes(int64(len(text)))
			lead := stripSpaceLeft(text)
			restore := false
			for _, p := range dbEffectRestorePrefixes {
				restore = restore || strings.HasPrefix(lead, p)
			}
			if restore {
				out.restore += tokens
				break
			}
			out.injections++
			active += tokens
			unseen += tokens
			out.add(day, 0, tokens)
		default:
			assistant := dbEffectAssistantRe().Match(line)
			if assistant && active != 0 {
				m := dbEffectRequestRe().FindSubmatch(line)
				if m == nil {
					m = dbEffectMessageRe().FindSubmatch(line)
				}
				if m != nil && !seen[string(m[1])] {
					seen[string(m[1])] = true
					reread, expandReread := active-unseen, activeExp-unseenExp
					unseen, unseenExp = 0, 0
					if reread > 0 {
						out.add(day, 1, reread)
					}
					if expandReread > 0 {
						out.add(day, 3, expandReread)
					}
				}
			}
			if assistant && bytes.Contains(line, []byte("expand")) && (bytes.Contains(line, []byte("measure.py")) ||
				bytes.Contains(line, []byte("tokopt")) || bytes.Contains(line, []byte("toidx"))) {
				dbEffectExpand(line, out, expandSeen, day, &active, &unseen, &activeExp, &unseenExp)
			}
		}
	}
}

// dbEffectInjection is _injection_text(json.loads(line).get('attachment')): TO's own
// injected text; ok=false for None (or the ValueError / AttributeError the scan swallows).
func dbEffectInjection(line []byte) (string, bool) {
	v, ok := dbEffectLoads(line)
	if !ok {
		return "", false
	}
	obj, ok := v.(jsonObj)
	if !ok {
		return "", false
	}
	att, ok := ptQGet(obj, "attachment", nil).(jsonObj)
	if !ok {
		return "", false
	}
	if t := ptQGet(att, "type", nil); !dbEffectIsStr(t, "hook_additional_context") && !dbEffectIsStr(t, "hook_system_message") {
		return "", false
	}
	content := ptQGet(att, "content", nil)
	parts, isList := content.([]any)
	if !isList {
		parts = []any{content}
	}
	var hits []string
	for _, p := range parts {
		if s, ok := p.(string); ok && strings.HasPrefix(stripSpaceLeft(s), "[Token Optimizer") {
			hits = append(hits, s)
		}
	}
	if len(hits) == 0 {
		return "", false
	}
	return strings.Join(hits, "\n"), true
}

// dbEffectExpand is the scan's `... expand <id>` branch: each new Bash tool_use whose
// command runs measure.py expand or the binary's expand counts as an injection. An exception the scan
// swallows (ValueError, TypeError, AttributeError) ends the line, keeping what was counted.
func dbEffectExpand(line []byte, out *dbEffectScanOut, expandSeen map[string]bool, day string,
	active, unseen, activeExp, unseenExp *int64) {
	v, ok := dbEffectLoads(line)
	if !ok {
		return
	}
	obj, ok := v.(jsonObj)
	if !ok {
		return
	}
	var msg jsonObj
	if m := ptQGet(obj, "message", nil); ptQTruthy(m) {
		if msg, ok = m.(jsonObj); !ok {
			return
		}
	}
	content, _ := ptQGet(msg, "content", nil).([]any)
	for _, b := range content {
		block, ok := b.(jsonObj)
		if !ok || !dbEffectIsStr(ptQGet(block, "type", nil), "tool_use") || !dbEffectIsStr(ptQGet(block, "name", nil), "Bash") {
			continue
		}
		ident := ptQGet(block, "id", nil)
		var input jsonObj
		if in := ptQGet(block, "input", nil); ptQTruthy(in) {
			if input, ok = in.(jsonObj); !ok {
				return
			}
		}
		command := ptQGet(input, "command", nil)
		if !ptQTruthy(command) {
			command = ""
		}
		if !ptQTruthy(ident) {
			continue
		}
		id, isStr := ident.(string)
		if !isStr {
			switch ident.(type) {
			case []any, jsonObj:
				return // unhashable: TypeError
			}
			ptQFail("db_effect_expand_id_type")
		}
		if expandSeen[id] {
			continue
		}
		cmd, isStr := command.(string)
		if !isStr {
			return // re.search on a non-str: TypeError
		}
		if !dbEffectExpandRe().MatchString(cmd) {
			continue
		}
		expandSeen[id] = true
		out.markers++
		tokens := colTailTokensFromBytes(int64(len(cmd)))
		out.injections++
		*active += tokens
		*unseen += tokens
		*activeExp += tokens
		*unseenExp += tokens
		out.add(day, 0, tokens)
		out.add(day, 2, tokens)
	}
}

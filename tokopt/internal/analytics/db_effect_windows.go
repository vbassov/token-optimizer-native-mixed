//go:build windows

package analytics

// db_effect_windows.go: the typical-session effect card of the savings payload (unit
// "savings-effect", dashboard-contract.md 7.2): savings.session_effect, as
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
// Reused: _init_trends_db (store.ColInitTrendsDB, on its own writable connection as Python
// opens one), _ensure_counted_views (store.ColEnsureCountedViews), _cost_from_model_breakdown
// (dbcore.PricingCostFromBreakdown), _counted_session_path / _counted_walk_transcript
// (ledger.ColCtdSessionPath / ledger.ColCtdWalk), transcript_stream.needs_resume (ledger.ColTSNeedsResume),
// token_estimate.estimate_tokens_from_bytes (collect.TailTokensFromBytes).
//
// Writes what Python writes: _init_trends_db's create/migrate, the TEMP counted views and
// the to_session_evidence scan cache (table created if missing, one row per newly scanned
// transcript). The scans run on a few workers and are taken in the serial loop's order
// (dbEffectScanOrdered): evidence_parallel returns the same scans.
//
// A Python exception that escapes compute is attach's {"available": False, "reason":
// <class>}: dbcore.EffectRaise carries the class there.

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.Register(dbcore.Unit{ID: "savings-effect", Keys: []string{"savings.session_effect"}, Build: dbEffectBuild})
}

const (
	dbEffectScannerVersion = 5
	dbEffectDefaultBudget  = 20.0 // DEFAULT_SCAN_BUDGET_S
)

func dbEffectBuild(c *dbcore.Ctx) (pyx.Dict, error) {
	defer dbcore.Guard(dbcore.DbEffectGuard)
	// _dashboard_savings_data computes the merged view first, and its keep-warm detector books
	// savings_events rows that put their sessions in the logged_no_ledger class.
	if settings.SsStructExists(c.TrendsDB) {
		DbSvEstMerged(c, c.SavingsDays(), "")
	}
	return pyx.Dict{{K: "savings.session_effect", V: DbEffectAttach(c, int(c.SavingsDays()))}}, nil
}

// ---- Python exceptions ------------------------------------------------------------------

func dbEffectThrow(class string) { panic(dbcore.EffectRaise{Class: class}) }

// dbEffectDBFail raises the sqlite3 error class of err (anything else hands off).
func dbEffectDBFail(err error) {
	if pe := store.ColDBErr(err); pe != nil {
		dbEffectThrow(pe.Class)
	}
	pyx.Fail("db_effect_db_error")
}

func dbEffectQuery(db *platform.SQLDB, q string, args ...any) [][]any {
	rows, err := db.Query(q, args...)
	if err != nil {
		dbEffectDBFail(err)
	}
	return rows
}

// DbEffectAttach is the session_effect half of headline.attach: summary(days), or
// {"available": False, "reason": type(err).__name__} for an exception.
func DbEffectAttach(c *dbcore.Ctx, days int) (res pyx.Dict) {
	if x, raised := platform.CatchAs[dbcore.EffectRaise](func() { res = dbEffectSummary(c, days, "") }); raised {
		return pyx.Dict{{K: "available", V: false}, {K: "reason", V: x.Class}}
	}
	return res
}

// dbEffectOverheadOf is the overhead block of a savings summary's session_effect: what the
// plugin's own notes cost in that window (empty when the effect is not available).
func dbEffectOverheadOf(s pyx.Dict) pyx.Dict {
	return dbSvStoryDict(DbSvStoryGet(dbSvStoryDict(DbSvStoryGet(s, "session_effect")), "overhead"))
}

// dbEffectNotesUSD splits the price of the plugin's own notes, both never negative: the
// expand commands, and everything else a hook put into the context.
func dbEffectNotesUSD(overhead pyx.Dict) (expand, notes float64) {
	expand = max(0, dbSvStoryFloat(DbSvStoryGet(overhead, "expand_usd")))
	return expand, max(0, float64(dbSvStoryFloat(DbSvStoryGet(overhead, "usd"))-expand))
}

// ---- summary ----------------------------------------------------------------------------

// dbEffectSummary mirrors session_effect.summary(days, since): the window ending now (naive
// local), days long or from since (a naive local ISO stamp) on.
func dbEffectSummary(c *dbcore.Ctx, days int, since string) pyx.Dict {
	if !settings.SsStructExists(c.TrendsDB) {
		return pyx.Dict{{K: "available", V: false}, {K: "reason", V: "counted ledger is Claude Code only"}}
	}
	nowUS := DbSmallNaive(c).UnixMicro()
	n := int64(max(1, days))
	start, end := ledger.ColCtdISO(nowUS-n*86_400_000_000), ledger.ColCtdISO(nowUS)
	if len(since) >= 10 {
		start = since
	}
	budget := dbEffectDefaultBudget
	if s := c.Getenv("TOKEN_OPTIMIZER_EFFECT_SCAN_BUDGET_S"); s != "" {
		f, valid, sure := pyx.ParseFloatStr(s)
		if !sure {
			pyx.Fail("db_effect_scan_budget_str")
		}
		if valid {
			budget = f
		}
	}
	e := *dbDetectColEnv(c)
	e.DB = nil
	var db *platform.SQLDB
	if x, failed := platform.CatchAs[store.ColDBError](func() { db = store.ColInitTrendsDB(&e) }); failed {
		dbEffectDBFail(x.Err) // its sqlite3 class, or a hand-off
	}
	defer func() {
		db.Close()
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
		pyx.Fail("db_effect_int_of_blob") // float(bytes) parses
	}
	if !pyx.PtQTruthy(v) {
		return 0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	if math.Abs(f) >= 9.2e18 {
		pyx.Fail("db_effect_int_huge")
	}
	return pyx.TruncInt(f)
}

// dbEffectFloat is float(v or 0.0); its TypeError / ValueError propagate.
func dbEffectFloat(v any) float64 {
	if b, ok := v.([]byte); ok {
		if len(b) == 0 {
			return 0
		}
		pyx.Fail("db_effect_float_of_blob")
	}
	if !pyx.PtQTruthy(v) {
		return 0
	}
	f, st := pyx.FloatAny(v)
	switch st {
	case pyx.FloatTypeError:
		dbEffectThrow("TypeError")
	case pyx.FloatValueError:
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
		pyx.Fail("db_effect_" + what + "_type")
	}
	return s
}

// dbEffectShare is _share(num, den): round(num / den, 6), None when den <= 0.
func dbEffectShare(num, den pyx.Num) any {
	if !(den.Float() > 0) {
		return nil
	}
	return pyx.RoundN(pyx.DivN(num, den), 6).Float()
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
		pyx.Fail("db_effect_json_encoding_sniff") // json.detect_encoding picks UTF-16/32
	}
	line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf")) // bytes input: utf-8-sig
	v, err := pyx.Loads(string(line))
	if err != nil {
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			pyx.Fail("db_effect_json")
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
func dbEffectCompute(c *dbcore.Ctx, e *store.ColEnv, db *platform.SQLDB, startTS, endTS string, budget float64) pyx.Dict {
	startDay, endDay := startTS[:10], endTS[:10]
	names := map[string]bool{}
	for _, r := range dbEffectQuery(db, "SELECT name FROM sqlite_master WHERE type='table'") {
		if s, ok := r[0].(string); ok {
			names[s] = true
		}
	}
	if !names["counted_reread"] || !names["session_log"] {
		return pyx.Dict{{K: "available", V: false}, {K: "reason", V: "counted ledger or session log missing"}}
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
	models := map[string]bool{} // the models the window's parent sessions ran on
	var order []string
	for _, r := range dbEffectQuery(db, "SELECT session_uuid, jsonl_path, input_tokens, "+parent+", "+daily+", "+side+" FROM session_log") {
		if !dbcore.PricingSQLTruthy(r[0]) {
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
		if dbcore.PricingSQLTruthy(r[5]) {
			continue
		}
		tokens, usd := dbEffectDayTraffic(c, dbEffectUsage(r[3], r[4]), startDay, endDay, models)
		cur.traffic += tokens
		cur.usd += usd
		cur.side = false
		if cur.path == "" && dbcore.PricingSQLTruthy(r[1]) {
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
		case pyx.PtQTruthy(ev.markers):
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
	byPlace := pyx.Dict{}
	for _, key := range []string{"local", "cloud"} {
		p := places[key]
		sort.Float64s(p.g)
		sort.Float64s(p.n)
		byPlace = append(byPlace, pyx.DictItem{K: key, V: pyx.Dict{{K: "sessions", V: int64(len(p.g))}, {K: "median", V: dbEffectPercentile(p.g, 1, 2)},
			{K: "p75", V: dbEffectPercentile(p.g, 3, 4)}, {K: "net_median", V: dbEffectPercentile(p.n, 1, 2)},
			{K: "net_p75", V: dbEffectPercentile(p.n, 3, 4)}}})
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
	local := byPlace[0].V.(pyx.Dict)
	byPlace[0].V = append(local, pyx.DictItem{K: "best", V: dbEffectVerifiedBest(e, db, ranked, shares)})
	byPlace = append(byPlace, pyx.DictItem{K: "basis", V: "cloud = the session's ledger rows were rebuilt from its transcript " +
		"(origin transcript_backfill: hooks ran elsewhere); local = logged on this machine"})

	oneRate, rrRate := 0.0, 0.0
	if rateTok > 0 {
		oneRate = rateUSD / float64(rateTok)
	}
	if rateRR > 0 {
		rrRate = rateRRUSD / float64(rateRR)
	}
	// A ledger with no priced removals prices the notes at the window's own models:
	// they cost the same whether anything was saved or not.
	if ohInjTok > 0 && (oneRate <= 0 || rrRate <= 0) {
		input, read := dbEffectModelRates(c, models)
		if oneRate <= 0 {
			oneRate = input
		}
		if rrRate <= 0 {
			rrRate = read
		}
	}
	ohUSD := float64(ohInjTok)*oneRate + float64(ohRR)*rrRate
	fleetOHUSD := float64(fOH)*oneRate + float64(fOHRR)*rrRate
	fleetOH := fOH + fOHRR
	var totalTraffic, totalSessions int64
	for _, k := range classes {
		totalTraffic += cov[k].traffic
		totalSessions += cov[k].sessions
	}
	classesObj := pyx.Dict{}
	shareOf := map[string]any{}
	for _, k := range classes {
		shareOf[k] = dbEffectShare(pyx.I(cov[k].traffic), pyx.I(totalTraffic))
		classesObj = append(classesObj, pyx.DictItem{K: k, V: pyx.Dict{{K: "sessions", V: cov[k].sessions},
			{K: "traffic_tokens", V: cov[k].traffic}, {K: "traffic_share", V: shareOf[k]}}})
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
		actual = pyx.RoundN(pyx.Fl(fActual), 4).Float()
		costShare = dbEffectShare(pyx.Fl(fSavedUSD), pyx.Fl(fActual+fSavedUSD))
		costShareNet = dbEffectShare(pyx.Fl(fSavedUSD-fleetOHUSD), pyx.Fl(fActual+fSavedUSD))
	}
	var maxG, maxN any
	if len(gross) > 0 {
		maxG = gross[len(gross)-1]
	}
	if len(net) > 0 {
		maxN = net[len(net)-1]
	}
	return pyx.Dict{
		{K: "available", V: true},
		{K: "window", V: pyx.Dict{{K: "start", V: startTS}, {K: "end", V: endTS}}},
		{K: "per_session", V: pyx.Dict{
			{K: "sessions", V: int64(len(gross))},
			{K: "median", V: dbEffectPercentile(gross, 1, 2)}, {K: "p75", V: dbEffectPercentile(gross, 3, 4)},
			{K: "p90", V: dbEffectPercentile(gross, 9, 10)}, {K: "max", V: maxG},
			{K: "net_median", V: dbEffectPercentile(net, 1, 2)}, {K: "net_p75", V: dbEffectPercentile(net, 3, 4)},
			{K: "net_p90", V: dbEffectPercentile(net, 9, 10)},
			{K: "net_max", V: maxN},
			{K: "by_place", V: byPlace},
			{K: "basis", V: "per session: (removed + rereads) / (session input incl. cache + removed + rereads), " +
				"counted ledger rows in the window; net subtracts TO injections and their rereads"},
			{K: "tier", V: "measured"},
		}},
		{K: "coverage", V: pyx.Dict{
			{K: "sessions", V: totalSessions}, {K: "traffic_tokens", V: totalTraffic}, {K: "classes", V: classesObj},
			{K: "ran_sessions", V: ranSessions},
			{K: "ran_traffic_share", V: dbEffectShare(pyx.I(ranTraffic), pyx.I(totalTraffic))},
			{K: "ledger_traffic_share", V: shareOf["ledger"]},
			{K: "ran_no_ledger_sessions", V: cov["logged_no_ledger"].sessions + cov["ran_unlogged"].sessions},
			{K: "unknown_sessions", V: cov["unknown"].sessions},
			{K: "evidence", V: "ledger rows, logged events, or a \"[Token Optimizer\" hook injection in the transcript"},
		}},
		{K: "fleet", V: pyx.Dict{
			{K: "sessions", V: fSessions}, {K: "traffic_tokens", V: fTraffic},
			{K: "saved_tokens", V: fSavedTok}, {K: "saved_usd", V: pyx.RoundN(pyx.Fl(fSavedUSD), 4).Float()},
			{K: "actual_usd", V: actual},
			{K: "token_share", V: dbEffectShare(pyx.I(fSavedTok), pyx.I(fTraffic+fSavedTok))},
			{K: "token_share_net", V: dbEffectShare(pyx.I(fSavedTok-fleetOH), pyx.I(fTraffic+fSavedTok))},
			{K: "cost_share", V: costShare},
			{K: "cost_share_net", V: costShareNet},
			{K: "ledger_token_share", V: dbEffectShare(pyx.I(ledgerSaved), pyx.I(ledgerTraffic+ledgerSaved))},
			{K: "ledger_token_share_session_input", V: dbEffectShare(pyx.I(wSaved), pyx.I(wDen))},
			{K: "token_tier", V: "measured"}, {K: "cost_tier", V: "estimated"},
			{K: "basis", V: "sessions where TO ran; traffic = fresh input, cache writes, cache reads and output " +
				"on the window days; cost = API-equivalent dollars, a proxy for limit weighting"},
		}},
		{K: "overhead", V: pyx.Dict{
			{K: "injections", V: ohInj}, {K: "injected_tokens", V: ohInjTok},
			{K: "reread_tokens", V: ohRR}, {K: "usd", V: pyx.RoundN(pyx.Fl(ohUSD), 4).Float()},
			{K: "expand_tokens", V: ohExp}, {K: "expand_reread_tokens", V: ohExpRR},
			{K: "expand_usd", V: pyx.RoundN(pyx.Fl(float64(ohExp)*oneRate+float64(ohExpRR)*rrRate), 6).Float()},
			{K: "restore_tokens_not_netted", V: ohRestore},
			{K: "sessions_scanned", V: ohScanned}, {K: "tier", V: "estimated"},
			{K: "basis", V: "hook text starting with \"[Token Optimizer\" that the model read, priced at the counted " +
				"ledger's own average one-shot and reread rates (at the window's models without one)"},
		}},
	}
}

// dbEffectModelRates is the mean input and cache-read price per token of the priced models.
func dbEffectModelRates(c *dbcore.Ctx, models map[string]bool) (input, read float64) {
	n := 0
	for _, m := range slices.Sorted(maps.Keys(models)) {
		if r := dbcore.PricingClassRates(c, m); r != nil {
			input += r["fresh_input"]
			read += r["cache_read"]
			n++
		}
	}
	if n == 0 {
		return 0, 0
	}
	return input / float64(n) / 1e6, read / float64(n) / 1e6
}

// dbEffectColumns is {row[1] for row in PRAGMA table_info(table)}.
func dbEffectColumns(db *platform.SQLDB, table string) map[string]bool {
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
func dbEffectExcluded(db *platform.SQLDB) map[string]bool {
	out := map[string]bool{}
	if !store.ColEnsureCountedViews(db) {
		return out
	}
	for _, t := range [][2]string{{"se", "savings_events"}, {"ce", "compression_events"}} {
		rows, err := db.Query("SELECT '" + t[0] + ":'||id FROM main." + t[1] + " EXCEPT SELECT '" + t[0] + ":'||id FROM counted_" + t[1])
		if err != nil {
			if store.ColDBErr(err) == nil {
				pyx.Fail("db_effect_excluded_query")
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
		if !dbcore.PricingSQLTruthy(merged) {
			raw = "null"
		}
	}
	switch x := raw.(type) {
	case string:
		v, err := pyx.Loads(x)
		if err != nil {
			if errors.Is(err, pyx.ErrPyJSONUnsure) {
				pyx.Fail("db_effect_usage_json")
			}
			return nil
		}
		return v
	case []byte:
		pyx.Fail("db_effect_usage_blob") // json.loads(bytes) decodes it
	}
	return nil // a number: TypeError
}

// dbEffectDayTraffic is _day_traffic(usage, start_day, end_day, price): parent tokens and
// dollars on the window's days. The models of those days are added to seen.
func dbEffectDayTraffic(c *dbcore.Ctx, usage any, startDay, endDay string, seen map[string]bool) (int64, float64) {
	u, ok := usage.(pyx.Dict)
	if !ok {
		return 0, 0.0
	}
	var tokens int64
	usd := 0.0
	for _, kv := range u {
		models, ok := kv.V.(pyx.Dict)
		if !(startDay <= kv.K && kv.K <= endDay) || !ok {
			continue
		}
		for _, m := range models {
			bucket, ok := m.V.(pyx.Dict)
			if !ok {
				continue
			}
			seen[m.K] = true
			for _, k := range []string{"fresh_input", "cache_create", "cache_read", "output"} {
				tokens += max(0, dbEffectInt(pyx.DictGetOr(bucket, k, nil)))
			}
		}
		usd += dbcore.PricingCostFromBreakdown(c, models, "", nil, nil)
	}
	return tokens, usd
}

// dbEffectOverhead is compute's overhead(path) for a scanned (or cached) transcript.
func dbEffectOverhead(ev *dbEffectEv, startDay, endDay string) (inj, rr, exp, expRR int64) {
	if !pyx.PtQTruthy(ev.days) {
		return
	}
	days, ok := ev.days.(pyx.Dict)
	if !ok {
		dbEffectThrow("AttributeError") // .items() of a non-dict
	}
	for _, kv := range days {
		pair, ok := kv.V.([]any)
		if !(startDay <= kv.K && kv.K <= endDay) || !ok || len(pair) < 2 {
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
func dbEffectVerifiedBest(e *store.ColEnv, db *platform.SQLDB, ranked []string, shares []float64) any {
	filtered := false
	for i, su := range ranked {
		path, ok := ledger.ColCtdSessionPath(e, db, su)
		if !ok {
			return nil
		}
		turns := ledger.ColCtdWalk(path, false).Turns
		var peak int64
		havePeak := false
		for _, t := range turns {
			if !t.HasPrompt {
				continue // no cache tuple
			}
			v := t.Cc[0] + t.Cc[3]
			if !havePeak || v > peak {
				peak, havePeak = v, true
			}
		}
		if !filtered && (len(turns) < 20 || peak < 50000) {
			filtered = true
		}
		if !filtered || len(turns) >= 20 {
			return pyx.Dict{{K: "net_max", V: shares[i]}, {K: "filtered", V: filtered},
				{K: "turns", V: int64(len(turns))}, {K: "context_tokens", V: peak}}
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
// scanner version), new or changed transcripts scanned until the budget runs out. A changed
// transcript the budget did not reach, and a deleted one, keep their last stored scan: notes
// that were paid for stay paid for.
func dbEffectEvidence(c *dbcore.Ctx, e *store.ColEnv, db *platform.SQLDB, paths []string, budget float64) map[string]*dbEffectEv {
	cached := map[string][]any{}
	_, err := db.Exec("CREATE TABLE IF NOT EXISTS to_session_evidence (" +
		"jsonl_path TEXT PRIMARY KEY, size INTEGER, mtime REAL, " +
		"scanner_version INTEGER, markers INTEGER, injections INTEGER, " +
		"restore_tokens INTEGER, days_json TEXT, scanned_at TEXT)")
	writable := err == nil
	if err != nil && store.ColDBErr(err) == nil {
		pyx.Fail("db_effect_cache_create")
	}
	if writable {
		rows, err := db.Query("SELECT jsonl_path, size, mtime, scanner_version, markers, " +
			"injections, restore_tokens, days_json FROM to_session_evidence")
		if err != nil && store.ColDBErr(err) == nil {
			pyx.Fail("db_effect_cache_read")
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
	deadline := ledger.Monotonic(e) + budget
	for _, p := range paths {
		row, known := cached[p]
		if known {
			var days any
			if days, known = dbEffectCachedDays(row[6]); known {
				out[p] = &dbEffectEv{row[3], row[4], row[5], days}
			}
		}
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		size, mtime := st.Size(), keepwarm.ColStatMtime(st)
		if known && dbEffectEqInt(row[0], size) && dbEffectEqFloat(row[1], mtime) &&
			dbEffectEqInt(row[2], dbEffectScannerVersion) && !ledger.ColTSNeedsResume(p) {
			continue
		}
		pending = append(pending, pend{p, size, mtime})
	}
	// Scan first, write after: an INSERT opens the write transaction, and
	// holding it across transcript scans (up to the whole budget) made hook
	// writers time out and spool or drop their rows.
	var rows [][]any
	scanPaths := make([]string, len(pending))
	for i, pd := range pending {
		scanPaths[i] = pd.path
	}
	dbEffectScanOrdered(e, scanPaths, deadline, func(i int, scan *dbEffectScanOut) {
		pd := pending[i]
		if scan == nil {
			return
		}
		days := scan.daysObj()
		out[pd.path] = &dbEffectEv{scan.markers, scan.injections, scan.restore, days}
		if writable && !ledger.ColTSNeedsResume(pd.path) {
			rows = append(rows, []any{pd.path, pd.size, pd.mtime, int64(dbEffectScannerVersion), scan.markers,
				scan.injections, scan.restore, pyx.Dumps(days, true, false),
				DbSmallNaive(c).Format("2006-01-02T15:04:05")})
		}
	})
	for _, row := range rows {
		_, err := db.Exec("INSERT OR REPLACE INTO to_session_evidence VALUES (?,?,?,?,?,?,?,?,?)", row...)
		if err != nil {
			if store.ColDBErr(err) == nil {
				pyx.Fail("db_effect_cache_insert")
			}
			writable = false
			break
		}
	}
	if writable {
		_ = db.Commit()
	}
	return out
}

// dbEffectCachedDays is json.loads(row[6] or '{}'): ok=false is the ValueError that sends
// the transcript back to the scan queue.
func dbEffectCachedDays(v any) (any, bool) {
	switch x := v.(type) {
	case []byte:
		if len(x) > 0 {
			pyx.Fail("db_effect_cached_days_blob")
		}
		return pyx.Dict{}, true
	case string:
		if x == "" {
			return pyx.Dict{}, true
		}
		d, err := pyx.Loads(x)
		if err != nil {
			if errors.Is(err, pyx.ErrPyJSONUnsure) {
				pyx.Fail("db_effect_cached_days_json")
			}
			return nil, false
		}
		return d, true
	}
	if !pyx.PtQTruthy(v) {
		return pyx.Dict{}, true
	}
	dbEffectThrow("TypeError") // json.loads(<number>)
	return nil, false
}

// ---- scan_transcript --------------------------------------------------------------------------

const dbEffectWS = `[ \t\n\r\f\v]` // \s of a bytes pattern

// dbEffectUWS is \s of a str pattern (str.isspace()).
const dbEffectUWS = `[\t\n\v\f\r \x1c-\x1f\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]`

var (
	dbEffectTSRe        = pyx.LazyRe(`"timestamp"` + dbEffectWS + `*:` + dbEffectWS + `*"([0-9]{4}-[0-9]{2}-[0-9]{2})`)
	dbEffectRequestRe   = pyx.LazyRe(`"requestId"` + dbEffectWS + `*:` + dbEffectWS + `*"([^"]+)"`)
	dbEffectMessageRe   = pyx.LazyRe(`"message"` + dbEffectWS + `*:` + dbEffectWS + `*\{[^{}]*?"id"` + dbEffectWS + `*:` + dbEffectWS + `*"([^"]+)"`)
	dbEffectAssistantRe = pyx.LazyRe(`"type"` + dbEffectWS + `*:` + dbEffectWS + `*"assistant"`)
	// $ of the Python pattern also matches before a final "\n", which \s already covers.
	// Python knows only measure.py; the binary's pointers count too, under its
	// current or former name.
	dbEffectExpandRe = pyx.LazyRe(`(?:(?:^|[ /])measure\.py|(?:^|[ /\\"'])(?:tokopt|` + platform.LegacyBinName + `)(?:\.exe)?)["']?` + dbEffectUWS + `+(?:--runtime` + dbEffectUWS +
		`+[A-Za-z0-9_-]+` + dbEffectUWS + `+)?expand` + dbEffectUWS + `+[A-Za-z0-9_-]+(?:` + dbEffectUWS + `|\z)`)
)

// dbEffectRestorePrefix starts the one note whose own credit already pays for it.
const dbEffectRestorePrefix = "[Token Optimizer] Cold-resume lean"

// dbEffectPlainEvents are the hook events whose plain printed text the model reads.
var dbEffectPlainEvents = map[string]bool{"SessionStart": true, "UserPromptSubmit": true}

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

func (s *dbEffectScanOut) daysObj() pyx.Dict {
	out := make(pyx.Dict, 0, len(s.dayOrder))
	for _, day := range s.dayOrder {
		d := s.days[day]
		out = append(out, pyx.DictItem{K: day, V: []any{d[0], d[1], d[2], d[3]}})
	}
	return out
}

// dbEffectScanJob is one transcript of dbEffectScanOrdered.
type dbEffectScanJob struct {
	scan  *dbEffectScanOut
	large bool // over LARGE_BYTES: scanned by the caller (the transcript index is not shared)
	late  bool // the budget ran out before its scan started
	exc   any  // what its scan panicked with
	done  chan struct{}
}

// dbEffectScanOrdered scans paths as the serial loop of _evidence did, each
// scan starting only while the budget lasts, and hands each result to each in
// the order of paths, on the calling goroutine. Transcripts up to LARGE_BYTES
// are scanned by dbScanWorkers workers, at most twice that many ahead of the
// one being handed over; larger ones (read through the transcript index) and
// any panic are dealt with on the calling goroutine, in order, so the
// outcome is the serial loop's. Only how far the budget reaches differs.
func dbEffectScanOrdered(e *store.ColEnv, paths []string, deadline float64, each func(i int, scan *dbEffectScanOut)) {
	n := len(paths)
	if n == 0 {
		return
	}
	workers := dbScanWorkers()
	jobs := make([]dbEffectScanJob, n)
	for i := range jobs {
		jobs[i].done = make(chan struct{})
	}
	ahead := make(chan struct{}, 2*workers) // a token per started job not yet handed over
	quit := make(chan struct{})
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case ahead <- struct{}{}:
				case <-quit:
					return
				}
				i := int(next.Add(1)) - 1
				select {
				case <-quit:
					i = n
				default:
				}
				if i >= n {
					<-ahead
					return
				}
				j := &jobs[i]
				func() {
					defer func() {
						if p := recover(); p != nil {
							j.exc = p
						}
						close(j.done)
					}()
					if ledger.Monotonic(e) > deadline {
						j.late = true
						return
					}
					// Its hand-off reason travels in the panic: the loop below
					// sets it, in path order.
					pyx.Quiet(func() { j.scan, j.large = dbEffectScanSized(paths[i], false) })
				}()
			}
		}()
	}
	defer func() {
		close(quit)
		wg.Wait()
	}()
	for i := range jobs {
		j := &jobs[i]
		<-j.done
		<-ahead
		if j.exc != nil {
			dbScanRaise(j.exc)
		}
		if j.late {
			return
		}
		scan := j.scan
		if j.large {
			if ledger.Monotonic(e) > deadline {
				return
			}
			scan = dbEffectScan(paths[i])
		}
		j.scan = nil
		each(i, scan)
	}
}

// dbEffectScan mirrors scan_transcript(path): nil when the transcript cannot be opened.
func dbEffectScan(path string) *dbEffectScanOut {
	out, _ := dbEffectScanSized(path, true)
	return out
}

// dbEffectScanSized is dbEffectScan; with large false a transcript over
// LARGE_BYTES is left alone (large=true, nil scan).
func dbEffectScanSized(path string, large bool) (*dbEffectScanOut, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, false
	}
	if st.Size() > transcript.LargeBytes && !large {
		return nil, true
	}
	return dbEffectScanStat(path, st), false
}

func dbEffectScanStat(path string, st os.FileInfo) *dbEffectScanOut {
	out := &dbEffectScanOut{days: map[string]*[4]int64{}}
	var active, unseen, activeExp, unseenExp int64
	seen := map[string]bool{}
	expandSeen := map[string]bool{}
	day := ""
	if st.Size() > transcript.LargeBytes {
		// binary_lines reads it through transcript_stream's index (records(raw=True)) while
		// the scan iterates: an index error there is an OSError that propagates.
		r, err := collect.TSOpenRaw(path)
		if err != nil {
			pyx.Fail("db_effect_transcript_read")
		}
		defer r.Close()
		if keepwarm.ColTSEachLine(r, func(line []byte) {
			dbEffectScanLine(line, out, seen, expandSeen, &day, &active, &unseen, &activeExp, &unseenExp)
		}) != nil {
			pyx.Fail("db_effect_transcript_read")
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
			pyx.Fail("db_effect_transcript_read") // OSError mid-file propagates in Python
		}
		if len(raw) == 0 {
			break
		}
		eof := rerr == io.EOF
		if len(raw) > transcript.LineBytes {
			if eof {
				break
			}
			continue
		}
		line := raw
		if !utf8.Valid(line) {
			line = []byte(pyx.CmDecodeUTF8Replace(line))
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
			text, read, ok := dbEffectInjection(line)
			if !ok {
				break
			}
			out.markers++
			if !read {
				break // shown to the user, not sent to the model
			}
			tokens := collect.TailTokensFromBytes(int64(len(text)))
			if strings.HasPrefix(pyx.StripSpaceLeft(text), dbEffectRestorePrefix) {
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
				bytes.Contains(line, []byte("tokopt")) || bytes.Contains(line, []byte(platform.LegacyBinName))) {
				dbEffectExpand(line, out, expandSeen, day, &active, &unseen, &activeExp, &unseenExp)
			}
		}
	}
}

// dbEffectInjection is _injection_text(json.loads(line).get('attachment')): TO's own
// injected text and whether the model reads it; ok=false for None (or the ValueError /
// AttributeError the scan swallows).
func dbEffectInjection(line []byte) (text string, read, ok bool) {
	v, ok := dbEffectLoads(line)
	if !ok {
		return "", false, false
	}
	obj, ok := v.(pyx.Dict)
	if !ok {
		return "", false, false
	}
	att, ok := pyx.DictGetOr(obj, "attachment", nil).(pyx.Dict)
	if !ok {
		return "", false, false
	}
	switch t, _ := pyx.DictGetOr(att, "type", nil).(string); t {
	case "hook_additional_context":
		read = true
	case "hook_success":
		event, _ := pyx.DictGetOr(att, "hookEvent", nil).(string)
		if read = dbEffectPlainEvents[event]; !read {
			return "", false, false
		}
	case "hook_system_message":
	default:
		return "", false, false
	}
	content := pyx.DictGetOr(att, "content", nil)
	parts, isList := content.([]any)
	if !isList {
		parts = []any{content}
	}
	var hits []string
	for _, p := range parts {
		if s, ok := p.(string); ok && strings.HasPrefix(pyx.StripSpaceLeft(s), "[Token Optimizer") {
			hits = append(hits, s)
		}
	}
	if len(hits) == 0 {
		return "", false, false
	}
	return strings.Join(hits, "\n"), read, true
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
	obj, ok := v.(pyx.Dict)
	if !ok {
		return
	}
	var msg pyx.Dict
	if m := pyx.DictGetOr(obj, "message", nil); pyx.PtQTruthy(m) {
		if msg, ok = m.(pyx.Dict); !ok {
			return
		}
	}
	content, _ := pyx.DictGetOr(msg, "content", nil).([]any)
	for _, b := range content {
		block, ok := b.(pyx.Dict)
		if !ok || !dbEffectIsStr(pyx.DictGetOr(block, "type", nil), "tool_use") || !dbEffectIsStr(pyx.DictGetOr(block, "name", nil), "Bash") {
			continue
		}
		ident := pyx.DictGetOr(block, "id", nil)
		var input pyx.Dict
		if in := pyx.DictGetOr(block, "input", nil); pyx.PtQTruthy(in) {
			if input, ok = in.(pyx.Dict); !ok {
				return
			}
		}
		command := pyx.DictGetOr(input, "command", nil)
		if !pyx.PtQTruthy(command) {
			command = ""
		}
		if !pyx.PtQTruthy(ident) {
			continue
		}
		id, isStr := ident.(string)
		if !isStr {
			switch ident.(type) {
			case []any, pyx.Dict:
				return // unhashable: TypeError
			}
			pyx.Fail("db_effect_expand_id_type")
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
		tokens := collect.TailTokensFromBytes(int64(len(cmd)))
		out.injections++
		*active += tokens
		*unseen += tokens
		*activeExp += tokens
		*unseenExp += tokens
		out.add(day, 0, tokens)
		out.add(day, 2, tokens)
	}
}

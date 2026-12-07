//go:build windows

package main

// db_sv_struct_windows.go: the structural cards of the savings payload (unit
// "savings-structural"): savings.structural_detail, savings.structural_potential and
// savings.skill_listing_budget, as savings._dashboard_savings_data(days=30) builds them
// (_merged_savings_uncached -> _compute_structural_savings / _compute_structural_potential,
// then structural_report.skill_listing_budget).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	savings._compute_structural_savings / _compute_structural_potential /
//	  _unused_skill_overhead_tokens            dbSvStructBuild, dbSvStructPotential
//	structural_report.compute / _local_sessions / price_synthetic /
//	  skill_listing_budget                      dbSvStructCompute, dbSvStructListingBudget
//	structural_ledger.load_trims(_from)        dbSvStructLoadTrims
//	structural_archives.discover               dbTrendsDiscover (trends unit)
//	setup_step.measured_epochs                 dbSvStructStepped over dbTrendsSetupSteps
//	setup_budget_monitor.measured_values / evaluate, setup_connector_ledger.measured_values
//	                                            dbSvStructBudget, dbSvStructConnector
//
// The valuation and the listing check are in db_sv_struct_value_windows.go.
//
// Hand-offs (ptQFail) beyond odd value types: an exception inside compute (Python logs it
// to structural-report.log and reports status "error"), a first-call step that measured a
// trim (its "carried" calls are not ported), an observed skill-list budget drop and an
// owner-confirmed connector action (both need setup_attachment_counter.measure).
//
// trends.db is read through c.DB() (read-only): Python's _open_db runs _init_trends_db,
// a no-op on a database the collector already migrated.

import (
	"path/filepath"
	"sort"
	"strings"
)

func init() {
	dbRegister(dbUnit{
		ID:    "savings-structural",
		Keys:  []string{"savings.structural_detail", "savings.structural_potential", "savings.skill_listing_budget"},
		Deps:  []string{"snapshot"},
		Build: dbSvStructBuild,
	})
}

// dbSvStructDays is the days _dashboard_savings_data passes down (30 in the dashboard build).
const dbSvStructDays = 30

func dbSvStructBuild(c *dbCtx) (pyObj, error) {
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	snap, _ := res.(pyObj)
	comps := dmObj(dmObj(snap, "snapshot"), "components")
	detail := dbSvStructCompute(c, dbSvStructDays)
	potential := dbSvStructPotential(c, comps)
	listing := dbSvStructListingBudget(c)
	return pyObj{
		{"savings.structural_detail", detail},
		{"savings.structural_potential", potential},
		{"savings.skill_listing_budget", listing},
	}, nil
}

// ---- _compute_structural_potential -----------------------------------------------------------

// dbSvStructPotential is _compute_structural_potential(days=30): the recoverable figure
// is 0 by construction (_unused_skill_overhead_tokens never prices inventory), so only
// the unused-skill count is measured.
func dbSvStructPotential(c *dbCtx, comps pyObj) pyObj {
	return pyObj{
		{"recoverable_tokens", int64(0)}, {"unused_skills", dbSvStructUnusedSkills(c, comps)}, {"events", int64(0)},
		{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"read_savings_usd", 0.0},
		{"write_1h_savings_usd", 0.0}, {"write_5m_savings_usd", 0.0}, {"evidence", "opportunity"},
		{"basis", "no measured listing reduction"},
	}
}

// dbSvStructUnusedSkills is the count _unused_skill_overhead_tokens(days=30) returns
// (0 on any exception).
func dbSvStructUnusedSkills(c *dbCtx, comps pyObj) (count int64) {
	if dbTrendsTry(func() { count = dbSvStructUnusedBody(c, comps) }) != "" {
		return 0
	}
	return count
}

func dbSvStructUnusedBody(c *dbCtx, comps pyObj) int64 {
	skillsV, has := pyObjGet(comps, "skills")
	if !has {
		return 0 // {}.get("names", []) is empty
	}
	skills, ok := skillsV.(pyObj)
	if !ok {
		dbTrendsThrow("AttributeError")
	}
	namesV, _ := pyObjGet(skills, "names")
	if namesV == nil {
		if _, has := pyObjGet(skills, "names"); has {
			dbTrendsThrow("TypeError") // set(None)
		}
		namesV = []any{}
	}
	list, ok := namesV.([]any)
	if !ok {
		ptQFail("db_sv_struct_skill_names_not_list")
	}
	installed := map[string]bool{}
	for _, n := range list {
		installed[dbSvStructStr(n, "skill_name_not_str")] = true
	}
	if len(installed) == 0 {
		return 0
	}
	nameToDir := pyObj{}
	if v, has := pyObjGet(skills, "name_to_dir"); has {
		d, ok := v.(pyObj)
		if !ok {
			ptQFail("db_sv_struct_name_to_dir_not_dict")
		}
		nameToDir = d
	}
	used := map[string]bool{}
	if ssStructExists(c.TrendsDB) {
		now, _ := dbSvStructNow(c)
		cutoff := now.AddDate(0, 0, -dbSvStructDays).Format("2006-01-02")
		db, err := c.DB()
		if err != nil {
			dbTrendsThrow("sqlite3.Error")
		}
		rows, err := db.query("SELECT DISTINCT skill FROM skill_daily WHERE date >= ? AND invocations > 0", cutoff)
		if err != nil {
			dbTrendsThrow("sqlite3.Error")
		}
		dirOf := func(k string) string {
			v, _ := pyObjGet(nameToDir, k)
			return dbSvStructStr(v, "name_to_dir_value_not_str")
		}
		for _, r := range rows {
			s, ok := r[0].(string)
			if !ok {
				dbTrendsThrow("TypeError") // `":" in s` of a non-str
			}
			_, mapped := pyObjGet(nameToDir, s)
			switch {
			case installed[s]:
				used[s] = true
			case mapped:
				used[dirOf(s)] = true
			default:
				parent, _, colon := strings.Cut(s, ":")
				switch {
				case !colon:
					used[s] = true
				case installed[parent]:
					used[parent] = true
				default:
					if _, has := pyObjGet(nameToDir, parent); has {
						used[dirOf(parent)] = true
					} else {
						used[s] = true
					}
				}
			}
		}
	}
	unused := int64(0)
	for n := range installed {
		if !used[n] {
			unused++
		}
	}
	return unused
}

// ---- structural_report.compute ---------------------------------------------------------------

func dbSvStructZero() pyObj {
	band := func() pyObj { return pyObj{{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"trims", int64(0)}} }
	proj := func() pyObj { return pyObj{{"tokens", int64(0)}, {"usd", 0.0}} }
	return pyObj{
		{"events", int64(0)}, {"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"baseline_source", nil},
		{"baseline_date", nil}, {"overhead_delta", int64(0)}, {"read_savings_usd", 0.0},
		{"write_1h_savings_usd", 0.0}, {"write_5m_savings_usd", 0.0}, {"evidence", "measured"},
		{"method", "trim_ledger"}, {"status", "no_trims"}, {"message", "no trims recorded yet"}, {"trims", []any{}},
		{"estimated", band()}, {"unattributed", band()},
		{"projected_30d", pyObj{{"measured", proj()}, {"estimated", proj()}}},
	}
}

// dbSvStructCompute is structural_report.compute(days). Its `except Exception` logs
// the failure to structural-report.log and reports status "error": handed off instead.
func dbSvStructCompute(c *dbCtx, days int) (out pyObj) {
	if cls := dbTrendsTry(func() { out = dbSvStructComputeBody(c, days) }); cls != "" {
		ptQFail("db_sv_struct_compute_raised")
	}
	return out
}

// dbSvStructLoadTrims is structural_ledger.load_trims_from(rows): each trim record with
// ts_epoch, closed_at, closed_epoch, close_reason and tokens resolved.
func dbSvStructLoadTrims(rows []any) []pyObj {
	voided := map[string]bool{}
	for _, r := range rows {
		if ssStructGet(r, "kind") == "void" {
			if b := ssStructGet(r, "batch"); ptQTruthy(b) {
				voided[ssStructKey(b)] = true
			}
		}
	}
	type closeRec struct {
		e          float64
		ts, reason any
	}
	closes := map[string]closeRec{}
	for _, r := range rows {
		if ssStructGet(r, "kind") != "close" || !ptQTruthy(ssStructGet(r, "trim_id")) {
			continue
		}
		ts := ssStructGet(r, "ts")
		e, has, _ := ssStructuralToEpoch(ts)
		if !has {
			continue
		}
		k := ssStructKey(ssStructItem(r.(pyObj), "trim_id"))
		if prev, ok := closes[k]; !ok || e < prev.e {
			closes[k] = closeRec{e, ts, ssStructGet(r, "reason")}
		}
	}
	var out []pyObj
	seen := map[string]bool{}
	for _, r := range rows {
		if ssStructGet(r, "kind") != "trim" {
			continue
		}
		idk := ssStructKey(ssStructGet(r, "id"))
		if seen[idk] {
			continue
		}
		seen[idk] = true
		if b := ssStructGet(r, "batch"); ptQTruthy(b) && voided[ssStructKey(b)] {
			continue
		}
		t := append(pyObj{}, r.(pyObj)...)
		e, has, _ := ssStructuralToEpoch(ssStructObjVal(t, "ts"))
		if !has {
			continue
		}
		t = pyObjSet(t, "ts_epoch", e)
		if cr, ok := closes[ssStructKey(ssStructItem(t, "id"))]; ok {
			t = pyObjSet(t, "closed_at", cr.ts)
			t = pyObjSet(t, "closed_epoch", cr.e)
			t = pyObjSet(t, "close_reason", cr.reason)
		} else {
			t = pyObjSet(t, "closed_at", nil)
			t = pyObjSet(t, "closed_epoch", nil)
			t = pyObjSet(t, "close_reason", nil)
		}
		t = pyObjSet(t, "tokens", ssStructInt(ssStructItem(t, "tokens_before"))-ssStructInt(ssStructItem(t, "tokens_after")))
		out = append(out, t)
	}
	return out
}

// dbSvStructDiscover is structural_archives.discover(CLAUDE_DIR, trims, estimate_tokens) as
// load_trims_from resolves its records: a discovered trim is closed by the earliest
// recorded trim of the same item.
func dbSvStructDiscover(c *dbCtx, trims []pyObj) []pyObj {
	existing := make([]dbTrendsTrim, len(trims))
	for i, t := range trims {
		existing[i] = dbTrendsTrim{row: t, tsEpoch: dbSvStructEpoch(t, "ts_epoch")}
	}
	var out []pyObj
	for _, d := range dbTrendsDiscover(c.ClaudeDir, existing) {
		t := append(pyObj{}, d.row...)
		t = pyObjSet(t, "ts_epoch", d.tsEpoch)
		if d.closed {
			key := dbTrendsTrimKey(d.row)
			var earliest *dbTrendsTrim
			for i := range existing {
				if dbTrendsTrimKey(existing[i].row) == key && (earliest == nil || existing[i].tsEpoch < earliest.tsEpoch) {
					earliest = &existing[i]
				}
			}
			if earliest == nil {
				ptQFail("db_sv_struct_discover_close")
			}
			t = pyObjSet(t, "closed_at", ssStructObjVal(earliest.row, "ts"))
			t = pyObjSet(t, "closed_epoch", d.closedEpoch)
			t = pyObjSet(t, "close_reason", "later recorded trim")
		} else {
			t = pyObjSet(t, "closed_at", nil)
			t = pyObjSet(t, "closed_epoch", nil)
			t = pyObjSet(t, "close_reason", nil)
		}
		t = pyObjSet(t, "tokens", d.tokens)
		out = append(out, t)
	}
	return out
}

// dbSvStructStepped is setup_step.measured_epochs(TRENDS_DB, SNAPSHOT_DIR, CLAUDE_DIR,
// card_resolver()): every visible step hands off (its carried calls are not ported), so
// what is left is the empty map.
func dbSvStructStepped(c *dbCtx) {
	if !ssStructExists(c.TrendsDB) {
		return // stat OSError: {}
	}
	steps, _ := ssStructObjVal(dbTrendsSetupSteps(c), "steps").([]any)
	for _, s := range steps {
		st, ok := s.(pyObj)
		if ok && ssStructObjVal(st, "status") == "measured" && ptQTruthy(ssStructObjVal(st, "estimated_tokens")) {
			ptQFail("db_sv_struct_step_measured")
		}
	}
}

func dbSvStructComputeBody(c *dbCtx, days int) pyObj {
	zero := dbSvStructZero()
	trims := dbSvStructLoadTrims(ssStructReadJSONL(filepath.Join(c.SnapshotDir, ssStructTrimsFile)))
	trims = append(trims, dbSvStructDiscover(c, trims)...)
	if !ssStructExists(c.TrendsDB) {
		if len(trims) == 0 {
			return zero
		}
		zero = pyObjSet(zero, "status", "no_data")
		return pyObjSet(zero, "message", "no usage data yet")
	}
	db, err := c.DB()
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	canon := dbSvStructCanonical(db)
	dbSvStructApplyListing(c, trims, dbSvStructLocalSessions(c, canon))
	for i, t := range trims {
		if ssStructObjVal(t, "listing_check") == "pending" && ssStructItem(t, "tier") == "measured" {
			t = pyObjSet(t, "tier", "estimated") // not yet verified against what was sent
		}
		if ssStructObjVal(t, "origin") == "dated_archive" && ssStructObjVal(t, "listing_check") == "measured" {
			t = pyObjSet(t, "tier", "measured")
		}
		trims[i] = t
	}
	dbSvStructStepped(c)
	start, end := dbSvStructWindow(c, days)
	cards := dbSvStructNewCards(c)
	_, nowEpoch := dbSvStructNow(c)
	winStart, winEnd := dbSvStructMidnight(c, start), nowEpoch
	budget := dbSvStructBudget(db, trims, winStart, winEnd)
	connector := dbSvStructConnector(db, trims, winStart, winEnd)
	budgetCalls, connCalls := dbSvStructNumOf(budget, "calls"), dbSvStructNumOf(connector, "calls")
	if len(trims) == 0 && !budgetCalls.truthy() && !connCalls.truthy() {
		return append(zero, pyKV{"budget_observed", budget}, pyKV{"connector_observed", connector})
	}
	sessions := dbSvStructLoadSessions(c, canon)
	real := dbSvStructValueTrims(c, db, trims, start, end, cards, false, sessions)
	pstart, pend := dbSvStructWindow(c, dbSvStructDays) // projection_days=30
	proj := dbSvStructValueTrims(c, db, trims, pstart, pend, cards, true, sessions)
	cover := dbSvStructCoverage(db, start)

	var rows []pyObj
	for _, t := range trims {
		r, p := real.trim(t), proj.trim(t)
		tokens := ssStructItem(t, "tokens")
		est, has := pyObjGet(t, "tokens_estimated")
		if !has {
			est = tokens
		}
		get := func(o pyObj, k string) any { v, _ := pyObjGet(o, k); return v }
		orDefault := func(k string, def any) any {
			if v, has := pyObjGet(t, k); has {
				return v
			}
			return def
		}
		rows = append(rows, pyObj{
			{"id", ssStructItem(t, "id")}, {"component", ssStructItem(t, "component")}, {"item", ssStructItem(t, "item")},
			{"scope", ssStructItem(t, "scope")}, {"source", ssStructItem(t, "source")}, {"tier", ssStructItem(t, "tier")},
			{"ts", ssStructItem(t, "ts")}, {"closed_at", ssStructObjVal(t, "closed_at")},
			{"evidence", orDefault("evidence", "")}, {"origin", orDefault("origin", "")},
			{"tokens_per_call", tokens}, {"tokens_estimated", est},
			{"listing_check", ssStructObjVal(t, "listing_check")}, {"listing_factor", ssStructObjVal(t, "listing_factor")},
			{"requests", get(r, "requests")}, {"tokens_saved", get(r, "read_tokens").(int64) + get(r, "write_tokens").(int64)},
			{"read_tokens", get(r, "read_tokens")}, {"write_tokens", get(r, "write_tokens")},
			{"cost_saved_usd", get(r, "usd")}, {"read_usd", get(r, "read_usd")},
			{"write_1h_usd", get(r, "write_1h_usd")}, {"write_5m_usd", get(r, "write_5m_usd")},
			{"projected_30d_tokens", get(p, "read_tokens").(int64) + get(p, "write_tokens").(int64)},
			{"projected_30d_usd", get(p, "usd")},
		})
	}
	tier := func(k string) []pyObj {
		var out []pyObj
		for _, r := range rows {
			if ssStructObjVal(r, "tier") == k {
				out = append(out, r)
			}
		}
		return out
	}
	meas, estimated, unattributed := tier("measured"), tier("estimated"), tier("unattributed")
	var openMeasGlobal []pyObj
	for _, r := range meas {
		if !ptQTruthy(ssStructObjVal(r, "closed_at")) && ssStructObjVal(r, "scope") == "global" {
			openMeasGlobal = append(openMeasGlobal, r)
		}
	}
	band := func(rs []pyObj) pyObj {
		return pyObj{{"tokens_saved", dbSvStructIntN(dbSvStructSum(rs, "tokens_saved"))},
			{"cost_saved_usd", pyRoundN(dbSvStructSum(rs, "cost_saved_usd"), 4).value()}, {"trims", int64(len(rs))}}
	}
	plus := func(key, bkey, ckey string) pyNum {
		return pyAddN(pyAddN(dbSvStructSum(meas, key), dbSvStructNumOf(budget, bkey)), dbSvStructNumOf(connector, ckey))
	}
	var baseline any
	for _, r := range rows {
		ts := dbSvStructStr(ssStructObjVal(r, "ts"), "trim_ts_not_str")
		if baseline == nil || ts < baseline.(string) {
			baseline = ts
		}
	}
	projected := func(rs []pyObj) pyObj {
		return pyObj{{"tokens", dbSvStructIntN(dbSvStructSum(rs, "projected_30d_tokens"))},
			{"usd", pyRoundN(dbSvStructSum(rs, "projected_30d_usd"), 4).value()}}
	}
	trimRows := make([]any, len(rows))
	for i, r := range rows {
		trimRows[i] = r
	}
	out := pyObj{
		{"events", dbSvStructIntN(pyAddN(pyAddN(pyI(dbSvStructIntN(dbSvStructSum(meas, "requests"))), budgetCalls), connCalls))},
		{"tokens_saved", pyAddN(pyAddN(pyI(dbSvStructIntN(dbSvStructSum(meas, "tokens_saved"))),
			dbSvStructNumOf(budget, "tokens_saved")), dbSvStructNumOf(connector, "tokens_saved")).value()},
		{"cost_saved_usd", pyRoundN(plus("cost_saved_usd", "usd", "usd"), 8).value()},
		{"read_savings_usd", pyRoundN(plus("read_usd", "read_usd", "read_usd"), 8).value()},
		{"write_1h_savings_usd", pyRoundN(plus("write_1h_usd", "write_1h_usd", "write_1h_usd"), 8).value()},
		{"write_5m_savings_usd", pyRoundN(plus("write_5m_usd", "write_5m_usd", "write_5m_usd"), 8).value()},
		{"baseline_source", "trim_ledger"},
		{"baseline_date", baseline},
		{"overhead_delta", dbSvStructIntN(dbSvStructSum(openMeasGlobal, "tokens_per_call"))},
		{"evidence", "measured"}, {"method", "trim_ledger"}, {"status", "ok"}, {"message", ""},
		{"trims", trimRows},
		{"estimated", band(estimated)},
		{"unattributed", band(unattributed)},
		{"projected_30d", pyObj{{"measured", projected(meas)}, {"estimated", projected(estimated)}}},
		{"budget_observed", budget}, {"connector_observed", connector},
		{"requests", real.requests}, {"unmatched_requests", real.unmatch},
		{"unpriced_tokens", real.unpriced}, {"by_day", real.days},
	}
	return append(out, cover...)
}

// dbSvStructSum is structural_report._sum(rows, key): sum(r.get(key, 0) or 0).
func dbSvStructSum(rows []pyObj, key string) pyNum {
	items := make([]pyNum, 0, len(rows))
	for _, r := range rows {
		v, _ := pyObjGet(r, key)
		if !ptQTruthy(v) {
			items = append(items, pyI(0))
			continue
		}
		n, ok := ptQNumOf(v)
		if !ok {
			ptQFail("db_sv_struct_sum_non_number")
		}
		items = append(items, n)
	}
	return pySumN(items...)
}

// dbSvStructIntN is int(x) of a number.
func dbSvStructIntN(n pyNum) int64 {
	if n.isF {
		if n.f != n.f || n.f-n.f != 0 {
			ptQFail("db_sv_struct_int_of_non_finite")
		}
		return pyTruncInt(n.f)
	}
	return n.i
}

func dbSvStructNumOf(o pyObj, k string) pyNum {
	v, _ := pyObjGet(o, k)
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("db_sv_struct_number_expected")
	}
	return n
}

// ---- budget and connector observations -------------------------------------------------------

// dbSvStructOverlaps is the overlap test of both measured_values: a credited trim of
// these components may hold inside [start, end].
func dbSvStructOverlaps(trims []pyObj, match func(any) bool, start, end float64) bool {
	for _, t := range trims {
		tier := ssStructObjVal(t, "tier")
		if !match(ssStructObjVal(t, "component")) || (tier != "measured" && tier != "estimated") {
			continue
		}
		if dbSvStructIntOr0(ssStructObjVal(t, "tokens")) <= 0 {
			continue
		}
		ts := 0.0
		if v := ssStructObjVal(t, "ts_epoch"); ptQTruthy(v) {
			ts = v.(float64)
		}
		if !(ts < end) {
			continue
		}
		if ce := ssStructObjVal(t, "closed_epoch"); ce == nil || ce.(float64) > start {
			return true
		}
	}
	return false
}

// dbSvStructBudget is setup_budget_monitor.measured_values(conn, trims, ...) over the
// window [start, end] (epochs).
func dbSvStructBudget(db *pyDB, trims []pyObj, start, end float64) pyObj {
	zero := func(overlap bool) pyObj {
		return pyObj{{"calls", int64(0)}, {"tokens_saved", int64(0)}, {"usd", 0.0}, {"read_usd", 0.0},
			{"write_1h_usd", 0.0}, {"write_5m_usd", 0.0}, {"overlap_suppressed", overlap},
			{"attribution_verified", false}, {"candidates", []any{}}}
	}
	if end <= start {
		return zero(false)
	}
	listing := func(v any) bool { s, _ := v.(string); return dbSvStructListingComponents[s] }
	if dbSvStructOverlaps(trims, listing, start, end) {
		return zero(true)
	}
	dbSvStructBudgetDrops(db)
	// sum() over no candidates: int zeros
	return pyObj{{"calls", int64(0)}, {"tokens_saved", int64(0)}, {"usd", int64(0)}, {"read_usd", int64(0)},
		{"write_1h_usd", int64(0)}, {"write_5m_usd", int64(0)}, {"overlap_suppressed", false},
		{"attribution_verified", false}, {"candidates", []any{}}}
}

// dbSvStructBudgetEpoch is setup_budget_monitor._epoch(value): ok=false is None.
func dbSvStructBudgetEpoch(v any) (float64, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false // str(non-str) is no ISO date (bytes hand off below)
	}
	e, has, _ := ssStructuralToEpoch(s)
	return e, has
}

// dbSvStructBudgetDrops walks evaluate()'s comparison chain; a lower budget after a
// higher one would open a candidate measured on transcripts: handed off.
func dbSvStructBudgetDrops(db *pyDB) {
	rows, err := db.query("SELECT session_id,project,transcript_path,budget,observed_at FROM setup_budget_observations")
	if err != nil {
		return // sqlite3.Error: no candidates
	}
	type obs struct{ budget any }
	var projects []string
	times := map[string]map[float64][]obs{}
	for _, r := range rows {
		for _, v := range r {
			if _, blob := v.([]byte); blob {
				ptQFail("db_sv_struct_blob_value")
			}
		}
		ts, ok := dbSvStructBudgetEpoch(r[4])
		if !ok {
			continue
		}
		pk := ssStructKey(r[1])
		if _, has := times[pk]; !has {
			projects = append(projects, pk)
			times[pk] = map[float64][]obs{}
		}
		times[pk][ts] = append(times[pk][ts], obs{r[3]})
	}
	for _, pk := range projects {
		var order []float64
		for ts := range times[pk] {
			order = append(order, ts)
		}
		sort.Float64s(order)
		var prev any
		havePrev := false
		for _, ts := range order {
			group := times[pk][ts]
			distinct := map[string]bool{}
			for _, o := range group {
				switch o.budget.(type) {
				case nil, int64:
				default:
					ptQFail("db_sv_struct_budget_type")
				}
				distinct[ssStructKey(o.budget)] = true
			}
			if len(distinct) != 1 {
				havePrev = false
				continue
			}
			b := group[0].budget
			if havePrev && prev != nil && b != nil && b.(int64) < prev.(int64) {
				ptQFail("db_sv_struct_budget_drop")
			}
			prev, havePrev = b, true
		}
	}
}

// dbSvStructConnector is setup_connector_ledger.measured_values(conn, trims, ...).
func dbSvStructConnector(db *pyDB, trims []pyObj, start, end float64) pyObj {
	zero := func(overlap bool) pyObj {
		return pyObj{{"calls", int64(0)}, {"tokens_saved", int64(0)}, {"usd", 0.0}, {"read_usd", 0.0},
			{"write_1h_usd", 0.0}, {"write_5m_usd", 0.0}, {"overlap_suppressed", overlap},
			{"missing_transcripts", int64(0)}, {"actions", []any{}}}
	}
	if end <= start {
		return zero(false)
	}
	if dbSvStructOverlaps(trims, func(v any) bool { return v == "mcp_tools" }, start, end) {
		return zero(true)
	}
	rows, err := db.query("SELECT action_id,project,component,changed_at,before_transcript,targets_json " +
		"FROM setup_connector_actions WHERE origin='owner_confirmed'")
	if err != nil {
		return zero(false)
	}
	if len(rows) > 0 {
		ptQFail("db_sv_struct_connector_action")
	}
	return zero(false)
}

// ---- skill_listing_budget --------------------------------------------------------------------

// dbSvStructListingBudget is structural_report.skill_listing_budget(30).
func dbSvStructListingBudget(c *dbCtx) pyObj {
	if !ssStructExists(c.TrendsDB) {
		return pyObj{{"available", false}, {"reason", "no usage data yet"}}
	}
	var out pyObj
	cls := dbTrendsTry(func() { out = dbSvStructListingBudgetBody(c) })
	switch cls {
	case "":
		return out
	case "AttributeError", "TypeError", "ValueError", "KeyError", "UnicodeDecodeError":
		return pyObj{{"available", false}, {"reason", cls}}
	}
	ptQFail("db_sv_struct_listing_budget_raised") // the exact class name is not known here
	return nil
}

func dbSvStructListingBudgetBody(c *dbCtx) pyObj {
	db, err := c.DB()
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	canon := dbSvStructCanonical(db)
	sessions := dbSvStructLocalSessions(c, canon)
	_, end := dbSvStructNow(c)
	growth := dbSvStructListingGrowth(c, sessions, end)
	if growth == nil {
		return pyObj{{"available", false}, {"reason", "not enough skill listings in transcripts"}}
	}
	calls, cost := int64(0), 0.0
	if g := ssStructObjVal(growth, "growth_tokens").(int64); g > 0 {
		// price_synthetic(growth, 30): a global trim of g tokens, projected over the window
		t := pyObj{{"id", "synthetic"}, {"component", "synthetic"}, {"item", "*"}, {"scope", "global"},
			{"tokens", g}, {"ts_epoch", 0.0}, {"closed_at", nil}}
		start, endDay := dbSvStructWindow(c, dbSvStructDays)
		res := dbSvStructValueTrims(c, db, []pyObj{t}, start, endDay, dbSvStructNewCards(c), true,
			dbSvStructLoadSessions(c, dbSvStructCanonical(db)))
		dbSvStructCoverage(db, start)
		a := res.trim(t)
		calls = ssStructObjVal(a, "requests").(int64)
		cost = pyRoundN(pyFl(ssStructObjVal(a, "usd").(float64)), 4).f
	}
	out := pyObj{{"available", true}, {"period_days", int64(dbSvStructDays)}}
	out = append(out, growth...)
	return append(out, pyKV{"calls", calls}, pyKV{"cost_usd", cost},
		pyKV{"basis", "growth tokens x local calls in the window x each call's cache-read rate"})
}

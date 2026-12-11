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
//	setup_step.measured_epochs                 dbSvStructStepped over dbTrendsSetupStepsCarried
//	structural_report._step_value / _log_error dbSvStructStepValue, dbSvStructLogError
//	setup_budget_monitor.measured_values / evaluate, setup_connector_ledger.measured_values
//	                                            dbSvStructBudget, dbSvStructConnector
//
// The valuation and the listing check are in db_sv_struct_value_windows.go, the budget and
// connector observations and the first-call steps in db_sv_struct_setup_windows.go.
//
// Hand-offs (ptQFail) are left for odd value types only, and for an exception inside compute
// or skill_listing_budget whose exact class (or, for compute's log line, message) is not
// known: an OSError subclass, a failed read-only open, a guard on odd data.
//
// trends.db is read through c.DB() (read-only): Python's _open_db runs _init_trends_db,
// a no-op on a database the collector already migrated.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// dbSvStructSteppedMemo is measured_epochs' _MEMO: one scan per build and trends.db state
// (its mtime).
func dbSvStructSteppedMemo(c *dbCtx) map[float64]*dbSvStructStep {
	st, err := os.Stat(c.TrendsDB)
	if err != nil {
		return map[float64]*dbSvStructStep{} // stat OSError: {}, not memoized
	}
	key := "db_sv_struct.stepped:" + strconv.FormatInt(st.ModTime().UnixNano(), 10)
	if v, ok := c.memo[key]; ok {
		return v.(map[float64]*dbSvStructStep)
	}
	m := dbSvStructStepped(c)
	if c.memo == nil {
		c.memo = map[string]any{}
	}
	c.memo[key] = m
	return m
}

func init() {
	dbRegister(dbUnit{
		ID:    "savings-structural",
		Keys:  []string{"savings.structural_detail", "savings.structural_potential", "savings.skill_listing_budget"},
		Deps:  []string{"snapshot"},
		Build: dbSvStructBuild,
	})
}

// dbSvStructProjectionDays is compute()'s projection_days, whatever the window is.
const dbSvStructProjectionDays = 30

func dbSvStructBuild(c *dbCtx) (jsonObj, error) {
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	snap, _ := res.(jsonObj)
	comps := dmObj(dmObj(snap, "snapshot"), "components")
	detail := dbSvStructCompute(c, int(c.savDays()))
	potential := dbSvStructPotential(c, comps)
	listing := dbSvStructListingBudget(c)
	return jsonObj{
		{"savings.structural_detail", detail},
		{"savings.structural_potential", potential},
		{"savings.skill_listing_budget", listing},
	}, nil
}

// ---- _compute_structural_potential -----------------------------------------------------------

// dbSvStructPotential is _compute_structural_potential(days=30): the recoverable figure
// is 0 by construction (_unused_skill_overhead_tokens never prices inventory), so only
// the unused-skill count is measured.
func dbSvStructPotential(c *dbCtx, comps jsonObj) jsonObj {
	return jsonObj{
		{"recoverable_tokens", int64(0)}, {"unused_skills", dbSvStructUnusedSkills(c, comps)}, {"events", int64(0)},
		{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"read_savings_usd", 0.0},
		{"write_1h_savings_usd", 0.0}, {"write_5m_savings_usd", 0.0}, {"evidence", "opportunity"},
		{"basis", "no measured listing reduction"},
	}
}

// dbSvStructUnusedSkills is the count _unused_skill_overhead_tokens(days=30) returns
// (0 on any exception).
func dbSvStructUnusedSkills(c *dbCtx, comps jsonObj) (count int64) {
	if dbTrendsTry(func() { count = dbSvStructUnusedBody(c, comps) }) != "" {
		return 0
	}
	return count
}

func dbSvStructUnusedBody(c *dbCtx, comps jsonObj) int64 {
	skillsV, has := jsonObjGet(comps, "skills")
	if !has {
		return 0 // {}.get("names", []) is empty
	}
	skills, ok := skillsV.(jsonObj)
	if !ok {
		dbTrendsThrow("AttributeError")
	}
	namesV, _ := jsonObjGet(skills, "names")
	if namesV == nil {
		if _, has := jsonObjGet(skills, "names"); has {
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
	nameToDir := jsonObj{}
	if v, has := jsonObjGet(skills, "name_to_dir"); has {
		d, ok := v.(jsonObj)
		if !ok {
			ptQFail("db_sv_struct_name_to_dir_not_dict")
		}
		nameToDir = d
	}
	used := map[string]bool{}
	if ssStructExists(c.TrendsDB) {
		now, _ := dbSvStructNow(c)
		cutoff := now.AddDate(0, 0, -int(c.savDays())).Format("2006-01-02")
		db, err := c.DB()
		if err != nil {
			dbTrendsThrow("sqlite3.Error")
		}
		rows, err := db.query("SELECT DISTINCT skill FROM skill_daily WHERE date >= ? AND invocations > 0", cutoff)
		if err != nil {
			dbTrendsThrow("sqlite3.Error")
		}
		dirOf := func(k string) string {
			v, _ := jsonObjGet(nameToDir, k)
			return dbSvStructStr(v, "name_to_dir_value_not_str")
		}
		for _, r := range rows {
			s, ok := r[0].(string)
			if !ok {
				dbTrendsThrow("TypeError") // `":" in s` of a non-str
			}
			_, mapped := jsonObjGet(nameToDir, s)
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
					if _, has := jsonObjGet(nameToDir, parent); has {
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

func dbSvStructZero() jsonObj {
	band := func() jsonObj {
		return jsonObj{{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"trims", int64(0)}}
	}
	proj := func() jsonObj { return jsonObj{{"tokens", int64(0)}, {"usd", 0.0}} }
	return jsonObj{
		{"events", int64(0)}, {"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"baseline_source", nil},
		{"baseline_date", nil}, {"overhead_delta", int64(0)}, {"read_savings_usd", 0.0},
		{"write_1h_savings_usd", 0.0}, {"write_5m_savings_usd", 0.0}, {"evidence", "measured"},
		{"method", "trim_ledger"}, {"status", "no_trims"}, {"message", "no trims recorded yet"}, {"trims", []any{}},
		{"estimated", band()}, {"unattributed", band()},
		{"projected_30d", jsonObj{{"measured", proj()}, {"estimated", proj()}}},
	}
}

// dbSvStructCompute is structural_report.compute(days). Its `except Exception` logs the
// failure to structural-report.log (_log_error) and reports status "error"; an exception whose
// exact class or message this port does not know (a guard on odd data) is handed off.
func dbSvStructCompute(c *dbCtx, days int) (out jsonObj) {
	exc := dbSvStructTry(func() { out = dbSvStructComputeBody(c, days) })
	if exc == nil {
		return out
	}
	if !exc.exact || !exc.hasMsg {
		ptQFail("db_sv_struct_compute_raised")
	}
	dbSvStructLogError(c, exc.class, exc.msg)
	out = dbSvStructZero()
	out = jsonObjSet(out, "status", "error")
	return jsonObjSet(out, "message", exc.class)
}

// dbSvStructLogError is structural_report._log_error(f, exc): one line appended to
// DAEMON_LOG_DIR/structural-report.log (text mode, capped at _APPEND_LOG_MAX_BYTES); any
// failure is swallowed.
func dbSvStructLogError(c *dbCtx, class, msg string) {
	dir := filepath.Join(c.SnapshotDir, "logs")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return
	}
	p := filepath.Join(dir, "structural-report.log")
	ssCapAppendLog(p, 1<<20)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err != nil {
		return
	}
	line := c.Now().In(c.Loc).Format("2006-01-02T15:04:05") + " structural report failed: " + class + ": " +
		runeHead(msg, 300) + "\n"
	_, _ = f.WriteString(strings.ReplaceAll(line, "\n", "\r\n"))
	_ = f.Close()
}

// dbSvStructSQLRaise is a sqlite3 exception with its exact class and message.
type dbSvStructSQLRaise struct{ pe *sqlError }

// dbSvStructSQLThrow raises err as the sqlite3 exception it is.
func dbSvStructSQLThrow(err error) {
	if pe := colDBErr(err); pe != nil {
		panic(dbSvStructSQLRaise{pe})
	}
	dbTrendsThrow("sqlite3.Error")
}

// dbSvStructExc is the exception an `except Exception as exc` of this unit caught: exact when
// type(exc).__name__ is known, hasMsg when str(exc) is too.
type dbSvStructExc struct {
	class, msg    string
	exact, hasMsg bool
}

// dbSvStructTry runs fn and returns the Python exception that escaped it (nil when none did).
func dbSvStructTry(fn func()) *dbSvStructExc {
	p, _ := catchWhere(fn, func(p any) bool {
		switch p.(type) {
		case dbSvStructSQLRaise, colDBError, dbTrendsRaise, ssStructRaise:
			return true
		}
		return false
	})
	switch r := p.(type) {
	case dbSvStructSQLRaise:
		return &dbSvStructExc{class: r.pe.class, msg: r.pe.msg, exact: true, hasMsg: true}
	case colDBError:
		if pe := colDBErr(r.err); pe != nil {
			return &dbSvStructExc{class: pe.class, msg: pe.msg, exact: true, hasMsg: true}
		}
		return &dbSvStructExc{class: "sqlite3.Error"}
	case dbTrendsRaise:
		// "OSError" may stand for one of its subclasses; "sqlite3.Error" for any sqlite3 class.
		return &dbSvStructExc{class: r.class, exact: r.class != "sqlite3.Error" && r.class != "OSError"}
	case ssStructRaise:
		cls, _, _ := strings.Cut(r.what, ":")
		return &dbSvStructExc{class: cls, exact: cls != "OSError"}
	}
	return nil
}

// dbSvStructLoadTrims is structural_ledger.load_trims_from(rows): each trim record with
// ts_epoch, closed_at, closed_epoch, close_reason and tokens resolved.
func dbSvStructLoadTrims(rows []any) []jsonObj {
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
		k := ssStructKey(ssStructItem(r.(jsonObj), "trim_id"))
		if prev, ok := closes[k]; !ok || e < prev.e {
			closes[k] = closeRec{e, ts, ssStructGet(r, "reason")}
		}
	}
	var out []jsonObj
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
		t := append(jsonObj{}, r.(jsonObj)...)
		e, has, _ := ssStructuralToEpoch(ssStructObjVal(t, "ts"))
		if !has {
			continue
		}
		t = jsonObjSet(t, "ts_epoch", e)
		if cr, ok := closes[ssStructKey(ssStructItem(t, "id"))]; ok {
			t = jsonObjSet(t, "closed_at", cr.ts)
			t = jsonObjSet(t, "closed_epoch", cr.e)
			t = jsonObjSet(t, "close_reason", cr.reason)
		} else {
			t = jsonObjSet(t, "closed_at", nil)
			t = jsonObjSet(t, "closed_epoch", nil)
			t = jsonObjSet(t, "close_reason", nil)
		}
		t = jsonObjSet(t, "tokens", ssStructInt(ssStructItem(t, "tokens_before"))-ssStructInt(ssStructItem(t, "tokens_after")))
		out = append(out, t)
	}
	return out
}

// dbSvStructDiscover is structural_archives.discover(CLAUDE_DIR, trims, estimate_tokens) as
// load_trims_from resolves its records: a discovered trim is closed by the earliest
// recorded trim of the same item.
func dbSvStructDiscover(c *dbCtx, trims []jsonObj) []jsonObj {
	existing := make([]dbTrendsTrim, len(trims))
	for i, t := range trims {
		existing[i] = dbTrendsTrim{row: t, tsEpoch: dbSvStructEpoch(t, "ts_epoch")}
	}
	var out []jsonObj
	for _, d := range dbTrendsDiscover(c.ClaudeDir, existing) {
		t := append(jsonObj{}, d.row...)
		t = jsonObjSet(t, "ts_epoch", d.tsEpoch)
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
			t = jsonObjSet(t, "closed_at", ssStructObjVal(earliest.row, "ts"))
			t = jsonObjSet(t, "closed_epoch", d.closedEpoch)
			t = jsonObjSet(t, "close_reason", "later recorded trim")
		} else {
			t = jsonObjSet(t, "closed_at", nil)
			t = jsonObjSet(t, "closed_epoch", nil)
			t = jsonObjSet(t, "close_reason", nil)
		}
		t = jsonObjSet(t, "tokens", d.tokens)
		out = append(out, t)
	}
	return out
}

func dbSvStructComputeBody(c *dbCtx, days int) jsonObj {
	zero := dbSvStructZero()
	trims := dbSvStructLoadTrims(ssStructReadJSONL(filepath.Join(c.SnapshotDir, ssStructTrimsFile)))
	trims = append(trims, dbSvStructDiscover(c, trims)...)
	if !ssStructExists(c.TrendsDB) {
		if len(trims) == 0 {
			return zero
		}
		zero = jsonObjSet(zero, "status", "no_data")
		return jsonObjSet(zero, "message", "no usage data yet")
	}
	db, err := c.DB()
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	canon := dbSvStructCanonical(db)
	dbSvStructApplyListing(c, trims, dbSvStructLocalSessions(c, canon))
	for i, t := range trims {
		if ssStructObjVal(t, "listing_check") == "pending" && ssStructItem(t, "tier") == "measured" {
			t = jsonObjSet(t, "tier", "estimated") // not yet verified against what was sent
		}
		if ssStructObjVal(t, "origin") == "dated_archive" && ssStructObjVal(t, "listing_check") == "measured" {
			t = jsonObjSet(t, "tier", "measured")
		}
		trims[i] = t
	}
	// a visible first-call step proves the dated trim (W5, capped at its size)
	stepped := dbSvStructSteppedMemo(c)
	steps := make([]*dbSvStructStep, len(trims))
	for i, t := range trims {
		ts, isFloat := ssStructObjVal(t, "ts_epoch").(float64)
		if st, in := stepped[ts]; isFloat && in && ssStructItem(t, "tier") == "estimated" {
			trims[i] = jsonObjSet(t, "tier", "measured")
			steps[i] = st
		}
	}
	start, end := dbSvStructWindow(c, days)
	cards := dbSvStructNewCards(c)
	_, nowEpoch := dbSvStructNow(c)
	winStart, winEnd := dbSvStructMidnight(c, start), nowEpoch
	budget := dbSvStructBudget(db, trims, winStart, winEnd, cards)
	connector := dbSvStructConnector(db, trims, winStart, winEnd, cards)
	budgetCalls, connCalls := dbSvStructNumOf(budget, "calls"), dbSvStructNumOf(connector, "calls")
	if len(trims) == 0 && !budgetCalls.truthy() && !connCalls.truthy() {
		return append(zero, jsonKV{"budget_observed", budget}, jsonKV{"connector_observed", connector})
	}
	sessions := dbSvStructLoadSessions(c, canon)
	real := dbSvStructValueTrims(c, db, trims, start, end, cards, false, sessions)
	pstart, pend := dbSvStructWindow(c, dbSvStructProjectionDays)
	proj := dbSvStructValueTrims(c, db, trims, pstart, pend, cards, true, sessions)
	cover := dbSvStructCoverage(db, start)

	var rows []jsonObj
	for i, t := range trims {
		r, p := real.trim(t), proj.trim(t)
		if steps[i] != nil { // priced on main-thread calls since the trim, at each call's cache-read rate
			r, p = dbSvStructStepValue(c, t, steps[i], r, p, start, end)
		}
		tokens := ssStructItem(t, "tokens")
		est, has := jsonObjGet(t, "tokens_estimated")
		if !has {
			est = tokens
		}
		get := func(o jsonObj, k string) any { v, _ := jsonObjGet(o, k); return v }
		orDefault := func(k string, def any) any {
			if v, has := jsonObjGet(t, k); has {
				return v
			}
			return def
		}
		row := jsonObj{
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
		}
		if steps[i] != nil {
			row = append(row, jsonKV{"step_measured", true}, jsonKV{"step_share", steps[i].share})
		}
		rows = append(rows, row)
	}
	tier := func(k string) []jsonObj {
		var out []jsonObj
		for _, r := range rows {
			if ssStructObjVal(r, "tier") == k {
				out = append(out, r)
			}
		}
		return out
	}
	meas, estimated, unattributed := tier("measured"), tier("estimated"), tier("unattributed")
	var openMeasGlobal []jsonObj
	for _, r := range meas {
		if !ptQTruthy(ssStructObjVal(r, "closed_at")) && ssStructObjVal(r, "scope") == "global" {
			openMeasGlobal = append(openMeasGlobal, r)
		}
	}
	band := func(rs []jsonObj) jsonObj {
		return jsonObj{{"tokens_saved", dbSvStructIntN(dbSvStructSum(rs, "tokens_saved"))},
			{"cost_saved_usd", pyRoundN(dbSvStructSum(rs, "cost_saved_usd"), 4).value()}, {"trims", int64(len(rs))}}
	}
	plus := func(key, bkey, ckey string) pyNum {
		return pyAddN(pyAddN(dbSvStructSum(meas, key), dbSvStructNumOf(budget, bkey)), dbSvStructNumOf(connector, ckey))
	}
	var baseline any
	minTS := func(v any) {
		ts := dbSvStructStr(v, "trim_ts_not_str")
		if baseline == nil || ts < baseline.(string) {
			baseline = ts
		}
	}
	for _, r := range rows {
		minTS(ssStructObjVal(r, "ts"))
	}
	for _, key := range [][2]string{{"candidates", "changed_at"}, {"actions", "changed_at"}} {
		src := budget
		if key[0] == "actions" {
			src = connector
		}
		list, _ := ssStructObjVal(src, key[0]).([]any)
		for _, cand := range list {
			if o := cand.(jsonObj); ptQTruthy(ssStructObjVal(o, "calls")) {
				minTS(ssStructObjVal(o, key[1]))
			}
		}
	}
	projected := func(rs []jsonObj) jsonObj {
		return jsonObj{{"tokens", dbSvStructIntN(dbSvStructSum(rs, "projected_30d_tokens"))},
			{"usd", pyRoundN(dbSvStructSum(rs, "projected_30d_usd"), 4).value()}}
	}
	trimRows := make([]any, len(rows))
	for i, r := range rows {
		trimRows[i] = r
	}
	out := jsonObj{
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
		{"projected_30d", jsonObj{{"measured", projected(meas)}, {"estimated", projected(estimated)}}},
		{"budget_observed", budget}, {"connector_observed", connector},
		{"requests", real.requests}, {"unmatched_requests", real.unmatch},
		{"unpriced_tokens", real.unpriced}, {"by_day", real.days},
	}
	return append(out, cover...)
}

// dbSvStructSum is structural_report._sum(rows, key): sum(r.get(key, 0) or 0).
func dbSvStructSum(rows []jsonObj, key string) pyNum {
	items := make([]pyNum, 0, len(rows))
	for _, r := range rows {
		v, _ := jsonObjGet(r, key)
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

func dbSvStructNumOf(o jsonObj, k string) pyNum {
	v, _ := jsonObjGet(o, k)
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("db_sv_struct_number_expected")
	}
	return n
}

// ---- budget and connector observations -------------------------------------------------------

// dbSvStructOverlaps is the overlap test of both measured_values: a credited trim of
// these components may hold inside [start, end].
func dbSvStructOverlaps(trims []jsonObj, match func(any) bool, start, end float64) bool {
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

// dbSvStructBudget is setup_budget_monitor.measured_values(conn, trims, estimate_tokens,
// card_fn, ...) over the window [start, end] (epochs).
func dbSvStructBudget(db *sqlDB, trims []jsonObj, start, end float64, cards *dbSvStructCards) jsonObj {
	zero := func(overlap bool) jsonObj {
		return jsonObj{{"calls", int64(0)}, {"tokens_saved", int64(0)}, {"usd", 0.0}, {"read_usd", 0.0},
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
	candidates := dbSvStructBudgetEvaluate(db, cards, start, end)
	var calls, tokens int64
	var usd, read, w1h, w5m []pyNum // sum() over no candidates: int zeros
	list := make([]any, len(candidates))
	for i, cd := range candidates {
		calls += cd.part.calls
		tokens += cd.part.readTokens + cd.part.writeTokens
		usd = append(usd, pyFl(cd.part.usd))
		read = append(read, pyFl(cd.part.readUSD))
		w1h = append(w1h, pyFl(cd.part.w1hUSD))
		w5m = append(w5m, pyFl(cd.part.w5mUSD))
		list[i] = cd.obj()
	}
	return jsonObj{{"calls", calls}, {"tokens_saved", tokens}, {"usd", pySumN(usd...).value()},
		{"read_usd", pySumN(read...).value()}, {"write_1h_usd", pySumN(w1h...).value()},
		{"write_5m_usd", pySumN(w5m...).value()}, {"overlap_suppressed", false},
		{"attribution_verified", false}, {"candidates", list}}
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

// dbSvStructConnector is setup_connector_ledger.measured_values(conn, trims, estimate_tokens,
// card_fn, ...) over the window [start, end] (epochs).
func dbSvStructConnector(db *sqlDB, trims []jsonObj, start, end float64, cards *dbSvStructCards) jsonObj {
	zero := func(overlap bool) jsonObj {
		return jsonObj{{"calls", int64(0)}, {"tokens_saved", int64(0)}, {"usd", 0.0}, {"read_usd", 0.0},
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
	return dbSvStructConnectorActions(db, rows, cards, start, end)
}

// ---- skill_listing_budget --------------------------------------------------------------------

// dbSvStructListingBudget is structural_report.skill_listing_budget(30).
func dbSvStructListingBudget(c *dbCtx) jsonObj {
	if !ssStructExists(c.TrendsDB) {
		return jsonObj{{"available", false}, {"reason", "no usage data yet"}}
	}
	var out jsonObj
	exc := dbSvStructTry(func() { out = dbSvStructListingBudgetBody(c) })
	if exc == nil {
		return out
	}
	if !exc.exact {
		ptQFail("db_sv_struct_listing_budget_raised") // the exact class name is not known here
	}
	return jsonObj{{"available", false}, {"reason", exc.class}}
}

func dbSvStructListingBudgetBody(c *dbCtx) jsonObj {
	db, err := c.DB()
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	canon := dbSvStructCanonical(db)
	sessions := dbSvStructLocalSessions(c, canon)
	_, end := dbSvStructNow(c)
	growth := dbSvStructListingGrowth(c, sessions, end)
	if growth == nil {
		return jsonObj{{"available", false}, {"reason", "not enough skill listings in transcripts"}}
	}
	calls, cost := int64(0), 0.0
	if g := ssStructObjVal(growth, "growth_tokens").(int64); g > 0 {
		// price_synthetic(growth, 30): a global trim of g tokens, projected over the window
		t := jsonObj{{"id", "synthetic"}, {"component", "synthetic"}, {"item", "*"}, {"scope", "global"},
			{"tokens", g}, {"ts_epoch", 0.0}, {"closed_at", nil}}
		start, endDay := dbSvStructWindow(c, int(c.savDays()))
		res := dbSvStructValueTrims(c, db, []jsonObj{t}, start, endDay, dbSvStructNewCards(c), true,
			dbSvStructLoadSessions(c, dbSvStructCanonical(db)))
		dbSvStructCoverage(db, start)
		a := res.trim(t)
		calls = ssStructObjVal(a, "requests").(int64)
		cost = pyRoundN(pyFl(ssStructObjVal(a, "usd").(float64)), 4).f
	}
	out := jsonObj{{"available", true}, {"period_days", c.savDays()}}
	out = append(out, growth...)
	return append(out, jsonKV{"calls", calls}, jsonKV{"cost_usd", cost},
		jsonKV{"basis", "growth tokens x local calls in the window x each call's cache-read rate"})
}

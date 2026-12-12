//go:build windows

package analytics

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
// Hand-offs (pyx.Fail) are left for odd value types only, and for an exception inside compute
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbSvStructSteppedMemo is measured_epochs' _MEMO: one scan per build and trends.db state
// (its mtime).
func dbSvStructSteppedMemo(c *dbcore.Ctx) map[float64]*dbSvStructStep {
	st, err := os.Stat(c.TrendsDB)
	if err != nil {
		return map[float64]*dbSvStructStep{} // stat OSError: {}, not memoized
	}
	key := "db_sv_struct.stepped:" + strconv.FormatInt(st.ModTime().UnixNano(), 10)
	if v, ok := c.MemoStore[key]; ok {
		return v.(map[float64]*dbSvStructStep)
	}
	m := dbSvStructStepped(c)
	if c.MemoStore == nil {
		c.MemoStore = map[string]any{}
	}
	c.MemoStore[key] = m
	return m
}

func init() {
	dbcore.Register(dbcore.Unit{
		ID:    "savings-structural",
		Keys:  []string{"savings.structural_detail", "savings.structural_potential", "savings.skill_listing_budget"},
		Deps:  []string{"snapshot"},
		Build: dbSvStructBuild,
	})
}

// dbSvStructProjectionDays is compute()'s projection_days, whatever the window is.
const dbSvStructProjectionDays = 30

func dbSvStructBuild(c *dbcore.Ctx) (pyx.Dict, error) {
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	snap, _ := res.(pyx.Dict)
	comps := dmObj(dmObj(snap, "snapshot"), "components")
	detail := dbSvStructCompute(c, int(c.SavingsDays()))
	potential := dbSvStructPotential(c, comps)
	listing := dbSvStructListingBudget(c)
	return pyx.Dict{
		{K: "savings.structural_detail", V: detail},
		{K: "savings.structural_potential", V: potential},
		{K: "savings.skill_listing_budget", V: listing},
	}, nil
}

// ---- _compute_structural_potential -----------------------------------------------------------

// dbSvStructPotential is _compute_structural_potential(days=30): the recoverable figure
// is 0 by construction (_unused_skill_overhead_tokens never prices inventory), so only
// the unused-skill count is measured.
func dbSvStructPotential(c *dbcore.Ctx, comps pyx.Dict) pyx.Dict {
	return pyx.Dict{
		{K: "recoverable_tokens", V: int64(0)}, {K: "unused_skills", V: dbSvStructUnusedSkills(c, comps)}, {K: "events", V: int64(0)},
		{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "read_savings_usd", V: 0.0},
		{K: "write_1h_savings_usd", V: 0.0}, {K: "write_5m_savings_usd", V: 0.0}, {K: "evidence", V: "opportunity"},
		{K: "basis", V: "no measured listing reduction"},
	}
}

// dbSvStructUnusedSkills is the count _unused_skill_overhead_tokens(days=30) returns
// (0 on any exception).
func dbSvStructUnusedSkills(c *dbcore.Ctx, comps pyx.Dict) (count int64) {
	if dbTrendsTry(func() { count = dbSvStructUnusedBody(c, comps) }) != "" {
		return 0
	}
	return count
}

func dbSvStructUnusedBody(c *dbcore.Ctx, comps pyx.Dict) int64 {
	skillsV, has := pyx.DictGet(comps, "skills")
	if !has {
		return 0 // {}.get("names", []) is empty
	}
	skills, ok := skillsV.(pyx.Dict)
	if !ok {
		dbTrendsThrow("AttributeError")
	}
	namesV, _ := pyx.DictGet(skills, "names")
	if namesV == nil {
		if _, has := pyx.DictGet(skills, "names"); has {
			dbTrendsThrow("TypeError") // set(None)
		}
		namesV = []any{}
	}
	list, ok := namesV.([]any)
	if !ok {
		pyx.Fail("db_sv_struct_skill_names_not_list")
	}
	installed := map[string]bool{}
	for _, n := range list {
		installed[dbSvStructStr(n, "skill_name_not_str")] = true
	}
	if len(installed) == 0 {
		return 0
	}
	nameToDir := pyx.Dict{}
	if v, has := pyx.DictGet(skills, "name_to_dir"); has {
		d, ok := v.(pyx.Dict)
		if !ok {
			pyx.Fail("db_sv_struct_name_to_dir_not_dict")
		}
		nameToDir = d
	}
	used := map[string]bool{}
	if settings.SsStructExists(c.TrendsDB) {
		now, _ := dbSvStructNow(c)
		cutoff := now.AddDate(0, 0, -int(c.SavingsDays())).Format("2006-01-02")
		db, err := c.DB()
		if err != nil {
			dbTrendsThrow("sqlite3.Error")
		}
		rows, err := db.Query("SELECT DISTINCT skill FROM skill_daily WHERE date >= ? AND invocations > 0", cutoff)
		if err != nil {
			dbTrendsThrow("sqlite3.Error")
		}
		dirOf := func(k string) string {
			v, _ := pyx.DictGet(nameToDir, k)
			return dbSvStructStr(v, "name_to_dir_value_not_str")
		}
		for _, r := range rows {
			s, ok := r[0].(string)
			if !ok {
				dbTrendsThrow("TypeError") // `":" in s` of a non-str
			}
			_, mapped := pyx.DictGet(nameToDir, s)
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
					if _, has := pyx.DictGet(nameToDir, parent); has {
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

func dbSvStructZero() pyx.Dict {
	band := func() pyx.Dict {
		return pyx.Dict{{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "trims", V: int64(0)}}
	}
	proj := func() pyx.Dict { return pyx.Dict{{K: "tokens", V: int64(0)}, {K: "usd", V: 0.0}} }
	return pyx.Dict{
		{K: "events", V: int64(0)}, {K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "baseline_source", V: nil},
		{K: "baseline_date", V: nil}, {K: "overhead_delta", V: int64(0)}, {K: "read_savings_usd", V: 0.0},
		{K: "write_1h_savings_usd", V: 0.0}, {K: "write_5m_savings_usd", V: 0.0}, {K: "evidence", V: "measured"},
		{K: "method", V: "trim_ledger"}, {K: "status", V: "no_trims"}, {K: "message", V: "no trims recorded yet"}, {K: "trims", V: []any{}},
		{K: "estimated", V: band()}, {K: "unattributed", V: band()},
		{K: "projected_30d", V: pyx.Dict{{K: "measured", V: proj()}, {K: "estimated", V: proj()}}},
	}
}

// dbSvStructCompute is structural_report.compute(days). Its `except Exception` logs the
// failure to structural-report.log (_log_error) and reports status "error"; an exception whose
// exact class or message this port does not know (a guard on odd data) is handed off.
func dbSvStructCompute(c *dbcore.Ctx, days int) (out pyx.Dict) {
	exc := dbSvStructTry(func() { out = dbSvStructComputeBody(c, days) })
	if exc == nil {
		return out
	}
	if !exc.exact || !exc.hasMsg {
		pyx.Fail("db_sv_struct_compute_raised")
	}
	dbSvStructLogError(c, exc.class, exc.msg)
	out = dbSvStructZero()
	out = quality.JsonObjSet(out, "status", "error")
	return quality.JsonObjSet(out, "message", exc.class)
}

// dbSvStructLogError is structural_report._log_error(f, exc): one line appended to
// DAEMON_LOG_DIR/structural-report.log (text mode, capped at _APPEND_LOG_MAX_BYTES); any
// failure is swallowed.
func dbSvStructLogError(c *dbcore.Ctx, class, msg string) {
	dir := filepath.Join(c.SnapshotDir, "logs")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return
	}
	p := filepath.Join(dir, "structural-report.log")
	settings.SsCapAppendLog(p, 1<<20)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err != nil {
		return
	}
	line := c.Now().In(c.Loc).Format("2006-01-02T15:04:05") + " structural report failed: " + class + ": " +
		pyx.RuneHead(msg, 300) + "\n"
	_, _ = f.WriteString(strings.ReplaceAll(line, "\n", "\r\n"))
	_ = f.Close()
}

// dbSvStructSQLRaise is a sqlite3 exception with its exact class and message.
type dbSvStructSQLRaise struct{ pe *platform.SQLError }

// dbSvStructSQLThrow raises err as the sqlite3 exception it is.
func dbSvStructSQLThrow(err error) {
	if pe := store.ColDBErr(err); pe != nil {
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
	p, _ := platform.CatchWhere(fn, func(p any) bool {
		switch p.(type) {
		case dbSvStructSQLRaise, store.ColDBError, dbcore.TrendsRaise, dbcore.SsStructRaise:
			return true
		}
		return false
	})
	switch r := p.(type) {
	case dbSvStructSQLRaise:
		return &dbSvStructExc{class: r.pe.Class, msg: r.pe.Msg, exact: true, hasMsg: true}
	case store.ColDBError:
		if pe := store.ColDBErr(r.Err); pe != nil {
			return &dbSvStructExc{class: pe.Class, msg: pe.Msg, exact: true, hasMsg: true}
		}
		return &dbSvStructExc{class: "sqlite3.Error"}
	case dbcore.TrendsRaise:
		// "OSError" may stand for one of its subclasses; "sqlite3.Error" for any sqlite3 class.
		return &dbSvStructExc{class: r.Class, exact: r.Class != "sqlite3.Error" && r.Class != "OSError"}
	case dbcore.SsStructRaise:
		cls, _, _ := strings.Cut(r.What, ":")
		return &dbSvStructExc{class: cls, exact: cls != "OSError"}
	}
	return nil
}

// dbSvStructLoadTrims is structural_ledger.load_trims_from(rows): each trim record with
// ts_epoch, closed_at, closed_epoch, close_reason and tokens resolved.
func dbSvStructLoadTrims(rows []any) []pyx.Dict {
	voided := map[string]bool{}
	for _, r := range rows {
		if settings.SsStructGet(r, "kind") == "void" {
			if b := settings.SsStructGet(r, "batch"); pyx.PtQTruthy(b) {
				voided[settings.SsStructKey(b)] = true
			}
		}
	}
	type closeRec struct {
		e          float64
		ts, reason any
	}
	closes := map[string]closeRec{}
	for _, r := range rows {
		if settings.SsStructGet(r, "kind") != "close" || !pyx.PtQTruthy(settings.SsStructGet(r, "trim_id")) {
			continue
		}
		ts := settings.SsStructGet(r, "ts")
		e, has, _ := settings.SsStructuralToEpoch(ts)
		if !has {
			continue
		}
		k := settings.SsStructKey(settings.SsStructItem(r.(pyx.Dict), "trim_id"))
		if prev, ok := closes[k]; !ok || e < prev.e {
			closes[k] = closeRec{e, ts, settings.SsStructGet(r, "reason")}
		}
	}
	var out []pyx.Dict
	seen := map[string]bool{}
	for _, r := range rows {
		if settings.SsStructGet(r, "kind") != "trim" {
			continue
		}
		idk := settings.SsStructKey(settings.SsStructGet(r, "id"))
		if seen[idk] {
			continue
		}
		seen[idk] = true
		if b := settings.SsStructGet(r, "batch"); pyx.PtQTruthy(b) && voided[settings.SsStructKey(b)] {
			continue
		}
		t := append(pyx.Dict{}, r.(pyx.Dict)...)
		e, has, _ := settings.SsStructuralToEpoch(settings.SsStructObjVal(t, "ts"))
		if !has {
			continue
		}
		t = quality.JsonObjSet(t, "ts_epoch", e)
		if cr, ok := closes[settings.SsStructKey(settings.SsStructItem(t, "id"))]; ok {
			t = quality.JsonObjSet(t, "closed_at", cr.ts)
			t = quality.JsonObjSet(t, "closed_epoch", cr.e)
			t = quality.JsonObjSet(t, "close_reason", cr.reason)
		} else {
			t = quality.JsonObjSet(t, "closed_at", nil)
			t = quality.JsonObjSet(t, "closed_epoch", nil)
			t = quality.JsonObjSet(t, "close_reason", nil)
		}
		t = quality.JsonObjSet(t, "tokens", settings.SsStructInt(settings.SsStructItem(t, "tokens_before"))-settings.SsStructInt(settings.SsStructItem(t, "tokens_after")))
		out = append(out, t)
	}
	return out
}

// dbSvStructDiscover is structural_archives.discover(CLAUDE_DIR, trims, estimate_tokens) as
// load_trims_from resolves its records: a discovered trim is closed by the earliest
// recorded trim of the same item.
func dbSvStructDiscover(c *dbcore.Ctx, trims []pyx.Dict) []pyx.Dict {
	existing := make([]dbTrendsTrim, len(trims))
	for i, t := range trims {
		existing[i] = dbTrendsTrim{row: t, tsEpoch: dbSvStructEpoch(t, "ts_epoch")}
	}
	var out []pyx.Dict
	for _, d := range dbTrendsDiscover(c.ClaudeDir, existing) {
		t := append(pyx.Dict{}, d.row...)
		t = quality.JsonObjSet(t, "ts_epoch", d.tsEpoch)
		if d.closed {
			key := dbTrendsTrimKey(d.row)
			var earliest *dbTrendsTrim
			for i := range existing {
				if dbTrendsTrimKey(existing[i].row) == key && (earliest == nil || existing[i].tsEpoch < earliest.tsEpoch) {
					earliest = &existing[i]
				}
			}
			if earliest == nil {
				pyx.Fail("db_sv_struct_discover_close")
			}
			t = quality.JsonObjSet(t, "closed_at", settings.SsStructObjVal(earliest.row, "ts"))
			t = quality.JsonObjSet(t, "closed_epoch", d.closedEpoch)
			t = quality.JsonObjSet(t, "close_reason", "later recorded trim")
		} else {
			t = quality.JsonObjSet(t, "closed_at", nil)
			t = quality.JsonObjSet(t, "closed_epoch", nil)
			t = quality.JsonObjSet(t, "close_reason", nil)
		}
		t = quality.JsonObjSet(t, "tokens", d.tokens)
		out = append(out, t)
	}
	return out
}

func dbSvStructComputeBody(c *dbcore.Ctx, days int) pyx.Dict {
	zero := dbSvStructZero()
	trims := dbSvStructLoadTrims(settings.SsStructReadJSONL(filepath.Join(c.SnapshotDir, settings.SsStructTrimsFile)))
	trims = append(trims, dbSvStructDiscover(c, trims)...)
	if !settings.SsStructExists(c.TrendsDB) {
		if len(trims) == 0 {
			return zero
		}
		zero = quality.JsonObjSet(zero, "status", "no_data")
		return quality.JsonObjSet(zero, "message", "no usage data yet")
	}
	db, err := c.DB()
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	canon := dbSvStructCanonical(db)
	dbSvStructApplyListing(c, trims, dbSvStructLocalSessions(c, canon))
	for i, t := range trims {
		if settings.SsStructObjVal(t, "listing_check") == "pending" && settings.SsStructItem(t, "tier") == "measured" {
			t = quality.JsonObjSet(t, "tier", "estimated") // not yet verified against what was sent
		}
		if settings.SsStructObjVal(t, "origin") == "dated_archive" && settings.SsStructObjVal(t, "listing_check") == "measured" {
			t = quality.JsonObjSet(t, "tier", "measured")
		}
		trims[i] = t
	}
	// a visible first-call step proves the dated trim (W5, capped at its size)
	stepped := dbSvStructSteppedMemo(c)
	steps := make([]*dbSvStructStep, len(trims))
	for i, t := range trims {
		ts, isFloat := settings.SsStructObjVal(t, "ts_epoch").(float64)
		if st, in := stepped[ts]; isFloat && in && settings.SsStructItem(t, "tier") == "estimated" {
			trims[i] = quality.JsonObjSet(t, "tier", "measured")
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
	if len(trims) == 0 && !budgetCalls.Truthy() && !connCalls.Truthy() {
		return append(zero, pyx.DictItem{K: "budget_observed", V: budget}, pyx.DictItem{K: "connector_observed", V: connector})
	}
	sessions := dbSvStructLoadSessions(c, canon)
	// One load covers both windows (the projection's lies inside a window of 30
	// days or more), each cut from it in load_requests' order.
	pstart, pend := dbSvStructWindow(c, dbSvStructProjectionDays)
	claims := dbSvStructLoadRequests(db, min(start, pstart), max(end, pend))
	real := dbSvStructValueTrims(c, dbSvStructClaimsIn(claims, start, end), trims, cards, false, sessions)
	proj := dbSvStructValueTrims(c, dbSvStructClaimsIn(claims, pstart, pend), trims, cards, true, sessions)
	cover := dbSvStructCoverage(db, start)

	var rows []pyx.Dict
	for i, t := range trims {
		r, p := real.trim(t), proj.trim(t)
		if steps[i] != nil { // priced on main-thread calls since the trim, at each call's cache-read rate
			r, p = dbSvStructStepValue(c, t, steps[i], r, p, start, end)
		}
		tokens := settings.SsStructItem(t, "tokens")
		est, has := pyx.DictGet(t, "tokens_estimated")
		if !has {
			est = tokens
		}
		get := func(o pyx.Dict, k string) any { v, _ := pyx.DictGet(o, k); return v }
		orDefault := func(k string, def any) any {
			if v, has := pyx.DictGet(t, k); has {
				return v
			}
			return def
		}
		row := pyx.Dict{
			{K: "id", V: settings.SsStructItem(t, "id")}, {K: "component", V: settings.SsStructItem(t, "component")}, {K: "item", V: settings.SsStructItem(t, "item")},
			{K: "scope", V: settings.SsStructItem(t, "scope")}, {K: "source", V: settings.SsStructItem(t, "source")}, {K: "tier", V: settings.SsStructItem(t, "tier")},
			{K: "ts", V: settings.SsStructItem(t, "ts")}, {K: "closed_at", V: settings.SsStructObjVal(t, "closed_at")},
			{K: "evidence", V: orDefault("evidence", "")}, {K: "origin", V: orDefault("origin", "")},
			{K: "tokens_per_call", V: tokens}, {K: "tokens_estimated", V: est},
			{K: "listing_check", V: settings.SsStructObjVal(t, "listing_check")}, {K: "listing_factor", V: settings.SsStructObjVal(t, "listing_factor")},
			{K: "requests", V: get(r, "requests")}, {K: "tokens_saved", V: get(r, "read_tokens").(int64) + get(r, "write_tokens").(int64)},
			{K: "read_tokens", V: get(r, "read_tokens")}, {K: "write_tokens", V: get(r, "write_tokens")},
			{K: "cost_saved_usd", V: get(r, "usd")}, {K: "read_usd", V: get(r, "read_usd")},
			{K: "write_1h_usd", V: get(r, "write_1h_usd")}, {K: "write_5m_usd", V: get(r, "write_5m_usd")},
			{K: "projected_30d_tokens", V: get(p, "read_tokens").(int64) + get(p, "write_tokens").(int64)},
			{K: "projected_30d_usd", V: get(p, "usd")},
		}
		if steps[i] != nil {
			row = append(row, pyx.DictItem{K: "step_measured", V: true}, pyx.DictItem{K: "step_share", V: steps[i].share})
		}
		rows = append(rows, row)
	}
	tier := func(k string) []pyx.Dict {
		var out []pyx.Dict
		for _, r := range rows {
			if settings.SsStructObjVal(r, "tier") == k {
				out = append(out, r)
			}
		}
		return out
	}
	meas, estimated, unattributed := tier("measured"), tier("estimated"), tier("unattributed")
	var openMeasGlobal []pyx.Dict
	for _, r := range meas {
		if !pyx.PtQTruthy(settings.SsStructObjVal(r, "closed_at")) && settings.SsStructObjVal(r, "scope") == "global" {
			openMeasGlobal = append(openMeasGlobal, r)
		}
	}
	band := func(rs []pyx.Dict) pyx.Dict {
		return pyx.Dict{{K: "tokens_saved", V: dbSvStructIntN(dbSvStructSum(rs, "tokens_saved"))},
			{K: "cost_saved_usd", V: pyx.RoundN(dbSvStructSum(rs, "cost_saved_usd"), 4).Value()}, {K: "trims", V: int64(len(rs))}}
	}
	plus := func(key, bkey, ckey string) pyx.Num {
		return pyx.AddN(pyx.AddN(dbSvStructSum(meas, key), dbSvStructNumOf(budget, bkey)), dbSvStructNumOf(connector, ckey))
	}
	var baseline any
	minTS := func(v any) {
		ts := dbSvStructStr(v, "trim_ts_not_str")
		if baseline == nil || ts < baseline.(string) {
			baseline = ts
		}
	}
	for _, r := range rows {
		minTS(settings.SsStructObjVal(r, "ts"))
	}
	for _, key := range [][2]string{{"candidates", "changed_at"}, {"actions", "changed_at"}} {
		src := budget
		if key[0] == "actions" {
			src = connector
		}
		list, _ := settings.SsStructObjVal(src, key[0]).([]any)
		for _, cand := range list {
			if o := cand.(pyx.Dict); pyx.PtQTruthy(settings.SsStructObjVal(o, "calls")) {
				minTS(settings.SsStructObjVal(o, key[1]))
			}
		}
	}
	projected := func(rs []pyx.Dict) pyx.Dict {
		return pyx.Dict{{K: "tokens", V: dbSvStructIntN(dbSvStructSum(rs, "projected_30d_tokens"))},
			{K: "usd", V: pyx.RoundN(dbSvStructSum(rs, "projected_30d_usd"), 4).Value()}}
	}
	trimRows := make([]any, len(rows))
	for i, r := range rows {
		trimRows[i] = r
	}
	out := pyx.Dict{
		{K: "events", V: dbSvStructIntN(pyx.AddN(pyx.AddN(pyx.I(dbSvStructIntN(dbSvStructSum(meas, "requests"))), budgetCalls), connCalls))},
		{K: "tokens_saved", V: pyx.AddN(pyx.AddN(pyx.I(dbSvStructIntN(dbSvStructSum(meas, "tokens_saved"))),
			dbSvStructNumOf(budget, "tokens_saved")), dbSvStructNumOf(connector, "tokens_saved")).Value()},
		{K: "cost_saved_usd", V: pyx.RoundN(plus("cost_saved_usd", "usd", "usd"), 8).Value()},
		{K: "read_savings_usd", V: pyx.RoundN(plus("read_usd", "read_usd", "read_usd"), 8).Value()},
		{K: "write_1h_savings_usd", V: pyx.RoundN(plus("write_1h_usd", "write_1h_usd", "write_1h_usd"), 8).Value()},
		{K: "write_5m_savings_usd", V: pyx.RoundN(plus("write_5m_usd", "write_5m_usd", "write_5m_usd"), 8).Value()},
		{K: "baseline_source", V: "trim_ledger"},
		{K: "baseline_date", V: baseline},
		{K: "overhead_delta", V: dbSvStructIntN(dbSvStructSum(openMeasGlobal, "tokens_per_call"))},
		{K: "evidence", V: "measured"}, {K: "method", V: "trim_ledger"}, {K: "status", V: "ok"}, {K: "message", V: ""},
		{K: "trims", V: trimRows},
		{K: "estimated", V: band(estimated)},
		{K: "unattributed", V: band(unattributed)},
		{K: "projected_30d", V: pyx.Dict{{K: "measured", V: projected(meas)}, {K: "estimated", V: projected(estimated)}}},
		{K: "budget_observed", V: budget}, {K: "connector_observed", V: connector},
		{K: "requests", V: real.requests}, {K: "unmatched_requests", V: real.unmatch},
		{K: "unpriced_tokens", V: real.unpriced}, {K: "by_day", V: real.days},
	}
	return append(out, cover...)
}

// dbSvStructSum is structural_report._sum(rows, key): sum(r.get(key, 0) or 0).
func dbSvStructSum(rows []pyx.Dict, key string) pyx.Num {
	items := make([]pyx.Num, 0, len(rows))
	for _, r := range rows {
		v, _ := pyx.DictGet(r, key)
		if !pyx.PtQTruthy(v) {
			items = append(items, pyx.I(0))
			continue
		}
		n, ok := pyx.NumOf(v)
		if !ok {
			pyx.Fail("db_sv_struct_sum_non_number")
		}
		items = append(items, n)
	}
	return pyx.SumN(items...)
}

// dbSvStructIntN is int(x) of a number.
func dbSvStructIntN(n pyx.Num) int64 {
	if n.IsF {
		if n.F != n.F || n.F-n.F != 0 {
			pyx.Fail("db_sv_struct_int_of_non_finite")
		}
		return pyx.TruncInt(n.F)
	}
	return n.I
}

func dbSvStructNumOf(o pyx.Dict, k string) pyx.Num {
	v, _ := pyx.DictGet(o, k)
	n, ok := pyx.NumOf(v)
	if !ok {
		pyx.Fail("db_sv_struct_number_expected")
	}
	return n
}

// ---- budget and connector observations -------------------------------------------------------

// dbSvStructOverlaps is the overlap test of both measured_values: a credited trim of
// these components may hold inside [start, end].
func dbSvStructOverlaps(trims []pyx.Dict, match func(any) bool, start, end float64) bool {
	for _, t := range trims {
		tier := settings.SsStructObjVal(t, "tier")
		if !match(settings.SsStructObjVal(t, "component")) || (tier != "measured" && tier != "estimated") {
			continue
		}
		if dbSvStructIntOr0(settings.SsStructObjVal(t, "tokens")) <= 0 {
			continue
		}
		ts := 0.0
		if v := settings.SsStructObjVal(t, "ts_epoch"); pyx.PtQTruthy(v) {
			ts = v.(float64)
		}
		if !(ts < end) {
			continue
		}
		if ce := settings.SsStructObjVal(t, "closed_epoch"); ce == nil || ce.(float64) > start {
			return true
		}
	}
	return false
}

// dbSvStructBudget is setup_budget_monitor.measured_values(conn, trims, estimate_tokens,
// card_fn, ...) over the window [start, end] (epochs).
func dbSvStructBudget(db *platform.SQLDB, trims []pyx.Dict, start, end float64, cards *dbSvStructCards) pyx.Dict {
	zero := func(overlap bool) pyx.Dict {
		return pyx.Dict{{K: "calls", V: int64(0)}, {K: "tokens_saved", V: int64(0)}, {K: "usd", V: 0.0}, {K: "read_usd", V: 0.0},
			{K: "write_1h_usd", V: 0.0}, {K: "write_5m_usd", V: 0.0}, {K: "overlap_suppressed", V: overlap},
			{K: "attribution_verified", V: false}, {K: "candidates", V: []any{}}}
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
	var usd, read, w1h, w5m []pyx.Num // sum() over no candidates: int zeros
	list := make([]any, len(candidates))
	for i, cd := range candidates {
		calls += cd.part.calls
		tokens += cd.part.readTokens + cd.part.writeTokens
		usd = append(usd, pyx.Fl(cd.part.usd))
		read = append(read, pyx.Fl(cd.part.readUSD))
		w1h = append(w1h, pyx.Fl(cd.part.w1hUSD))
		w5m = append(w5m, pyx.Fl(cd.part.w5mUSD))
		list[i] = cd.obj()
	}
	return pyx.Dict{{K: "calls", V: calls}, {K: "tokens_saved", V: tokens}, {K: "usd", V: pyx.SumN(usd...).Value()},
		{K: "read_usd", V: pyx.SumN(read...).Value()}, {K: "write_1h_usd", V: pyx.SumN(w1h...).Value()},
		{K: "write_5m_usd", V: pyx.SumN(w5m...).Value()}, {K: "overlap_suppressed", V: false},
		{K: "attribution_verified", V: false}, {K: "candidates", V: list}}
}

// dbSvStructBudgetEpoch is setup_budget_monitor._epoch(value): ok=false is None.
func dbSvStructBudgetEpoch(v any) (float64, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false // str(non-str) is no ISO date (bytes hand off below)
	}
	e, has, _ := settings.SsStructuralToEpoch(s)
	return e, has
}

// dbSvStructConnector is setup_connector_ledger.measured_values(conn, trims, estimate_tokens,
// card_fn, ...) over the window [start, end] (epochs).
func dbSvStructConnector(db *platform.SQLDB, trims []pyx.Dict, start, end float64, cards *dbSvStructCards) pyx.Dict {
	zero := func(overlap bool) pyx.Dict {
		return pyx.Dict{{K: "calls", V: int64(0)}, {K: "tokens_saved", V: int64(0)}, {K: "usd", V: 0.0}, {K: "read_usd", V: 0.0},
			{K: "write_1h_usd", V: 0.0}, {K: "write_5m_usd", V: 0.0}, {K: "overlap_suppressed", V: overlap},
			{K: "missing_transcripts", V: int64(0)}, {K: "actions", V: []any{}}}
	}
	if end <= start {
		return zero(false)
	}
	if dbSvStructOverlaps(trims, func(v any) bool { return v == "mcp_tools" }, start, end) {
		return zero(true)
	}
	rows, err := db.Query("SELECT action_id,project,component,changed_at,before_transcript,targets_json " +
		"FROM setup_connector_actions WHERE origin='owner_confirmed'")
	if err != nil {
		return zero(false)
	}
	return dbSvStructConnectorActions(db, rows, cards, start, end)
}

// ---- skill_listing_budget --------------------------------------------------------------------

// dbSvStructListingBudget is structural_report.skill_listing_budget(30).
func dbSvStructListingBudget(c *dbcore.Ctx) pyx.Dict {
	if !settings.SsStructExists(c.TrendsDB) {
		return pyx.Dict{{K: "available", V: false}, {K: "reason", V: "no usage data yet"}}
	}
	var out pyx.Dict
	exc := dbSvStructTry(func() { out = dbSvStructListingBudgetBody(c) })
	if exc == nil {
		return out
	}
	if !exc.exact {
		pyx.Fail("db_sv_struct_listing_budget_raised") // the exact class name is not known here
	}
	return pyx.Dict{{K: "available", V: false}, {K: "reason", V: exc.class}}
}

func dbSvStructListingBudgetBody(c *dbcore.Ctx) pyx.Dict {
	db, err := c.DB()
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	canon := dbSvStructCanonical(db)
	sessions := dbSvStructLocalSessions(c, canon)
	_, end := dbSvStructNow(c)
	growth := dbSvStructListingGrowth(c, sessions, end)
	if growth == nil {
		return pyx.Dict{{K: "available", V: false}, {K: "reason", V: "not enough skill listings in transcripts"}}
	}
	calls, cost := int64(0), 0.0
	if g := settings.SsStructObjVal(growth, "growth_tokens").(int64); g > 0 {
		// price_synthetic(growth, 30): a global trim of g tokens, projected over the window
		t := pyx.Dict{{K: "id", V: "synthetic"}, {K: "component", V: "synthetic"}, {K: "item", V: "*"}, {K: "scope", V: "global"},
			{K: "tokens", V: g}, {K: "ts_epoch", V: 0.0}, {K: "closed_at", V: nil}}
		start, endDay := dbSvStructWindow(c, int(c.SavingsDays()))
		cards, sessions := dbSvStructNewCards(c), dbSvStructLoadSessions(c, dbSvStructCanonical(db))
		res := dbSvStructValueTrims(c, dbSvStructLoadRequests(db, start, endDay), []pyx.Dict{t}, cards, true, sessions)
		dbSvStructCoverage(db, start)
		a := res.trim(t)
		calls = settings.SsStructObjVal(a, "requests").(int64)
		cost = pyx.RoundN(pyx.Fl(settings.SsStructObjVal(a, "usd").(float64)), 4).F
	}
	out := pyx.Dict{{K: "available", V: true}, {K: "period_days", V: c.SavingsDays()}}
	out = append(out, growth...)
	return append(out, pyx.DictItem{K: "calls", V: calls}, pyx.DictItem{K: "cost_usd", V: cost},
		pyx.DictItem{K: "basis", V: "growth tokens x local calls in the window x each call's cache-read rate"})
}

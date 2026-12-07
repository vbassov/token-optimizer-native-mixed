//go:build windows

package main

// db_sv_route_ba_windows.go: savings._estimate_before_after_savings and its pools for the
// savings-routing unit (see db_sv_route_windows.go for the list of mirrored functions).

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	dbSvRoutePoolTTL      = 900.0   // measure._SUBAGENT_POOL_TTL
	dbSvRoutePoolTTLLong  = 21600.0 // measure._SUBAGENT_POOL_TTL_LONG
	dbSvRoutePoolSchema   = "sidechain-classifier-v2"
	dbSvRoutePoolMaxFiles = 4000 // measure._SUBAGENT_SCAN_MAX_FILES
)

// dbSvRouteQualityFilter is measure._SESSION_QUALITY_FILTER (or its _NEGATED form).
func dbSvRouteQualityFilter(c *dbCtx, negated bool) string {
	inp := dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_MIN_INPUT_TOKENS", 1000)
	dur := dbSvRouteFloatEnv(c, "TOKEN_OPTIMIZER_MIN_DURATION_MINUTES", 1.0, "1.0")
	body := "COALESCE(input_tokens, 0) >= " + strconv.FormatInt(inp, 10) +
		" AND COALESCE(duration_minutes, 0) >= " + pyFloatStr(dur)
	if negated {
		return "AND NOT (" + body + ") "
	}
	return "AND " + body + " "
}

func dbSvRouteR2(f float64) float64 { return pyRoundN(pyFl(f), 2).f }
func dbSvRouteR4(f float64) float64 { return pyRoundN(pyFl(f), 4).f }

func dbSvRouteFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// dbSvRouteActivityDB is _init_trends_db() + ensure_activity_view(conn).
func dbSvRouteActivityDB(c *dbCtx) *pyDB {
	db := dbSvCoreDB(c)
	if colEnsureActivityView(db) != nil {
		dbSvRouteThrow("sqlite")
	}
	return db
}

func dbSvRouteQuery(db *pyDB, sql string, args ...any) [][]any {
	rows, err := db.query(sql, args...)
	if err != nil {
		dbSvRouteThrow("sqlite")
	}
	return rows
}

// dbSvRouteDistinct is len({r[i] for r in rows}).
func dbSvRouteDistinct(rows [][]any, i int) int64 {
	seen := map[string]bool{}
	for _, r := range rows {
		seen[dbSvRouteKey(r[i])] = true
	}
	return int64(len(seen))
}

// ---- pricing helpers -----------------------------------------------------------------------

// dbSvRouteMixCost is the shared shape of _cost_per_session / _subagent_model_cost /
// cw_session_cost: cost(default) with no positive share, else the share-weighted mean of
// cost(model, or the runtime default when unpriced) over the total present share.
func dbSvRouteMixCost(c *dbCtx, shares pyObj, tier string, cost func(model string) float64) float64 {
	items := dbSvRouteShares(shares)
	def := dbPricingDefaultModel()
	if len(items) == 0 {
		return cost(def)
	}
	weights := make([]pyNum, len(items))
	terms := make([]pyNum, len(items))
	for i, it := range items {
		weights[i] = it.s
		m := it.m
		if !dbPricingIsPriced(c, m, tier) {
			m = def
		}
		terms[i] = pyMulN(it.s, pyFl(cost(m)))
	}
	return pyDivN(pySumN(terms...), pySumN(weights...)).f
}

func dbSvRouteIntOf(f float64) int64 { return dbPricingIntN(pyFl(f)) }

// dbSvRouteCostPerSession is _cost_per_session(fi, cw, cr, out, shares, tier).
func dbSvRouteCostPerSession(c *dbCtx, fi, cw, cr, out float64, shares pyObj, tier string) float64 {
	i, o, r, w := dbSvRouteIntOf(fi), dbSvRouteIntOf(out), dbSvRouteIntOf(cr), dbSvRouteIntOf(cw)
	return dbSvRouteMixCost(c, shares, tier, func(m string) float64 {
		return dbPricingModelCost(c, m, i, o, r, w, tier, nil, nil, false)
	})
}

// dbSvRouteSubagentModelCost is _subagent_model_cost(model, fi, cr, out, cw, cw1h, cw5m,
// shares, tier).
func dbSvRouteSubagentModelCost(c *dbCtx, fi, cr, out, cw, cw1h, cw5m float64, shares pyObj, tier string) float64 {
	i, o, r, w := dbSvRouteIntOf(fi), dbSvRouteIntOf(out), dbSvRouteIntOf(cr), dbSvRouteIntOf(cw)
	h, m5 := dbSvRouteIntOf(cw1h), dbSvRouteIntOf(cw5m)
	return dbSvRouteMixCost(c, shares, tier, func(m string) float64 {
		return dbPricingModelCost(c, m, i, o, r, w, tier, &h, &m5, false)
	})
}

// dbSvRouteOpusShares is _opus_baseline_shares(opus_share).
func dbSvRouteOpusShares(share pyNum) pyObj {
	x := share.float()
	o := 1.0
	if x < 1.0 {
		o = x
	}
	if !(o > 0.0) {
		o = 0.0
	}
	return pyObj{{"opus", o}, {"sonnet", dbSvRouteR4(float64(1.0 - o))}}
}

// dbSvRouteFloorConsented is _opus_floor_consented() (an empty TOKEN_OPTIMIZER_PRETOOL_OPUS
// reads as unset: c.Getenv cannot tell them apart).
func dbSvRouteFloorConsented(c *dbCtx) bool {
	if env := c.Getenv("TOKEN_OPTIMIZER_PRETOOL_OPUS"); env != "" {
		switch strings.ToLower(pyStrip(env)) {
		case "1", "true", "yes", "on":
			return true
		}
		return false
	}
	return ptQTruthy(c.Flag("pretool_opus_baseline_confirmed", false))
}

// dbSvRouteFamilyShare is _family_share(shares, family) (int 0 when nothing matches).
func dbSvRouteFamilyShare(shares pyObj, family string) pyNum {
	var items []pyNum
	for _, kv := range shares {
		if f, ok := colNormalizeModelName(kv.k); ok && f == family {
			items = append(items, pyFl(dbSvRouteFloat(kv.v)))
		}
	}
	return pySumN(items...)
}

// dbSvRouteAnyPositive is any(s and s > 0 for s in shares.values()).
func dbSvRouteAnyPositive(shares pyObj) bool {
	for _, kv := range shares {
		if ptQTruthy(kv.v) && pyGT(dbSvRouteNum(kv.v), pyI(0)) {
			return true
		}
	}
	return false
}

// dbSvRouteSharesEq is dict == dict for two share dicts.
func dbSvRouteSharesEq(a, b pyObj) bool {
	if len(a) != len(b) {
		return false
	}
	for _, kv := range a {
		w, ok := pyObjGet(b, kv.k)
		if !ok {
			return false
		}
		na, okA := ptQNumOf(kv.v)
		nb, okB := ptQNumOf(w)
		switch {
		case okA && okB:
			if !pyLE(na, nb) || !pyLE(nb, na) {
				return false
			}
		case okA || okB:
			if _, isStr := kv.v.(string); !isStr && kv.v != nil {
				if _, isStr := w.(string); !isStr && w != nil {
					ptQFail("db_sv_route_share_eq_type")
				}
			}
			return false
		default:
			sa, okSA := kv.v.(string)
			sb, okSB := w.(string)
			switch {
			case okSA && okSB:
				if sa != sb {
					return false
				}
			case kv.v == nil && w == nil:
			case (okSA || kv.v == nil) && (okSB || w == nil):
				return false
			default:
				ptQFail("db_sv_route_share_eq_type")
			}
		}
	}
	return true
}

// ---- _mix_from_session_rows ------------------------------------------------------------------

// dbSvRouteMixFromRows is _mix_from_session_rows(cutoff).
func dbSvRouteMixFromRows(c *dbCtx, cutoff string) pyObj {
	var totals dbSvRouteOrdered
	if !ssStructExists(c.TrendsDB) {
		return pyObj{}
	}
	if dbSvRouteCatch(func() {
		db := dbSvRouteActivityDB(c)
		rows := dbSvRouteQuery(db, "SELECT model_usage_json, all_model_usage_json FROM session_activity "+
			"WHERE date >= ? AND COALESCE(is_sidechain, 0) = 0", cutoff)
		for _, r := range rows {
			usage := dbPricingSafeJSONDict(r[0])
			if len(usage) == 0 {
				usage = dbPricingSafeJSONDict(r[1])
			}
			for _, kv := range usage {
				if kv.k == "" {
					continue
				}
				t := 0.0
				if ptQTruthy(kv.v) {
					f, st := pyFloatAny(kv.v)
					if st != pyFloatOK {
						continue
					}
					t = f
				}
				if t > 0 {
					totals.add(kv.k, pyFl(t))
				}
			}
		}
	}, "sqlite", "os") {
		return pyObj{}
	}
	grand := totals.sum()
	if !pyGT(grand, pyI(0)) {
		return pyObj{}
	}
	out := make(pyObj, 0, len(totals.keys))
	for _, k := range totals.keys {
		out = append(out, pyKV{k, pyDivN(totals.vals[k], grand).f})
	}
	return out
}

// ---- _baseline_progress ----------------------------------------------------------------------

// dbSvRouteProgress is _baseline_progress() (nil for None).
func dbSvRouteProgress(c *dbCtx) (res any) {
	if !ssStructExists(c.TrendsDB) {
		return nil
	}
	if dbSvRouteCatch(func() { res = dbSvRouteProgressTry(c) }, "*") {
		return nil
	}
	return res
}

func dbSvRouteProgressTry(c *dbCtx) any {
	db := dbSvRouteActivityDB(c)
	rows := dbSvRouteQuery(db, "SELECT date,id FROM session_activity WHERE input_tokens IS NOT NULL "+
		"AND COALESCE(is_sidechain, 0) = 0 ORDER BY date, id")
	if len(rows) == 0 {
		return nil
	}
	first := dbSvRouteFromISO(rows[0][0])
	winStart := first.AddDate(0, 0, int(dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_BASELINE_ONBOARDING_DAYS", 1)))
	windowDays := dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_BASELINE_WINDOW_DAYS", 30)
	winEnd := winStart.AddDate(0, 0, int(windowDays))
	ids := map[string]bool{}
	for _, r := range rows {
		if d := dbSvRouteFromISO(r[0]); !d.Before(winStart) && d.Before(winEnd) {
			ids[dbSvRouteKey(r[1])] = true
		}
	}
	inWindow := int64(len(ids))
	now := dbSmallNaive(c)
	ns := winEnd.Sub(now).Nanoseconds()
	const day = int64(86400e9)
	daysLeft := ns / day
	if ns%day != 0 && ns < 0 {
		daysLeft-- // timedelta.days floors
	}
	minStable := dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_BASELINE_MIN_SESSIONS", 30)
	return pyObj{
		{"ready", inWindow >= minStable && !now.Before(winEnd)},
		{"first_date", pyHead(dbPricingSQLStr(rows[0][0]), 10)},
		{"sessions_in_window", inWindow},
		{"sessions_needed", minStable},
		{"early_window_days", windowDays},
		{"days_left", max(0, daysLeft)},
	}
}

// ---- _session_weight_pool_savings (its "no pool" branches) ------------------------------------

// dbSvRouteWeightPool is `bool(_session_weight_pool_savings(cutoff, days, tier))`: it returns
// only when the pool is None and hands off wherever a pool would be priced.
func dbSvRouteWeightPool(c *dbCtx) {
	if !ssStructExists(c.TrendsDB) {
		return
	}
	dbSvRouteCatch(func() { dbSvRouteWeightPoolTry(c) }, "sqlite", "os", "value", "type", "zerodiv")
}

func dbSvRouteWeightPoolTry(c *dbCtx) {
	db := dbSvRouteActivityDB(c)
	var months []string
	for _, r := range dbSvRouteQuery(db, "SELECT DISTINCT substr(date, 1, 7) AS ym FROM session_activity "+
		"WHERE input_tokens IS NOT NULL AND COALESCE(is_sidechain, 0) = 0 ORDER BY ym") {
		if len(r) > 0 && dbPricingSQLTruthy(r[0]) {
			months = append(months, dbPricingSQLStr(r[0]))
		}
	}
	if colTailPinnedAnchor(dbDetectColEnv(c)) {
		ptQFail("db_sv_route_weight_pool_pinned") // own_price_card / like_for_like are not ported
	}
	if dbSvRouteWorkloadAnchor(c, db) {
		ptQFail("db_sv_route_weight_pool_window")
	}
	if len(months) < 2 || dbSvRouteHasInstallAnchor(c) {
		return
	}
	row, err := db.queryRow("SELECT MIN(date) FROM session_activity WHERE input_tokens IS NOT NULL " +
		"AND COALESCE(is_sidechain, 0) = 0")
	if err != nil {
		dbSvRouteThrow("sqlite")
	}
	firstDay := ""
	if len(row) > 0 && dbPricingSQLTruthy(row[0]) {
		firstDay = pyHead(dbPricingSQLStr(row[0]), 10)
	}
	thisMonth := dbSmallNaive(c).Format("2006-01")
	for _, ym := range months {
		if ym == thisMonth {
			continue
		}
		if firstDay != "" && ym == pyHead(firstDay, 7) && !strings.HasSuffix(firstDay, "-01") {
			continue
		}
		ptQFail("db_sv_route_weight_pool_anchor_month")
	}
}

// dbSvRouteWorkloadAnchor is `bool(install_baseline.workload_anchor(f, conn, tier))`: the
// frozen window has rows to price.
func dbSvRouteWorkloadAnchor(c *dbCtx, db *pyDB) bool {
	v, ok := colTailReadJSON(filepath.Join(c.SnapshotDir, "baseline_state.json"), "db_sv_route_anchor_json")
	if !ok {
		return false
	}
	state, isDict := v.(pyObj)
	if !isDict {
		dbSvRouteThrow("attribute") // state.get: not caught there, nor by the pool
	}
	if !colCtdJSONEqInt(ptQGet(state, "version", nil), dbSvRouteBaselineVersion) {
		return false
	}
	window := dbSvRouteDict(ptQGet(state, "window", nil))
	start, end := ptQGet(window, "start", nil), ptQGet(window, "end", nil)
	if !ptQTruthy(start) || !ptQTruthy(end) {
		return false
	}
	s, okS := start.(string)
	e, okE := end.(string)
	if !okS || !okE {
		ptQFail("db_sv_route_anchor_window_type")
	}
	row, err := db.queryRow("SELECT COUNT(*) FROM session_activity WHERE input_tokens IS NOT NULL "+
		"AND (COALESCE(is_sidechain, 0) = 0 OR COALESCE(usage_parser_version, 0) >= ?) "+
		"AND date >= ? AND date <= ?", int64(dbPricingUsageParserVer), s, e)
	if err != nil {
		dbSvRouteThrow("sqlite")
	}
	n, _ := ptQNumOf(row[0])
	return n.truthy()
}

// dbSvRouteHasInstallAnchor is install_baseline.has_install_anchor(f).
func dbSvRouteHasInstallAnchor(c *dbCtx) bool {
	v, ok := colTailReadJSON(filepath.Join(c.SnapshotDir, "baseline_state.json"), "db_sv_route_anchor_json")
	if !ok {
		return false
	}
	state, isDict := v.(pyObj)
	return isDict && colCtdJSONEqInt(ptQGet(state, "version", nil), dbSvRouteBaselineVersion)
}

// ---- _subagent_pool_savings --------------------------------------------------------------------

type dbSvRouteSlot struct{ fi, cw, cw1h, cw5m, cr, out float64 }

type dbSvRouteSlots struct {
	keys []string
	m    map[string]*dbSvRouteSlot
}

func (s *dbSvRouteSlots) get(model string) *dbSvRouteSlot {
	if s.m == nil {
		s.m = map[string]*dbSvRouteSlot{}
	}
	if x, ok := s.m[model]; ok {
		return x
	}
	x := &dbSvRouteSlot{}
	s.m[model] = x
	s.keys = append(s.keys, model)
	return x
}

// add folds one parent-thread / sidechain breakdown {model: {fresh_input, ...}} in.
func (s *dbSvRouteSlots) add(breakdown pyObj) {
	for _, kv := range breakdown {
		if kv.k == "" || strings.HasPrefix(kv.k, "<") {
			continue
		}
		bd, isDict := kv.v.(pyObj)
		if !isDict {
			dbSvRouteThrow("attribute")
		}
		slot := s.get(kv.k)
		slot.fi = float64(slot.fi + dbSvRouteFloat(ptQGet(bd, "fresh_input", int64(0))))
		slot.cr = float64(slot.cr + dbSvRouteFloat(ptQGet(bd, "cache_read", int64(0))))
		slot.cw = float64(slot.cw + dbSvRouteFloat(ptQGet(bd, "cache_create", int64(0))))
		slot.cw1h = float64(slot.cw1h + dbSvRouteFloat(ptQGet(bd, "cache_create_1h", int64(0))))
		slot.cw5m = float64(slot.cw5m + dbSvRouteFloat(ptQGet(bd, "cache_create_5m", int64(0))))
		slot.out = float64(slot.out + dbSvRouteFloat(ptQGet(bd, "output", int64(0))))
	}
}

// price returns (actual, counterfactual, premium, by friendly model) of the slots.
func (s *dbSvRouteSlots) price(c *dbCtx, share pyNum, tier string, avail bool) (float64, float64, float64, *dbSvRouteOrdered) {
	before := dbSvRouteOpusShares(share)
	actual, cf, premium := 0.0, 0.0, 0.0
	byModel := &dbSvRouteOrdered{}
	for _, model := range s.keys {
		x := s.m[model]
		cw5m := x.cw5m
		if float64(x.cw1h+x.cw5m) <= 0 {
			cw5m = x.cw
		}
		a := dbSvRouteSubagentModelCost(c, x.fi, x.cr, x.out, x.cw, x.cw1h, cw5m, pyObj{{model, 1.0}}, tier)
		cost := a
		if avail {
			cost = dbSvRouteSubagentModelCost(c, x.fi, x.cr, x.out, x.cw, x.cw1h, cw5m, before, tier)
		}
		actual = float64(actual + a)
		cf = float64(cf + cost)
		if cost < a {
			premium = float64(premium + float64(a-cost))
		}
		byModel.add(dbPricingFriendlyModel(model), pyFl(a))
	}
	return actual, cf, premium, byModel
}

func dbSvRoutePoolZero() pyObj {
	return pyObj{{"actual_usd", 0.0}, {"counterfactual_usd", 0.0},
		{"transformation_usd", 0.0}, {"premium_delegation_usd", 0.0},
		{"sessions", int64(0)}, {"by_model", pyObj{}}}
}

// dbSvRoutePoolKey is _subagent_pool_key_str(key) for the pool's cache key tuple.
func dbSvRoutePoolKey(days int64, share pyNum, tier string, avail bool) string {
	b := "False"
	if avail {
		b = "True"
	}
	return strings.Join([]string{dbSvRoutePoolSchema,
		pyFloatStr(pyRoundN(pyFl(float64(days)), 3).f),
		pyFloatStr(pyRoundN(pyFl(share.float()), 4).f),
		"claude", tier, b}, "|")
}

// dbSvRouteSubagentPool is _subagent_pool_savings(share, days, tier,
// baseline_mix_available=avail) (its module memo is the build memo).
func dbSvRouteSubagentPool(c *dbCtx, share pyNum, days int64, tier string, avail bool) pyObj {
	key := dbSvRoutePoolKey(days, share, tier, avail)
	return c.Memo("db_sv_route.subagent_pool:"+key, func() any {
		var out pyObj
		if dbSvRouteCatch(func() { out = dbSvRouteSubagentPoolTry(c, key, share, days, tier, avail) },
			"sqlite", "os", "value", "type", "key", "overflow") {
			return dbSvRoutePoolZero()
		}
		return out
	}).(pyObj)
}

func dbSvRouteSubagentPoolTry(c *dbCtx, key string, share pyNum, days int64, tier string, avail bool) pyObj {
	now := dbEpoch(c.Now())
	ttl := dbSvRoutePoolTTL
	if float64(days) > 31 {
		ttl = dbSvRoutePoolTTLLong
	}
	if side := dbSvRouteReadPoolSidecar(c, key, now, ttl); side != nil {
		return side
	}
	projects := filepath.Join(c.ClaudeDir, "projects")
	if !ssStructExists(projects) {
		return dbSvRoutePoolZero()
	}
	cutoff := float64(now - float64(days*86400))
	entries, err := colListDir(projects)
	if err != nil {
		dbSvRouteThrow("os")
	}
	type cand struct {
		mtime float64
		path  string
	}
	var cands []cand
	for _, ent := range entries {
		dir := filepath.Join(projects, ent.Name())
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		for _, jf := range mcScRGlobJSONL(dir) {
			st, err := os.Stat(jf)
			if err != nil {
				continue
			}
			if m := colStatMtime(st); m >= cutoff {
				cands = append(cands, cand{m, jf})
			}
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].mtime > cands[j].mtime })
	if len(cands) > dbSvRoutePoolMaxFiles {
		cands = cands[:dbSvRoutePoolMaxFiles]
	}
	env := dbDetectColEnv(c)
	var slots dbSvRouteSlots
	nSide := int64(0)
	ledger := map[string]*colShare{}
	for _, cd := range cands {
		if filepath.Base(filepath.Dir(cd.path)) != "subagents" {
			if v, _ := colClassifyJSONLIsSidechain(cd.path, 200); v == nil || !*v {
				continue
			}
		}
		parsed := colParseSession(env, cd.path)
		if len(parsed) == 0 || !ptQTruthy(ptQGet(parsed, "is_sidechain", nil)) {
			continue
		}
		nSide++
		parsed = colParsedNetOfLedger(parsed, ledger)
		slots.add(dbSvRouteDict(ptQGet(parsed, "model_usage_breakdown", nil)))
	}
	if len(slots.keys) == 0 {
		payload := pyObjSet(dbSvRoutePoolZero(), "sessions", nSide)
		dbSvRouteWritePoolSidecar(c, key, payload, now)
		return payload
	}
	actual, cf, premium, byModel := slots.price(c, share, tier, avail)
	byOut := pyObj{}
	for _, k := range byModel.keys {
		byOut = append(byOut, pyKV{k, pyRoundN(byModel.vals[k], 2).value()})
	}
	payload := pyObj{
		{"actual_usd", dbSvRouteR2(actual)},
		{"counterfactual_usd", dbSvRouteR2(cf)},
		{"transformation_usd", dbSvRouteR2(float64(cf - actual))},
		{"premium_delegation_usd", dbSvRouteR2(premium)},
		{"sessions", nSide},
		{"by_model", byOut},
	}
	dbSvRouteWritePoolSidecar(c, key, payload, now)
	return payload
}

// dbSvRouteReadPoolSidecar is _read_subagent_pool_sidecar(key, ttl) (nil for None).
func dbSvRouteReadPoolSidecar(c *dbCtx, key string, now, ttl float64) pyObj {
	path := filepath.Join(c.SnapshotDir, "subagent_pool.json")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	v, ok := colTailReadJSON(path, "db_sv_route_pool_sidecar_json")
	if !ok {
		return nil
	}
	store, isDict := v.(pyObj)
	if !isDict {
		return nil
	}
	entry, isDict := ptQGet(store, key, nil).(pyObj)
	if !isDict {
		return nil
	}
	ts, st := pyFloatAny(ptQGet(entry, "_cached_ts", int64(0)))
	if st != pyFloatOK || !(float64(now-ts) < ttl) {
		return nil
	}
	out := pyObj{}
	for _, kv := range entry {
		if !strings.HasPrefix(kv.k, "_") {
			out = append(out, kv)
		}
	}
	return out
}

// dbSvRouteWritePoolSidecar is _write_subagent_pool_sidecar(key, payload): merge, prune at
// the long TTL, atomic replace. Best-effort.
func dbSvRouteWritePoolSidecar(c *dbCtx, key string, payload pyObj, now float64) {
	path := filepath.Join(c.SnapshotDir, "subagent_pool.json")
	store := pyObj{}
	if v, ok := colTailReadJSON(path, "db_sv_route_pool_sidecar_json"); ok {
		if d, isDict := v.(pyObj); isDict {
			store = d
		}
	}
	kept := pyObj{}
	for _, kv := range store {
		e, isDict := kv.v.(pyObj)
		if !isDict {
			continue
		}
		ts, st := pyFloatAny(ptQGet(e, "_cached_ts", int64(0)))
		if st != pyFloatOK {
			return // float() raised inside the prune: except Exception: pass
		}
		if float64(now-ts) < dbSvRoutePoolTTLLong {
			kept = append(kept, kv)
		}
	}
	entry := pyObjSet(dbCopy(payload).(pyObj), "_cached_ts", now)
	kept = pyObjSet(kept, key, entry)
	if err := os.MkdirAll(c.SnapshotDir, 0o755); err != nil {
		return
	}
	f, err := os.CreateTemp(c.SnapshotDir, ".subagent_pool.*.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	_, werr := f.WriteString(pyDumps(kept, true, false))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
	}
}

// ---- _short_session_pool_savings ----------------------------------------------------------------

func dbSvRouteShortZero() pyObj {
	return pyObj{{"actual_usd", 0.0}, {"counterfactual_usd", 0.0}, {"sessions", int64(0)}}
}

// dbSvRouteShortPool is _short_session_pool_savings(cutoff, share, tier, avail).
func dbSvRouteShortPool(c *dbCtx, cutoff string, share pyNum, tier string, avail bool) (out pyObj) {
	if dbSvRouteCatch(func() { out = dbSvRouteShortPoolTry(c, cutoff, share, tier, avail) },
		"sqlite", "os", "value", "type", "key", "zerodiv", "overflow") {
		return dbSvRouteShortZero()
	}
	return out
}

func dbSvRouteShortPoolTry(c *dbCtx, cutoff string, share pyNum, tier string, avail bool) pyObj {
	if !ssStructExists(c.TrendsDB) {
		return dbSvRouteShortZero()
	}
	db := dbSvRouteActivityDB(c)
	rows := dbSvRouteQuery(db, "SELECT model_usage_breakdown_json, id FROM session_activity "+
		"WHERE input_tokens IS NOT NULL AND date >= ? "+
		"AND COALESCE(is_sidechain, 0) = 0 "+
		"AND id IN (SELECT id FROM session_log "+
		"WHERE COALESCE(is_sidechain, 0) = 0 "+dbSvRouteQualityFilter(c, true)+")", cutoff)
	if len(rows) == 0 {
		return dbSvRouteShortZero()
	}
	var slots dbSvRouteSlots
	for _, r := range rows {
		slots.add(dbPricingSafeJSONDict(r[0]))
	}
	n := dbSvRouteDistinct(rows, 1)
	if len(slots.keys) == 0 {
		return pyObjSet(dbSvRouteShortZero(), "sessions", n)
	}
	actual, cf, _, _ := slots.price(c, share, tier, avail)
	return pyObj{{"actual_usd", dbSvRouteR2(actual)}, {"counterfactual_usd", dbSvRouteR2(cf)}, {"sessions", n}}
}

// ---- routing reprice -----------------------------------------------------------------------------

// dbSvRouteRepriceRatio is _routing_mix_reprice_ratio(model_routing).
func dbSvRouteRepriceRatio(r pyObj) (ratio float64) {
	ratio = 1.0
	dbSvRouteCatch(func() {
		if !colCtdJSONEqStr(ptQGet(r, "evidence", nil), "estimated") {
			return
		}
		base := dbSvRouteFloat(ptQGet(r, "standardized_baseline_cost_usd", nil))
		actual := dbSvRouteFloat(ptQGet(r, "standardized_actual_cost_usd", nil))
		if base <= 0 || actual <= 0 {
			return
		}
		ratio = base / actual
	}, "*")
	return ratio
}

// dbSvRouteRepriceBasis is _routing_reprice_basis(model_routing).
func dbSvRouteRepriceBasis(r pyObj) string {
	ev := ptQGet(r, "evidence", nil)
	if colCtdJSONEqStr(ev, "pending") {
		return "routing_pending"
	}
	if colCtdJSONEqStr(ev, "estimated") {
		base, actual := 0.0, 0.0
		if dbSvRouteCatch(func() {
			base = dbSvRouteFloat(ptQGet(r, "standardized_baseline_cost_usd", nil))
			actual = dbSvRouteFloat(ptQGet(r, "standardized_actual_cost_usd", nil))
		}, "type", "value") {
			base, actual = 0.0, 0.0
		}
		if base > 0 && actual > 0 {
			return "routing_recipe"
		}
	}
	return "routing_unavailable"
}

// ---- _estimate_before_after_savings ----------------------------------------------------------

func dbSvRouteBAZero() pyObj {
	return pyObj{
		{"before_cost_per_session", 0.0}, {"after_cost_per_session", 0.0},
		{"savings_per_session", 0.0}, {"sessions_per_month", int64(0)},
		{"monthly_savings_usd", 0.0}, {"counterfactual_monthly_usd", 0.0},
		{"actual_monthly_usd", 0.0}, {"transformation_pct", 0.0},
		{"uncapped_monthly_savings_usd", 0.0},
		{"savings_capped", false}, {"savings_cap_note", nil},
		{"baseline_opus_share", 0.0}, {"before_opus", 0.0}, {"after_opus", 0.0},
		{"before_mix_label", ""}, {"after_mix_label", ""},
		{"before_tokens", int64(0)}, {"after_tokens", int64(0)}, {"before_sessions", int64(0)},
		{"after_sessions", int64(0)}, {"baseline_source", nil}, {"breakdown", []any{}},
		{"transformation_state", nil},
		{"breakdown_caveat", ""}, {"reason", nil}, {"evidence", "estimated"},
		{"verbosity_transformation_usd", 0.0}, {"verbosity_measured_usd", 0.0},
		{"compression_reprice_ratio", 1.0},
		{"compression_reprice_basis", nil},
		{"estimated_volume_transformation_usd", 0.0},
		{"estimated_volume_pools", pyObj{}},
		{"short_session_transformation_usd", 0.0},
		{"short_session_actual_usd", 0.0},
		{"short_session_counterfactual_usd", 0.0},
		{"short_session_count", int64(0)},
	}
}

// dbSvRouteWith is {**base, k: v, ...}.
func dbSvRouteWith(base pyObj, kvs ...pyKV) pyObj {
	out := dbCopy(base).(pyObj)
	for _, kv := range kvs {
		out = pyObjSet(out, kv.k, kv.v)
	}
	return out
}

// dbSvRoutePoolLabels is pool_labels (iteration order).
var dbSvRoutePoolLabels = []struct{ key, label string }{
	{"uncaptured_runtime", "Compressed subagent context (estimated)"},
	{"behavioral_loops", "Prevented loop continuations (estimated)"},
	{"hint_followed", "Followed context hints (estimated)"},
	{"handover_rerun", "Continuity handovers (estimated)"},
	{"retrieval_serve", "Direct context retrieval (estimated)"},
	{"checkpoint_restore", "Checkpoint restores (estimated)"},
	{"codemap_lookup", "Code map lookups (estimated)"},
}

// dbSvRouteBeforeAfter is _estimate_before_after_savings(days, estimated_pools=pools,
// model_routing=routing, since).
func dbSvRouteBeforeAfter(c *dbCtx, days int64, since string, pools, routing pyObj) (out pyObj) {
	if dbSvRouteCatch(func() { out = dbSvRouteBATry(c, days, since, pools, routing) },
		"sqlite", "os", "value", "type", "key", "zerodiv", "overflow") {
		return dbSvRouteBAZero()
	}
	return out
}

func dbSvRouteBATry(c *dbCtx, days int64, since string, pools, routing pyObj) pyObj {
	zero := dbSvRouteBAZero()
	if !ssStructExists(c.TrendsDB) {
		return zero
	}
	baseline := dbSvRouteBaselineState(c)
	if baseline == nil || !ptQTruthy(ptQGet(baseline, "typical_session", nil)) {
		return dbSvRouteWith(zero, pyKV{"reason", "insufficient_history"},
			pyKV{"baseline_building", dbSvRouteProgress(c)})
	}
	ts, isDict := ptQGet(baseline, "typical_session", nil).(pyObj)
	if !isDict {
		dbSvRouteThrow("attribute")
	}
	bfi := dbSvRouteFloat(ptQGet(ts, "fresh_input", int64(0)))
	bcw := dbSvRouteFloat(ptQGet(ts, "cache_write", int64(0)))
	bcr := dbSvRouteFloat(ptQGet(ts, "cache_read", int64(0)))
	bout := dbSvRouteFloat(ptQGet(ts, "output", int64(0)))
	frozenOpus := dbSvRouteFloat(ptQGet(baseline, "opus_share", int64(0)))
	baselineSource := ptQGet(baseline, "opus_share_source", nil)
	if !ptQTruthy(baselineSource) {
		baselineSource = "robust_earliest"
	}
	bn := dbSvRouteInt(ptQGet(dbSvRouteDict(ptQGet(baseline, "window", nil)), "sessions_used", int64(0)))
	cutoff := dbSvCoreCutoffDate(c, days)
	after := dbSvRouteMixFromRows(c, cutoff)
	var before pyObj
	switch ms := ptQGet(baseline, "model_shares", nil); {
	case ptQTruthy(ms):
		d, ok := ms.(pyObj)
		if !ok {
			ptQFail("db_sv_route_model_shares_type") // dict(<non-dict>) is not reproduced
		}
		before = dbCopy(d).(pyObj)
	case frozenOpus > 0:
		before = pyObj{{"opus", frozenOpus}, {"sonnet", dbSvRouteR4(float64(1.0 - frozenOpus))}}
	default:
		before = dbCopy(after).(pyObj)
	}
	baselineOpus := dbSvRouteFamilyShare(before, "opus")

	db := dbSvRouteActivityDB(c)
	recent := dbSvRouteQuery(db, "SELECT input_tokens, output_tokens, cache_create_5m_tokens, "+
		"cache_create_1h_tokens, cache_hit_rate, id FROM session_activity "+
		"WHERE input_tokens IS NOT NULL AND date >= ? "+
		"AND COALESCE(is_sidechain, 0) = 0 "+
		"AND id IN (SELECT id FROM session_log "+
		"WHERE COALESCE(is_sidechain, 0) = 0 "+dbSvRouteQualityFilter(c, false)+")", cutoff)
	allHit := dbSvRouteQuery(db, "SELECT input_tokens, output_tokens, cache_create_5m_tokens, "+
		"cache_create_1h_tokens, cache_hit_rate FROM session_activity "+
		"WHERE input_tokens IS NOT NULL AND date >= ? "+
		"AND COALESCE(is_sidechain, 0) = 0", cutoff)
	recentN := dbSvRouteDistinct(recent, 5)
	dbSvRouteWeightPool(c) // None unless handed off
	if recentN < dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_AFTER_MIN_SESSIONS", 10) {
		return dbSvRouteWith(zero, pyKV{"before_sessions", bn}, pyKV{"reason", "no_recent_sessions"},
			pyKV{"baseline_building", dbSvRouteProgress(c)})
	}
	F, CR, CW := 0.0, 0.0, 0.0
	for _, r := range allHit {
		v := dbPricingSessionTokenVector(r)
		F = float64(F + v[0])
		CW = float64(CW + v[1])
		CR = float64(CR + v[2])
	}
	totalIn := float64(float64(F+CR) + CW)
	if !(totalIn > 0) {
		return dbSvRouteWith(zero, pyKV{"before_sessions", bn}, pyKV{"after_sessions", recentN},
			pyKV{"reason", "no_recent_sessions"})
	}
	curPool := float64(F + CR)
	curHit := 0.0
	if curPool > 0 {
		curHit = CR / curPool
	}
	if !dbSvRouteAnyPositive(after) {
		after = dbSvRouteMixFromRows(c, cutoff)
		if !dbSvRouteAnyPositive(after) {
			return dbSvRouteWith(zero, pyKV{"before_sessions", bn}, pyKV{"after_sessions", recentN},
				pyKV{"reason", "no_mix"})
		}
		if !(frozenOpus > 0) && !dbSvRouteFloorConsented(c) {
			before = dbCopy(after).(pyObj)
		}
	}
	afterOpus := dbSvRouteFamilyShare(after, "opus")
	if dbSvRouteSharesEq(before, after) {
		baselineOpus = afterOpus
	} else {
		baselineOpus = dbSvRouteFamilyShare(before, "opus")
	}
	tier := dbPricingTier(c)
	avail := frozenOpus > 0 || dbSvRouteFloorConsented(c)

	sub := dbSvRouteSubagentPool(c, baselineOpus, days, tier, avail)
	subWA := dbSvRouteFloat(ptQGet(sub, "actual_usd", 0.0))
	subWCF := dbSvRouteFloat(ptQGet(sub, "counterfactual_usd", 0.0))
	subSessions := dbSvRouteInt(ptQGet(sub, "sessions", int64(0)))

	short := dbSvRouteShortPool(c, cutoff, baselineOpus, tier, avail)
	shortA := dbSvRouteFloat(ptQGet(short, "actual_usd", 0.0))
	shortCF := dbSvRouteFloat(ptQGet(short, "counterfactual_usd", 0.0))
	shortDelta := float64(shortCF - shortA)
	shortN := dbSvRouteInt(ptQGet(short, "sessions", int64(0)))

	price := func(fi, cr, out float64, shares pyObj) float64 {
		return dbSvRouteCostPerSession(c, fi, 0.0, cr, out, shares, tier)
	}
	cwCost := func(shares pyObj) float64 {
		cwTok := max(0, dbSvRouteIntOf(bcw))
		return dbSvRouteMixCost(c, shares, tier, func(m string) float64 {
			return dbPricingModelCost(c, m, 0, 0, 0, cwTok, tier, nil, nil, false)
		})
	}
	tPool := float64(bfi + bcr)
	oldCps := float64(price(bfi, bcr, bout, before) + cwCost(before))
	curCRs := float64(curHit * tPool)
	curFs := float64(tPool - curCRs)
	nowCps := float64(price(curFs, curCRs, bout, after) + cwCost(after))
	if !(dbSvRouteFinite(oldCps) && dbSvRouteFinite(nowCps) && oldCps > 0 && nowCps > 0) {
		return dbSvRouteWith(zero, pyKV{"before_sessions", bn}, pyKV{"after_sessions", recentN},
			pyKV{"reason", "insufficient_history"})
	}
	actualMonthly := float64(nowCps * float64(recentN))
	cfMonthly := float64(oldCps * float64(recentN))

	comp := dbSvCoreSavingsSummary(c, days, since).Out
	compMeasured := dbSvRouteFloat(ptQGet(comp, "total_cost_usd", 0.0))
	reprice := dbSvRouteRepriceRatio(routing)
	repriceBasis := dbSvRouteRepriceBasis(routing)
	compAddback := pyMaxN(pyFl(0.0), pyFl(float64(compMeasured*reprice))).f

	evPools := pyObj{}
	var evTerms []pyNum
	for _, pl := range dbSvRoutePoolLabels {
		cur := dbSvRouteFloat(ptQGet(dbSvRouteDict(ptQGet(pools, pl.key, nil)), "cost_saved_usd", 0.0))
		delta := float64(cur * reprice)
		t := dbSvRouteR2(delta)
		evPools = append(evPools, pyKV{pl.key, pyObj{
			{"label", pl.label}, {"actual_usd", 0.0},
			{"counterfactual_usd", t}, {"transformation_usd", t},
			{"current_mix_usd", dbSvRouteR4(cur)},
		}})
		evTerms = append(evTerms, pyFl(t))
	}
	evAddback := pySumN(evTerms...).f

	// Verbosity steer: no measured credit (vs_measured = 0.0), so the add-back is
	// max(0.0, 0.0 * ratio) = 0.0 whatever the output-rate ratio is.
	_ = price(0.0, 0.0, 1_000_000.0, after)
	_ = price(0.0, 0.0, 1_000_000.0, before)
	verbosityAddback := 0.0

	mainT := float64(cfMonthly - actualMonthly)
	subActual, subCF := subWA, subWCF
	subDelta := float64(subCF - subActual)
	premiumDeleg := dbSvRouteFloat(ptQGet(sub, "premium_delegation_usd", 0.0))
	combinedActual := float64(float64(actualMonthly+subActual) + shortA)
	combinedCF := float64(float64(float64(float64(float64(cfMonthly+subCF)+shortCF)+compAddback)+verbosityAddback) + evAddback)
	net := float64(combinedCF - combinedActual)
	provenance := dbSvRouteTransformation(c, baseline)
	beforeLabel, afterLabel := dbPricingMixLabel(before), dbPricingMixLabel(after)
	tokens := pyTruncInt(float64(float64(tPool+bcw) + bout))
	beforeHit := 0.0
	if den := float64(float64(bfi+bcw) + bcr); den > 0 {
		beforeHit = bcr / den
	}
	afterHit := 0.0
	if den := float64(float64(F+CW) + CR); den > 0 {
		afterHit = CR / den
	}
	opusR := pyRoundN(baselineOpus, 4).value()
	afterOpusR := pyRoundN(afterOpus, 4).value()

	notHeadlined := dbSvRouteWith(zero,
		pyKV{"before_sessions", bn}, pyKV{"after_sessions", recentN},
		pyKV{"actual_monthly_usd", dbSvRouteR2(combinedActual)},
		pyKV{"counterfactual_monthly_usd", dbSvRouteR2(combinedCF)},
		pyKV{"main_actual_monthly_usd", dbSvRouteR2(actualMonthly)},
		pyKV{"main_counterfactual_monthly_usd", dbSvRouteR2(cfMonthly)},
		pyKV{"main_transformation_usd", dbSvRouteR2(mainT)},
		pyKV{"subagent_transformation_usd", dbSvRouteR2(subDelta)},
		pyKV{"premium_delegation_cost_usd", dbSvRouteR2(premiumDeleg)},
		pyKV{"compression_transformation_usd", 0.0},
		pyKV{"compression_measured_usd", dbSvRouteR2(compMeasured)},
		pyKV{"compression_reprice_ratio", dbSvRouteR4(reprice)},
		pyKV{"compression_reprice_basis", repriceBasis},
		pyKV{"estimated_volume_transformation_usd", 0.0},
		pyKV{"estimated_volume_pools", evPools},
		pyKV{"verbosity_transformation_usd", 0.0},
		pyKV{"verbosity_measured_usd", dbSvRouteR2(0.0)},
		pyKV{"short_session_transformation_usd", dbSvRouteR2(shortDelta)},
		pyKV{"short_session_actual_usd", dbSvRouteR2(shortA)},
		pyKV{"short_session_counterfactual_usd", dbSvRouteR2(shortCF)},
		pyKV{"short_session_count", shortN},
		pyKV{"subagent_actual_usd", dbSvRouteR2(subActual)},
		pyKV{"subagent_counterfactual_usd", dbSvRouteR2(subCF)},
		pyKV{"subagent_sessions", subSessions},
		pyKV{"subagent_window_actual_usd", dbSvRouteR2(subWA)},
		pyKV{"subagent_window_counterfactual_usd", dbSvRouteR2(subWCF)},
		pyKV{"baseline_opus_share", opusR},
		pyKV{"before_opus", opusR},
		pyKV{"after_opus", afterOpusR},
		pyKV{"before_mix_label", beforeLabel},
		pyKV{"after_mix_label", afterLabel},
		pyKV{"sessions_per_month", recentN},
		pyKV{"before_tokens", tokens},
		pyKV{"after_tokens", tokens},
		pyKV{"baseline_source", baselineSource}, pyKV{"baseline_provenance", provenance},
		pyKV{"before_cost_per_session", dbSvRouteR4(oldCps)},
		pyKV{"after_cost_per_session", dbSvRouteR4(nowCps)},
		pyKV{"savings_per_session", dbSvRouteR4(float64(oldCps - nowCps))},
		pyKV{"before_cache_hit", dbSvRouteR4(beforeHit)},
		pyKV{"after_cache_hit", dbSvRouteR4(afterHit)},
		pyKV{"before_opus_label", beforeLabel},
		pyKV{"session_weight_pool", nil},
	)
	// like_for_like.method_disclosures(None, ...) is {}.
	if net < 0.01 {
		return dbSvRouteWith(notHeadlined,
			pyKV{"net_shortfall_usd", dbSvRouteR2(net)},
			pyKV{"transformation_state", "net_negative"},
			pyKV{"reason", "net_negative"})
	}

	transformation := net
	pct := 0.0
	if combinedCF > 0 {
		pct = net / combinedCF
	}
	vRoute := float64(price(bfi, bcr, bout, after) + cwCost(after))
	sRoute := float64(float64(oldCps-vRoute) * float64(recentN))
	sCache := float64(float64(vRoute-nowCps) * float64(recentN))
	type lever struct {
		key, pos, neg string
		d             float64
	}
	levers := []lever{
		{"routing", "Smarter model routing (lighter mix)", "Model mix shifted to costlier models (added cost)", sRoute},
		{"context_rereads", "Lighter sessions (better cache reuse)", "Heavier context re-reads (added cost)", sCache},
		{"subagent_routing", "Cheaper subagents (lighter models)", "Costlier subagents (premium models)", subDelta},
		{"short_sessions", "Quick one-shot sessions (lighter mix)", "Quick one-shot sessions (costlier mix)", shortDelta},
		{"context_compression", "Lighter context (fewer re-reads, metered)", "Lighter context (fewer re-reads, metered)", compAddback},
		{"verbosity_steer", "Lean output nudges (less output, estimated)", "Verbosity nudges (less output, estimated)", verbosityAddback},
	}
	for i, pl := range dbSvRoutePoolLabels {
		levers = append(levers, lever{pl.key, pl.label, pl.label, evTerms[i].f})
	}
	type entry struct {
		abs float64
		obj pyObj
	}
	entries := make([]entry, len(levers))
	for i, l := range levers {
		label := l.neg
		if l.d >= 0 {
			label = l.pos
		}
		r := dbSvRouteR2(l.d)
		entries[i] = entry{math.Abs(r), pyObj{{"key", l.key}, {"waterfall_index", int64(i)},
			{"label", label}, {"monthly_usd", r}}}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].abs > entries[j].abs })
	breakdown := make([]any, len(entries))
	for i, e := range entries {
		breakdown[i] = e.obj
	}
	about := ""
	if pyGT(baselineOpus, pyI(0)) {
		about = "about " + strconv.FormatInt(pyRound0(pyMulN(pyI(100), baselineOpus)), 10) + "% Opus, "
	}
	caveat := "Counterfactual attribution: your FROZEN typical pre-TO session is priced two " +
		"ways -- the way you work now, and the way you worked before Token Optimizer " +
		"(" + about + "your old cache pattern) -- then scaled by your session count this " +
		"period. The per-session difference is split between model routing (including " +
		"cache-write, which is billed at the writing model's rate) and caching. Subagent " +
		"(sidechain) work is a second pool: the window's real delegated tokens priced at " +
		"each subagent's actual model vs the same baseline mix, entering the net at face " +
		"value. A third pool prices sessions below the quality gates (sub-minute " +
		"one-shots) the same way on their own real volume; they stay out of the session " +
		"count. A fourth pool adds the directly-metered tokens Token Optimizer removed " +
		"from context (tool archiving, skeletons, lean resumes) -- real volume the old " +
		"way would have re-read -- repriced at the baseline mix. A fifth pool adds " +
		"estimated output-token savings from lean-output conciseness nudges. The " +
		"remaining estimated pools add avoided subagent context, loop continuations, " +
		"followed hints, continuity reruns, and exploratory retrieval reads as separate " +
		"lines. Host-runtime MCP capping and opportunity-tier items stay outside the " +
		"transformation. The " +
		"per-session volume anchor is frozen, so workload size never inflates or zeroes " +
		"the baseline."

	uncapped := transformation
	capped := false
	var capNote any
	if transformation > combinedActual && combinedActual > 0 {
		transformation = combinedActual
		capped = true
		capNote = "The counterfactual saving for this period exceeds your actual " +
			"spend, so the figure is shown conservatively (capped at what " +
			"you actually paid). The uncapped estimate was " +
			"$" + dbSvRouteMoney(uncapped) + "."
		pct = 0.0
		if combinedCF > 0 {
			pct = transformation / combinedCF
		}
	}
	return pyObj{
		{"before_cost_per_session", dbSvRouteR4(oldCps)},
		{"after_cost_per_session", dbSvRouteR4(nowCps)},
		{"savings_per_session", dbSvRouteR4(float64(oldCps - nowCps))},
		{"before_cache_hit", dbSvRouteR4(beforeHit)},
		{"after_cache_hit", dbSvRouteR4(afterHit)},
		{"sessions_per_month", recentN},
		{"monthly_savings_usd", dbSvRouteR2(transformation)},
		{"uncapped_monthly_savings_usd", dbSvRouteR2(uncapped)},
		{"savings_capped", capped},
		{"savings_cap_note", capNote},
		{"main_transformation_usd", dbSvRouteR2(mainT)},
		{"subagent_transformation_usd", dbSvRouteR2(subDelta)},
		{"premium_delegation_cost_usd", dbSvRouteR2(premiumDeleg)},
		{"compression_transformation_usd", dbSvRouteR2(compAddback)},
		{"compression_measured_usd", dbSvRouteR2(compMeasured)},
		{"compression_reprice_ratio", dbSvRouteR4(reprice)},
		{"compression_reprice_basis", repriceBasis},
		{"estimated_volume_transformation_usd", dbSvRouteR2(evAddback)},
		{"estimated_volume_pools", evPools},
		{"verbosity_transformation_usd", dbSvRouteR2(verbosityAddback)},
		{"verbosity_measured_usd", dbSvRouteR2(0.0)},
		{"short_session_transformation_usd", dbSvRouteR2(shortDelta)},
		{"short_session_actual_usd", dbSvRouteR2(shortA)},
		{"short_session_counterfactual_usd", dbSvRouteR2(shortCF)},
		{"short_session_count", shortN},
		{"counterfactual_monthly_usd", dbSvRouteR2(combinedCF)},
		{"actual_monthly_usd", dbSvRouteR2(combinedActual)},
		{"main_counterfactual_monthly_usd", dbSvRouteR2(cfMonthly)},
		{"main_actual_monthly_usd", dbSvRouteR2(actualMonthly)},
		{"subagent_counterfactual_usd", dbSvRouteR2(subCF)},
		{"subagent_actual_usd", dbSvRouteR2(subActual)},
		{"subagent_sessions", subSessions},
		{"subagent_window_actual_usd", dbSvRouteR2(subWA)},
		{"subagent_window_counterfactual_usd", dbSvRouteR2(subWCF)},
		{"subagent_by_model", ptQGet(sub, "by_model", pyObj{})},
		{"transformation_pct", dbSvRouteR4(pct)},
		{"transformation_state", "ok"},
		{"reason", nil},
		{"session_weight_pool", nil},
		{"capacity_neutral_monthly_usd", nil},
		{"baseline_opus_share", opusR},
		{"before_opus", opusR},
		{"after_opus", afterOpusR},
		{"before_mix_label", beforeLabel},
		{"after_mix_label", afterLabel},
		{"before_tokens", tokens},
		{"after_tokens", tokens},
		{"before_sessions", bn},
		{"after_sessions", recentN},
		{"baseline_source", baselineSource}, {"baseline_provenance", provenance},
		{"breakdown", breakdown},
		{"breakdown_caveat", caveat},
		{"evidence", "estimated"},
	}
}

// dbSvRouteMoney is f"{x:,.2f}".
func dbSvRouteMoney(f float64) string {
	if !dbSvRouteFinite(f) {
		ptQFail("db_sv_route_money_non_finite")
	}
	s := strconv.FormatFloat(f, 'f', 2, 64)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i := 0; i < len(whole); i++ {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(whole[i])
	}
	return sign + b.String() + "." + frac
}

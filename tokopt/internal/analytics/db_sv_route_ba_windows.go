//go:build windows

package analytics

// db_sv_route_ba_windows.go: savings._estimate_before_after_savings and its pools for the
// savings-routing unit (see db_sv_route_windows.go for the list of mirrored functions).

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	ledgerpkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbSvRoutePoolTTL      = 900.0   // measure._SUBAGENT_POOL_TTL
	dbSvRoutePoolTTLLong  = 21600.0 // measure._SUBAGENT_POOL_TTL_LONG
	dbSvRoutePoolSchema   = "sidechain-classifier-v2"
	dbSvRoutePoolMaxFiles = 4000 // measure._SUBAGENT_SCAN_MAX_FILES
)

// dbSvRouteQualityFilter is measure._SESSION_QUALITY_FILTER (or its _NEGATED form).
func dbSvRouteQualityFilter(c *dbcore.Ctx, negated bool) string {
	inp := dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_MIN_INPUT_TOKENS", 1000)
	dur := dbSvRouteFloatEnv(c, "TOKEN_OPTIMIZER_MIN_DURATION_MINUTES", 1.0, "1.0")
	body := "COALESCE(input_tokens, 0) >= " + strconv.FormatInt(inp, 10) +
		" AND COALESCE(duration_minutes, 0) >= " + pyx.FloatStr(dur)
	if negated {
		return "AND NOT (" + body + ") "
	}
	return "AND " + body + " "
}

func dbSvRouteR2(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 2).F }
func dbSvRouteR4(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 4).F }

func dbSvRouteFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// dbSvRouteActivityDB is _init_trends_db() + ensure_activity_view(conn).
func dbSvRouteActivityDB(c *dbcore.Ctx) *platform.SQLDB {
	db := dbSvCoreDB(c)
	if store.ColEnsureActivityView(db) != nil {
		dbSvRouteThrow("sqlite")
	}
	return db
}

func dbSvRouteQuery(db *platform.SQLDB, sql string, args ...any) [][]any {
	rows, err := db.Query(sql, args...)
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
func dbSvRouteMixCost(c *dbcore.Ctx, shares pyx.Dict, tier string, cost func(model string) float64) float64 {
	items := dbSvRouteShares(shares)
	def := dbcore.PricingDefaultModel()
	if len(items) == 0 {
		return cost(def)
	}
	weights := make([]pyx.Num, len(items))
	terms := make([]pyx.Num, len(items))
	for i, it := range items {
		weights[i] = it.s
		m := it.m
		if !dbcore.PricingIsPriced(c, m, tier) {
			m = def
		}
		terms[i] = pyx.MulN(it.s, pyx.Fl(cost(m)))
	}
	return pyx.DivN(pyx.SumN(terms...), pyx.SumN(weights...)).F
}

func dbSvRouteIntOf(f float64) int64 { return dbcore.PricingIntN(pyx.Fl(f)) }

// dbSvRouteCostPerSession is _cost_per_session(fi, cw, cr, out, shares, tier).
func dbSvRouteCostPerSession(c *dbcore.Ctx, fi, cw, cr, out float64, shares pyx.Dict, tier string) float64 {
	i, o, r, w := dbSvRouteIntOf(fi), dbSvRouteIntOf(out), dbSvRouteIntOf(cr), dbSvRouteIntOf(cw)
	return dbSvRouteMixCost(c, shares, tier, func(m string) float64 {
		return dbcore.PricingModelCost(c, m, i, o, r, w, tier, nil, nil, false)
	})
}

// dbSvRouteSubagentModelCost is _subagent_model_cost(model, fi, cr, out, cw, cw1h, cw5m,
// shares, tier).
func dbSvRouteSubagentModelCost(c *dbcore.Ctx, fi, cr, out, cw, cw1h, cw5m float64, shares pyx.Dict, tier string) float64 {
	i, o, r, w := dbSvRouteIntOf(fi), dbSvRouteIntOf(out), dbSvRouteIntOf(cr), dbSvRouteIntOf(cw)
	h, m5 := dbSvRouteIntOf(cw1h), dbSvRouteIntOf(cw5m)
	return dbSvRouteMixCost(c, shares, tier, func(m string) float64 {
		return dbcore.PricingModelCost(c, m, i, o, r, w, tier, &h, &m5, false)
	})
}

// dbSvRouteOpusShares is _opus_baseline_shares(opus_share).
func dbSvRouteOpusShares(share pyx.Num) pyx.Dict {
	x := share.Float()
	o := 1.0
	if x < 1.0 {
		o = x
	}
	if !(o > 0.0) {
		o = 0.0
	}
	return pyx.Dict{{K: "opus", V: o}, {K: "sonnet", V: dbSvRouteR4(float64(1.0 - o))}}
}

// dbSvRouteFloorConsented is _opus_floor_consented() (an empty TOKEN_OPTIMIZER_PRETOOL_OPUS
// reads as unset: c.Getenv cannot tell them apart).
func dbSvRouteFloorConsented(c *dbcore.Ctx) bool {
	if env := c.Getenv("TOKEN_OPTIMIZER_PRETOOL_OPUS"); env != "" {
		switch strings.ToLower(pyx.StripSpace(env)) {
		case "1", "true", "yes", "on":
			return true
		}
		return false
	}
	return pyx.PtQTruthy(c.Flag("pretool_opus_baseline_confirmed", false))
}

// dbSvRouteFamilyShare is _family_share(shares, family) (int 0 when nothing matches).
func dbSvRouteFamilyShare(shares pyx.Dict, family string) pyx.Num {
	var items []pyx.Num
	for _, kv := range shares {
		if f, ok := prices.ColNormalizeModelName(kv.K); ok && f == family {
			items = append(items, pyx.Fl(dbSvRouteFloat(kv.V)))
		}
	}
	return pyx.SumN(items...)
}

// dbSvRouteAnyPositive is any(s and s > 0 for s in shares.values()).
func dbSvRouteAnyPositive(shares pyx.Dict) bool {
	for _, kv := range shares {
		if pyx.PtQTruthy(kv.V) && pyx.GT(dbSvRouteNum(kv.V), pyx.I(0)) {
			return true
		}
	}
	return false
}

// dbSvRouteSharesEq is dict == dict for two share dicts.
func dbSvRouteSharesEq(a, b pyx.Dict) bool {
	if len(a) != len(b) {
		return false
	}
	for _, kv := range a {
		w, ok := pyx.DictGet(b, kv.K)
		if !ok {
			return false
		}
		na, okA := pyx.NumOf(kv.V)
		nb, okB := pyx.NumOf(w)
		switch {
		case okA && okB:
			if !pyx.LE(na, nb) || !pyx.LE(nb, na) {
				return false
			}
		case okA || okB:
			if _, isStr := kv.V.(string); !isStr && kv.V != nil {
				if _, isStr := w.(string); !isStr && w != nil {
					pyx.Fail("db_sv_route_share_eq_type")
				}
			}
			return false
		default:
			sa, okSA := kv.V.(string)
			sb, okSB := w.(string)
			switch {
			case okSA && okSB:
				if sa != sb {
					return false
				}
			case kv.V == nil && w == nil:
			case (okSA || kv.V == nil) && (okSB || w == nil):
				return false
			default:
				pyx.Fail("db_sv_route_share_eq_type")
			}
		}
	}
	return true
}

// ---- _mix_from_session_rows ------------------------------------------------------------------

// dbSvRouteMixFromRows is _mix_from_session_rows(cutoff).
func dbSvRouteMixFromRows(c *dbcore.Ctx, cutoff string) pyx.Dict {
	var totals dbSvRouteOrdered
	if !settings.SsStructExists(c.TrendsDB) {
		return pyx.Dict{}
	}
	if dbSvRouteCatch(func() {
		db := dbSvRouteActivityDB(c)
		rows := dbSvRouteQuery(db, "SELECT model_usage_json, all_model_usage_json FROM session_activity "+
			"WHERE date >= ? AND COALESCE(is_sidechain, 0) = 0", cutoff)
		for _, r := range rows {
			usage := dbcore.PricingSafeJSONDict(r[0])
			if len(usage) == 0 {
				usage = dbcore.PricingSafeJSONDict(r[1])
			}
			for _, kv := range usage {
				if kv.K == "" {
					continue
				}
				t := 0.0
				if pyx.PtQTruthy(kv.V) {
					f, st := pyx.FloatAny(kv.V)
					if st != pyx.FloatOK {
						continue
					}
					t = f
				}
				if t > 0 {
					totals.add(kv.K, pyx.Fl(t))
				}
			}
		}
	}, "sqlite", "os") {
		return pyx.Dict{}
	}
	grand := totals.sum()
	if !pyx.GT(grand, pyx.I(0)) {
		return pyx.Dict{}
	}
	out := make(pyx.Dict, 0, len(totals.keys))
	for _, k := range totals.keys {
		out = append(out, pyx.DictItem{K: k, V: pyx.DivN(totals.vals[k], grand).F})
	}
	return out
}

// ---- _baseline_progress ----------------------------------------------------------------------

// dbSvRouteProgress is _baseline_progress() (nil for None).
func dbSvRouteProgress(c *dbcore.Ctx) (res any) {
	if !settings.SsStructExists(c.TrendsDB) {
		return nil
	}
	if dbSvRouteCatch(func() { res = dbSvRouteProgressTry(c) }, "*") {
		return nil
	}
	return res
}

func dbSvRouteProgressTry(c *dbcore.Ctx) any {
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
	now := DbSmallNaive(c)
	ns := winEnd.Sub(now).Nanoseconds()
	const day = int64(86400e9)
	daysLeft := ns / day
	if ns%day != 0 && ns < 0 {
		daysLeft-- // timedelta.days floors
	}
	minStable := dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_BASELINE_MIN_SESSIONS", 30)
	return pyx.Dict{
		{K: "ready", V: inWindow >= minStable && !now.Before(winEnd)},
		{K: "first_date", V: pyx.RuneHead(dbcore.PricingSQLStr(rows[0][0]), 10)},
		{K: "sessions_in_window", V: inWindow},
		{K: "sessions_needed", V: minStable},
		{K: "early_window_days", V: windowDays},
		{K: "days_left", V: max(0, daysLeft)},
	}
}

// dbSvRouteHasInstallAnchor is install_baseline.has_install_anchor(f).
func dbSvRouteHasInstallAnchor(c *dbcore.Ctx) bool {
	v, ok := collect.TailReadJSON(filepath.Join(c.SnapshotDir, "baseline_state.json"), "db_sv_route_anchor_json")
	if !ok {
		return false
	}
	state, isDict := v.(pyx.Dict)
	return isDict && ledgerpkg.ColCtdJSONEqInt(pyx.DictGetOr(state, "version", nil), dbSvRouteBaselineVersion)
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
func (s *dbSvRouteSlots) add(breakdown pyx.Dict) {
	for _, kv := range breakdown {
		if kv.K == "" || strings.HasPrefix(kv.K, "<") {
			continue
		}
		bd, isDict := kv.V.(pyx.Dict)
		if !isDict {
			dbSvRouteThrow("attribute")
		}
		slot := s.get(kv.K)
		slot.fi = float64(slot.fi + dbSvRouteFloat(pyx.DictGetOr(bd, "fresh_input", int64(0))))
		slot.cr = float64(slot.cr + dbSvRouteFloat(pyx.DictGetOr(bd, "cache_read", int64(0))))
		slot.cw = float64(slot.cw + dbSvRouteFloat(pyx.DictGetOr(bd, "cache_create", int64(0))))
		slot.cw1h = float64(slot.cw1h + dbSvRouteFloat(pyx.DictGetOr(bd, "cache_create_1h", int64(0))))
		slot.cw5m = float64(slot.cw5m + dbSvRouteFloat(pyx.DictGetOr(bd, "cache_create_5m", int64(0))))
		slot.out = float64(slot.out + dbSvRouteFloat(pyx.DictGetOr(bd, "output", int64(0))))
	}
}

// price returns (actual, counterfactual, premium, by friendly model) of the slots.
func (s *dbSvRouteSlots) price(c *dbcore.Ctx, share pyx.Num, tier string, avail bool) (float64, float64, float64, *dbSvRouteOrdered) {
	before := dbSvRouteOpusShares(share)
	actual, cf, premium := 0.0, 0.0, 0.0
	byModel := &dbSvRouteOrdered{}
	for _, model := range s.keys {
		x := s.m[model]
		cw5m := x.cw5m
		if float64(x.cw1h+x.cw5m) <= 0 {
			cw5m = x.cw
		}
		a := dbSvRouteSubagentModelCost(c, x.fi, x.cr, x.out, x.cw, x.cw1h, cw5m, pyx.Dict{{K: model, V: 1.0}}, tier)
		cost := a
		if avail {
			cost = dbSvRouteSubagentModelCost(c, x.fi, x.cr, x.out, x.cw, x.cw1h, cw5m, before, tier)
		}
		actual = float64(actual + a)
		cf = float64(cf + cost)
		if cost < a {
			premium = float64(premium + float64(a-cost))
		}
		byModel.add(dbcore.PricingFriendlyModel(model), pyx.Fl(a))
	}
	return actual, cf, premium, byModel
}

func dbSvRoutePoolZero() pyx.Dict {
	return pyx.Dict{{K: "actual_usd", V: 0.0}, {K: "counterfactual_usd", V: 0.0},
		{K: "transformation_usd", V: 0.0}, {K: "premium_delegation_usd", V: 0.0},
		{K: "sessions", V: int64(0)}, {K: "by_model", V: pyx.Dict{}}}
}

// dbSvRoutePoolKey is _subagent_pool_key_str(key) for the pool's cache key tuple.
func dbSvRoutePoolKey(days int64, share pyx.Num, tier string, avail bool) string {
	b := "False"
	if avail {
		b = "True"
	}
	return strings.Join([]string{dbSvRoutePoolSchema,
		pyx.FloatStr(pyx.RoundN(pyx.Fl(float64(days)), 3).F),
		pyx.FloatStr(pyx.RoundN(pyx.Fl(share.Float()), 4).F),
		"claude", tier, b}, "|")
}

// dbSvRouteSubagentPool is _subagent_pool_savings(share, days, tier,
// baseline_mix_available=avail) (its module memo is the build memo).
func dbSvRouteSubagentPool(c *dbcore.Ctx, share pyx.Num, days int64, tier string, avail bool) pyx.Dict {
	key := dbSvRoutePoolKey(days, share, tier, avail)
	return c.Memo("db_sv_route.subagent_pool:"+key, func() any {
		var out pyx.Dict
		if dbSvRouteCatch(func() { out = dbSvRouteSubagentPoolTry(c, key, share, days, tier, avail) },
			"sqlite", "os", "value", "type", "key", "overflow") {
			return dbSvRoutePoolZero()
		}
		return out
	}).(pyx.Dict)
}

func dbSvRouteSubagentPoolTry(c *dbcore.Ctx, key string, share pyx.Num, days int64, tier string, avail bool) pyx.Dict {
	now := dbcore.Epoch(c.Now())
	ttl := dbSvRoutePoolTTL
	if float64(days) > 31 {
		ttl = dbSvRoutePoolTTLLong
	}
	if side := dbSvRouteReadPoolSidecar(c, key, now, ttl); side != nil {
		return side
	}
	projects := filepath.Join(c.ClaudeDir, "projects")
	if !settings.SsStructExists(projects) {
		return dbSvRoutePoolZero()
	}
	cutoff := float64(now - float64(days*86400))
	entries, err := quality.ColListDir(projects)
	if err != nil {
		dbSvRouteThrow("os")
	}
	type cand struct {
		mtime float64
		path  string
		size  int64
	}
	var cands []cand
	for _, ent := range entries {
		dir := filepath.Join(projects, ent.Name())
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		for _, jf := range ledgerpkg.McScRGlobJSONL(dir) {
			st, err := os.Stat(jf)
			if err != nil {
				continue
			}
			if m := keepwarm.ColStatMtime(st); m >= cutoff {
				cands = append(cands, cand{m, jf, st.Size()})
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
	ledger := map[string]*collect.ColShare{}
	// The parses run ahead on a few goroutines (ledger/col_prefetch.go).
	var pre *ledgerpkg.ColPrefetch
	if ledgerpkg.ColPrefetchOK(env) {
		pre = ledgerpkg.StartColPrefetch(len(cands), ledgerpkg.ColPrefetchWorkers(),
			func(i int, step ledgerpkg.ColPrefetchStep) {
				path := cands[i].path
				if filepath.Base(filepath.Dir(path)) != "subagents" {
					if v, _ := store.ColClassifyJSONLIsSidechain(path, 200); v == nil || !*v {
						return
					}
				}
				if step(cands[i].size) {
					ledgerpkg.ColPrefetchSession(env, path)
				}
			})
	}
	defer pre.Stop()
	for i, cd := range cands {
		pre.Reached(i)
		if filepath.Base(filepath.Dir(cd.path)) != "subagents" {
			if v, _ := store.ColClassifyJSONLIsSidechain(cd.path, 200); v == nil || !*v {
				continue
			}
		}
		parsed := ledgerpkg.ColParseSessionShared(env, cd.path) // read only: ParsedNetOfLedger copies what it changes
		if len(parsed) == 0 || !pyx.PtQTruthy(pyx.DictGetOr(parsed, "is_sidechain", nil)) {
			continue
		}
		nSide++
		parsed = collect.ParsedNetOfLedger(parsed, ledger)
		slots.add(dbSvRouteDict(pyx.DictGetOr(parsed, "model_usage_breakdown", nil)))
	}
	if len(slots.keys) == 0 {
		payload := quality.JsonObjSet(dbSvRoutePoolZero(), "sessions", nSide)
		dbSvRouteWritePoolSidecar(c, key, payload, now)
		return payload
	}
	actual, cf, premium, byModel := slots.price(c, share, tier, avail)
	byOut := pyx.Dict{}
	for _, k := range byModel.keys {
		byOut = append(byOut, pyx.DictItem{K: k, V: pyx.RoundN(byModel.vals[k], 2).Value()})
	}
	payload := pyx.Dict{
		{K: "actual_usd", V: dbSvRouteR2(actual)},
		{K: "counterfactual_usd", V: dbSvRouteR2(cf)},
		{K: "transformation_usd", V: dbSvRouteR2(float64(cf - actual))},
		{K: "premium_delegation_usd", V: dbSvRouteR2(premium)},
		{K: "sessions", V: nSide},
		{K: "by_model", V: byOut},
	}
	dbSvRouteWritePoolSidecar(c, key, payload, now)
	return payload
}

// dbSvRouteReadPoolSidecar is _read_subagent_pool_sidecar(key, ttl) (nil for None).
func dbSvRouteReadPoolSidecar(c *dbcore.Ctx, key string, now, ttl float64) pyx.Dict {
	path := filepath.Join(c.SnapshotDir, "subagent_pool.json")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	v, ok := collect.TailReadJSON(path, "db_sv_route_pool_sidecar_json")
	if !ok {
		return nil
	}
	store, isDict := v.(pyx.Dict)
	if !isDict {
		return nil
	}
	entry, isDict := pyx.DictGetOr(store, key, nil).(pyx.Dict)
	if !isDict {
		return nil
	}
	ts, st := pyx.FloatAny(pyx.DictGetOr(entry, "_cached_ts", int64(0)))
	if st != pyx.FloatOK || !(float64(now-ts) < ttl) {
		return nil
	}
	out := pyx.Dict{}
	for _, kv := range entry {
		if !strings.HasPrefix(kv.K, "_") {
			out = append(out, kv)
		}
	}
	return out
}

// dbSvRouteWritePoolSidecar is _write_subagent_pool_sidecar(key, payload): merge, prune at
// the long TTL, atomic replace. Best-effort.
func dbSvRouteWritePoolSidecar(c *dbcore.Ctx, key string, payload pyx.Dict, now float64) {
	path := filepath.Join(c.SnapshotDir, "subagent_pool.json")
	store := pyx.Dict{}
	if v, ok := collect.TailReadJSON(path, "db_sv_route_pool_sidecar_json"); ok {
		if d, isDict := v.(pyx.Dict); isDict {
			store = d
		}
	}
	kept := pyx.Dict{}
	for _, kv := range store {
		e, isDict := kv.V.(pyx.Dict)
		if !isDict {
			continue
		}
		ts, st := pyx.FloatAny(pyx.DictGetOr(e, "_cached_ts", int64(0)))
		if st != pyx.FloatOK {
			return // float() raised inside the prune: except Exception: pass
		}
		if float64(now-ts) < dbSvRoutePoolTTLLong {
			kept = append(kept, kv)
		}
	}
	entry := quality.JsonObjSet(dbcore.Copy(payload).(pyx.Dict), "_cached_ts", now)
	kept = quality.JsonObjSet(kept, key, entry)
	if err := os.MkdirAll(c.SnapshotDir, 0o755); err != nil {
		return
	}
	_ = platform.WriteStringAtomic(path, pyx.Dumps(kept, true, false), 0o600)
}

// ---- _short_session_pool_savings ----------------------------------------------------------------

func dbSvRouteShortZero() pyx.Dict {
	return pyx.Dict{{K: "actual_usd", V: 0.0}, {K: "counterfactual_usd", V: 0.0}, {K: "sessions", V: int64(0)}}
}

// dbSvRouteShortPool is _short_session_pool_savings(cutoff, share, tier, avail).
func dbSvRouteShortPool(c *dbcore.Ctx, cutoff string, share pyx.Num, tier string, avail bool) (out pyx.Dict) {
	if dbSvRouteCatch(func() { out = dbSvRouteShortPoolTry(c, cutoff, share, tier, avail) },
		"sqlite", "os", "value", "type", "key", "zerodiv", "overflow") {
		return dbSvRouteShortZero()
	}
	return out
}

func dbSvRouteShortPoolTry(c *dbcore.Ctx, cutoff string, share pyx.Num, tier string, avail bool) pyx.Dict {
	if !settings.SsStructExists(c.TrendsDB) {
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
		slots.add(dbcore.PricingSafeJSONDict(r[0]))
	}
	n := dbSvRouteDistinct(rows, 1)
	if len(slots.keys) == 0 {
		return quality.JsonObjSet(dbSvRouteShortZero(), "sessions", n)
	}
	actual, cf, _, _ := slots.price(c, share, tier, avail)
	return pyx.Dict{{K: "actual_usd", V: dbSvRouteR2(actual)}, {K: "counterfactual_usd", V: dbSvRouteR2(cf)}, {K: "sessions", V: n}}
}

// ---- routing reprice -----------------------------------------------------------------------------

// dbSvRouteRepriceRatio is _routing_mix_reprice_ratio(model_routing).
func dbSvRouteRepriceRatio(r pyx.Dict) (ratio float64) {
	ratio = 1.0
	dbSvRouteCatch(func() {
		if !ledgerpkg.ColCtdJSONEqStr(pyx.DictGetOr(r, "evidence", nil), "estimated") {
			return
		}
		base := dbSvRouteFloat(pyx.DictGetOr(r, "standardized_baseline_cost_usd", nil))
		actual := dbSvRouteFloat(pyx.DictGetOr(r, "standardized_actual_cost_usd", nil))
		if base <= 0 || actual <= 0 {
			return
		}
		ratio = base / actual
	}, "*")
	return ratio
}

// dbSvRouteRepriceBasis is _routing_reprice_basis(model_routing).
func dbSvRouteRepriceBasis(r pyx.Dict) string {
	ev := pyx.DictGetOr(r, "evidence", nil)
	if ledgerpkg.ColCtdJSONEqStr(ev, "pending") {
		return "routing_pending"
	}
	if ledgerpkg.ColCtdJSONEqStr(ev, "estimated") {
		base, actual := 0.0, 0.0
		if dbSvRouteCatch(func() {
			base = dbSvRouteFloat(pyx.DictGetOr(r, "standardized_baseline_cost_usd", nil))
			actual = dbSvRouteFloat(pyx.DictGetOr(r, "standardized_actual_cost_usd", nil))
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

func dbSvRouteBAZero() pyx.Dict {
	return pyx.Dict{
		{K: "before_cost_per_session", V: 0.0}, {K: "after_cost_per_session", V: 0.0},
		{K: "savings_per_session", V: 0.0}, {K: "sessions_per_month", V: int64(0)},
		{K: "monthly_savings_usd", V: 0.0}, {K: "counterfactual_monthly_usd", V: 0.0},
		{K: "actual_monthly_usd", V: 0.0}, {K: "transformation_pct", V: 0.0},
		{K: "uncapped_monthly_savings_usd", V: 0.0},
		{K: "savings_capped", V: false}, {K: "savings_cap_note", V: nil},
		{K: "baseline_opus_share", V: 0.0}, {K: "before_opus", V: 0.0}, {K: "after_opus", V: 0.0},
		{K: "before_mix_label", V: ""}, {K: "after_mix_label", V: ""},
		{K: "before_tokens", V: int64(0)}, {K: "after_tokens", V: int64(0)}, {K: "before_sessions", V: int64(0)},
		{K: "after_sessions", V: int64(0)}, {K: "baseline_source", V: nil}, {K: "breakdown", V: []any{}},
		{K: "transformation_state", V: nil},
		{K: "breakdown_caveat", V: ""}, {K: "reason", V: nil}, {K: "evidence", V: "estimated"},
		{K: "verbosity_transformation_usd", V: 0.0}, {K: "verbosity_measured_usd", V: 0.0},
		{K: "compression_reprice_ratio", V: 1.0},
		{K: "compression_reprice_basis", V: nil},
		{K: "estimated_volume_transformation_usd", V: 0.0},
		{K: "estimated_volume_pools", V: pyx.Dict{}},
		{K: "short_session_transformation_usd", V: 0.0},
		{K: "short_session_actual_usd", V: 0.0},
		{K: "short_session_counterfactual_usd", V: 0.0},
		{K: "short_session_count", V: int64(0)},
	}
}

// dbSvRouteWith is {**base, k: v, ...}.
func dbSvRouteWith(base pyx.Dict, kvs ...pyx.DictItem) pyx.Dict {
	out := dbcore.Copy(base).(pyx.Dict)
	for _, kv := range kvs {
		out = quality.JsonObjSet(out, kv.K, kv.V)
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
func dbSvRouteBeforeAfter(c *dbcore.Ctx, days int64, since string, pools, routing pyx.Dict) (out pyx.Dict) {
	if dbSvRouteCatch(func() { out = dbSvRouteBATry(c, days, since, pools, routing) },
		"sqlite", "os", "value", "type", "key", "zerodiv", "overflow") {
		return dbSvRouteBAZero()
	}
	return out
}

func dbSvRouteBATry(c *dbcore.Ctx, days int64, since string, pools, routing pyx.Dict) pyx.Dict {
	zero := dbSvRouteBAZero()
	if !settings.SsStructExists(c.TrendsDB) {
		return zero
	}
	baseline := dbSvRouteBaselineState(c)
	if baseline == nil || !pyx.PtQTruthy(pyx.DictGetOr(baseline, "typical_session", nil)) {
		return dbSvRouteWith(zero, pyx.DictItem{K: "reason", V: "insufficient_history"},
			pyx.DictItem{K: "baseline_building", V: dbSvRouteProgress(c)})
	}
	ts, isDict := pyx.DictGetOr(baseline, "typical_session", nil).(pyx.Dict)
	if !isDict {
		dbSvRouteThrow("attribute")
	}
	bfi := dbSvRouteFloat(pyx.DictGetOr(ts, "fresh_input", int64(0)))
	bcw := dbSvRouteFloat(pyx.DictGetOr(ts, "cache_write", int64(0)))
	bcr := dbSvRouteFloat(pyx.DictGetOr(ts, "cache_read", int64(0)))
	bout := dbSvRouteFloat(pyx.DictGetOr(ts, "output", int64(0)))
	frozenOpus := dbSvRouteFloat(pyx.DictGetOr(baseline, "opus_share", int64(0)))
	baselineSource := pyx.DictGetOr(baseline, "opus_share_source", nil)
	if !pyx.PtQTruthy(baselineSource) {
		baselineSource = "robust_earliest"
	}
	bn := dbSvRouteInt(pyx.DictGetOr(dbSvRouteDict(pyx.DictGetOr(baseline, "window", nil)), "sessions_used", int64(0)))
	cutoff := dbSvCoreCutoffDate(c, days)
	after := dbSvRouteMixFromRows(c, cutoff)
	var before pyx.Dict
	switch ms := pyx.DictGetOr(baseline, "model_shares", nil); {
	case pyx.PtQTruthy(ms):
		d, ok := ms.(pyx.Dict)
		if !ok {
			pyx.Fail("db_sv_route_model_shares_type") // dict(<non-dict>) is not reproduced
		}
		before = dbcore.Copy(d).(pyx.Dict)
	case frozenOpus > 0:
		before = pyx.Dict{{K: "opus", V: frozenOpus}, {K: "sonnet", V: dbSvRouteR4(float64(1.0 - frozenOpus))}}
	default:
		before = dbcore.Copy(after).(pyx.Dict)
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
	wp := dbSvRouteWeightPool(c, cutoff, days, nil)
	if recentN < dbSvRouteIntEnv(c, "TOKEN_OPTIMIZER_AFTER_MIN_SESSIONS", 10) && wp == nil {
		return dbSvRouteWith(zero, pyx.DictItem{K: "before_sessions", V: bn}, pyx.DictItem{K: "reason", V: "no_recent_sessions"},
			pyx.DictItem{K: "baseline_building", V: dbSvRouteProgress(c)})
	}
	F, CR, CW := 0.0, 0.0, 0.0
	for _, r := range allHit {
		v := dbcore.PricingSessionTokenVector(r)
		F = float64(F + v[0])
		CW = float64(CW + v[1])
		CR = float64(CR + v[2])
	}
	totalIn := float64(float64(F+CR) + CW)
	if totalIn <= 0 && wp == nil {
		return dbSvRouteWith(zero, pyx.DictItem{K: "before_sessions", V: bn}, pyx.DictItem{K: "after_sessions", V: recentN},
			pyx.DictItem{K: "reason", V: "no_recent_sessions"})
	}
	curPool := float64(F + CR)
	curHit := 0.0
	if curPool > 0 {
		curHit = CR / curPool
	}
	if !dbSvRouteAnyPositive(after) {
		after = dbSvRouteMixFromRows(c, cutoff)
		if !dbSvRouteAnyPositive(after) && wp == nil {
			return dbSvRouteWith(zero, pyx.DictItem{K: "before_sessions", V: bn}, pyx.DictItem{K: "after_sessions", V: recentN},
				pyx.DictItem{K: "reason", V: "no_mix"})
		}
		if !(frozenOpus > 0) && !dbSvRouteFloorConsented(c) {
			before = dbcore.Copy(after).(pyx.Dict)
		}
	}
	afterOpus := dbSvRouteFamilyShare(after, "opus")
	if dbSvRouteSharesEq(before, after) {
		baselineOpus = afterOpus
	} else {
		baselineOpus = dbSvRouteFamilyShare(before, "opus")
	}
	tier := dbcore.PricingTier(c)
	avail := frozenOpus > 0 || dbSvRouteFloorConsented(c)

	sub := dbSvRouteSubagentPool(c, baselineOpus, days, tier, avail)
	subWA := dbSvRouteFloat(pyx.DictGetOr(sub, "actual_usd", 0.0))
	subWCF := dbSvRouteFloat(pyx.DictGetOr(sub, "counterfactual_usd", 0.0))
	subSessions := dbSvRouteInt(pyx.DictGetOr(sub, "sessions", int64(0)))

	short := dbSvRouteShortPool(c, cutoff, baselineOpus, tier, avail)
	shortA := dbSvRouteFloat(pyx.DictGetOr(short, "actual_usd", 0.0))
	shortCF := dbSvRouteFloat(pyx.DictGetOr(short, "counterfactual_usd", 0.0))
	shortDelta := float64(shortCF - shortA)
	shortN := dbSvRouteInt(pyx.DictGetOr(short, "sessions", int64(0)))

	price := func(fi, cr, out float64, shares pyx.Dict) float64 {
		return dbSvRouteCostPerSession(c, fi, 0.0, cr, out, shares, tier)
	}
	cwCost := func(shares pyx.Dict) float64 {
		cwTok := max(0, dbSvRouteIntOf(bcw))
		return dbSvRouteMixCost(c, shares, tier, func(m string) float64 {
			return dbcore.PricingModelCost(c, m, 0, 0, 0, cwTok, tier, nil, nil, false)
		})
	}
	tPool := float64(bfi + bcr)
	oldCps := float64(price(bfi, bcr, bout, before) + cwCost(before))
	curCRs := float64(curHit * tPool)
	curFs := float64(tPool - curCRs)
	nowCps := float64(price(curFs, curCRs, bout, after) + cwCost(after))
	if !(dbSvRouteFinite(oldCps) && dbSvRouteFinite(nowCps) && oldCps > 0 && nowCps > 0) {
		if wp == nil {
			return dbSvRouteWith(zero, pyx.DictItem{K: "before_sessions", V: bn}, pyx.DictItem{K: "after_sessions", V: recentN},
				pyx.DictItem{K: "reason", V: "insufficient_history"})
		}
		oldCps, nowCps = 0.0, 0.0 // the pool supersedes the frozen-anchor arms
	}
	actualMonthly := float64(nowCps * float64(recentN))
	cfMonthly := float64(oldCps * float64(recentN))

	comp := dbSvCoreSavingsSummary(c, days, since).Out
	compMeasured := dbSvRouteFloat(pyx.DictGetOr(comp, "total_cost_usd", 0.0))
	reprice := dbSvRouteRepriceRatio(routing)
	repriceBasis := dbSvRouteRepriceBasis(routing)
	compAddback := pyx.MaxN(pyx.Fl(0.0), pyx.Fl(float64(compMeasured*reprice))).F

	evPools := pyx.Dict{}
	var evTerms []pyx.Num
	for _, pl := range dbSvRoutePoolLabels {
		cur := dbSvRouteFloat(pyx.DictGetOr(dbSvRouteDict(pyx.DictGetOr(pools, pl.key, nil)), "cost_saved_usd", 0.0))
		delta := float64(cur * reprice)
		t := dbSvRouteR2(delta)
		evPools = append(evPools, pyx.DictItem{K: pl.key, V: pyx.Dict{
			{K: "label", V: pl.label}, {K: "actual_usd", V: 0.0},
			{K: "counterfactual_usd", V: t}, {K: "transformation_usd", V: t},
			{K: "current_mix_usd", V: dbSvRouteR4(cur)},
		}})
		evTerms = append(evTerms, pyx.Fl(t))
	}
	evAddback := pyx.SumN(evTerms...).F

	// Verbosity steer: no measured credit (vs_measured = 0.0), so the add-back is
	// max(0.0, 0.0 * ratio) = 0.0 whatever the output-rate ratio is.
	_ = price(0.0, 0.0, 1_000_000.0, after)
	_ = price(0.0, 0.0, 1_000_000.0, before)
	verbosityAddback := 0.0

	mainT := float64(cfMonthly - actualMonthly)
	subActual, subCF := subWA, subWCF
	subDelta := float64(subCF - subActual)
	subWindowDelta := subDelta
	premiumDeleg := dbSvRouteFloat(pyx.DictGetOr(sub, "premium_delegation_usd", 0.0))
	if wp != nil {
		// The session-weight pool supersedes every other transformation pool.
		mainT, actualMonthly, cfMonthly = wp.Transformation, wp.actual, wp.cf
		subActual, subCF, subDelta = 0.0, 0.0, 0.0
		shortA, shortCF, shortDelta = 0.0, 0.0, 0.0
		compAddback, verbosityAddback, evAddback = 0.0, 0.0, 0.0
		for i := range evPools {
			p := evPools[i].V.(pyx.Dict)
			p = quality.JsonObjSet(p, "superseded_by", "session_weight")
			evPools[i].V = quality.JsonObjSet(p, "transformation_usd", 0.0)
		}
	}
	combinedActual := float64(float64(actualMonthly+subActual) + shortA)
	combinedCF := float64(float64(float64(float64(float64(cfMonthly+subCF)+shortCF)+compAddback)+verbosityAddback) + evAddback)
	net := float64(combinedCF - combinedActual)
	provenance := dbSvRouteTransformation(c, baseline, wp)
	beforeLabel, afterLabel := dbcore.PricingMixLabel(before), dbcore.PricingMixLabel(after)
	tokens := pyx.TruncInt(float64(float64(tPool+bcw) + bout))
	beforeHit := 0.0
	if den := float64(float64(bfi+bcw) + bcr); den > 0 {
		beforeHit = bcr / den
	}
	afterHit := 0.0
	if den := float64(float64(F+CW) + CR); den > 0 {
		afterHit = CR / den
	}
	opusR := pyx.RoundN(baselineOpus, 4).Value()
	afterOpusR := pyx.RoundN(afterOpus, 4).Value()
	// The per-session keys: the pool's arms when it drove the headline.
	sessionsOut, beforeTok, afterTok := recentN, tokens, tokens
	beforeCps, afterCps := oldCps, nowCps
	var poolPayload any
	if wp != nil {
		sessionsOut = dbSvRouteTrunc(wp.nN)
		beforeTok, afterTok = pyx.TruncInt(wp.beforeTPS), pyx.TruncInt(wp.nTPS)
		beforeCps, afterCps = wp.beforeCPS, wp.nowCPS
		poolPayload = wp.payload()
	}
	disclosures := dbSvRouteMethodDisclosures(wp, subWA, subWCF, subWindowDelta)

	notHeadlined := dbSvRouteWith(zero,
		pyx.DictItem{K: "before_sessions", V: bn}, pyx.DictItem{K: "after_sessions", V: recentN},
		pyx.DictItem{K: "actual_monthly_usd", V: dbSvRouteR2(combinedActual)},
		pyx.DictItem{K: "counterfactual_monthly_usd", V: dbSvRouteR2(combinedCF)},
		pyx.DictItem{K: "main_actual_monthly_usd", V: dbSvRouteR2(actualMonthly)},
		pyx.DictItem{K: "main_counterfactual_monthly_usd", V: dbSvRouteR2(cfMonthly)},
		pyx.DictItem{K: "main_transformation_usd", V: dbSvRouteR2(mainT)},
		pyx.DictItem{K: "subagent_transformation_usd", V: dbSvRouteR2(subDelta)},
		pyx.DictItem{K: "premium_delegation_cost_usd", V: dbSvRouteR2(premiumDeleg)},
		pyx.DictItem{K: "compression_transformation_usd", V: 0.0},
		pyx.DictItem{K: "compression_measured_usd", V: dbSvRouteR2(compMeasured)},
		pyx.DictItem{K: "compression_reprice_ratio", V: dbSvRouteR4(reprice)},
		pyx.DictItem{K: "compression_reprice_basis", V: repriceBasis},
		pyx.DictItem{K: "estimated_volume_transformation_usd", V: 0.0},
		pyx.DictItem{K: "estimated_volume_pools", V: evPools},
		pyx.DictItem{K: "verbosity_transformation_usd", V: 0.0},
		pyx.DictItem{K: "verbosity_measured_usd", V: dbSvRouteR2(0.0)},
		pyx.DictItem{K: "short_session_transformation_usd", V: dbSvRouteR2(shortDelta)},
		pyx.DictItem{K: "short_session_actual_usd", V: dbSvRouteR2(shortA)},
		pyx.DictItem{K: "short_session_counterfactual_usd", V: dbSvRouteR2(shortCF)},
		pyx.DictItem{K: "short_session_count", V: shortN},
		pyx.DictItem{K: "subagent_actual_usd", V: dbSvRouteR2(subActual)},
		pyx.DictItem{K: "subagent_counterfactual_usd", V: dbSvRouteR2(subCF)},
		pyx.DictItem{K: "subagent_sessions", V: subSessions},
		pyx.DictItem{K: "subagent_window_actual_usd", V: dbSvRouteR2(subWA)},
		pyx.DictItem{K: "subagent_window_counterfactual_usd", V: dbSvRouteR2(subWCF)},
		pyx.DictItem{K: "baseline_opus_share", V: opusR},
		pyx.DictItem{K: "before_opus", V: opusR},
		pyx.DictItem{K: "after_opus", V: afterOpusR},
		pyx.DictItem{K: "before_mix_label", V: beforeLabel},
		pyx.DictItem{K: "after_mix_label", V: afterLabel},
		pyx.DictItem{K: "sessions_per_month", V: sessionsOut},
		pyx.DictItem{K: "before_tokens", V: beforeTok},
		pyx.DictItem{K: "after_tokens", V: afterTok},
		pyx.DictItem{K: "baseline_source", V: baselineSource}, pyx.DictItem{K: "baseline_provenance", V: provenance},
		pyx.DictItem{K: "before_cost_per_session", V: dbSvRouteR4(beforeCps)},
		pyx.DictItem{K: "after_cost_per_session", V: dbSvRouteR4(afterCps)},
		pyx.DictItem{K: "savings_per_session", V: dbSvRouteR4(float64(beforeCps - afterCps))},
		pyx.DictItem{K: "before_cache_hit", V: dbSvRouteR4(beforeHit)},
		pyx.DictItem{K: "after_cache_hit", V: dbSvRouteR4(afterHit)},
		pyx.DictItem{K: "before_opus_label", V: beforeLabel},
		pyx.DictItem{K: "session_weight_pool", V: poolPayload},
	)
	for _, kv := range disclosures {
		notHeadlined = quality.JsonObjSet(notHeadlined, kv.K, kv.V)
	}
	if wp != nil && wp.flat(combinedCF) {
		return dbSvRouteWith(notHeadlined,
			pyx.DictItem{K: "transformation_state", V: "flat"},
			pyx.DictItem{K: "reason", V: "flat"})
	}
	// No direction (saving or regression) without two covered units of work that
	// agree. Decided before net_negative, so units pointing in opposite directions
	// read as "can't tell yet", never as a regression. Without a work-unit pool, or
	// without a covered second unit, nothing was compared.
	if state := DbSvRouteVerdictState(wp); state != "" {
		return dbSvRouteWith(notHeadlined,
			pyx.DictItem{K: "transformation_state", V: state},
			pyx.DictItem{K: "reason", V: state})
	}
	if net < 0.01 {
		return dbSvRouteWith(notHeadlined,
			pyx.DictItem{K: "net_shortfall_usd", V: dbSvRouteR2(net)},
			pyx.DictItem{K: "transformation_state", V: "net_negative"},
			pyx.DictItem{K: "reason", V: "net_negative"})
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
	var levers []lever
	if wp != nil {
		unitLabel := "message"
		if wp.Unit == "api_call" {
			unitLabel = "API call"
		}
		levers = []lever{{"session_weight", "Lighter work (fewer tokens per " + unitLabel + ")",
			"Heavier work (more tokens per " + unitLabel + ")", mainT}}
	} else {
		levers = []lever{
			{"routing", "Smarter model routing (lighter mix)", "Model mix shifted to costlier models (added cost)", sRoute},
			{"context_rereads", "Lighter sessions (better cache reuse)", "Heavier context re-reads (added cost)", sCache},
			{"subagent_routing", "Cheaper subagents (lighter models)", "Costlier subagents (premium models)", subDelta},
			{"short_sessions", "Quick one-shot sessions (lighter mix)", "Quick one-shot sessions (costlier mix)", shortDelta},
		}
	}
	levers = append(levers,
		lever{"context_compression", "Lighter context (fewer re-reads, metered)", "Lighter context (fewer re-reads, metered)", compAddback},
		lever{"verbosity_steer", "Lean output nudges (less output, estimated)", "Verbosity nudges (less output, estimated)", verbosityAddback})
	if wp == nil {
		for i, pl := range dbSvRoutePoolLabels {
			levers = append(levers, lever{pl.key, pl.label, pl.label, evTerms[i].F})
		}
	}
	type entry struct {
		abs float64
		obj pyx.Dict
	}
	entries := make([]entry, len(levers))
	for i, l := range levers {
		label := l.neg
		if l.d >= 0 {
			label = l.pos
		}
		r := dbSvRouteR2(l.d)
		entries[i] = entry{math.Abs(r), pyx.Dict{{K: "key", V: l.key}, {K: "waterfall_index", V: int64(i)},
			{K: "label", V: label}, {K: "monthly_usd", V: r}}}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].abs > entries[j].abs })
	breakdown := make([]any, len(entries))
	for i, e := range entries {
		breakdown[i] = e.obj
	}
	about := ""
	if wp == nil && pyx.GT(baselineOpus, pyx.I(0)) {
		about = "about " + strconv.FormatInt(pyx.Round0(pyx.MulN(pyx.I(100), baselineOpus)), 10) + "% Opus, "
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
	if wp != nil {
		caveat = dbSvRouteWeightPoolCaveat(wp.anchorMonth, provenance, wp.Unit)
	}
	beforeSessions, afterSessions := bn, recentN
	if wp != nil {
		beforeSessions, afterSessions = dbSvRouteTrunc(wp.bN), dbSvRouteTrunc(wp.nN)
	}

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
	out := pyx.Dict{
		{K: "before_cost_per_session", V: dbSvRouteR4(beforeCps)},
		{K: "after_cost_per_session", V: dbSvRouteR4(afterCps)},
		{K: "savings_per_session", V: dbSvRouteR4(float64(beforeCps - afterCps))},
		{K: "before_cache_hit", V: dbSvRouteR4(beforeHit)},
		{K: "after_cache_hit", V: dbSvRouteR4(afterHit)},
		{K: "sessions_per_month", V: sessionsOut},
		{K: "monthly_savings_usd", V: dbSvRouteR2(transformation)},
		{K: "uncapped_monthly_savings_usd", V: dbSvRouteR2(uncapped)},
		{K: "savings_capped", V: capped},
		{K: "savings_cap_note", V: capNote},
		{K: "main_transformation_usd", V: dbSvRouteR2(mainT)},
		{K: "subagent_transformation_usd", V: dbSvRouteR2(subDelta)},
		{K: "premium_delegation_cost_usd", V: dbSvRouteR2(premiumDeleg)},
		{K: "compression_transformation_usd", V: dbSvRouteR2(compAddback)},
		{K: "compression_measured_usd", V: dbSvRouteR2(compMeasured)},
		{K: "compression_reprice_ratio", V: dbSvRouteR4(reprice)},
		{K: "compression_reprice_basis", V: repriceBasis},
		{K: "estimated_volume_transformation_usd", V: dbSvRouteR2(evAddback)},
		{K: "estimated_volume_pools", V: evPools},
		{K: "verbosity_transformation_usd", V: dbSvRouteR2(verbosityAddback)},
		{K: "verbosity_measured_usd", V: dbSvRouteR2(0.0)},
		{K: "short_session_transformation_usd", V: dbSvRouteR2(shortDelta)},
		{K: "short_session_actual_usd", V: dbSvRouteR2(shortA)},
		{K: "short_session_counterfactual_usd", V: dbSvRouteR2(shortCF)},
		{K: "short_session_count", V: shortN},
		{K: "counterfactual_monthly_usd", V: dbSvRouteR2(combinedCF)},
		{K: "actual_monthly_usd", V: dbSvRouteR2(combinedActual)},
		{K: "main_counterfactual_monthly_usd", V: dbSvRouteR2(cfMonthly)},
		{K: "main_actual_monthly_usd", V: dbSvRouteR2(actualMonthly)},
		{K: "subagent_counterfactual_usd", V: dbSvRouteR2(subCF)},
		{K: "subagent_actual_usd", V: dbSvRouteR2(subActual)},
		{K: "subagent_sessions", V: subSessions},
		{K: "subagent_window_actual_usd", V: dbSvRouteR2(subWA)},
		{K: "subagent_window_counterfactual_usd", V: dbSvRouteR2(subWCF)},
		{K: "subagent_by_model", V: pyx.DictGetOr(sub, "by_model", pyx.Dict{})},
		{K: "transformation_pct", V: dbSvRouteR4(pct)},
		{K: "transformation_state", V: "ok"},
		{K: "reason", V: nil},
		{K: "session_weight_pool", V: poolPayload},
	}
	out = append(out, disclosures...)
	return append(out, pyx.Dict{
		{K: "capacity_neutral_monthly_usd", V: nil},
		{K: "baseline_opus_share", V: opusR},
		{K: "before_opus", V: opusR},
		{K: "after_opus", V: afterOpusR},
		{K: "before_mix_label", V: beforeLabel},
		{K: "after_mix_label", V: afterLabel},
		{K: "before_tokens", V: beforeTok},
		{K: "after_tokens", V: afterTok},
		{K: "before_sessions", V: beforeSessions},
		{K: "after_sessions", V: afterSessions},
		{K: "baseline_source", V: baselineSource}, {K: "baseline_provenance", V: provenance},
		{K: "breakdown", V: breakdown},
		{K: "breakdown_caveat", V: caveat},
		{K: "evidence", V: "estimated"},
	}...)
}

// dbSvRouteMoney is f"{x:,.2f}".
func dbSvRouteMoney(f float64) string {
	if !dbSvRouteFinite(f) {
		pyx.Fail("db_sv_route_money_non_finite")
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

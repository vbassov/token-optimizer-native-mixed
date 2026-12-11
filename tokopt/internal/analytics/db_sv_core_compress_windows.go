//go:build windows

package analytics

// db_sv_core_compress_windows.go: trends._get_compression_summary with its _compression_*
// helpers, and savings._merge_v5_compression / _logged_oneshot_pricing (see
// db_sv_core_windows.go).

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// DbSvCoreCompressionSummary is trends._get_compression_summary(days, since), memoized per build.
func DbSvCoreCompressionSummary(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	defer dbcore.DbGuard(dbcore.DbSvCoreGuard)
	key := "db_sv_core.compression:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvCoreCompressionCompute(c, days, since) }).(pyx.JsonObj)
}

// dbSvCoreTerm is one (share, input_rate) term of a session's model mix.
type dbSvCoreTerm struct{ share, rate float64 }

type dbSvCoreFeat struct {
	events, orig, comp, saved int64
	avg, quality, verified    float64
	cost, credit, debit       pyx.Num
}

func dbSvCoreCompressionCompute(c *dbcore.DbCtx, days int64, since string) pyx.JsonObj {
	zero := pyx.JsonObj{{K: "total_events", V: int64(0)}, {K: "total_tokens_saved", V: int64(0)}, {K: "by_feature", V: pyx.JsonObj{}}, {K: "period_days", V: days}}
	db := dbSvCoreDB(c)
	cutoff := since
	if cutoff == "" {
		cutoff = DbSvCoreCutoffISO(c, days)
	}
	var rows [][]any
	var rates map[string][]dbSvCoreTerm
	if dbSvCoreTry(func() {
		res, err := db.Query("SELECT feature, COUNT(*) as cnt, "+
			"SUM(original_tokens) as orig, SUM(compressed_tokens) as comp, "+
			"AVG(compression_ratio) as avg_ratio, "+
			"SUM(CASE WHEN quality_preserved = 1 THEN 1 ELSE 0 END) as quality_ok, "+
			"SUM(CASE WHEN verified = 1 THEN 1 ELSE 0 END) as verified_cnt, "+
			"model, session_uuid, session_id, "+
			"SUM(CASE WHEN original_tokens > compressed_tokens "+
			"    THEN original_tokens - compressed_tokens ELSE 0 END) as gross_credit, "+
			"SUM(CASE WHEN compressed_tokens > original_tokens "+
			"    THEN compressed_tokens - original_tokens ELSE 0 END) as gross_debit "+
			"FROM "+store.ColCountedTable(db, "compression_events")+" WHERE timestamp >= ? "+
			"AND feature != 'quality_nudge' AND (tier IS NULL OR tier = 'measured') "+
			"GROUP BY feature, model, session_uuid, session_id ORDER BY orig DESC", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		rows = res
		var uuids []any
		for _, r := range rows {
			if !dbSvCoreKnownModel(c, r[7]) {
				uuids = append(uuids, r[8])
			}
		}
		rates = dbSvCoreSessionRates(c, db, uuids)
	}) {
		return zero
	}

	byFeature := map[string]*dbSvCoreFeat{}
	var order []string
	var totOrig, totComp, totEvents int64
	for _, r := range rows {
		feature, ok := dbcore.DbPricingSQLText(r[0], "compression_feature")
		if !ok {
			pyx.PtQFail("db_sv_core_compression_feature_null")
		}
		cnt := dbSvCoreSQLIntOr0(r[1])
		orig := dbSvCoreSQLIntOr0(r[2])
		comp := dbSvCoreSQLIntOr0(r[3])
		qok := dbSvCoreSQLIntOr0(r[5])
		ver := dbSvCoreSQLIntOr0(r[6])
		rate, share := dbSvCoreRateCoverage(c, r[7], r[8], rates)
		saved := pyx.SubN(pyx.I(orig), pyx.I(comp)).I
		cost := pyx.Fl(0.0)
		if feature != "mod_clean" && feature != "mod_clean_first" {
			cost = pyx.RoundN(pyx.DivN(pyx.MulN(pyx.I(saved), rate), pyx.I(1_000_000)), 6)
		}
		uncovered := pyx.MaxN(pyx.Fl(0.0), pyx.SubN(pyx.Fl(1.0), share))
		credit := pyx.MulN(pyx.I(dbSvCoreSQLIntOr0(r[10])), uncovered)
		debit := pyx.MulN(pyx.I(dbSvCoreSQLIntOr0(r[11])), uncovered)

		if e, in := byFeature[feature]; in {
			e.events = pyx.AddN(pyx.I(e.events), pyx.I(cnt)).I
			e.orig = pyx.AddN(pyx.I(e.orig), pyx.I(orig)).I
			e.comp = pyx.AddN(pyx.I(e.comp), pyx.I(comp)).I
			e.saved = pyx.AddN(pyx.I(e.saved), pyx.I(saved)).I
			e.cost = pyx.RoundN(pyx.AddN(e.cost, cost), 6)
			e.credit = pyx.AddN(e.credit, credit)
			e.debit = pyx.AddN(e.debit, debit)
			q := pyx.AddN(pyx.MulN(pyx.Fl(e.quality), pyx.I(e.events-cnt)), pyx.MulN(pyx.I(100), pyx.I(qok)))
			e.quality = pyx.RoundN(pyx.DivN(q, pyx.I(max(e.events, 1))), 1).F
		} else {
			avg := 0.0
			switch x := r[4].(type) {
			case nil:
			case float64:
				avg = pyx.RoundN(pyx.Fl(x), 4).F
				if x == 0 {
					avg = 0.0 // `avg_ratio or 0.0`
				}
			default:
				pyx.PtQFail("db_sv_core_compression_avg_type")
			}
			byFeature[feature] = &dbSvCoreFeat{
				events: cnt, orig: orig, comp: comp, saved: saved, avg: avg,
				cost: cost, credit: credit, debit: debit,
				quality:  pyx.RoundN(pyx.DivN(pyx.MulN(pyx.I(100), pyx.I(qok)), pyx.I(max(cnt, 1))), 1).F,
				verified: pyx.RoundN(pyx.DivN(pyx.MulN(pyx.I(100), pyx.I(ver)), pyx.I(max(cnt, 1))), 1).F,
			}
			order = append(order, feature)
		}
		totOrig = pyx.AddN(pyx.I(totOrig), pyx.I(orig)).I
		totComp = pyx.AddN(pyx.I(totComp), pyx.I(comp)).I
		totEvents = pyx.AddN(pyx.I(totEvents), pyx.I(cnt)).I
	}

	overall := pyx.RoundN(pyx.SubN(pyx.Fl(1.0), pyx.DivN(pyx.I(totComp), pyx.I(max(totOrig, 1)))), 4).F
	out := pyx.JsonObj{}
	var unpriced, credits, debits int64
	for _, f := range order {
		e := byFeature[f]
		cr, dr := pyx.Round0(e.credit), pyx.Round0(e.debit)
		up := pyx.AddN(pyx.I(cr), pyx.I(dr)).I
		unpriced = pyx.AddN(pyx.I(unpriced), pyx.I(up)).I
		credits = pyx.AddN(pyx.I(credits), pyx.I(cr)).I
		debits = pyx.AddN(pyx.I(debits), pyx.I(dr)).I
		out = append(out, pyx.JsonKV{K: f, V: pyx.JsonObj{
			{K: "events", V: e.events}, {K: "original_tokens", V: e.orig}, {K: "compressed_tokens", V: e.comp},
			{K: "avg_ratio", V: e.avg}, {K: "tokens_saved", V: e.saved}, {K: "cost_saved_usd", V: e.cost.Value()},
			{K: "unpriced_credit_tokens", V: cr}, {K: "unpriced_debit_tokens", V: dr},
			{K: "quality_preserved_pct", V: e.quality}, {K: "verified_pct", V: e.verified},
			{K: "unpriced_tokens", V: up},
		}})
	}
	return pyx.JsonObj{
		{K: "total_events", V: totEvents},
		{K: "total_original_tokens", V: totOrig},
		{K: "total_compressed_tokens", V: totComp},
		{K: "total_tokens_saved", V: pyx.SubN(pyx.I(totOrig), pyx.I(totComp)).I},
		{K: "unpriced_tokens", V: unpriced},
		{K: "unpriced_credit_tokens", V: credits},
		{K: "unpriced_debit_tokens", V: debits},
		{K: "overall_ratio", V: overall},
		{K: "by_feature", V: out},
		{K: "period_days", V: days},
	}
}

// dbSvCoreSQLIntOr0 is `v or 0` for an INTEGER aggregate (a REAL one is handed off).
func dbSvCoreSQLIntOr0(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case int64:
		return x
	}
	pyx.PtQFail("db_sv_core_compression_tokens_not_int")
	return 0
}

// dbSvCoreKnownModel mirrors trends._compression_known_model(model): a priced model id
// whose generation (when it names one) has its own card in the configured tier.
func dbSvCoreKnownModel(c *dbcore.DbCtx, model any) bool {
	m, isStr := model.(string)
	if !isStr || !dbcore.DbPricingIsPriced(c, m, "") {
		return false
	}
	low := prices.ColPyLower(m)
	var family, major, minor string
	var hasMinor bool
	if g := pyx.ReSearch(prices.ColLegacyIDRe(), low); g != nil {
		major, _ = pyx.PtQGroup(g, 1)
		minor, hasMinor = pyx.PtQGroup(g, 2)
		family, _ = pyx.PtQGroup(g, 3)
		if major == "3" && family == "sonnet" && (!hasMinor || minor == "5" || minor == "7") {
			return true
		}
	} else if g := pyx.ReSearch(prices.ColGenerationRe(), low); g != nil {
		family, _ = pyx.PtQGroup(g, 1)
		major, _ = pyx.PtQGroup(g, 2)
		minor, hasMinor = pyx.PtQGroup(g, 3)
	} else {
		return true
	}
	if family == "mythos" {
		family = "fable"
	}
	key := family + "_" + major
	if hasMinor && minor != "" {
		key += "_" + minor
	}
	_, ok := dbcore.DbPricingTierData(c, "").Models[key]
	return ok
}

// dbSvCoreInputRate is _get_model_cost(model, 1, 0) * 1_000_000.
func dbSvCoreInputRate(c *dbcore.DbCtx, model string) float64 {
	return float64(dbcore.DbPricingModelCost(c, model, 1, 0, 0, 0, "", nil, nil, false) * 1_000_000)
}

// dbSvCoreRateCoverage mirrors trends._compression_rate_coverage: the known input price and
// the priced share of the row's tokens.
func dbSvCoreRateCoverage(c *dbcore.DbCtx, model, sessionUUID any, rates map[string][]dbSvCoreTerm) (pyx.Num, pyx.Num) {
	if dbSvCoreKnownModel(c, model) {
		return pyx.Fl(dbSvCoreInputRate(c, model.(string))), pyx.Fl(1.0)
	}
	var terms []dbSvCoreTerm
	if s, ok := sessionUUID.(string); ok {
		terms = rates[s]
	}
	prods := make([]pyx.Num, len(terms))
	shares := make([]pyx.Num, len(terms))
	for i, t := range terms {
		prods[i] = pyx.Fl(float64(t.share * t.rate))
		shares[i] = pyx.Fl(t.share)
	}
	return pyx.SumN(prods...), pyx.MinN(pyx.Fl(1.0), pyx.SumN(shares...))
}

// dbSvCoreSessionRates mirrors trends._compression_session_rates(conn, session_uuids): each
// session's known input rates, weighted by its own model mix ({} on a sqlite3 error).
func dbSvCoreSessionRates(c *dbcore.DbCtx, db *platform.SqlDB, uuids []any) map[string][]dbSvCoreTerm {
	out := map[string][]dbSvCoreTerm{}
	seen := map[string]bool{}
	var ids []string
	for _, u := range uuids {
		if !dbcore.DbPricingSQLTruthy(u) {
			continue
		}
		s, isStr := u.(string)
		if !isStr {
			pyx.PtQFail("db_sv_core_compression_session_uuid_type")
		}
		if !seen[s] {
			seen[s] = true
			ids = append(ids, s)
		}
	}
	if len(ids) == 0 {
		return out
	}
	// A uuid's rows all fall in one chunk, so the chunking order (a set's in Python) does
	// not change the result.
	sort.Strings(ids)
	if dbSvCoreTry(func() {
		cols, err := dbcore.DbPricingColumns(db, "session_log")
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		pick := func(col string) string {
			if cols[col] {
				return col
			}
			return "NULL"
		}
		if !cols["session_uuid"] {
			return
		}
		for i := 0; i < len(ids); i += 500 {
			chunk := ids[i:min(i+500, len(ids))]
			args := make([]any, len(chunk))
			for j, s := range chunk {
				args[j] = s
			}
			marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			rows, err := db.Query("SELECT session_uuid, "+pick("model_usage_breakdown_json")+", "+
				pick("model_usage_json")+", "+pick("all_model_usage_json")+" FROM session_log "+
				"WHERE session_uuid IN ("+marks+") ORDER BY id", args...)
			if err != nil {
				dbSvCoreThrow("sqlite3.Error")
			}
			for _, r := range rows {
				terms := dbSvCoreMixInputTerms(c, r[1], r[2], r[3])
				if len(terms) == 0 {
					continue
				}
				uuid, isStr := r[0].(string)
				if !isStr {
					pyx.PtQFail("db_sv_core_session_log_uuid_type")
				}
				out[uuid] = terms
			}
		}
	}) {
		return map[string][]dbSvCoreTerm{}
	}
	return out
}

// dbSvCoreMixInputTerms mirrors trends._compression_mix_input_terms(*blobs): the first blob
// with a positive total weight gives the known models' (share, input rate) terms.
func dbSvCoreMixInputTerms(c *dbcore.DbCtx, blobs ...any) []dbSvCoreTerm {
	type weighted struct {
		name   string
		weight float64
	}
	for _, blob := range blobs {
		if !dbcore.DbPricingSQLTruthy(blob) {
			continue
		}
		s, isStr := blob.(string)
		if !isStr {
			if _, isBlob := blob.([]byte); isBlob {
				pyx.PtQFail("db_sv_core_mix_json_blob")
			}
			continue // json.loads(int / float): TypeError
		}
		v, err := pyx.JsonLoads(s)
		if err != nil {
			if errors.Is(err, pyx.ErrPyJSONDecode) {
				continue
			}
			pyx.PtQFail("db_sv_core_mix_json_unsure")
		}
		values, isObj := v.(pyx.JsonObj)
		if !isObj || len(values) == 0 {
			continue
		}
		var weights []weighted
		for _, kv := range values {
			value := kv.V
			if d, isDict := value.(pyx.JsonObj); isDict {
				parts := make([]pyx.Num, 0, 3)
				bad := false
				for _, field := range []string{"fresh_input", "cache_create", "output"} {
					fv, _ := pyx.JsonObjGet(d, field)
					if !pyx.PtQTruthy(fv) {
						parts = append(parts, pyx.Fl(0.0))
						continue
					}
					f, st := pyx.FloatAny(fv)
					if st != pyx.FloatOK {
						bad = true
						break
					}
					parts = append(parts, pyx.Fl(f))
				}
				if bad {
					continue
				}
				value = pyx.SumN(parts...).F
			}
			w, st := pyx.FloatAny(value)
			if st != pyx.FloatOK {
				continue
			}
			if !math.IsInf(w, 0) && !math.IsNaN(w) && w > 0 {
				weights = append(weights, weighted{kv.K, w})
			}
		}
		ws := make([]pyx.Num, len(weights))
		for i, w := range weights {
			ws[i] = pyx.Fl(w.weight)
		}
		total := pyx.SumN(ws...)
		if !total.Truthy() {
			continue
		}
		var terms []dbSvCoreTerm
		for _, w := range weights {
			if dbSvCoreKnownModel(c, w.name) {
				terms = append(terms, dbSvCoreTerm{float64(w.weight / total.F), dbSvCoreInputRate(c, w.name)})
			}
		}
		return terms
	}
	return nil
}

// ---- _merge_v5_compression -----------------------------------------------------------------

// dbSvCoreNetDeltaReread mirrors limit_units.net_delta_reread_compression(by_feature).
func dbSvCoreNetDeltaReread(byFeature pyx.JsonObj) pyx.JsonObj {
	out := dbcore.DbCopy(byFeature).(pyx.JsonObj)
	v, has := pyx.JsonObjGet(out, "delta_read_reread")
	if has {
		out = dbSvCoreDel(out, "delta_read_reread")
	}
	if !has || !pyx.PtQTruthy(v) {
		return out
	}
	tv, ok := pyx.JsonObjGet(out, "delta_read")
	if !ok {
		tv = pyx.JsonObj{{K: "events", V: int64(0)}, {K: "original_tokens", V: int64(0)}, {K: "compressed_tokens", V: int64(0)},
			{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}}
		out = append(out, pyx.JsonKV{K: "delta_read", V: tv})
	}
	target, isObj := tv.(pyx.JsonObj)
	if !isObj {
		pyx.PtQFail("db_sv_core_entry_not_a_dict")
	}
	for _, k := range []string{"original_tokens", "compressed_tokens", "tokens_saved",
		"unpriced_credit_tokens", "unpriced_debit_tokens", "unpriced_tokens"} {
		a := dbcore.DbPricingPyInt(pyx.PtQGet(target, k, int64(0)))
		b := dbcore.DbPricingPyInt(dbSvCoreDictGet(v, k, int64(0)))
		target = quality.JsonObjSet(target, k, pyx.AddN(pyx.I(a), pyx.I(b)).I)
	}
	tc := dbSvCoreFloatOr0(pyx.PtQGet(target, "cost_saved_usd", 0.0))
	dc := dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", 0.0))
	target = quality.JsonObjSet(target, "cost_saved_usd", pyx.RoundN(pyx.Fl(float64(tc+dc)), 6).F)
	return quality.JsonObjSet(out, "delta_read", target)
}

// dbSvCoreMergeV5 mirrors savings._merge_v5_compression(by_category, by_feature, _): the known
// v5 features savings_events does not own join by_category; returns what they add.
func dbSvCoreMergeV5(byCat *pyx.JsonObj, byFeature pyx.JsonObj) (int64, float64, int64) {
	var addTok, addEvents int64
	addCost := 0.0
	for _, kv := range dbSvCoreNetDeltaReread(byFeature) {
		if !DbSvCoreV5[kv.K] {
			continue
		}
		if _, owned := pyx.JsonObjGet(*byCat, kv.K); owned {
			continue
		}
		tok := dbcore.DbPricingPyInt(dbSvCoreDictGet(kv.V, "tokens_saved", int64(0)))
		events := dbcore.DbPricingPyInt(dbSvCoreDictGet(kv.V, "events", int64(0)))
		if tok <= 0 && events <= 0 {
			continue
		}
		fdata := kv.V.(pyx.JsonObj)
		cv, _ := pyx.JsonObjGet(fdata, "cost_saved_usd")
		cost := 0.0
		if cv != nil {
			f, st := pyx.FloatAny(cv)
			if st != pyx.FloatOK {
				pyx.PtQFail("db_sv_core_compression_cost_type")
			}
			cost = pyx.RoundN(pyx.Fl(f), 4).F
		}
		unpricedDefault := cv == nil
		credit, ok := pyx.JsonObjGet(fdata, "unpriced_credit_tokens")
		if !ok {
			credit = int64(0)
			if unpricedDefault {
				credit = max(0, tok)
			}
		}
		debit, ok := pyx.JsonObjGet(fdata, "unpriced_debit_tokens")
		if !ok {
			debit = int64(0)
			if unpricedDefault {
				debit = max(0, -tok)
			}
		}
		unpriced, ok := pyx.JsonObjGet(fdata, "unpriced_tokens")
		if !ok {
			unpriced = pyx.AddN(pyx.PtQMustNum(credit), pyx.PtQMustNum(debit)).Value()
		}
		*byCat = append(*byCat, pyx.JsonKV{K: kv.K, V: pyx.JsonObj{
			{K: "events", V: events}, {K: "tokens_saved", V: tok}, {K: "cost_saved_usd", V: cost},
			{K: "unpriced_tokens", V: unpriced}, {K: "unpriced_credit_tokens", V: credit}, {K: "unpriced_debit_tokens", V: debit},
		}})
		addTok = pyx.AddN(pyx.I(addTok), pyx.I(tok)).I
		addCost = float64(addCost + cost)
		addEvents = pyx.AddN(pyx.I(addEvents), pyx.I(events)).I
	}
	return addTok, addCost, addEvents
}

// dbSvCoreLoggedOneshotPricing mirrors savings._logged_oneshot_pricing(by_category).
func dbSvCoreLoggedOneshotPricing(byCat pyx.JsonObj) pyx.JsonObj {
	var events, tokens int64
	for _, kv := range byCat {
		removes := (dbSvCoreCountedSE[kv.K] && kv.K != "tool_archive_reexpand") ||
			(DbSvCoreV5[kv.K] && !dbSvCoreCountedCEExcluded[kv.K])
		saved := dbcore.DbPricingPyInt(dbSvCoreDictGet(kv.V, "tokens_saved", int64(0)))
		if removes && saved > 0 {
			events = pyx.AddN(pyx.I(events), pyx.I(dbcore.DbPricingPyInt(dbSvCoreDictGet(kv.V, "events", int64(0))))).I
			tokens = pyx.AddN(pyx.I(tokens), pyx.I(saved)).I
		}
	}
	return pyx.JsonObj{{K: "basis", V: "input_rate_minimum"}, {K: "removal_events", V: events}, {K: "removal_tokens", V: tokens}}
}

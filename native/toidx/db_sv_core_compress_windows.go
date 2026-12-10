//go:build windows

package main

// db_sv_core_compress_windows.go: trends._get_compression_summary with its _compression_*
// helpers, and savings._merge_v5_compression / _logged_oneshot_pricing (see
// db_sv_core_windows.go).

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
)

// dbSvCoreCompressionSummary is trends._get_compression_summary(days, since), memoized per build.
func dbSvCoreCompressionSummary(c *dbCtx, days int64, since string) jsonObj {
	defer dbGuard(dbSvCoreGuard)
	key := "db_sv_core.compression:" + strconv.FormatInt(days, 10) + ":" + since
	return c.Memo(key, func() any { return dbSvCoreCompressionCompute(c, days, since) }).(jsonObj)
}

// dbSvCoreTerm is one (share, input_rate) term of a session's model mix.
type dbSvCoreTerm struct{ share, rate float64 }

type dbSvCoreFeat struct {
	events, orig, comp, saved int64
	avg, quality, verified    float64
	cost, credit, debit       pyNum
}

func dbSvCoreCompressionCompute(c *dbCtx, days int64, since string) jsonObj {
	zero := jsonObj{{"total_events", int64(0)}, {"total_tokens_saved", int64(0)}, {"by_feature", jsonObj{}}, {"period_days", days}}
	db := dbSvCoreDB(c)
	cutoff := since
	if cutoff == "" {
		cutoff = dbSvCoreCutoffISO(c, days)
	}
	var rows [][]any
	var rates map[string][]dbSvCoreTerm
	if dbSvCoreTry(func() {
		res, err := db.query("SELECT feature, COUNT(*) as cnt, "+
			"SUM(original_tokens) as orig, SUM(compressed_tokens) as comp, "+
			"AVG(compression_ratio) as avg_ratio, "+
			"SUM(CASE WHEN quality_preserved = 1 THEN 1 ELSE 0 END) as quality_ok, "+
			"SUM(CASE WHEN verified = 1 THEN 1 ELSE 0 END) as verified_cnt, "+
			"model, session_uuid, session_id, "+
			"SUM(CASE WHEN original_tokens > compressed_tokens "+
			"    THEN original_tokens - compressed_tokens ELSE 0 END) as gross_credit, "+
			"SUM(CASE WHEN compressed_tokens > original_tokens "+
			"    THEN compressed_tokens - original_tokens ELSE 0 END) as gross_debit "+
			"FROM "+colCountedTable(db, "compression_events")+" WHERE timestamp >= ? "+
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
		feature, ok := dbPricingSQLText(r[0], "compression_feature")
		if !ok {
			ptQFail("db_sv_core_compression_feature_null")
		}
		cnt := dbSvCoreSQLIntOr0(r[1])
		orig := dbSvCoreSQLIntOr0(r[2])
		comp := dbSvCoreSQLIntOr0(r[3])
		qok := dbSvCoreSQLIntOr0(r[5])
		ver := dbSvCoreSQLIntOr0(r[6])
		rate, share := dbSvCoreRateCoverage(c, r[7], r[8], rates)
		saved := pySubN(pyI(orig), pyI(comp)).i
		cost := pyFl(0.0)
		if feature != "mod_clean" && feature != "mod_clean_first" {
			cost = pyRoundN(pyDivN(pyMulN(pyI(saved), rate), pyI(1_000_000)), 6)
		}
		uncovered := pyMaxN(pyFl(0.0), pySubN(pyFl(1.0), share))
		credit := pyMulN(pyI(dbSvCoreSQLIntOr0(r[10])), uncovered)
		debit := pyMulN(pyI(dbSvCoreSQLIntOr0(r[11])), uncovered)

		if e, in := byFeature[feature]; in {
			e.events = pyAddN(pyI(e.events), pyI(cnt)).i
			e.orig = pyAddN(pyI(e.orig), pyI(orig)).i
			e.comp = pyAddN(pyI(e.comp), pyI(comp)).i
			e.saved = pyAddN(pyI(e.saved), pyI(saved)).i
			e.cost = pyRoundN(pyAddN(e.cost, cost), 6)
			e.credit = pyAddN(e.credit, credit)
			e.debit = pyAddN(e.debit, debit)
			q := pyAddN(pyMulN(pyFl(e.quality), pyI(e.events-cnt)), pyMulN(pyI(100), pyI(qok)))
			e.quality = pyRoundN(pyDivN(q, pyI(max(e.events, 1))), 1).f
		} else {
			avg := 0.0
			switch x := r[4].(type) {
			case nil:
			case float64:
				avg = pyRoundN(pyFl(x), 4).f
				if x == 0 {
					avg = 0.0 // `avg_ratio or 0.0`
				}
			default:
				ptQFail("db_sv_core_compression_avg_type")
			}
			byFeature[feature] = &dbSvCoreFeat{
				events: cnt, orig: orig, comp: comp, saved: saved, avg: avg,
				cost: cost, credit: credit, debit: debit,
				quality:  pyRoundN(pyDivN(pyMulN(pyI(100), pyI(qok)), pyI(max(cnt, 1))), 1).f,
				verified: pyRoundN(pyDivN(pyMulN(pyI(100), pyI(ver)), pyI(max(cnt, 1))), 1).f,
			}
			order = append(order, feature)
		}
		totOrig = pyAddN(pyI(totOrig), pyI(orig)).i
		totComp = pyAddN(pyI(totComp), pyI(comp)).i
		totEvents = pyAddN(pyI(totEvents), pyI(cnt)).i
	}

	overall := pyRoundN(pySubN(pyFl(1.0), pyDivN(pyI(totComp), pyI(max(totOrig, 1)))), 4).f
	out := jsonObj{}
	var unpriced, credits, debits int64
	for _, f := range order {
		e := byFeature[f]
		cr, dr := pyRound0(e.credit), pyRound0(e.debit)
		up := pyAddN(pyI(cr), pyI(dr)).i
		unpriced = pyAddN(pyI(unpriced), pyI(up)).i
		credits = pyAddN(pyI(credits), pyI(cr)).i
		debits = pyAddN(pyI(debits), pyI(dr)).i
		out = append(out, jsonKV{f, jsonObj{
			{"events", e.events}, {"original_tokens", e.orig}, {"compressed_tokens", e.comp},
			{"avg_ratio", e.avg}, {"tokens_saved", e.saved}, {"cost_saved_usd", e.cost.value()},
			{"unpriced_credit_tokens", cr}, {"unpriced_debit_tokens", dr},
			{"quality_preserved_pct", e.quality}, {"verified_pct", e.verified},
			{"unpriced_tokens", up},
		}})
	}
	return jsonObj{
		{"total_events", totEvents},
		{"total_original_tokens", totOrig},
		{"total_compressed_tokens", totComp},
		{"total_tokens_saved", pySubN(pyI(totOrig), pyI(totComp)).i},
		{"unpriced_tokens", unpriced},
		{"unpriced_credit_tokens", credits},
		{"unpriced_debit_tokens", debits},
		{"overall_ratio", overall},
		{"by_feature", out},
		{"period_days", days},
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
	ptQFail("db_sv_core_compression_tokens_not_int")
	return 0
}

// dbSvCoreKnownModel mirrors trends._compression_known_model(model): a priced model id
// whose generation (when it names one) has its own card in the configured tier.
func dbSvCoreKnownModel(c *dbCtx, model any) bool {
	m, isStr := model.(string)
	if !isStr || !dbPricingIsPriced(c, m, "") {
		return false
	}
	low := colPyLower(m)
	var family, major, minor string
	var hasMinor bool
	if g := reSearch(colLegacyIDRe(), low); g != nil {
		major, _ = ptQGroup(g, 1)
		minor, hasMinor = ptQGroup(g, 2)
		family, _ = ptQGroup(g, 3)
		if major == "3" && family == "sonnet" && (!hasMinor || minor == "5" || minor == "7") {
			return true
		}
	} else if g := reSearch(colGenerationRe(), low); g != nil {
		family, _ = ptQGroup(g, 1)
		major, _ = ptQGroup(g, 2)
		minor, hasMinor = ptQGroup(g, 3)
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
	_, ok := dbPricingTierData(c, "").models[key]
	return ok
}

// dbSvCoreInputRate is _get_model_cost(model, 1, 0) * 1_000_000.
func dbSvCoreInputRate(c *dbCtx, model string) float64 {
	return float64(dbPricingModelCost(c, model, 1, 0, 0, 0, "", nil, nil, false) * 1_000_000)
}

// dbSvCoreRateCoverage mirrors trends._compression_rate_coverage: the known input price and
// the priced share of the row's tokens.
func dbSvCoreRateCoverage(c *dbCtx, model, sessionUUID any, rates map[string][]dbSvCoreTerm) (pyNum, pyNum) {
	if dbSvCoreKnownModel(c, model) {
		return pyFl(dbSvCoreInputRate(c, model.(string))), pyFl(1.0)
	}
	var terms []dbSvCoreTerm
	if s, ok := sessionUUID.(string); ok {
		terms = rates[s]
	}
	prods := make([]pyNum, len(terms))
	shares := make([]pyNum, len(terms))
	for i, t := range terms {
		prods[i] = pyFl(float64(t.share * t.rate))
		shares[i] = pyFl(t.share)
	}
	return pySumN(prods...), pyMinN(pyFl(1.0), pySumN(shares...))
}

// dbSvCoreSessionRates mirrors trends._compression_session_rates(conn, session_uuids): each
// session's known input rates, weighted by its own model mix ({} on a sqlite3 error).
func dbSvCoreSessionRates(c *dbCtx, db *sqlDB, uuids []any) map[string][]dbSvCoreTerm {
	out := map[string][]dbSvCoreTerm{}
	seen := map[string]bool{}
	var ids []string
	for _, u := range uuids {
		if !dbPricingSQLTruthy(u) {
			continue
		}
		s, isStr := u.(string)
		if !isStr {
			ptQFail("db_sv_core_compression_session_uuid_type")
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
		cols, err := dbPricingColumns(db, "session_log")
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
			rows, err := db.query("SELECT session_uuid, "+pick("model_usage_breakdown_json")+", "+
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
					ptQFail("db_sv_core_session_log_uuid_type")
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
func dbSvCoreMixInputTerms(c *dbCtx, blobs ...any) []dbSvCoreTerm {
	type weighted struct {
		name   string
		weight float64
	}
	for _, blob := range blobs {
		if !dbPricingSQLTruthy(blob) {
			continue
		}
		s, isStr := blob.(string)
		if !isStr {
			if _, isBlob := blob.([]byte); isBlob {
				ptQFail("db_sv_core_mix_json_blob")
			}
			continue // json.loads(int / float): TypeError
		}
		v, err := jsonLoads(s)
		if err != nil {
			if errors.Is(err, errPyJSONDecode) {
				continue
			}
			ptQFail("db_sv_core_mix_json_unsure")
		}
		values, isObj := v.(jsonObj)
		if !isObj || len(values) == 0 {
			continue
		}
		var weights []weighted
		for _, kv := range values {
			value := kv.v
			if d, isDict := value.(jsonObj); isDict {
				parts := make([]pyNum, 0, 3)
				bad := false
				for _, field := range []string{"fresh_input", "cache_create", "output"} {
					fv, _ := jsonObjGet(d, field)
					if !ptQTruthy(fv) {
						parts = append(parts, pyFl(0.0))
						continue
					}
					f, st := pyFloatAny(fv)
					if st != pyFloatOK {
						bad = true
						break
					}
					parts = append(parts, pyFl(f))
				}
				if bad {
					continue
				}
				value = pySumN(parts...).f
			}
			w, st := pyFloatAny(value)
			if st != pyFloatOK {
				continue
			}
			if !math.IsInf(w, 0) && !math.IsNaN(w) && w > 0 {
				weights = append(weights, weighted{kv.k, w})
			}
		}
		ws := make([]pyNum, len(weights))
		for i, w := range weights {
			ws[i] = pyFl(w.weight)
		}
		total := pySumN(ws...)
		if !total.truthy() {
			continue
		}
		var terms []dbSvCoreTerm
		for _, w := range weights {
			if dbSvCoreKnownModel(c, w.name) {
				terms = append(terms, dbSvCoreTerm{float64(w.weight / total.f), dbSvCoreInputRate(c, w.name)})
			}
		}
		return terms
	}
	return nil
}

// ---- _merge_v5_compression -----------------------------------------------------------------

// dbSvCoreNetDeltaReread mirrors limit_units.net_delta_reread_compression(by_feature).
func dbSvCoreNetDeltaReread(byFeature jsonObj) jsonObj {
	out := dbCopy(byFeature).(jsonObj)
	v, has := jsonObjGet(out, "delta_read_reread")
	if has {
		out = dbSvCoreDel(out, "delta_read_reread")
	}
	if !has || !ptQTruthy(v) {
		return out
	}
	tv, ok := jsonObjGet(out, "delta_read")
	if !ok {
		tv = jsonObj{{"events", int64(0)}, {"original_tokens", int64(0)}, {"compressed_tokens", int64(0)},
			{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}}
		out = append(out, jsonKV{"delta_read", tv})
	}
	target, isObj := tv.(jsonObj)
	if !isObj {
		ptQFail("db_sv_core_entry_not_a_dict")
	}
	for _, k := range []string{"original_tokens", "compressed_tokens", "tokens_saved",
		"unpriced_credit_tokens", "unpriced_debit_tokens", "unpriced_tokens"} {
		a := dbPricingPyInt(ptQGet(target, k, int64(0)))
		b := dbPricingPyInt(dbSvCoreDictGet(v, k, int64(0)))
		target = jsonObjSet(target, k, pyAddN(pyI(a), pyI(b)).i)
	}
	tc := dbSvCoreFloatOr0(ptQGet(target, "cost_saved_usd", 0.0))
	dc := dbSvCoreFloatOr0(dbSvCoreDictGet(v, "cost_saved_usd", 0.0))
	target = jsonObjSet(target, "cost_saved_usd", pyRoundN(pyFl(float64(tc+dc)), 6).f)
	return jsonObjSet(out, "delta_read", target)
}

// dbSvCoreMergeV5 mirrors savings._merge_v5_compression(by_category, by_feature, _): the known
// v5 features savings_events does not own join by_category; returns what they add.
func dbSvCoreMergeV5(byCat *jsonObj, byFeature jsonObj) (int64, float64, int64) {
	var addTok, addEvents int64
	addCost := 0.0
	for _, kv := range dbSvCoreNetDeltaReread(byFeature) {
		if !dbSvCoreV5[kv.k] {
			continue
		}
		if _, owned := jsonObjGet(*byCat, kv.k); owned {
			continue
		}
		tok := dbPricingPyInt(dbSvCoreDictGet(kv.v, "tokens_saved", int64(0)))
		events := dbPricingPyInt(dbSvCoreDictGet(kv.v, "events", int64(0)))
		if tok <= 0 && events <= 0 {
			continue
		}
		fdata := kv.v.(jsonObj)
		cv, _ := jsonObjGet(fdata, "cost_saved_usd")
		cost := 0.0
		if cv != nil {
			f, st := pyFloatAny(cv)
			if st != pyFloatOK {
				ptQFail("db_sv_core_compression_cost_type")
			}
			cost = pyRoundN(pyFl(f), 4).f
		}
		unpricedDefault := cv == nil
		credit, ok := jsonObjGet(fdata, "unpriced_credit_tokens")
		if !ok {
			credit = int64(0)
			if unpricedDefault {
				credit = max(0, tok)
			}
		}
		debit, ok := jsonObjGet(fdata, "unpriced_debit_tokens")
		if !ok {
			debit = int64(0)
			if unpricedDefault {
				debit = max(0, -tok)
			}
		}
		unpriced, ok := jsonObjGet(fdata, "unpriced_tokens")
		if !ok {
			unpriced = pyAddN(ptQMustNum(credit), ptQMustNum(debit)).value()
		}
		*byCat = append(*byCat, jsonKV{kv.k, jsonObj{
			{"events", events}, {"tokens_saved", tok}, {"cost_saved_usd", cost},
			{"unpriced_tokens", unpriced}, {"unpriced_credit_tokens", credit}, {"unpriced_debit_tokens", debit},
		}})
		addTok = pyAddN(pyI(addTok), pyI(tok)).i
		addCost = float64(addCost + cost)
		addEvents = pyAddN(pyI(addEvents), pyI(events)).i
	}
	return addTok, addCost, addEvents
}

// dbSvCoreLoggedOneshotPricing mirrors savings._logged_oneshot_pricing(by_category).
func dbSvCoreLoggedOneshotPricing(byCat jsonObj) jsonObj {
	var events, tokens int64
	for _, kv := range byCat {
		removes := (dbSvCoreCountedSE[kv.k] && kv.k != "tool_archive_reexpand") ||
			(dbSvCoreV5[kv.k] && !dbSvCoreCountedCEExcluded[kv.k])
		saved := dbPricingPyInt(dbSvCoreDictGet(kv.v, "tokens_saved", int64(0)))
		if removes && saved > 0 {
			events = pyAddN(pyI(events), pyI(dbPricingPyInt(dbSvCoreDictGet(kv.v, "events", int64(0))))).i
			tokens = pyAddN(pyI(tokens), pyI(saved)).i
		}
	}
	return jsonObj{{"basis", "input_rate_minimum"}, {"removal_events", events}, {"removal_tokens", tokens}}
}

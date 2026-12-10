package main

// db_counted_rollup.go: the arithmetic of the counted-ledger cards (unit
// "savings-counted").
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings.py: _counted_rollup_rows (1043-1112, for_close False),
//	  _counted_session_cache_mix (1014-1040, rate_key "cache_read" by default),
//	  _counted_coverage_totals (226-254), _counted_pricing_note (257-287), the add_missing
//	  helper of _counted_cumulative_summary (1173-1179), _apply_counted_oneshot_pricing
//	  (5879-5890)
//	_measure/counted_pricing_v5.py: session_cache_mix_terms (217-228), session_mix_price
//	  (231-239), class_premium_usd (37-50)
//	_measure/token_type_split.py: from_rows

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// dbCountedTotals is the dict _counted_rollup_rows builds (plus add_missing's keys), kept
// as fields; obj() lays it out in Python's insertion order with the derived
// _counted_coverage_totals keys.
type dbCountedTotals struct {
	cov                    [9]int64 // measure._COUNTED_COVERAGE_KEYS (colCtdCoverage)
	events, removed        int64
	rereads                int64
	oneshotUSD, classPrem  float64
	rereadUSD              float64
	legacy, missTurns      int64
	missPremium            float64
	unverified, estimated  int64
	refreshIncomplete      int64
	mixTokens, mixEvents   int64
	totalUSD               float64
	hasMissing             bool // add_missing ran
	unmeasured, unmeasTok  int64
	unmeasCred, unmeasDebt int64
}

// dbCountedAdd is a += b on a Python int (an int64 overflow hands off).
func dbCountedAdd(a *int64, b int64) { *a = pyAddN(pyI(*a), pyI(b)).i }

// dbCountedRollup mirrors _counted_rollup_rows(rows, conn, mix_memo) (for_close=False);
// the coverage totals are derived when the result is laid out.
func dbCountedRollup(c *dbCtx, db *sqlDB, rows []colCtdRow, memo dbCountedMixMemo) *dbCountedTotals {
	r := &dbCountedTotals{}
	for _, row := range rows {
		r.events++
		tokens, rereads := dbPricingPyInt(row["tokens"]), dbPricingPyInt(row["reread_tokens"])
		dbCountedAdd(&r.removed, tokens)
		dbCountedAdd(&r.rereads, rereads)
		detail := colCtdRowDetail(row)
		cov, current := dbCountedCurrent(detail)
		if current {
			r.oneshotUSD += dbCountedFloatOr0(row["oneshot_usd"])
			r.rereadUSD += dbCountedFloatOr0(row["reread_usd"])
			r.classPrem += dbCountedFloatOr0(colCtdGet(detail, "oneshot_class_premium_usd"))
			dbCountedAdd(&r.missTurns, dbPricingPyInt(colCtdGet(detail, "reread_miss_turns")))
			r.missPremium += dbCountedFloatOr0(colCtdGet(detail, "reread_miss_premium_usd"))
			for i := range cov {
				dbCountedAdd(&r.cov[i], cov[i])
			}
		} else {
			r.legacy++
			var mix, inputMix []dbCountedTerm
			if rereads != 0 {
				mix = memo.terms(c, db, row["session_uuid"], "cache_read")
			}
			if tokens != 0 {
				inputMix = memo.terms(c, db, row["session_uuid"], "input")
			}
			for _, part := range []struct {
				oneshot bool
				amount  int64
				terms   []dbCountedTerm
			}{{true, tokens, inputMix}, {false, rereads, mix}} {
				amount := part.amount
				if part.terms != nil {
					usd, priced, rest := dbCountedMixPrice(amount, part.terms)
					if part.oneshot {
						r.oneshotUSD += usd
						dbCountedAdd(&r.cov[ctdFloorEvents], 1)
						dbCountedAdd(&r.cov[ctdFloorTokens], priced)
					} else {
						r.rereadUSD += usd
						dbCountedAdd(&r.mixTokens, priced)
						r.mixEvents++
						dbCountedAdd(&r.cov[ctdPricedReread], max(1, dbPricingPyInt(row["turns_counted"])))
					}
					amount = rest
				}
				idx := ctdRereadCredit
				if part.oneshot {
					idx = ctdOneshotCredit
				}
				if amount < 0 {
					idx++ // the debit key follows its credit key
				}
				dbCountedAdd(&r.cov[idx], pyAbsN(pyI(amount)).i)
			}
		}
		if !current && row["transcript_mtime"] == nil && !dbCountedIsStr(row["source"], "mk") {
			r.unverified++
		}
		if colCtdJSONEqStr(colCtdGet(detail, "magnitude_basis"), "estimated_marker") ||
			(dbCountedIsStr(row["source"], "mk") && !current) {
			r.estimated++
		}
		if ptQTruthy(colCtdGet(detail, "refresh_incomplete")) {
			r.refreshIncomplete++
		}
	}
	round6 := func(x float64) float64 { return pyRoundN(pyFl(x), 6).f }
	r.oneshotUSD = round6(r.oneshotUSD)
	r.classPrem = round6(r.classPrem)
	r.missPremium = round6(r.missPremium)
	r.rereadUSD = round6(r.rereadUSD)
	r.totalUSD = round6(r.oneshotUSD + r.rereadUSD)
	return r
}

// dbCountedCurrent is the rollup's `current` test: the row carries the current pricing
// version and every coverage key as a non-negative int (a bool counts as an int).
func dbCountedCurrent(detail jsonObj) (cov [9]int64, current bool) {
	if !colCtdJSONEqStr(colCtdGet(detail, "version"), colCtdPricingVersion) {
		return cov, false
	}
	for i, k := range colCtdCoverage {
		v, ok := jsonObjGet(detail, k)
		n, isInt := dbCountedJSONInt(v, true)
		if !ok || !isInt || n < 0 {
			return [9]int64{}, false
		}
		cov[i] = n
	}
	return cov, true
}

// dbCountedJSONInt is isinstance(v, int) for a json.loads value (withBool: bool counts,
// as isinstance does; without it, `type(v) is int`) and its value.
func dbCountedJSONInt(v any, withBool bool) (int64, bool) {
	n, isNum := ptQNumOf(v)
	if !isNum || n.isF {
		return 0, false
	}
	if _, isBool := v.(bool); isBool && !withBool {
		return 0, false
	}
	return n.i, true
}

// dbCountedFloatOr0 is float(v or 0) for a sqlite or json.loads value; what raises in
// Python hands off.
func dbCountedFloatOr0(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_counted_float_of_blob")
	}
	if !ptQTruthy(v) {
		return 0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		ptQFail("db_counted_float_raises")
	}
	return f
}

// addMissing is add_missing(coverage, amounts): the candidate events without a stored row.
func (r *dbCountedTotals) addMissing(amounts []int64) {
	r.hasMissing = true
	r.unmeasured = int64(len(amounts))
	r.unmeasTok, r.unmeasCred, r.unmeasDebt = 0, 0, 0
	for _, n := range amounts {
		dbCountedAdd(&r.unmeasTok, n)
		if n >= 0 {
			dbCountedAdd(&r.unmeasCred, n)
		} else {
			dbCountedAdd(&r.unmeasDebt, pyAbsN(pyI(n)).i)
		}
	}
}

// obj lays the totals out as Python's dict: the rollup keys, then the keys
// _counted_coverage_totals adds, then add_missing's.
func (r *dbCountedTotals) obj() jsonObj {
	o := make(jsonObj, 0, 46)
	for i, k := range colCtdCoverage {
		o = append(o, jsonKV{k, r.cov[i]})
	}
	oneshotUnpriced := pyAddN(pyI(r.cov[ctdOneshotCredit]), pyI(r.cov[ctdOneshotDebit])).i
	rereadUnpriced := pyAddN(pyI(r.cov[ctdRereadCredit]), pyI(r.cov[ctdRereadDebit])).i
	missingEvidence := r.legacy != 0 || r.unmeasured != 0
	oneshotComplete := !(oneshotUnpriced != 0 || missingEvidence)
	complete := !(oneshotUnpriced != 0 || rereadUnpriced != 0 || missingEvidence)
	rereadComplete := !(rereadUnpriced != 0 || missingEvidence)
	floorNote := ""
	if n := r.cov[ctdFloorEvents]; n != 0 {
		verb, pron := "are", "their"
		if n == 1 {
			verb, pron = "is", "its"
		}
		floorNote = dbCountN(n, "initial removal", "initial removals") + " (" + dbCountN(r.cov[ctdFloorTokens], "token", "tokens") +
			") " + verb + " priced at the input rate, a minimum: " + pron + " billed token class is not on record."
	}
	o = append(o,
		jsonKV{"events", r.events},
		jsonKV{"removed_tokens", r.removed},
		jsonKV{"reread_tokens", r.rereads},
		jsonKV{"oneshot_usd", r.oneshotUSD},
		jsonKV{"oneshot_class_premium_usd", r.classPrem},
		jsonKV{"reread_usd", r.rereadUSD},
		jsonKV{"legacy_unverified_events", r.legacy},
		jsonKV{"reread_miss_turns", r.missTurns},
		jsonKV{"reread_miss_premium_usd", r.missPremium},
		jsonKV{"unverified_history_events", r.unverified},
		jsonKV{"estimated_magnitude_events", r.estimated},
		jsonKV{"refresh_incomplete_events", r.refreshIncomplete},
		jsonKV{"reread_session_mix_priced_tokens", r.mixTokens},
		jsonKV{"session_mix_priced_events", r.mixEvents},
		jsonKV{"total_usd", r.totalUSD},
		jsonKV{"oneshot_unpriced_tokens", oneshotUnpriced},
		jsonKV{"reread_unpriced_tokens", rereadUnpriced},
		jsonKV{"oneshot_pricing_complete", oneshotComplete},
		jsonKV{"pricing_complete", complete},
		jsonKV{"reread_pricing_complete", rereadComplete},
		jsonKV{"prices_available", r.cov[ctdPricedOneshot] != 0 || r.cov[ctdPricedReread] != 0 || complete},
		jsonKV{"oneshot_prices_available", r.cov[ctdPricedOneshot] != 0 || oneshotComplete},
		jsonKV{"reread_prices_available", r.cov[ctdPricedReread] != 0 || rereadComplete},
		jsonKV{"pricing_note", r.pricingNote(false)},
		jsonKV{"reread_pricing_note", r.pricingNote(true)},
		jsonKV{"oneshot_floor_note", floorNote},
	)
	if r.hasMissing {
		o = append(o,
			jsonKV{"unmeasured_events", r.unmeasured},
			jsonKV{"unmeasured_removed_tokens", r.unmeasTok},
			jsonKV{"unmeasured_removed_credit_tokens", r.unmeasCred},
			jsonKV{"unmeasured_removed_debit_tokens", r.unmeasDebt},
		)
	}
	return o
}

// dbCountN is a count with its noun: "1 event", "1,200 events".
func dbCountN(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return dbDetectComma(n) + " " + many
}

// pricingNote mirrors _counted_pricing_note(out, reread_only).
func (r *dbCountedTotals) pricingNote(rereadOnly bool) string {
	var parts []string
	for _, k := range []struct {
		oneshot       bool
		label         string
		credit, debit int64
	}{
		{true, "initial-removal", r.cov[ctdOneshotCredit], r.cov[ctdOneshotDebit]},
		{false, "repeat-read", r.cov[ctdRereadCredit], r.cov[ctdRereadDebit]},
	} {
		if rereadOnly && k.oneshot {
			continue
		}
		if k.credit != 0 || k.debit != 0 {
			parts = append(parts, fmt.Sprintf("%s %s tokens unpriced (%s credits, %s debits)",
				dbDetectComma(pyAddN(pyI(k.credit), pyI(k.debit)).i), k.label, dbDetectComma(k.credit), dbDetectComma(k.debit)))
		}
	}
	if r.legacy != 0 {
		parts = append(parts, dbCountN(r.legacy, "historical event has", "historical events have")+" unverifiable prices")
	}
	if r.unmeasured != 0 {
		counts := "their repeat-read counts are"
		if r.unmeasured == 1 {
			counts = "its repeat-read count is"
		}
		parts = append(parts, fmt.Sprintf("%s usable transcript evidence "+
			"(%s known removed tokens, %s re-expanded tokens); %s unavailable",
			dbCountN(r.unmeasured, "removal event lacks", "removal events lack"), dbDetectComma(r.unmeasCred), dbDetectComma(r.unmeasDebt), counts))
	}
	text := ""
	if len(parts) > 0 {
		text = "Priced subtotal only: " + strings.Join(parts, "; ") + ". The complete net dollar value is unavailable."
	}
	if r.mixTokens != 0 {
		text += " " + dbDetectComma(r.mixTokens) + " repeat-read tokens are priced at the cache-read rate of the " +
			"models each session recorded, because their per-turn evidence is unavailable."
	}
	if r.refreshIncomplete != 0 {
		text += " Stored evidence retained for " + dbDetectComma(r.refreshIncomplete) + " incomplete transcript refreshes."
	}
	return stripSpace(text)
}

// ---- session-mix pricing ----------------------------------------------------------------------

// dbCountedTerm is one (cache_read weight, rate or None) of session_cache_mix_terms.
type dbCountedTerm struct {
	weight int64
	rate   float64
	rated  bool
}

type dbCountedMix struct {
	terms []dbCountedTerm // nil: None
}

// dbCountedMixMemo is the mix_memo dict, keyed by (session_uuid, rate_key).
type dbCountedMixMemo map[string]dbCountedMix

// terms mirrors _counted_session_cache_mix(conn, session_uuid, tier_data, memo, rate_key):
// nil is None.
func (m dbCountedMixMemo) terms(c *dbCtx, db *sqlDB, uuid any, rateKey string) []dbCountedTerm {
	key := "\x00none"
	switch x := uuid.(type) {
	case nil:
	case string:
		key = "s" + x
	default:
		ptQFail("db_counted_mix_session_type")
	}
	key = rateKey + "\x01" + key
	if v, ok := m[key]; ok {
		return v.terms
	}
	var breakdown any
	row, err := db.queryRow("SELECT model_usage_breakdown_json FROM session_log "+
		"WHERE session_uuid = ? ORDER BY id DESC LIMIT 1", uuid)
	if err != nil {
		if colDBErr(err) == nil {
			panic(err)
		}
	} else if row != nil && dbPricingSQLTruthy(row[0]) {
		s, isStr := row[0].(string)
		if !isStr {
			ptQFail("db_counted_breakdown_not_text")
		}
		v, err := jsonLoads(s)
		if errors.Is(err, errPyJSONUnsure) {
			ptQFail("db_counted_breakdown_json")
		}
		if err == nil {
			breakdown = v
		}
	}
	var terms []dbCountedTerm
	if o, isDict := breakdown.(jsonObj); isDict {
		terms = dbCountedMixTerms(c, o, rateKey)
	}
	m[key] = dbCountedMix{terms}
	return terms
}

// dbCountedMixTerms mirrors counted_pricing_v5.session_cache_mix_terms(breakdown,
// exact_card, rate_key) with exact_card = _counted_exact_card(model, tier_data): nil
// when no term has a rate.
func dbCountedMixTerms(c *dbCtx, breakdown jsonObj, rateKey string) []dbCountedTerm {
	var terms []dbCountedTerm
	rated := false
	for _, kv := range breakdown {
		parts, isDict := kv.v.(jsonObj)
		if !isDict {
			continue
		}
		w, _ := jsonObjGet(parts, "cache_read")
		weight, isInt := dbCountedJSONInt(w, false)
		if !isInt || weight <= 0 {
			continue
		}
		t := dbCountedTerm{weight: weight}
		if card := dbPricingExactCard(c, kv.k, "", nil); card != nil {
			if v, has := card[rateKey]; has && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
				t.rate, t.rated = v, true
				rated = true
			}
		}
		terms = append(terms, t)
	}
	if !rated {
		return nil
	}
	return terms
}

// dbCountedMixPrice mirrors counted_pricing_v5.session_mix_price(amount, terms):
// (usd, priced tokens, unpriced signed remainder).
//
// An int meeting a float (weight * rate, float * abs(amount), float / total_weight,
// math.copysign) is converted with float(int), which rounds to nearest even exactly like
// Go's float64(int64); int / int is Python's correctly rounded true division.
func dbCountedMixPrice(amount int64, terms []dbCountedTerm) (float64, int64, int64) {
	var total, ratedWeight int64
	var products []pyNum
	for _, t := range terms {
		dbCountedAdd(&total, t.weight)
		if t.rated {
			dbCountedAdd(&ratedWeight, t.weight)
			products = append(products, pyFl(float64(float64(t.weight)*t.rate)))
		}
	}
	abs := pyAbsN(pyI(amount)).i
	priced := pyRound0(pyFl(dbCountedTrueDiv(pyMulN(pyI(abs), pyI(ratedWeight)).i, total)))
	sign := 1.0 // math.copysign(1, amount): +1.0 for 0
	if amount < 0 {
		sign = -1.0
	}
	usd := float64(float64(float64(sign*float64(abs))*pySumN(products...).float())/float64(total)) / 1e6
	rest := pyTruncInt(float64(pySubN(pyI(abs), pyI(priced)).i)) // int(math.copysign(rest, amount))
	if amount < 0 {
		return usd, priced, -rest
	}
	return usd, priced, rest
}

// dbCountedTrueDiv is a / b for two Python ints (b != 0): correctly rounded, ties to even.
func dbCountedTrueDiv(a, b int64) float64 {
	if a <= pyExactInt && a >= -pyExactInt && b <= pyExactInt && b >= -pyExactInt {
		return float64(a) / float64(b) // both exact: IEEE division is correctly rounded
	}
	f, _ := new(big.Rat).SetFrac64(a, b).Float64()
	return f
}

// ---- token_type_split.from_rows ----------------------------------------------------------------

// dbCountedTokenTypes mirrors token_type_split.from_rows(rows, _COUNTED_PRICING_VERSION).
func dbCountedTokenTypes(rows []colCtdRow) jsonObj {
	var reread, write int64
	hasReread, hasWrite := false, false
	for _, row := range rows {
		raw := row["pricing_detail"]
		if !dbPricingSQLTruthy(raw) {
			raw = "{}"
		}
		s, isStr := raw.(string)
		if !isStr {
			continue // detail = raw: not a dict
		}
		v, err := jsonLoads(s)
		if errors.Is(err, errPyJSONUnsure) {
			ptQFail("db_counted_token_types_json")
		}
		detail, isDict := v.(jsonObj)
		if err != nil || !isDict {
			continue
		}
		if !colCtdJSONEqStr(colCtdGet(detail, "version"), colCtdPricingVersion) ||
			ptQTruthy(colCtdGet(detail, "refresh_incomplete")) {
			continue
		}
		tokens, ok1 := dbPricingIntOrSkip(row["tokens"])
		turns, ok2 := dbPricingIntOrSkip(row["turns_counted"])
		rereads, ok3 := dbPricingIntOrSkip(row["reread_tokens"])
		if !ok1 || !ok2 || !ok3 {
			continue // ValueError / TypeError
		}
		misses, isInt := dbCountedJSONInt(colCtdGet(detail, "reread_miss_turns"), false)
		if isInt && misses >= 0 && misses <= turns && turns > 0 && rereads == pyMulN(pyI(tokens), pyI(turns)).i {
			missed := pyMulN(pyI(tokens), pyI(misses)).i
			dbCountedAdd(&reread, pySubN(pyI(rereads), pyI(missed)).i)
			dbCountedAdd(&write, missed)
			hasReread, hasWrite = true, true
		}
		if colCtdJSONEqInt(colCtdGet(detail, "oneshot_class_events"), 1) &&
			colCtdJSONEqInt(colCtdGet(detail, "priced_oneshot_events"), 1) {
			dbCountedAdd(&write, tokens)
			hasWrite = true
		}
	}
	out := jsonObj{}
	if hasReread {
		out = append(out, jsonKV{"cache_reread", reread})
	}
	if hasWrite {
		out = append(out, jsonKV{"cache_write", write})
	}
	return out
}

// ---- helpers for the units that consume the counted period ------------------------------------

// dbCountedApplyOneshotPricing mirrors savings._apply_counted_oneshot_pricing(summary,
// counted) on a savings payload (returned with oneshot_pricing replaced). For the unit that
// owns savings.oneshot_pricing; this unit's keys do not use it.
func dbCountedApplyOneshotPricing(summary, counted jsonObj) jsonObj {
	cur, _ := jsonObjGet(summary, "oneshot_pricing")
	if !ptQTruthy(cur) {
		return summary
	}
	src, isDict := cur.(jsonObj)
	if !isDict {
		ptQFail("db_counted_oneshot_pricing_not_a_dict")
	}
	get := func(k string) any { v, _ := jsonObjGet(counted, k); return v }
	pricing := dbCopy(src).(jsonObj)
	pricing = jsonObjSet(pricing, "class_events", dbPricingPyInt(get("oneshot_class_events")))
	pricing = jsonObjSet(pricing, "class_premium_usd", pyRoundN(pyFl(dbCountedFloatOr0(get("oneshot_class_premium_usd"))), 4).f)
	pricing = jsonObjSet(pricing, "floor_events", dbPricingPyInt(get("oneshot_floor_events")))
	pricing = jsonObjSet(pricing, "floor_tokens", dbPricingPyInt(get("oneshot_floor_tokens")))
	return jsonObjSet(summary, "oneshot_pricing", pricing)
}

// dbCountedClassPremiumUSD mirrors counted_pricing_v5.class_premium_usd(counted): the
// measured write-class premium of a counted summary, 0.0 when it is unavailable.
func dbCountedClassPremiumUSD(counted jsonObj) float64 {
	if v, _ := jsonObjGet(counted, "available"); !ptQTruthy(v) {
		return 0.0
	}
	v, ok := jsonObjGet(counted, "oneshot_class_premium_usd")
	if !ok || !ptQTruthy(v) {
		return 0.0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0.0
	}
	return f
}

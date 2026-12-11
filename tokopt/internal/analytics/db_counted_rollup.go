package analytics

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbCountedTotals is the dict _counted_rollup_rows builds (plus add_missing's keys), kept
// as fields; obj() lays it out in Python's insertion order with the derived
// _counted_coverage_totals keys.
type dbCountedTotals struct {
	cov                    [9]int64 // measure._COUNTED_COVERAGE_KEYS (ledger.ColCtdCoverage)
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
func dbCountedAdd(a *int64, b int64) { *a = pyx.AddN(pyx.I(*a), pyx.I(b)).I }

// dbCountedRollup mirrors _counted_rollup_rows(rows, conn, mix_memo) (for_close=False);
// the coverage totals are derived when the result is laid out.
func dbCountedRollup(c *dbcore.DbCtx, db *platform.SqlDB, rows []ledger.ColCtdRow, memo dbCountedMixMemo) *dbCountedTotals {
	r := &dbCountedTotals{}
	for _, row := range rows {
		r.events++
		tokens, rereads := dbcore.DbPricingPyInt(row["tokens"]), dbcore.DbPricingPyInt(row["reread_tokens"])
		dbCountedAdd(&r.removed, tokens)
		dbCountedAdd(&r.rereads, rereads)
		detail := ledger.ColCtdRowDetail(row)
		cov, current := dbCountedCurrent(detail)
		if current {
			r.oneshotUSD += dbCountedFloatOr0(row["oneshot_usd"])
			r.rereadUSD += dbCountedFloatOr0(row["reread_usd"])
			r.classPrem += dbCountedFloatOr0(ledger.ColCtdGet(detail, "oneshot_class_premium_usd"))
			dbCountedAdd(&r.missTurns, dbcore.DbPricingPyInt(ledger.ColCtdGet(detail, "reread_miss_turns")))
			r.missPremium += dbCountedFloatOr0(ledger.ColCtdGet(detail, "reread_miss_premium_usd"))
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
						dbCountedAdd(&r.cov[ledger.CtdFloorEvents], 1)
						dbCountedAdd(&r.cov[ledger.CtdFloorTokens], priced)
					} else {
						r.rereadUSD += usd
						dbCountedAdd(&r.mixTokens, priced)
						r.mixEvents++
						dbCountedAdd(&r.cov[ledger.CtdPricedReread], max(1, dbcore.DbPricingPyInt(row["turns_counted"])))
					}
					amount = rest
				}
				idx := ledger.CtdRereadCredit
				if part.oneshot {
					idx = ledger.CtdOneshotCredit
				}
				if amount < 0 {
					idx++ // the debit key follows its credit key
				}
				dbCountedAdd(&r.cov[idx], pyx.AbsN(pyx.I(amount)).I)
			}
		}
		if !current && row["transcript_mtime"] == nil && !dbCountedIsStr(row["source"], "mk") {
			r.unverified++
		}
		if ledger.ColCtdJSONEqStr(ledger.ColCtdGet(detail, "magnitude_basis"), "estimated_marker") ||
			(dbCountedIsStr(row["source"], "mk") && !current) {
			r.estimated++
		}
		if pyx.PtQTruthy(ledger.ColCtdGet(detail, "refresh_incomplete")) {
			r.refreshIncomplete++
		}
	}
	round6 := func(x float64) float64 { return pyx.RoundN(pyx.Fl(x), 6).F }
	r.oneshotUSD = round6(r.oneshotUSD)
	r.classPrem = round6(r.classPrem)
	r.missPremium = round6(r.missPremium)
	r.rereadUSD = round6(r.rereadUSD)
	r.totalUSD = round6(r.oneshotUSD + r.rereadUSD)
	return r
}

// dbCountedCurrent is the rollup's `current` test: the row carries the current pricing
// version and every coverage key as a non-negative int (a bool counts as an int).
func dbCountedCurrent(detail pyx.JsonObj) (cov [9]int64, current bool) {
	if !ledger.ColCtdJSONEqStr(ledger.ColCtdGet(detail, "version"), ledger.ColCtdPricingVersion) {
		return cov, false
	}
	for i, k := range ledger.ColCtdCoverage {
		v, ok := pyx.JsonObjGet(detail, k)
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
	n, isNum := pyx.PtQNumOf(v)
	if !isNum || n.IsF {
		return 0, false
	}
	if _, isBool := v.(bool); isBool && !withBool {
		return 0, false
	}
	return n.I, true
}

// dbCountedFloatOr0 is float(v or 0) for a sqlite or json.loads value; what raises in
// Python hands off.
func dbCountedFloatOr0(v any) float64 {
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_counted_float_of_blob")
	}
	if !pyx.PtQTruthy(v) {
		return 0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		pyx.PtQFail("db_counted_float_raises")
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
			dbCountedAdd(&r.unmeasDebt, pyx.AbsN(pyx.I(n)).I)
		}
	}
}

// obj lays the totals out as Python's dict: the rollup keys, then the keys
// _counted_coverage_totals adds, then add_missing's.
func (r *dbCountedTotals) obj() pyx.JsonObj {
	o := make(pyx.JsonObj, 0, 46)
	for i, k := range ledger.ColCtdCoverage {
		o = append(o, pyx.JsonKV{K: k, V: r.cov[i]})
	}
	oneshotUnpriced := pyx.AddN(pyx.I(r.cov[ledger.CtdOneshotCredit]), pyx.I(r.cov[ledger.CtdOneshotDebit])).I
	rereadUnpriced := pyx.AddN(pyx.I(r.cov[ledger.CtdRereadCredit]), pyx.I(r.cov[ledger.CtdRereadDebit])).I
	missingEvidence := r.legacy != 0 || r.unmeasured != 0
	oneshotComplete := !(oneshotUnpriced != 0 || missingEvidence)
	complete := !(oneshotUnpriced != 0 || rereadUnpriced != 0 || missingEvidence)
	rereadComplete := !(rereadUnpriced != 0 || missingEvidence)
	floorNote := ""
	if n := r.cov[ledger.CtdFloorEvents]; n != 0 {
		verb, pron := "are", "their"
		if n == 1 {
			verb, pron = "is", "its"
		}
		floorNote = dbCountN(n, "initial removal", "initial removals") + " (" + dbCountN(r.cov[ledger.CtdFloorTokens], "token", "tokens") +
			") " + verb + " priced at the input rate, a minimum: " + pron + " billed token class is not on record."
	}
	o = append(o,
		pyx.JsonKV{K: "events", V: r.events},
		pyx.JsonKV{K: "removed_tokens", V: r.removed},
		pyx.JsonKV{K: "reread_tokens", V: r.rereads},
		pyx.JsonKV{K: "oneshot_usd", V: r.oneshotUSD},
		pyx.JsonKV{K: "oneshot_class_premium_usd", V: r.classPrem},
		pyx.JsonKV{K: "reread_usd", V: r.rereadUSD},
		pyx.JsonKV{K: "legacy_unverified_events", V: r.legacy},
		pyx.JsonKV{K: "reread_miss_turns", V: r.missTurns},
		pyx.JsonKV{K: "reread_miss_premium_usd", V: r.missPremium},
		pyx.JsonKV{K: "unverified_history_events", V: r.unverified},
		pyx.JsonKV{K: "estimated_magnitude_events", V: r.estimated},
		pyx.JsonKV{K: "refresh_incomplete_events", V: r.refreshIncomplete},
		pyx.JsonKV{K: "reread_session_mix_priced_tokens", V: r.mixTokens},
		pyx.JsonKV{K: "session_mix_priced_events", V: r.mixEvents},
		pyx.JsonKV{K: "total_usd", V: r.totalUSD},
		pyx.JsonKV{K: "oneshot_unpriced_tokens", V: oneshotUnpriced},
		pyx.JsonKV{K: "reread_unpriced_tokens", V: rereadUnpriced},
		pyx.JsonKV{K: "oneshot_pricing_complete", V: oneshotComplete},
		pyx.JsonKV{K: "pricing_complete", V: complete},
		pyx.JsonKV{K: "reread_pricing_complete", V: rereadComplete},
		pyx.JsonKV{K: "prices_available", V: r.cov[ledger.CtdPricedOneshot] != 0 || r.cov[ledger.CtdPricedReread] != 0 || complete},
		pyx.JsonKV{K: "oneshot_prices_available", V: r.cov[ledger.CtdPricedOneshot] != 0 || oneshotComplete},
		pyx.JsonKV{K: "reread_prices_available", V: r.cov[ledger.CtdPricedReread] != 0 || rereadComplete},
		pyx.JsonKV{K: "pricing_note", V: r.pricingNote(false)},
		pyx.JsonKV{K: "reread_pricing_note", V: r.pricingNote(true)},
		pyx.JsonKV{K: "oneshot_floor_note", V: floorNote},
	)
	if r.hasMissing {
		o = append(o,
			pyx.JsonKV{K: "unmeasured_events", V: r.unmeasured},
			pyx.JsonKV{K: "unmeasured_removed_tokens", V: r.unmeasTok},
			pyx.JsonKV{K: "unmeasured_removed_credit_tokens", V: r.unmeasCred},
			pyx.JsonKV{K: "unmeasured_removed_debit_tokens", V: r.unmeasDebt},
		)
	}
	return o
}

// dbCountN is a count with its noun: "1 event", "1,200 events".
func dbCountN(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return ledger.DbDetectComma(n) + " " + many
}

// pricingNote mirrors _counted_pricing_note(out, reread_only).
func (r *dbCountedTotals) pricingNote(rereadOnly bool) string {
	var parts []string
	for _, k := range []struct {
		oneshot       bool
		label         string
		credit, debit int64
	}{
		{true, "initial-removal", r.cov[ledger.CtdOneshotCredit], r.cov[ledger.CtdOneshotDebit]},
		{false, "repeat-read", r.cov[ledger.CtdRereadCredit], r.cov[ledger.CtdRereadDebit]},
	} {
		if rereadOnly && k.oneshot {
			continue
		}
		if k.credit != 0 || k.debit != 0 {
			parts = append(parts, fmt.Sprintf("%s %s tokens unpriced (%s credits, %s debits)",
				ledger.DbDetectComma(pyx.AddN(pyx.I(k.credit), pyx.I(k.debit)).I), k.label, ledger.DbDetectComma(k.credit), ledger.DbDetectComma(k.debit)))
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
			dbCountN(r.unmeasured, "removal event lacks", "removal events lack"), ledger.DbDetectComma(r.unmeasCred), ledger.DbDetectComma(r.unmeasDebt), counts))
	}
	text := ""
	if len(parts) > 0 {
		text = "Priced subtotal only: " + strings.Join(parts, "; ") + ". The complete net dollar value is unavailable."
	}
	if r.mixTokens != 0 {
		text += " " + ledger.DbDetectComma(r.mixTokens) + " repeat-read tokens are priced at the cache-read rate of the " +
			"models each session recorded, because their per-turn evidence is unavailable."
	}
	if r.refreshIncomplete != 0 {
		text += " Stored evidence retained for " + ledger.DbDetectComma(r.refreshIncomplete) + " incomplete transcript refreshes."
	}
	return pyx.StripSpace(text)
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
func (m dbCountedMixMemo) terms(c *dbcore.DbCtx, db *platform.SqlDB, uuid any, rateKey string) []dbCountedTerm {
	key := "\x00none"
	switch x := uuid.(type) {
	case nil:
	case string:
		key = "s" + x
	default:
		pyx.PtQFail("db_counted_mix_session_type")
	}
	key = rateKey + "\x01" + key
	if v, ok := m[key]; ok {
		return v.terms
	}
	var breakdown any
	row, err := db.QueryRow("SELECT model_usage_breakdown_json FROM session_log "+
		"WHERE session_uuid = ? ORDER BY id DESC LIMIT 1", uuid)
	if err != nil {
		if store.ColDBErr(err) == nil {
			panic(err)
		}
	} else if row != nil && dbcore.DbPricingSQLTruthy(row[0]) {
		s, isStr := row[0].(string)
		if !isStr {
			pyx.PtQFail("db_counted_breakdown_not_text")
		}
		v, err := pyx.JsonLoads(s)
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			pyx.PtQFail("db_counted_breakdown_json")
		}
		if err == nil {
			breakdown = v
		}
	}
	var terms []dbCountedTerm
	if o, isDict := breakdown.(pyx.JsonObj); isDict {
		terms = dbCountedMixTerms(c, o, rateKey)
	}
	m[key] = dbCountedMix{terms}
	return terms
}

// dbCountedMixTerms mirrors counted_pricing_v5.session_cache_mix_terms(breakdown,
// exact_card, rate_key) with exact_card = _counted_exact_card(model, tier_data): nil
// when no term has a rate.
func dbCountedMixTerms(c *dbcore.DbCtx, breakdown pyx.JsonObj, rateKey string) []dbCountedTerm {
	var terms []dbCountedTerm
	rated := false
	for _, kv := range breakdown {
		parts, isDict := kv.V.(pyx.JsonObj)
		if !isDict {
			continue
		}
		w, _ := pyx.JsonObjGet(parts, "cache_read")
		weight, isInt := dbCountedJSONInt(w, false)
		if !isInt || weight <= 0 {
			continue
		}
		t := dbCountedTerm{weight: weight}
		if card := dbcore.DbPricingExactCard(c, kv.K, "", nil); card != nil {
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
	var products []pyx.Num
	for _, t := range terms {
		dbCountedAdd(&total, t.weight)
		if t.rated {
			dbCountedAdd(&ratedWeight, t.weight)
			products = append(products, pyx.Fl(float64(float64(t.weight)*t.rate)))
		}
	}
	abs := pyx.AbsN(pyx.I(amount)).I
	priced := pyx.Round0(pyx.Fl(dbCountedTrueDiv(pyx.MulN(pyx.I(abs), pyx.I(ratedWeight)).I, total)))
	sign := 1.0 // math.copysign(1, amount): +1.0 for 0
	if amount < 0 {
		sign = -1.0
	}
	usd := float64(float64(float64(sign*float64(abs))*pyx.SumN(products...).Float())/float64(total)) / 1e6
	rest := pyx.TruncInt(float64(pyx.SubN(pyx.I(abs), pyx.I(priced)).I)) // int(math.copysign(rest, amount))
	if amount < 0 {
		return usd, priced, -rest
	}
	return usd, priced, rest
}

// dbCountedTrueDiv is a / b for two Python ints (b != 0): correctly rounded, ties to even.
func dbCountedTrueDiv(a, b int64) float64 {
	if a <= pyx.ExactInt && a >= -pyx.ExactInt && b <= pyx.ExactInt && b >= -pyx.ExactInt {
		return float64(a) / float64(b) // both exact: IEEE division is correctly rounded
	}
	f, _ := new(big.Rat).SetFrac64(a, b).Float64()
	return f
}

// ---- token_type_split.from_rows ----------------------------------------------------------------

// dbCountedTokenTypes mirrors token_type_split.from_rows(rows, _COUNTED_PRICING_VERSION).
func dbCountedTokenTypes(rows []ledger.ColCtdRow) pyx.JsonObj {
	var reread, write int64
	hasReread, hasWrite := false, false
	for _, row := range rows {
		raw := row["pricing_detail"]
		if !dbcore.DbPricingSQLTruthy(raw) {
			raw = "{}"
		}
		s, isStr := raw.(string)
		if !isStr {
			continue // detail = raw: not a dict
		}
		v, err := pyx.JsonLoads(s)
		if errors.Is(err, pyx.ErrPyJSONUnsure) {
			pyx.PtQFail("db_counted_token_types_json")
		}
		detail, isDict := v.(pyx.JsonObj)
		if err != nil || !isDict {
			continue
		}
		if !ledger.ColCtdJSONEqStr(ledger.ColCtdGet(detail, "version"), ledger.ColCtdPricingVersion) ||
			pyx.PtQTruthy(ledger.ColCtdGet(detail, "refresh_incomplete")) {
			continue
		}
		tokens, ok1 := dbcore.DbPricingIntOrSkip(row["tokens"])
		turns, ok2 := dbcore.DbPricingIntOrSkip(row["turns_counted"])
		rereads, ok3 := dbcore.DbPricingIntOrSkip(row["reread_tokens"])
		if !ok1 || !ok2 || !ok3 {
			continue // ValueError / TypeError
		}
		misses, isInt := dbCountedJSONInt(ledger.ColCtdGet(detail, "reread_miss_turns"), false)
		if isInt && misses >= 0 && misses <= turns && turns > 0 && rereads == pyx.MulN(pyx.I(tokens), pyx.I(turns)).I {
			missed := pyx.MulN(pyx.I(tokens), pyx.I(misses)).I
			dbCountedAdd(&reread, pyx.SubN(pyx.I(rereads), pyx.I(missed)).I)
			dbCountedAdd(&write, missed)
			hasReread, hasWrite = true, true
		}
		if ledger.ColCtdJSONEqInt(ledger.ColCtdGet(detail, "oneshot_class_events"), 1) &&
			ledger.ColCtdJSONEqInt(ledger.ColCtdGet(detail, "priced_oneshot_events"), 1) {
			dbCountedAdd(&write, tokens)
			hasWrite = true
		}
	}
	out := pyx.JsonObj{}
	if hasReread {
		out = append(out, pyx.JsonKV{K: "cache_reread", V: reread})
	}
	if hasWrite {
		out = append(out, pyx.JsonKV{K: "cache_write", V: write})
	}
	return out
}

// ---- helpers for the units that consume the counted period ------------------------------------

// DbCountedApplyOneshotPricing mirrors savings._apply_counted_oneshot_pricing(summary,
// counted) on a savings payload (returned with oneshot_pricing replaced). For the unit that
// owns savings.oneshot_pricing; this unit's keys do not use it.
func DbCountedApplyOneshotPricing(summary, counted pyx.JsonObj) pyx.JsonObj {
	cur, _ := pyx.JsonObjGet(summary, "oneshot_pricing")
	if !pyx.PtQTruthy(cur) {
		return summary
	}
	src, isDict := cur.(pyx.JsonObj)
	if !isDict {
		pyx.PtQFail("db_counted_oneshot_pricing_not_a_dict")
	}
	get := func(k string) any { v, _ := pyx.JsonObjGet(counted, k); return v }
	pricing := dbcore.DbCopy(src).(pyx.JsonObj)
	pricing = quality.JsonObjSet(pricing, "class_events", dbcore.DbPricingPyInt(get("oneshot_class_events")))
	pricing = quality.JsonObjSet(pricing, "class_premium_usd", pyx.RoundN(pyx.Fl(dbCountedFloatOr0(get("oneshot_class_premium_usd"))), 4).F)
	pricing = quality.JsonObjSet(pricing, "floor_events", dbcore.DbPricingPyInt(get("oneshot_floor_events")))
	pricing = quality.JsonObjSet(pricing, "floor_tokens", dbcore.DbPricingPyInt(get("oneshot_floor_tokens")))
	return quality.JsonObjSet(summary, "oneshot_pricing", pricing)
}

// dbCountedClassPremiumUSD mirrors counted_pricing_v5.class_premium_usd(counted): the
// measured write-class premium of a counted summary, 0.0 when it is unavailable.
func dbCountedClassPremiumUSD(counted pyx.JsonObj) float64 {
	if v, _ := pyx.JsonObjGet(counted, "available"); !pyx.PtQTruthy(v) {
		return 0.0
	}
	v, ok := pyx.JsonObjGet(counted, "oneshot_class_premium_usd")
	if !ok || !pyx.PtQTruthy(v) {
		return 0.0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0.0
	}
	return f
}

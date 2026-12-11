package dbcore

// db_pricing_ttl.go: the explicit_ttl cache-rebuild detector of the shared pricing layer
// (see db_pricing_core.go). Mirrors skills/token-optimizer/scripts/_measure/pricing.py
// _dominant_turn_model and _detect_explicit_ttl, with runtime.py _turn_prefix_cached /
// _turn_resume_write and measure._CACHE_REWRITE_PREFIX_FRACTION.

import (
	"math"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const DbPricingRewritePrefixFraction = 0.5 // measure._CACHE_REWRITE_PREFIX_FRACTION

// DbPricingDominantTurnModel mirrors pricing._dominant_turn_model(turns) -> str | None ("" =
// None): the most frequent non-empty model id of the turns (first seen wins ties).
func DbPricingDominantTurnModel(turns []pyx.JsonObj) string {
	var order []string
	counts := map[string]int{}
	for _, t := range turns {
		m := pyx.PtQGet(t, "model", nil)
		if !pyx.PtQTruthy(m) {
			continue
		}
		s, ok := m.(string)
		if !ok {
			pyx.PtQFail("db_pricing_turn_model_not_str")
		}
		if len(s) > 0 && s[0] == '<' {
			continue
		}
		if counts[s] == 0 {
			order = append(order, s)
		}
		counts[s]++
	}
	best := ""
	for _, s := range order {
		if best == "" || counts[s] > counts[best] {
			best = s
		}
	}
	return best
}

// DbPricingTurnPrefixCached mirrors runtime._turn_prefix_cached(turn) -> int.
func DbPricingTurnPrefixCached(t pyx.JsonObj) int64 {
	if v, has := pyx.JsonObjGet(t, "ctx_cache"); has {
		return max(0, pyx.PtQSafeInt(v))
	}
	return pyx.AddN(pyx.I(pyx.PtQSafeInt(pyx.PtQGet(t, "cache_read", nil))), pyx.I(pyx.PtQSafeInt(pyx.PtQGet(t, "cache_creation", nil)))).I
}

// DbPricingTurnResumeWrite mirrors runtime._turn_resume_write(turn) -> int.
func DbPricingTurnResumeWrite(t pyx.JsonObj) int64 {
	if v, has := pyx.JsonObjGet(t, "resume_cache_creation"); has {
		return max(0, pyx.PtQSafeInt(v))
	}
	return pyx.PtQSafeInt(pyx.PtQGet(t, "cache_creation", nil))
}

// dbPricingTTLResult is the (wasted_tokens, wasted_cost_usd, recoverable_usd, had_waste)
// tuple of _detect_explicit_ttl. Cost is the int 0 when no rebuild was found past the
// card checks (Python's sum([])).
type dbPricingTTLResult struct {
	Tokens      int64
	Cost        pyx.Num
	Recoverable float64
	HadWaste    bool
}

// DbPricingDetectExplicitTTL mirrors pricing._detect_explicit_ttl(turns, tier_data, profile,
// dominant_model=None, detail_out=None, *, boundary=None, cutoff_ts=None, events_out=None).
//
//	turns: the parse_session_turns dicts (decoded JSON); tier: the tier name of tier_data
//	("" = the configured tier); profile: a PROVIDER_CACHE_PROFILES dict; dominantModel nil =
//	None; detailOut nil = None, else the caller's dict (gets "max_gap"); boundary nil = None,
//	else a number; cutoffTS nil = None (epoch seconds); eventsOut nil = None, else the list
//	the rebuild events are appended to.
func DbPricingDetectExplicitTTL(c *DbCtx, turns []pyx.JsonObj, tier string, profile pyx.JsonObj, dominantModel *string,
	detailOut *pyx.JsonObj, boundary any, cutoffTS *float64, eventsOut *[]pyx.JsonObj) dbPricingTTLResult {
	if boundary == nil {
		boundary = pyx.PtQGet(profile, "effective_ttl_seconds", nil)
	}
	var bound pyx.Num
	hasBound := boundary != nil
	if hasBound {
		bound = pyx.PtQMustNum(boundary)
	}
	kind, _ := pyx.PtQGet(profile, "recoverable_kind", "avoidable_behavioral").(string)
	trackRepeat := kind == "recoverable_1h"

	model := ""
	if dominantModel != nil {
		model = *dominantModel
	} else {
		model = DbPricingDominantTurnModel(turns)
	}
	zero := int64(0)
	rates := dbPricingClaudeRates(c, model, tier)
	if rates == nil || DbPricingExactCard(c, model, tier, &zero) == nil {
		return dbPricingTTLResult{Cost: pyx.Fl(0)}
	}
	get := func(k string, def float64) float64 {
		if v, ok := rates[k]; ok {
			return v
		}
		return def
	}
	input := get("input", 3.0)
	write5m := get("cache_write", input)
	write1h := get("cache_write_1h", write5m)
	readRate := get("cache_read", float64(input*0.1))
	defaultWrite := write5m
	if hasBound && pyx.GE(bound, pyx.I(3600)) {
		defaultWrite = write1h
	}

	var events []pyx.JsonObj
	firstWrite := int64(0)
	var prev pyx.JsonObj
	for _, turn := range turns {
		cc := DbPricingPyInt(pyx.PtQGet(turn, "cache_creation", int64(0)))
		if trackRepeat && cc > 0 && firstWrite == 0 {
			firstWrite = cc
		}
		if prev != nil {
			gap := pyx.PtQGet(turn, "gap_since_prev_seconds", nil)
			prevCached := DbPricingTurnPrefixCached(prev)
			resumeWrite := DbPricingTurnResumeWrite(turn)
			if gap != nil && hasBound && pyx.GT(pyx.PtQMustNum(gap), bound) && prevCached > 0 &&
				pyx.GE(pyx.I(resumeWrite), pyx.MulN(pyx.Fl(DbPricingRewritePrefixFraction), pyx.I(prevCached))) {
				rawTS := pyx.PtQGet(turn, "timestamp", nil)
				if cutoffTS != nil {
					ts, ok := DbPricingTurnEpoch(rawTS)
					if !ok || ts < *cutoffTS {
						prev = turn
						continue
					}
				}
				rebuilt := min(resumeWrite, prevCached)
				cc1h := DbPricingPyInt(pyx.PtQGet(turn, "cache_creation_1h", int64(0)))
				cc5m := DbPricingPyInt(pyx.PtQGet(turn, "cache_creation_5m", int64(0)))
				var share any
				writeRate := defaultWrite
				if cc1h != 0 || cc5m != 0 {
					s := pyx.DivN(pyx.I(cc1h), pyx.Fl(pyx.AddN(pyx.I(cc1h), pyx.I(cc5m)).Float())).F
					share = s
					writeRate = float64(float64(s*write1h) + float64(float64(1-s)*write5m))
				}
				cost := pyx.MaxN(pyx.Fl(0), pyx.Fl(float64(float64(float64(rebuilt)*float64(writeRate-readRate))/1e6))).F
				repeat := 0.0
				if trackRepeat {
					repeat = float64(float64(float64(rebuilt)*write5m) / 1e6)
				}
				events = append(events, pyx.JsonObj{
					{K: "request_id", V: pyx.PtQGet(turn, "request_id", nil)},
					{K: "timestamp", V: rawTS},
					{K: "gap_seconds", V: gap},
					{K: "prev_cached", V: prevCached},
					{K: "resume_write", V: resumeWrite},
					{K: "tokens", V: rebuilt},
					{K: "write_rate", V: writeRate},
					{K: "share_1h", V: share},
					{K: "write_1h", V: write1h},
					{K: "write_5m", V: write5m},
					{K: "read_rate", V: readRate},
					{K: "cost_usd", V: cost},
					{K: "repeat_write_usd", V: repeat},
				})
				if detailOut != nil {
					cur := pyx.PtQGet(*detailOut, "max_gap", int64(0))
					if pyx.GT(pyx.PtQMustNum(gap), pyx.PtQMustNum(cur)) {
						DbPricingSetKey(detailOut, "max_gap", gap)
					}
				}
			}
		}
		prev = turn
	}

	firstPremium := 0.0
	if firstWrite > 0 {
		firstPremium = float64(float64(float64(firstWrite)*float64(write1h-write5m)) / 1e6)
	}
	if eventsOut != nil {
		for i := range events {
			events[i] = append(events[i], pyx.JsonKV{K: "first_premium_usd", V: firstPremium})
		}
		*eventsOut = append(*eventsOut, events...)
	}
	toks := make([]pyx.Num, len(events))
	costs := make([]pyx.Num, len(events))
	repeats := make([]pyx.Num, len(events))
	for i, e := range events {
		toks[i] = pyx.I(pyx.PtQGet(e, "tokens", nil).(int64))
		costs[i] = pyx.Fl(pyx.PtQGet(e, "cost_usd", nil).(float64))
		repeats[i] = pyx.Fl(pyx.PtQGet(e, "repeat_write_usd", nil).(float64))
	}
	res := dbPricingTTLResult{Tokens: pyx.SumN(toks...).I, Cost: pyx.SumN(costs...), HadWaste: len(events) > 0}
	if len(events) > 0 {
		if kind == "recoverable_1h" {
			res.Recoverable = pyx.MaxN(pyx.Fl(0), pyx.Fl(float64(pyx.SumN(repeats...).Float()-firstPremium))).F
		} else {
			res.Recoverable = res.Cost.Float()
		}
	}
	return res
}

// DbPricingTurnEpoch is datetime.fromisoformat(str(ts).replace("Z", "+00:00")).timestamp();
// ok=false where Python leaves ts None (a falsy value or a ValueError). Only the
// shape Claude Code writes is parsed; any other string is handed off.
func DbPricingTurnEpoch(raw any) (float64, bool) {
	if !pyx.PtQTruthy(raw) {
		return 0, false
	}
	s, ok := raw.(string)
	if !ok {
		pyx.PtQFail("db_pricing_turn_timestamp_not_str")
	}
	t, ok := pyx.ParseISO(s)
	if !ok {
		pyx.PtQFail("db_pricing_turn_timestamp_shape")
	}
	f := float64(t.Us) / 1e6
	if math.IsInf(f, 0) {
		pyx.PtQFail("db_pricing_turn_timestamp_range")
	}
	return f, true
}

// DbPricingSetKey is d[key] = v on an ordered dict (an existing key keeps its place).
func DbPricingSetKey(d *pyx.JsonObj, key string, v any) {
	for i := range *d {
		if (*d)[i].K == key {
			(*d)[i].V = v
			return
		}
	}
	*d = append(*d, pyx.JsonKV{K: key, V: v})
}

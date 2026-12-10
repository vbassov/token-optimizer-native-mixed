package main

// db_pricing_ttl.go: the explicit_ttl cache-rebuild detector of the shared pricing layer
// (see db_pricing_core.go). Mirrors skills/token-optimizer/scripts/_measure/pricing.py
// _dominant_turn_model and _detect_explicit_ttl, with runtime.py _turn_prefix_cached /
// _turn_resume_write and measure._CACHE_REWRITE_PREFIX_FRACTION.

import "math"

const dbPricingRewritePrefixFraction = 0.5 // measure._CACHE_REWRITE_PREFIX_FRACTION

// dbPricingDominantTurnModel mirrors pricing._dominant_turn_model(turns) -> str | None ("" =
// None): the most frequent non-empty model id of the turns (first seen wins ties).
func dbPricingDominantTurnModel(turns []jsonObj) string {
	var order []string
	counts := map[string]int{}
	for _, t := range turns {
		m := ptQGet(t, "model", nil)
		if !ptQTruthy(m) {
			continue
		}
		s, ok := m.(string)
		if !ok {
			ptQFail("db_pricing_turn_model_not_str")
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

// dbPricingTurnPrefixCached mirrors runtime._turn_prefix_cached(turn) -> int.
func dbPricingTurnPrefixCached(t jsonObj) int64 {
	if v, has := jsonObjGet(t, "ctx_cache"); has {
		return max(0, ptQSafeInt(v))
	}
	return pyAddN(pyI(ptQSafeInt(ptQGet(t, "cache_read", nil))), pyI(ptQSafeInt(ptQGet(t, "cache_creation", nil)))).i
}

// dbPricingTurnResumeWrite mirrors runtime._turn_resume_write(turn) -> int.
func dbPricingTurnResumeWrite(t jsonObj) int64 {
	if v, has := jsonObjGet(t, "resume_cache_creation"); has {
		return max(0, ptQSafeInt(v))
	}
	return ptQSafeInt(ptQGet(t, "cache_creation", nil))
}

// dbPricingTTLResult is the (wasted_tokens, wasted_cost_usd, recoverable_usd, had_waste)
// tuple of _detect_explicit_ttl. Cost is the int 0 when no rebuild was found past the
// card checks (Python's sum([])).
type dbPricingTTLResult struct {
	Tokens      int64
	Cost        pyNum
	Recoverable float64
	HadWaste    bool
}

// dbPricingDetectExplicitTTL mirrors pricing._detect_explicit_ttl(turns, tier_data, profile,
// dominant_model=None, detail_out=None, *, boundary=None, cutoff_ts=None, events_out=None).
//
//	turns: the parse_session_turns dicts (decoded JSON); tier: the tier name of tier_data
//	("" = the configured tier); profile: a PROVIDER_CACHE_PROFILES dict; dominantModel nil =
//	None; detailOut nil = None, else the caller's dict (gets "max_gap"); boundary nil = None,
//	else a number; cutoffTS nil = None (epoch seconds); eventsOut nil = None, else the list
//	the rebuild events are appended to.
func dbPricingDetectExplicitTTL(c *dbCtx, turns []jsonObj, tier string, profile jsonObj, dominantModel *string,
	detailOut *jsonObj, boundary any, cutoffTS *float64, eventsOut *[]jsonObj) dbPricingTTLResult {
	if boundary == nil {
		boundary = ptQGet(profile, "effective_ttl_seconds", nil)
	}
	var bound pyNum
	hasBound := boundary != nil
	if hasBound {
		bound = ptQMustNum(boundary)
	}
	kind, _ := ptQGet(profile, "recoverable_kind", "avoidable_behavioral").(string)
	trackRepeat := kind == "recoverable_1h"

	model := ""
	if dominantModel != nil {
		model = *dominantModel
	} else {
		model = dbPricingDominantTurnModel(turns)
	}
	zero := int64(0)
	rates := dbPricingClaudeRates(c, model, tier)
	if rates == nil || dbPricingExactCard(c, model, tier, &zero) == nil {
		return dbPricingTTLResult{Cost: pyFl(0)}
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
	if hasBound && pyGE(bound, pyI(3600)) {
		defaultWrite = write1h
	}

	var events []jsonObj
	firstWrite := int64(0)
	var prev jsonObj
	for _, turn := range turns {
		cc := dbPricingPyInt(ptQGet(turn, "cache_creation", int64(0)))
		if trackRepeat && cc > 0 && firstWrite == 0 {
			firstWrite = cc
		}
		if prev != nil {
			gap := ptQGet(turn, "gap_since_prev_seconds", nil)
			prevCached := dbPricingTurnPrefixCached(prev)
			resumeWrite := dbPricingTurnResumeWrite(turn)
			if gap != nil && hasBound && pyGT(ptQMustNum(gap), bound) && prevCached > 0 &&
				pyGE(pyI(resumeWrite), pyMulN(pyFl(dbPricingRewritePrefixFraction), pyI(prevCached))) {
				rawTS := ptQGet(turn, "timestamp", nil)
				if cutoffTS != nil {
					ts, ok := dbPricingTurnEpoch(rawTS)
					if !ok || ts < *cutoffTS {
						prev = turn
						continue
					}
				}
				rebuilt := min(resumeWrite, prevCached)
				cc1h := dbPricingPyInt(ptQGet(turn, "cache_creation_1h", int64(0)))
				cc5m := dbPricingPyInt(ptQGet(turn, "cache_creation_5m", int64(0)))
				var share any
				writeRate := defaultWrite
				if cc1h != 0 || cc5m != 0 {
					s := pyDivN(pyI(cc1h), pyFl(pyAddN(pyI(cc1h), pyI(cc5m)).float())).f
					share = s
					writeRate = float64(float64(s*write1h) + float64(float64(1-s)*write5m))
				}
				cost := pyMaxN(pyFl(0), pyFl(float64(float64(float64(rebuilt)*float64(writeRate-readRate))/1e6))).f
				repeat := 0.0
				if trackRepeat {
					repeat = float64(float64(float64(rebuilt)*write5m) / 1e6)
				}
				events = append(events, jsonObj{
					{"request_id", ptQGet(turn, "request_id", nil)},
					{"timestamp", rawTS},
					{"gap_seconds", gap},
					{"prev_cached", prevCached},
					{"resume_write", resumeWrite},
					{"tokens", rebuilt},
					{"write_rate", writeRate},
					{"share_1h", share},
					{"write_1h", write1h},
					{"write_5m", write5m},
					{"read_rate", readRate},
					{"cost_usd", cost},
					{"repeat_write_usd", repeat},
				})
				if detailOut != nil {
					cur := ptQGet(*detailOut, "max_gap", int64(0))
					if pyGT(ptQMustNum(gap), ptQMustNum(cur)) {
						dbPricingSetKey(detailOut, "max_gap", gap)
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
			events[i] = append(events[i], jsonKV{"first_premium_usd", firstPremium})
		}
		*eventsOut = append(*eventsOut, events...)
	}
	toks := make([]pyNum, len(events))
	costs := make([]pyNum, len(events))
	repeats := make([]pyNum, len(events))
	for i, e := range events {
		toks[i] = pyI(ptQGet(e, "tokens", nil).(int64))
		costs[i] = pyFl(ptQGet(e, "cost_usd", nil).(float64))
		repeats[i] = pyFl(ptQGet(e, "repeat_write_usd", nil).(float64))
	}
	res := dbPricingTTLResult{Tokens: pySumN(toks...).i, Cost: pySumN(costs...), HadWaste: len(events) > 0}
	if len(events) > 0 {
		if kind == "recoverable_1h" {
			res.Recoverable = pyMaxN(pyFl(0), pyFl(float64(pySumN(repeats...).float()-firstPremium))).f
		} else {
			res.Recoverable = res.Cost.float()
		}
	}
	return res
}

// dbPricingTurnEpoch is datetime.fromisoformat(str(ts).replace("Z", "+00:00")).timestamp();
// ok=false where Python leaves ts None (a falsy value or a ValueError). Only the
// shape Claude Code writes is parsed; any other string is handed off.
func dbPricingTurnEpoch(raw any) (float64, bool) {
	if !ptQTruthy(raw) {
		return 0, false
	}
	s, ok := raw.(string)
	if !ok {
		ptQFail("db_pricing_turn_timestamp_not_str")
	}
	t, ok := parseISO(s)
	if !ok {
		ptQFail("db_pricing_turn_timestamp_shape")
	}
	f := float64(t.us) / 1e6
	if math.IsInf(f, 0) {
		ptQFail("db_pricing_turn_timestamp_range")
	}
	return f, true
}

// dbPricingSetKey is d[key] = v on an ordered dict (an existing key keeps its place).
func dbPricingSetKey(d *jsonObj, key string, v any) {
	for i := range *d {
		if (*d)[i].k == key {
			(*d)[i].v = v
			return
		}
	}
	*d = append(*d, jsonKV{key, v})
}

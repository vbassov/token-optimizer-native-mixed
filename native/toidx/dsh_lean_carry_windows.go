//go:build windows

package main

// dsh_lean_carry_windows.go: the resume_lean rows of lean_resume_carry.summary(days=30):
// _score_event with lean_resume_threshold.threshold (_scan_file, no memo: summary's
// prompt_tokens has no memo_key) and _card_for / _cache_read_rate. The transcript lookup,
// _walk and the compaction-window resolver are verified_summary's (db_gap_lean_*_windows.go),
// sharing what this build has read.

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
)

// dshLeanItem is what summary() reads back of one _score_event result.
type dshLeanItem struct {
	turns, carry    int64
	cost            float64 // round(cost, 6)
	stopped, source string  // source "" = None
	priced          bool
}

// dshLeanCarryEvents finishes summary(): rows are _events(days=30); out is `empty`.
func dshLeanCarryEvents(c *dbCtx, out jsonObj, rows [][]any) jsonObj {
	g := dbGapLeanState(c)
	tier := dbPricingTierData(c, "")
	var observed, fallback, carryTokens, priced, withTranscript, missing, noTurns int64
	carryCost := 0.0
	details := []any{}
	for _, r := range rows {
		for _, v := range r {
			if _, isBlob := v.([]byte); isBlob {
				ptQFail("dsh_lean_carry_blob_column")
			}
		}
		item, it, ok := g.carryScore(r, tier)
		if !ok {
			continue // `except Exception: continue`
		}
		details = append(details, item)
		switch it.source {
		case "observed_auto":
			observed++
		case "fallback":
			fallback++
		}
		carryTokens = ptQAddInt(carryTokens, it.carry)
		carryCost = float64(carryCost + it.cost)
		switch it.stopped {
		case "no_transcript", "unreadable", "bad_timestamp":
			missing++
		case "no_avoided_context":
		default:
			withTranscript++
		}
		if it.priced {
			priced++
		}
		if it.turns <= 0 {
			noTurns++
		}
	}
	out = dshSet(out, "threshold_source_counts", jsonObj{{"observed_auto", observed}, {"fallback", fallback}})
	out = append(out, jsonKV{"event_details", details})
	out = dshSet(out, "available", true)
	out = dshSet(out, "events", int64(len(rows)))
	out = dshSet(out, "events_with_transcript", withTranscript)
	out = dshSet(out, "events_priced", priced)
	out = dshSet(out, "missing_transcript", missing)
	out = dshSet(out, "no_post_event_turns", noTurns)
	out = dshSet(out, "carry_tokens", carryTokens)
	return dshSet(out, "carry_cost_usd", pyRoundN(pyFl(carryCost), 4).f)
}

// carryScore is _score_event(row, m, tier_data); ok=false is an exception it lets escape.
func (g *dbGapLean) carryScore(r []any, tier *colTier) (item jsonObj, it dshLeanItem, ok bool) {
	if _, raised := catchAs[dbGapLeanRaise](func() { item, it, ok = g.carryScoreRaw(r, tier) }); raised {
		return nil, dshLeanItem{}, false
	}
	return item, it, ok
}

func (g *dbGapLean) carryScoreRaw(r []any, tier *colTier) (item jsonObj, it dshLeanItem, ok bool) {
	row := dbGapLeanRow{id: r[0], ts: r[1], tokens: r[2], sessionID: r[4], sessionUUID: r[5], model: r[6], detail: r[7]}
	sid := g.sidFor(row)
	avoided := dbGapLeanInt(row.tokens)
	it.stopped = "no_transcript"
	build := func() (jsonObj, dshLeanItem, bool) {
		var session, source any
		if sid != "" {
			session = sid
		}
		if it.source != "" {
			source = it.source
		}
		return jsonObj{{"event_id", r[0]}, {"session", session}, {"event_ts", r[1]}, {"avoided_tokens", avoided},
			{"logged_cost_usd", r[3]}, {"turns", it.turns}, {"carry_tokens", it.carry},
			{"carry_cost_usd", it.cost}, {"stopped_by", it.stopped}, {"priced", it.priced},
			{"threshold_source", source}}, it, true
	}
	if sid == "" || avoided <= 0 {
		it.stopped = "no_avoided_context"
		return build()
	}
	path := g.transcriptFor(sid)
	if path == "" {
		return build()
	}
	ev, evOK := g.eventDT(row.ts)
	if !evOK {
		it.stopped = "bad_timestamp"
		return build()
	}
	floor := colFloorDiv(ev, 1_000_000) * 1_000_000 // ev_dt.replace(microsecond=0)
	threshold, source, readable := g.carryThreshold(path)
	if !readable {
		it.stopped = "unreadable"
		return build()
	}
	it.source = source
	turns, stopped, walked := g.walk(path, floor, avoided, threshold, false)
	if !walked {
		it.stopped = "unreadable"
		return build()
	}
	it.stopped = stopped
	cost := 0.0
	for _, t := range turns {
		rate := dshLeanCacheRead(g.c, tier, t.model, t.ctx, row.model)
		cost = float64(cost + float64(float64(avoided)*rate)/1e6)
	}
	n := int64(len(turns))
	if n > 0 && avoided > math.MaxInt64/n {
		ptQFail("dsh_lean_carry_tokens_range")
	}
	it.turns, it.carry = n, avoided*n
	it.cost = pyRoundN(pyFl(cost), 6).f
	it.priced = n > 0
	return build()
}

// carryThreshold is lean_resume_threshold.threshold(path, prompt_tokens, _resolver(m)) as an
// integer bound for `ctx + avoided >= threshold` (a float preTokens rounds up); ok=false is
// (None, None).
func (g *dbGapLean) carryThreshold(path string) (int64, string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, "", false
	}
	least, seen := 0.0, false
	var largest int64
	var model any
	for _, lb := range colRevLines(raw) {
		// Only an assistant record or a compact_boundary counts; a line naming neither (nor
		// holding a \u escape) is not one.
		if !bytes.Contains(lb, []byte("assistant")) && !bytes.Contains(lb, []byte("compact_boundary")) &&
			!bytes.Contains(lb, []byte(`\u`)) {
			continue
		}
		v, err := jsonLoads(cmDecodeUTF8Replace(lb))
		if err == errPyJSONUnsure {
			ptQFail("dsh_lean_carry_json_unsure")
		}
		if err != nil {
			continue
		}
		rec, isDict := v.(jsonObj)
		if !isDict || colTruthy(colGet(rec, "isSidechain")) {
			continue
		}
		meta, metaDict := colGet(rec, "compactMetadata").(jsonObj)
		if colCtdJSONEqStr(colGet(rec, "type"), "system") && colCtdJSONEqStr(colGet(rec, "subtype"), "compact_boundary") &&
			metaDict && colCtdJSONEqStr(colGet(meta, "trigger"), "auto") {
			if f, ok := dshLeanPreTokens(colGet(meta, "preTokens")); ok && (!seen || f < least) {
				least, seen = f, true
			}
			continue
		}
		if !colCtdJSONEqStr(colGet(rec, "type"), "assistant") {
			continue
		}
		msg, isDict := colGet(rec, "message").(jsonObj)
		if !isDict {
			continue
		}
		usage, isDict := colGet(msg, "usage").(jsonObj)
		if !isDict {
			continue
		}
		largest = max(largest, dbGapLeanPrompt(usage))
		if m := colGet(msg, "model"); colTruthy(m) {
			model = m
		}
	}
	if seen {
		return int64(math.Ceil(least)), "observed_auto", true
	}
	return g.resolve(model, largest, "tokens"), "fallback", true
}

// dshLeanPreTokens is a preTokens value _scan_file keeps (an int or float above 0).
func dshLeanPreTokens(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || f >= 9e15 {
			ptQFail("dsh_lean_carry_pre_tokens_range")
		}
		return f, f > 0
	case float64:
		if x > 0 {
			ptQFail("dsh_lean_carry_pre_tokens_infinite") // Infinity
		}
	}
	return 0, false
}

// dshLeanCacheRead is _cache_read_rate(_card_for(m, model, ctx, tier_data, fallback_key)).
func dshLeanCacheRead(c *dbCtx, tier *colTier, model any, ctx int64, fallback any) float64 {
	var card map[string]float64
	if s, isStr := model.(string); isStr && s != "" {
		p := ctx
		card = dbPricingExactCard(c, s, "", &p) // None for a model that is not a str
	}
	if card == nil && dbPricingSQLTruthy(fallback) && tier != nil {
		if s, isStr := fallback.(string); isStr {
			card = tier.models[s]
		}
	}
	if card == nil && tier != nil {
		card = tier.models["sonnet"]
	}
	if rate, has := card["cache_read"]; has {
		return rate
	}
	return card["input"]
}

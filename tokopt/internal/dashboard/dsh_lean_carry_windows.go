//go:build windows

package dashboard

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dshLeanItem is what summary() reads back of one _score_event result.
type dshLeanItem struct {
	turns, carry    int64
	cost            float64 // round(cost, 6)
	stopped, source string  // source "" = None
	priced          bool
}

// dshLeanCarryEvents finishes summary(): rows are _events(days=30); out is `empty`.
func dshLeanCarryEvents(c *dbcore.DbCtx, out pyx.JsonObj, rows [][]any) pyx.JsonObj {
	g := analytics.DbGapLeanState(c)
	tier := dbcore.DbPricingTierData(c, "")
	var observed, fallback, carryTokens, priced, withTranscript, missing, noTurns int64
	carryCost := 0.0
	details := []any{}
	for _, r := range rows {
		for _, v := range r {
			if _, isBlob := v.([]byte); isBlob {
				pyx.PtQFail("dsh_lean_carry_blob_column")
			}
		}
		item, it, ok := carryScore(g, r, tier)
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
		carryTokens = quality.PtQAddInt(carryTokens, it.carry)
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
	out = dshSet(out, "threshold_source_counts", pyx.JsonObj{{K: "observed_auto", V: observed}, {K: "fallback", V: fallback}})
	out = append(out, pyx.JsonKV{K: "event_details", V: details})
	out = dshSet(out, "available", true)
	out = dshSet(out, "events", int64(len(rows)))
	out = dshSet(out, "events_with_transcript", withTranscript)
	out = dshSet(out, "events_priced", priced)
	out = dshSet(out, "missing_transcript", missing)
	out = dshSet(out, "no_post_event_turns", noTurns)
	out = dshSet(out, "carry_tokens", carryTokens)
	return dshSet(out, "carry_cost_usd", pyx.RoundN(pyx.Fl(carryCost), 4).F)
}

// carryScore is _score_event(row, m, tier_data); ok=false is an exception it lets escape.
func carryScore(g *analytics.DbGapLean, r []any, tier *prices.ColTier) (item pyx.JsonObj, it dshLeanItem, ok bool) {
	if _, raised := platform.CatchAs[analytics.DbGapLeanRaise](func() { item, it, ok = carryScoreRaw(g, r, tier) }); raised {
		return nil, dshLeanItem{}, false
	}
	return item, it, ok
}

func carryScoreRaw(g *analytics.DbGapLean, r []any, tier *prices.ColTier) (item pyx.JsonObj, it dshLeanItem, ok bool) {
	row := analytics.DbGapLeanRow{Id: r[0], Ts: r[1], Tokens: r[2], SessionID: r[4], SessionUUID: r[5], Model: r[6], Detail: r[7]}
	sid := g.SidFor(row)
	avoided := analytics.DbGapLeanInt(row.Tokens)
	it.stopped = "no_transcript"
	build := func() (pyx.JsonObj, dshLeanItem, bool) {
		var session, source any
		if sid != "" {
			session = sid
		}
		if it.source != "" {
			source = it.source
		}
		return pyx.JsonObj{{K: "event_id", V: r[0]}, {K: "session", V: session}, {K: "event_ts", V: r[1]}, {K: "avoided_tokens", V: avoided},
			{K: "logged_cost_usd", V: r[3]}, {K: "turns", V: it.turns}, {K: "carry_tokens", V: it.carry},
			{K: "carry_cost_usd", V: it.cost}, {K: "stopped_by", V: it.stopped}, {K: "priced", V: it.priced},
			{K: "threshold_source", V: source}}, it, true
	}
	if sid == "" || avoided <= 0 {
		it.stopped = "no_avoided_context"
		return build()
	}
	path := g.TranscriptFor(sid)
	if path == "" {
		return build()
	}
	ev, evOK := g.EventDT(row.Ts)
	if !evOK {
		it.stopped = "bad_timestamp"
		return build()
	}
	floor := keepwarm.ColFloorDiv(ev, 1_000_000) * 1_000_000 // ev_dt.replace(microsecond=0)
	threshold, source, readable := carryThreshold(g, path)
	if !readable {
		it.stopped = "unreadable"
		return build()
	}
	it.source = source
	turns, stopped, walked := g.Walk(path, floor, avoided, threshold, false)
	if !walked {
		it.stopped = "unreadable"
		return build()
	}
	it.stopped = stopped
	cost := 0.0
	for _, t := range turns {
		rate := dshLeanCacheRead(g.C, tier, t.Model, t.Ctx, row.Model)
		cost = float64(cost + float64(float64(avoided)*rate)/1e6)
	}
	n := int64(len(turns))
	if n > 0 && avoided > math.MaxInt64/n {
		pyx.PtQFail("dsh_lean_carry_tokens_range")
	}
	it.turns, it.carry = n, avoided*n
	it.cost = pyx.RoundN(pyx.Fl(cost), 6).F
	it.priced = n > 0
	return build()
}

// carryThreshold is lean_resume_threshold.threshold(path, prompt_tokens, _resolver(m)) as an
// integer bound for `ctx + avoided >= threshold` (a float preTokens rounds up); ok=false is
// (None, None).
func carryThreshold(g *analytics.DbGapLean, path string) (int64, string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, "", false
	}
	least, seen := 0.0, false
	var largest int64
	var model any
	for _, lb := range ledger.ColRevLines(raw) {
		// Only an assistant record or a compact_boundary counts; a line naming neither (nor
		// holding a \u escape) is not one.
		if !bytes.Contains(lb, []byte("assistant")) && !bytes.Contains(lb, []byte("compact_boundary")) &&
			!bytes.Contains(lb, []byte(`\u`)) {
			continue
		}
		v, err := pyx.JsonLoads(pyx.CmDecodeUTF8Replace(lb))
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("dsh_lean_carry_json_unsure")
		}
		if err != nil {
			continue
		}
		rec, isDict := v.(pyx.JsonObj)
		if !isDict || store.ColTruthy(collect.ColGet(rec, "isSidechain")) {
			continue
		}
		meta, metaDict := collect.ColGet(rec, "compactMetadata").(pyx.JsonObj)
		if ledger.ColCtdJSONEqStr(collect.ColGet(rec, "type"), "system") && ledger.ColCtdJSONEqStr(collect.ColGet(rec, "subtype"), "compact_boundary") &&
			metaDict && ledger.ColCtdJSONEqStr(collect.ColGet(meta, "trigger"), "auto") {
			if f, ok := dshLeanPreTokens(collect.ColGet(meta, "preTokens")); ok && (!seen || f < least) {
				least, seen = f, true
			}
			continue
		}
		if !ledger.ColCtdJSONEqStr(collect.ColGet(rec, "type"), "assistant") {
			continue
		}
		msg, isDict := collect.ColGet(rec, "message").(pyx.JsonObj)
		if !isDict {
			continue
		}
		usage, isDict := collect.ColGet(msg, "usage").(pyx.JsonObj)
		if !isDict {
			continue
		}
		largest = max(largest, analytics.DbGapLeanPrompt(usage))
		if m := collect.ColGet(msg, "model"); store.ColTruthy(m) {
			model = m
		}
	}
	if seen {
		return int64(math.Ceil(least)), "observed_auto", true
	}
	return g.Resolve(model, largest, "tokens"), "fallback", true
}

// dshLeanPreTokens is a preTokens value _scan_file keeps (an int or float above 0).
func dshLeanPreTokens(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || f >= 9e15 {
			pyx.PtQFail("dsh_lean_carry_pre_tokens_range")
		}
		return f, f > 0
	case float64:
		if x > 0 {
			pyx.PtQFail("dsh_lean_carry_pre_tokens_infinite") // Infinity
		}
	}
	return 0, false
}

// dshLeanCacheRead is _cache_read_rate(_card_for(m, model, ctx, tier_data, fallback_key)).
func dshLeanCacheRead(c *dbcore.DbCtx, tier *prices.ColTier, model any, ctx int64, fallback any) float64 {
	var card map[string]float64
	if s, isStr := model.(string); isStr && s != "" {
		p := ctx
		card = dbcore.DbPricingExactCard(c, s, "", &p) // None for a model that is not a str
	}
	if card == nil && dbcore.DbPricingSQLTruthy(fallback) && tier != nil {
		if s, isStr := fallback.(string); isStr {
			card = tier.Models[s]
		}
	}
	if card == nil && tier != nil {
		card = tier.Models["sonnet"]
	}
	if rate, has := card["cache_read"]; has {
		return rate
	}
	return card["input"]
}

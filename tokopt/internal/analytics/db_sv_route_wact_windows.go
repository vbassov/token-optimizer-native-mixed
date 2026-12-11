//go:build windows

package analytics

// db_sv_route_wact_windows.go: weekly_activity.price (savings._price_parent_activity_window), the
// "now" arm of the work-unit pool when the runway's weekly signal asks for an activity window:
// every parent transcript parsed inside [start, end) (_parse_session_jsonl with a window: the
// native "session" compute with its window bounds, col_parse.go), its sub-agent transcripts
// added, priced with own_price_card.price_rows, with the transcript coverage disclosed.
//
// The fork's native_compute.prepare_session warm-up (a cache fill under `except Exception: pass`)
// has no effect on the result and is not ported.

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	ledgerpkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const dbSvRouteSettledSlack = 86400.0 // weekly_activity._SETTLED_SLACK_SECONDS

// dbSvRouteSettledBefore is weekly_activity._settled_before(paths, start).
func dbSvRouteSettledBefore(paths []string, startUS int64) bool {
	cutoff := float64(float64(startUS)/1e6 - dbSvRouteSettledSlack)
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil || !(keepwarm.ColStatMtime(st) < cutoff) {
			return false
		}
	}
	return true
}

// dbSvRouteMergeUsage is weekly_activity._merge_model_usage(into, extra).
func dbSvRouteMergeUsage(into pyx.JsonObj, extra any) pyx.JsonObj {
	if !pyx.PtQTruthy(extra) {
		return into
	}
	d, isDict := extra.(pyx.JsonObj)
	if !isDict {
		dbSvRouteThrow("attribute")
	}
	for _, kv := range d {
		value := 0.0
		if pyx.PtQTruthy(kv.V) {
			f, st := pyx.FloatAny(kv.V)
			if st != pyx.FloatOK {
				continue
			}
			value = f
		}
		if value > 0 {
			cur := 0.0
			if v, has := pyx.JsonObjGet(into, kv.K); has {
				cur = v.(float64)
			}
			into = quality.JsonObjSet(into, kv.K, float64(cur+value))
		}
	}
	return into
}

// dbSvRouteMergeBreakdown is weekly_activity._merge_breakdown(into, extra).
func dbSvRouteMergeBreakdown(into pyx.JsonObj, extra any) pyx.JsonObj {
	if !pyx.PtQTruthy(extra) {
		return into
	}
	d, isDict := extra.(pyx.JsonObj)
	if !isDict {
		dbSvRouteThrow("attribute")
	}
	for _, kv := range d {
		parts, isDict := kv.V.(pyx.JsonObj)
		if !isDict {
			continue
		}
		target := pyx.JsonObj{}
		if v, has := pyx.JsonObjGet(into, kv.K); has {
			target = v.(pyx.JsonObj)
		}
		for _, p := range parts {
			_, isBool := p.V.(bool)
			n, isNum := pyx.PtQNumOf(p.V)
			cur, has := pyx.JsonObjGet(target, p.K)
			switch {
			case isNum && !isBool:
				base := pyx.I(0)
				if has {
					b, ok := pyx.PtQNumOf(cur)
					if _, curBool := cur.(bool); !ok && !curBool {
						pyx.PtQFail("db_sv_route_merge_breakdown_add") // <non-number> + number: TypeError
					}
					base = b
				}
				target = quality.JsonObjSet(target, p.K, pyx.AddN(base, n).Value())
			case p.K == "requests":
				if l, isList := p.V.([]any); isList {
					var merged []any
					if has && pyx.PtQTruthy(cur) {
						prev, isList := cur.([]any)
						if !isList {
							pyx.PtQFail("db_sv_route_merge_breakdown_list") // list(<non-list>)
						}
						merged = append(merged, prev...)
					}
					target = quality.JsonObjSet(target, p.K, append(append([]any{}, merged...), l...))
					continue
				}
				if !has {
					target = quality.JsonObjSet(target, p.K, p.V)
				}
			case !has:
				target = quality.JsonObjSet(target, p.K, p.V)
			}
		}
		into = quality.JsonObjSet(into, kv.K, target)
	}
	return into
}

// dbSvRouteWindowEnd drops a window end a transcript cannot reach. One last written more
// than 5 minutes before the end holds no record after it, so parsing it without the end
// gives the same result, and that result is cached across runs (the end is "now", which
// would make every run miss the cache).
func dbSvRouteWindowEnd(path, we string, endUS int64) string {
	st, err := os.Stat(path)
	if err == nil && st.ModTime().UnixMicro() < endUS-300_000_000 {
		return ""
	}
	return we
}

// dbSvRouteActivityPrice is weekly_activity.price(facade, conn, start, end, tier) (nil = None).
func dbSvRouteActivityPrice(c *dbcore.DbCtx, db *platform.SqlDB, w *dbSvRouteActWin) pyx.JsonObj {
	env := dbDetectColEnv(c)
	type entry struct{ name, date, last, cost any }
	var paths []entry
	known := map[string]bool{}
	for _, r := range dbSvRouteQuery(db, "SELECT jsonl_path, date, last_activity_day, cost_usd FROM session_log "+
		"WHERE input_tokens IS NOT NULL AND COALESCE(is_sidechain,0)=0") {
		paths = append(paths, entry{r[0], r[1], r[2], r[3]})
		known[platform.ResolveLoose(dbSvRouteStr(r[0], "db_sv_route_activity_path_type"))] = true
	}
	for _, f := range collect.ColFindAllJSONL(env) {
		if real := platform.ResolveLoose(f.Path); !known[real] {
			paths = append(paths, entry{f.Path, "", nil, nil})
			known[real] = true
		}
	}
	startDay := time.UnixMicro(w.startUS).UTC().Format("2006-01-02")
	endDay := time.UnixMicro(w.endUS).UTC().Format("2006-01-02")
	ws, we := dbCountedISOUTC(w.startUS), dbCountedISOUTC(w.endUS)
	floatOf := func(v any) float64 {
		if _, isBlob := v.([]byte); isBlob {
			pyx.PtQFail("db_sv_route_activity_cost_blob")
		}
		f, st := pyx.FloatAny(v)
		switch st {
		case pyx.FloatTypeError:
			dbSvRouteThrow("type")
		case pyx.FloatValueError:
			dbSvRouteThrow("value")
		}
		return f
	}
	var rows [][]any
	missing := int64(0)
	costs, missingCost, costComplete := 0.0, 0.0, true
	ledger := map[string]*collect.ColShare{}
	for _, p := range paths {
		name, isStr := p.name.(string)
		if !isStr {
			dbSvRouteThrow("type") // Path(<non-str>)
		}
		if _, err := os.Stat(name); err != nil {
			day := p.last
			if !pyx.PtQTruthy(day) {
				day = p.date
			}
			if (pyx.PtQTruthy(day) && dbSvRouteStr(day, "db_sv_route_activity_day_type") < startDay) ||
				(pyx.PtQTruthy(p.date) && dbSvRouteStr(p.date, "db_sv_route_activity_day_type") > endDay) {
				continue
			}
			missing++
			if p.cost == nil {
				costComplete = false
			} else {
				missingCost = float64(missingCost + pyx.MaxN(pyx.Fl(0.0), pyx.Fl(floatOf(p.cost))).F)
			}
			continue
		}
		children := collect.ColFindSubagentJSONL(name)
		if dbSvRouteSettledBefore(append([]string{name}, children...), w.startUS) {
			continue
		}
		parsed := ledgerpkg.ColParseSessionWindow(env, name, ws, dbSvRouteWindowEnd(name, we, w.endUS))
		if len(parsed) > 0 && pyx.PtQTruthy(collect.ColGet(parsed, "is_sidechain")) {
			continue
		}
		if len(parsed) > 0 {
			raw := collect.ColReqsOf(collect.ColGet(parsed, "request_usage"))
			parsed = collect.ColParsedNetOfLedger(parsed, ledger)
			// A reply an earlier copy already billed leaves the message count too.
			var replayed int64
			for _, n := range collect.ColReplayedReplies(raw, collect.ColReqsOf(collect.ColGet(parsed, "request_usage"))) {
				replayed += n
			}
			if replayed > 0 {
				have := dbSvRouteKeyNum(parsed, "message_count")
				parsed = quality.JsonObjSet(ledgerpkg.ColCopyObj(parsed), "message_count", max(0, dbSvRouteTrunc(have)-replayed))
			}
		}
		if len(parsed) == 0 {
			parsed = pyx.JsonObj{{K: "total_input_tokens", V: int64(0)}, {K: "total_output_tokens", V: int64(0)},
				{K: "total_cache_create_1h", V: int64(0)}, {K: "total_cache_create_5m", V: int64(0)},
				{K: "cache_hit_rate", V: int64(0)}, {K: "model_usage", V: pyx.JsonObj{}}, {K: "api_calls", V: int64(0)},
				{K: "message_count", V: int64(0)}}
		}
		inp, out := dbSvRouteKeyNum(parsed, "total_input_tokens"), dbSvRouteKeyNum(parsed, "total_output_tokens")
		cw1, cw5 := dbSvRouteKeyNum(parsed, "total_cache_create_1h"), dbSvRouteKeyNum(parsed, "total_cache_create_5m")
		childRead := pyx.I(0)
		apiCalls, has := pyx.JsonObjGet(parsed, "api_calls")
		if !has {
			dbSvRouteThrow("key")
		}
		// Billed child requests count as API calls, as in the baseline; messages
		// stay the parent's own.
		calls := pyx.I(0)
		if pyx.PtQTruthy(apiCalls) {
			calls = dbSvRouteNum(apiCalls)
		}
		usage := dbSvRouteMergeUsage(pyx.JsonObj{}, collect.ColGet(parsed, "model_usage"))
		breakdown := dbSvRouteMergeBreakdown(pyx.JsonObj{}, collect.ColGet(parsed, "model_usage_breakdown"))
		for _, child := range children {
			cp := ledgerpkg.ColParseSessionWindow(env, child, ws, dbSvRouteWindowEnd(child, we, w.endUS))
			if len(cp) == 0 {
				continue
			}
			cp = collect.ColParsedNetOfLedger(cp, ledger)
			inp = pyx.AddN(inp, dbSvRouteKeyNum(cp, "total_input_tokens"))
			out = pyx.AddN(out, dbSvRouteKeyNum(cp, "total_output_tokens"))
			cw1 = pyx.AddN(cw1, dbSvRouteKeyNum(cp, "total_cache_create_1h"))
			cw5 = pyx.AddN(cw5, dbSvRouteKeyNum(cp, "total_cache_create_5m"))
			childRead = pyx.AddN(childRead, dbSvRouteKeyNum(cp, "total_cache_read"))
			if v := collect.ColGet(cp, "api_calls"); pyx.PtQTruthy(v) {
				calls = pyx.AddN(calls, dbSvRouteNum(v))
			}
			usage = dbSvRouteMergeUsage(usage, collect.ColGet(cp, "model_usage"))
			breakdown = dbSvRouteMergeBreakdown(breakdown, collect.ColGet(cp, "model_usage_breakdown"))
		}
		if !calls.Truthy() && !pyx.AddN(inp, out).Truthy() {
			continue
		}
		if p.cost == nil {
			costComplete = false
		} else {
			costs = float64(costs + pyx.MaxN(pyx.Fl(0.0), pyx.Fl(floatOf(p.cost))).F)
		}
		mu, has := pyx.JsonObjGet(parsed, "model_usage")
		if !has {
			dbSvRouteThrow("key")
		}
		msgs, has := pyx.JsonObjGet(parsed, "message_count")
		if !has {
			dbSvRouteThrow("key")
		}
		read := pyx.AddN(pyx.Fl(dbSvRouteFloat(collect.ColGet(parsed, "total_cache_read"))), childRead)
		var hit any = int64(0)
		if inp.Truthy() {
			hit = dbSvRouteDiv(read, inp).F
		}
		rows = append(rows, []any{inp.Value(), out.Value(), cw5.Value(), cw1.Value(), hit,
			pyx.JsonDumps(mu, true, false), pyx.JsonDumps(usage, true, false),
			calls.Value(), dbSvRouteNum(msgs).Value(), pyx.JsonDumps(breakdown, true, false)})
	}
	total := int64(len(rows)) + missing
	var costShare any
	if costComplete && float64(costs+missingCost) > 0 {
		costShare = missingCost / float64(costs+missingCost)
	}
	if total == 0 || float64(missing)/float64(total) > 0.05 || (costShare != nil && costShare.(float64) > 0.05) {
		return nil
	}
	result := collect.ColTailPriceRows(c, rows, 0)
	if result != nil {
		result = quality.JsonObjSet(result, "coverage", pyx.JsonObj{{K: "priced_sessions", V: int64(len(rows))},
			{K: "total_sessions", V: total}, {K: "missing_recorded_cost_share", V: costShare}})
	}
	return result
}

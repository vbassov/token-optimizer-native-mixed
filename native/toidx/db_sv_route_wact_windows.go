//go:build windows

package main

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
)

const dbSvRouteSettledSlack = 86400.0 // weekly_activity._SETTLED_SLACK_SECONDS

// dbSvRouteSettledBefore is weekly_activity._settled_before(paths, start).
func dbSvRouteSettledBefore(paths []string, startUS int64) bool {
	cutoff := float64(float64(startUS)/1e6 - dbSvRouteSettledSlack)
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil || !(colStatMtime(st) < cutoff) {
			return false
		}
	}
	return true
}

// dbSvRouteMergeUsage is weekly_activity._merge_model_usage(into, extra).
func dbSvRouteMergeUsage(into jsonObj, extra any) jsonObj {
	if !ptQTruthy(extra) {
		return into
	}
	d, isDict := extra.(jsonObj)
	if !isDict {
		dbSvRouteThrow("attribute")
	}
	for _, kv := range d {
		value := 0.0
		if ptQTruthy(kv.v) {
			f, st := pyFloatAny(kv.v)
			if st != pyFloatOK {
				continue
			}
			value = f
		}
		if value > 0 {
			cur := 0.0
			if v, has := jsonObjGet(into, kv.k); has {
				cur = v.(float64)
			}
			into = jsonObjSet(into, kv.k, float64(cur+value))
		}
	}
	return into
}

// dbSvRouteMergeBreakdown is weekly_activity._merge_breakdown(into, extra).
func dbSvRouteMergeBreakdown(into jsonObj, extra any) jsonObj {
	if !ptQTruthy(extra) {
		return into
	}
	d, isDict := extra.(jsonObj)
	if !isDict {
		dbSvRouteThrow("attribute")
	}
	for _, kv := range d {
		parts, isDict := kv.v.(jsonObj)
		if !isDict {
			continue
		}
		target := jsonObj{}
		if v, has := jsonObjGet(into, kv.k); has {
			target = v.(jsonObj)
		}
		for _, p := range parts {
			_, isBool := p.v.(bool)
			n, isNum := ptQNumOf(p.v)
			cur, has := jsonObjGet(target, p.k)
			switch {
			case isNum && !isBool:
				base := pyI(0)
				if has {
					b, ok := ptQNumOf(cur)
					if _, curBool := cur.(bool); !ok && !curBool {
						ptQFail("db_sv_route_merge_breakdown_add") // <non-number> + number: TypeError
					}
					base = b
				}
				target = jsonObjSet(target, p.k, pyAddN(base, n).value())
			case p.k == "requests":
				if l, isList := p.v.([]any); isList {
					var merged []any
					if has && ptQTruthy(cur) {
						prev, isList := cur.([]any)
						if !isList {
							ptQFail("db_sv_route_merge_breakdown_list") // list(<non-list>)
						}
						merged = append(merged, prev...)
					}
					target = jsonObjSet(target, p.k, append(append([]any{}, merged...), l...))
					continue
				}
				if !has {
					target = jsonObjSet(target, p.k, p.v)
				}
			case !has:
				target = jsonObjSet(target, p.k, p.v)
			}
		}
		into = jsonObjSet(into, kv.k, target)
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
func dbSvRouteActivityPrice(c *dbCtx, db *sqlDB, w *dbSvRouteActWin) jsonObj {
	env := dbDetectColEnv(c)
	type entry struct{ name, date, last, cost any }
	var paths []entry
	known := map[string]bool{}
	for _, r := range dbSvRouteQuery(db, "SELECT jsonl_path, date, last_activity_day, cost_usd FROM session_log "+
		"WHERE input_tokens IS NOT NULL AND COALESCE(is_sidechain,0)=0") {
		paths = append(paths, entry{r[0], r[1], r[2], r[3]})
		known[resolveLoose(dbSvRouteStr(r[0], "db_sv_route_activity_path_type"))] = true
	}
	for _, f := range colFindAllJSONL(env) {
		if real := resolveLoose(f.Path); !known[real] {
			paths = append(paths, entry{f.Path, "", nil, nil})
			known[real] = true
		}
	}
	startDay := time.UnixMicro(w.startUS).UTC().Format("2006-01-02")
	endDay := time.UnixMicro(w.endUS).UTC().Format("2006-01-02")
	ws, we := dbCountedISOUTC(w.startUS), dbCountedISOUTC(w.endUS)
	floatOf := func(v any) float64 {
		if _, isBlob := v.([]byte); isBlob {
			ptQFail("db_sv_route_activity_cost_blob")
		}
		f, st := pyFloatAny(v)
		switch st {
		case pyFloatTypeError:
			dbSvRouteThrow("type")
		case pyFloatValueError:
			dbSvRouteThrow("value")
		}
		return f
	}
	var rows [][]any
	missing := int64(0)
	costs, missingCost, costComplete := 0.0, 0.0, true
	ledger := map[string]*colShare{}
	for _, p := range paths {
		name, isStr := p.name.(string)
		if !isStr {
			dbSvRouteThrow("type") // Path(<non-str>)
		}
		if _, err := os.Stat(name); err != nil {
			day := p.last
			if !ptQTruthy(day) {
				day = p.date
			}
			if (ptQTruthy(day) && dbSvRouteStr(day, "db_sv_route_activity_day_type") < startDay) ||
				(ptQTruthy(p.date) && dbSvRouteStr(p.date, "db_sv_route_activity_day_type") > endDay) {
				continue
			}
			missing++
			if p.cost == nil {
				costComplete = false
			} else {
				missingCost = float64(missingCost + pyMaxN(pyFl(0.0), pyFl(floatOf(p.cost))).f)
			}
			continue
		}
		children := colFindSubagentJSONL(name)
		if dbSvRouteSettledBefore(append([]string{name}, children...), w.startUS) {
			continue
		}
		parsed := colParseSessionWindow(env, name, ws, dbSvRouteWindowEnd(name, we, w.endUS))
		if len(parsed) > 0 && ptQTruthy(colGet(parsed, "is_sidechain")) {
			continue
		}
		if len(parsed) > 0 {
			raw := colReqsOf(colGet(parsed, "request_usage"))
			parsed = colParsedNetOfLedger(parsed, ledger)
			// A reply an earlier copy already billed leaves the message count too.
			var replayed int64
			for _, n := range colReplayedReplies(raw, colReqsOf(colGet(parsed, "request_usage"))) {
				replayed += n
			}
			if replayed > 0 {
				have := dbSvRouteKeyNum(parsed, "message_count")
				parsed = jsonObjSet(colCopyObj(parsed), "message_count", max(0, dbSvRouteTrunc(have)-replayed))
			}
		}
		if len(parsed) == 0 {
			parsed = jsonObj{{"total_input_tokens", int64(0)}, {"total_output_tokens", int64(0)},
				{"total_cache_create_1h", int64(0)}, {"total_cache_create_5m", int64(0)},
				{"cache_hit_rate", int64(0)}, {"model_usage", jsonObj{}}, {"api_calls", int64(0)},
				{"message_count", int64(0)}}
		}
		inp, out := dbSvRouteKeyNum(parsed, "total_input_tokens"), dbSvRouteKeyNum(parsed, "total_output_tokens")
		cw1, cw5 := dbSvRouteKeyNum(parsed, "total_cache_create_1h"), dbSvRouteKeyNum(parsed, "total_cache_create_5m")
		childRead := pyI(0)
		apiCalls, has := jsonObjGet(parsed, "api_calls")
		if !has {
			dbSvRouteThrow("key")
		}
		// Billed child requests count as API calls, as in the baseline; messages
		// stay the parent's own.
		calls := pyI(0)
		if ptQTruthy(apiCalls) {
			calls = dbSvRouteNum(apiCalls)
		}
		usage := dbSvRouteMergeUsage(jsonObj{}, colGet(parsed, "model_usage"))
		breakdown := dbSvRouteMergeBreakdown(jsonObj{}, colGet(parsed, "model_usage_breakdown"))
		for _, child := range children {
			cp := colParseSessionWindow(env, child, ws, dbSvRouteWindowEnd(child, we, w.endUS))
			if len(cp) == 0 {
				continue
			}
			cp = colParsedNetOfLedger(cp, ledger)
			inp = pyAddN(inp, dbSvRouteKeyNum(cp, "total_input_tokens"))
			out = pyAddN(out, dbSvRouteKeyNum(cp, "total_output_tokens"))
			cw1 = pyAddN(cw1, dbSvRouteKeyNum(cp, "total_cache_create_1h"))
			cw5 = pyAddN(cw5, dbSvRouteKeyNum(cp, "total_cache_create_5m"))
			childRead = pyAddN(childRead, dbSvRouteKeyNum(cp, "total_cache_read"))
			if v := colGet(cp, "api_calls"); ptQTruthy(v) {
				calls = pyAddN(calls, dbSvRouteNum(v))
			}
			usage = dbSvRouteMergeUsage(usage, colGet(cp, "model_usage"))
			breakdown = dbSvRouteMergeBreakdown(breakdown, colGet(cp, "model_usage_breakdown"))
		}
		if !calls.truthy() && !pyAddN(inp, out).truthy() {
			continue
		}
		if p.cost == nil {
			costComplete = false
		} else {
			costs = float64(costs + pyMaxN(pyFl(0.0), pyFl(floatOf(p.cost))).f)
		}
		mu, has := jsonObjGet(parsed, "model_usage")
		if !has {
			dbSvRouteThrow("key")
		}
		msgs, has := jsonObjGet(parsed, "message_count")
		if !has {
			dbSvRouteThrow("key")
		}
		read := pyAddN(pyFl(dbSvRouteFloat(colGet(parsed, "total_cache_read"))), childRead)
		var hit any = int64(0)
		if inp.truthy() {
			hit = dbSvRouteDiv(read, inp).f
		}
		rows = append(rows, []any{inp.value(), out.value(), cw5.value(), cw1.value(), hit,
			jsonDumps(mu, true, false), jsonDumps(usage, true, false),
			calls.value(), dbSvRouteNum(msgs).value(), jsonDumps(breakdown, true, false)})
	}
	total := int64(len(rows)) + missing
	var costShare any
	if costComplete && float64(costs+missingCost) > 0 {
		costShare = missingCost / float64(costs+missingCost)
	}
	if total == 0 || float64(missing)/float64(total) > 0.05 || (costShare != nil && costShare.(float64) > 0.05) {
		return nil
	}
	result := colTailPriceRows(c, rows, 0)
	if result != nil {
		result = jsonObjSet(result, "coverage", jsonObj{{"priced_sessions", int64(len(rows))},
			{"total_sessions", total}, {"missing_recorded_cost_share", costShare}})
	}
	return result
}

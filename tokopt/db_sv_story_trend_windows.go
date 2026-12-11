//go:build windows

package main

// db_sv_story_trend_windows.go: savings.cost_per_message_trend (unit "savings-story").
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	cost_per_message_trend.query / index_rows                         dbSvStoryCostTrend
//	like_for_like.model_key / empty_classes / add_parts / _num /
//	  value_model_classes (usd and coverage)                          below
//
// _dashboard_savings_data wraps the query in `except Exception: []`: an unreadable
// trends.db or a failing session_activity view gives the empty list.

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
)

// dbSvStoryClasses is like_for_like._CLASSES.
var dbSvStoryClasses = []string{"fresh_input", "cache_read", "cache_create_5m", "cache_create_1h", "output", "unsplit"}

// dbSvStoryLFLNum is like_for_like._num(v): float(v or 0.0), 0.0 where that raises.
func dbSvStoryLFLNum(v any) float64 {
	if !ptQTruthy(v) {
		return 0.0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		return 0.0
	}
	return f
}

// dbSvStoryModelKey is like_for_like.model_key(facade, model) ("" = None).
func dbSvStoryModelKey(model string) string {
	stripped := stripSpace(model)
	if stripped == "" {
		return ""
	}
	key, ok := colNormalizeModelName(model)
	if !ok {
		key = ""
	}
	if key == "sonnet_legacy" {
		key = "sonnet"
	}
	if key != "" {
		return key
	}
	return ptQLower(stripped)
}

// dbSvStoryClassMap is {model_group: class bucket} in insertion order.
type dbSvStoryClassMap struct {
	keys []string
	vals map[string]map[string]float64
}

func (m *dbSvStoryClassMap) bucket(k string) map[string]float64 {
	if m.vals == nil {
		m.vals = map[string]map[string]float64{}
	}
	b, ok := m.vals[k]
	if !ok {
		b = map[string]float64{}
		for _, c := range dbSvStoryClasses {
			b[c] = 0.0
		}
		m.vals[k] = b
		m.keys = append(m.keys, k)
	}
	return b
}

// dbSvStoryAddParts is like_for_like.add_parts(classes, parts) (multiplier 1.0).
func dbSvStoryAddParts(b map[string]float64, parts jsonObj) {
	get := func(k string) float64 { return dbSvStoryLFLNum(ptQGet(parts, k, nil)) }
	cc, write1, write5 := get("cache_create"), get("cache_create_1h"), get("cache_create_5m")
	write5 = float64(write5 + pyMaxN(pyFl(0.0), pyFl(float64(float64(cc-write1)-write5))).f)
	b["fresh_input"] = float64(b["fresh_input"] + float64(float64(get("fresh_input")+get("input"))*1.0))
	b["cache_read"] = float64(b["cache_read"] + float64(get("cache_read")*1.0))
	b["cache_create_5m"] = float64(b["cache_create_5m"] + float64(write5*1.0))
	b["cache_create_1h"] = float64(b["cache_create_1h"] + float64(write1*1.0))
	b["output"] = float64(b["output"] + float64(get("output")*1.0))
	b["unsplit"] = float64(b["unsplit"] + float64(get("unsplit")*1.0))
}

// dbSvStoryValue is like_for_like.value_model_classes(facade, classes): usd and coverage;
// ok=false is None.
func dbSvStoryValue(c *dbCtx, m *dbSvStoryClassMap) (usd, coverage float64, ok bool) {
	priced, all := 0.0, 0.0
	for _, key := range m.keys {
		parts := m.vals[key]
		vol := make([]pyNum, len(dbSvStoryClasses))
		for i, k := range dbSvStoryClasses {
			vol[i] = pyFl(parts[k])
		}
		volume := pySumN(vol...).f
		if volume <= 0 {
			continue
		}
		all = float64(all + volume)
		rates := dbPricingClassRates(c, dbPricingRoutingReferenceModel(c, key))
		if len(rates) == 0 {
			continue
		}
		mul := func(k, r string) float64 { return float64(parts[k] * rates[r]) }
		cost := float64(mul("fresh_input", "fresh_input") + mul("output", "output"))
		cost = float64(cost + mul("cache_read", "cache_read"))
		cost = float64(cost + mul("cache_create_5m", "cache_create_5m"))
		cost = float64(cost + mul("cache_create_1h", "cache_create_1h"))
		cost = float64(cost + mul("unsplit", "fresh_input"))
		cost = cost / 1_000_000.0
		usd = float64(usd + cost)
		priced = float64(priced + volume)
	}
	if all <= 0 {
		return 0, 0, false
	}
	return usd, priced / all, true
}

// dbSvStoryMessages is int(messages or 0) of a session_activity value; ok=false where it
// raises (the row is skipped).
func dbSvStoryMessages(v any) (int64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, true
	case int64:
		return x, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return pyTruncInt(x), true
	case string:
		if x == "" {
			return 0, true
		}
		n, err := strconv.ParseInt(stripSpace(x), 10, 64)
		if err != nil {
			if strings.ContainsAny(x, "_+") {
				ptQFail("db_sv_story_messages_str")
			}
			return 0, false
		}
		return n, true
	}
	ptQFail("db_sv_story_messages_type") // int(bytes) parses digits
	return 0, false
}

// dbSvStoryCostTrend mirrors cost_per_message_trend.query(conn) under the payload's
// `except Exception: []`.
func dbSvStoryCostTrend(c *dbCtx) []any {
	db, err := c.DB()
	if err != nil {
		return []any{}
	}
	if colEnsureActivityView(db) != nil {
		return []any{}
	}
	rows, err := db.query("SELECT date, message_count, model_usage_breakdown_json FROM session_activity " +
		"WHERE COALESCE(is_sidechain,0)=0 ORDER BY date")
	if err != nil {
		if colDBErr(err) == nil {
			panic(err)
		}
		return []any{}
	}
	cost := map[string]float64{}
	msgs := map[string]int64{}
	var months []string
	for _, r := range rows {
		day, raw := r[0], r[2]
		messages, ok := dbSvStoryMessages(r[1])
		if !ok {
			continue
		}
		var models any
		switch x := raw.(type) {
		case string:
			if x != "" {
				v, err := jsonLoads(x)
				if errors.Is(err, errPyJSONUnsure) {
					ptQFail("db_sv_story_trend_json")
				}
				if err != nil {
					continue // ValueError
				}
				models = v
			} else {
				models = jsonObj{}
			}
		default:
			if dbPricingSQLTruthy(raw) {
				models = raw
			} else {
				models = jsonObj{}
			}
		}
		obj, isDict := models.(jsonObj)
		if !dbPricingSQLTruthy(day) || messages < 0 || !isDict {
			continue
		}
		dayStr, isStr := day.(string)
		if !isStr {
			ptQFail("db_sv_story_trend_day_type")
		}
		classes := &dbSvStoryClassMap{}
		for _, kv := range obj {
			key := dbSvStoryModelKey(kv.k)
			parts, isParts := kv.v.(jsonObj)
			if key != "" && isParts {
				dbSvStoryAddParts(classes.bucket(key), parts)
			}
		}
		usd, coverage, ok := dbSvStoryValue(c, classes)
		if !ok || coverage < 0.80 || math.IsNaN(usd) || math.IsInf(usd, 0) {
			continue
		}
		month := runeHead(dayStr, 7)
		if _, seen := msgs[month]; !seen {
			months = append(months, month)
			msgs[month] = 0
		}
		cost[month] = float64(cost[month] + usd)
		msgs[month] = pyAddN(pyI(msgs[month]), pyI(messages)).i
	}
	sort.Strings(months)
	type point struct {
		month string
		value float64
	}
	var values []point
	for _, m := range months {
		if msgs[m] != 0 && cost[m] > 0 {
			values = append(values, point{m, cost[m] / pyI(msgs[m]).float()})
		}
	}
	out := []any{}
	if len(values) == 0 {
		return out
	}
	base := values[0].value
	for _, p := range values {
		idx := pyRoundN(pyFl(float64(float64(p.value/base)*100)), 1).f
		out = append(out, jsonObj{{"month", p.month}, {"index", idx}, {"price_basis", "current_model_reference"}})
	}
	return out
}

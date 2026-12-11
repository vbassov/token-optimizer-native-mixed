//go:build windows

package analytics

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbSvStoryClasses is like_for_like._CLASSES.
var dbSvStoryClasses = []string{"fresh_input", "cache_read", "cache_create_5m", "cache_create_1h", "output", "unsplit"}

// dbSvStoryLFLNum is like_for_like._num(v): float(v or 0.0), 0.0 where that raises.
func dbSvStoryLFLNum(v any) float64 {
	if !pyx.PtQTruthy(v) {
		return 0.0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		return 0.0
	}
	return f
}

// dbSvStoryModelKey is like_for_like.model_key(facade, model) ("" = None).
func dbSvStoryModelKey(model string) string {
	stripped := pyx.StripSpace(model)
	if stripped == "" {
		return ""
	}
	key, ok := prices.ColNormalizeModelName(model)
	if !ok {
		key = ""
	}
	if key == "sonnet_legacy" {
		key = "sonnet"
	}
	if key != "" {
		return key
	}
	return pyx.PtQLower(stripped)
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
func dbSvStoryAddParts(b map[string]float64, parts pyx.JsonObj) {
	get := func(k string) float64 { return dbSvStoryLFLNum(pyx.PtQGet(parts, k, nil)) }
	cc, write1, write5 := get("cache_create"), get("cache_create_1h"), get("cache_create_5m")
	write5 = float64(write5 + pyx.MaxN(pyx.Fl(0.0), pyx.Fl(float64(float64(cc-write1)-write5))).F)
	b["fresh_input"] = float64(b["fresh_input"] + float64(float64(get("fresh_input")+get("input"))*1.0))
	b["cache_read"] = float64(b["cache_read"] + float64(get("cache_read")*1.0))
	b["cache_create_5m"] = float64(b["cache_create_5m"] + float64(write5*1.0))
	b["cache_create_1h"] = float64(b["cache_create_1h"] + float64(write1*1.0))
	b["output"] = float64(b["output"] + float64(get("output")*1.0))
	b["unsplit"] = float64(b["unsplit"] + float64(get("unsplit")*1.0))
}

// dbSvStoryValue is like_for_like.value_model_classes(facade, classes): usd and coverage;
// ok=false is None.
func dbSvStoryValue(c *dbcore.DbCtx, m *dbSvStoryClassMap) (usd, coverage float64, ok bool) {
	priced, all := 0.0, 0.0
	for _, key := range m.keys {
		parts := m.vals[key]
		vol := make([]pyx.Num, len(dbSvStoryClasses))
		for i, k := range dbSvStoryClasses {
			vol[i] = pyx.Fl(parts[k])
		}
		volume := pyx.SumN(vol...).F
		if volume <= 0 {
			continue
		}
		all = float64(all + volume)
		rates := dbcore.DbPricingClassRates(c, dbcore.DbPricingRoutingReferenceModel(c, key))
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
		return pyx.TruncInt(x), true
	case string:
		if x == "" {
			return 0, true
		}
		n, err := strconv.ParseInt(pyx.StripSpace(x), 10, 64)
		if err != nil {
			if strings.ContainsAny(x, "_+") {
				pyx.PtQFail("db_sv_story_messages_str")
			}
			return 0, false
		}
		return n, true
	}
	pyx.PtQFail("db_sv_story_messages_type") // int(bytes) parses digits
	return 0, false
}

// dbSvStoryCostTrend mirrors cost_per_message_trend.query(conn) under the payload's
// `except Exception: []`.
func dbSvStoryCostTrend(c *dbcore.DbCtx) []any {
	db, err := c.DB()
	if err != nil {
		return []any{}
	}
	if store.ColEnsureActivityView(db) != nil {
		return []any{}
	}
	rows, err := db.Query("SELECT date, message_count, model_usage_breakdown_json FROM session_activity " +
		"WHERE COALESCE(is_sidechain,0)=0 ORDER BY date")
	if err != nil {
		if store.ColDBErr(err) == nil {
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
				v, err := pyx.JsonLoads(x)
				if errors.Is(err, pyx.ErrPyJSONUnsure) {
					pyx.PtQFail("db_sv_story_trend_json")
				}
				if err != nil {
					continue // ValueError
				}
				models = v
			} else {
				models = pyx.JsonObj{}
			}
		default:
			if dbcore.DbPricingSQLTruthy(raw) {
				models = raw
			} else {
				models = pyx.JsonObj{}
			}
		}
		obj, isDict := models.(pyx.JsonObj)
		if !dbcore.DbPricingSQLTruthy(day) || messages < 0 || !isDict {
			continue
		}
		dayStr, isStr := day.(string)
		if !isStr {
			pyx.PtQFail("db_sv_story_trend_day_type")
		}
		classes := &dbSvStoryClassMap{}
		for _, kv := range obj {
			key := dbSvStoryModelKey(kv.K)
			parts, isParts := kv.V.(pyx.JsonObj)
			if key != "" && isParts {
				dbSvStoryAddParts(classes.bucket(key), parts)
			}
		}
		usd, coverage, ok := dbSvStoryValue(c, classes)
		if !ok || coverage < 0.80 || math.IsNaN(usd) || math.IsInf(usd, 0) {
			continue
		}
		month := pyx.RuneHead(dayStr, 7)
		if _, seen := msgs[month]; !seen {
			months = append(months, month)
			msgs[month] = 0
		}
		cost[month] = float64(cost[month] + usd)
		msgs[month] = pyx.AddN(pyx.I(msgs[month]), pyx.I(messages)).I
	}
	sort.Strings(months)
	type point struct {
		month string
		value float64
	}
	var values []point
	for _, m := range months {
		if msgs[m] != 0 && cost[m] > 0 {
			values = append(values, point{m, cost[m] / pyx.I(msgs[m]).Float()})
		}
	}
	out := []any{}
	if len(values) == 0 {
		return out
	}
	base := values[0].value
	for _, p := range values {
		idx := pyx.RoundN(pyx.Fl(float64(float64(p.value/base)*100)), 1).F
		out = append(out, pyx.JsonObj{{K: "month", V: p.month}, {K: "index", V: idx}, {K: "price_basis", V: "current_model_reference"}})
	}
	return out
}

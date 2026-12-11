package main

// db_small_ttl_windows.go: the small-ttl unit (native/dashboard-contract.md, unit "small-ttl"):
// ttl_period_summary, the 7- and 30-day cache-write TTL mix.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	dashboard._build_ttl_period_summary(period_days)       dbSmallTTLSummary
//	the generate_standalone_dashboard loop over (7, 30)    dbSmallTTLBuild
//	ttl_period.base_trends                                 dbTrendsBase (db_trends_windows.go)
//
// Each period runs the trends query again (with its read-path upkeep), as Python does.

import (
	"strconv"
	"strings"
)

func init() {
	dbRegister(dbUnit{ID: "small-ttl", Keys: []string{"ttl_period_summary"}, Deps: []string{"snapshot"}, Build: dbSmallTTLBuild})
}

func dbSmallTTLBuild(c *dbCtx) (out jsonObj, err error) {
	defer dbGuard(dbTrendsGuard)
	var list []any
	for _, period := range []int{7, 30} {
		var summary jsonObj
		if dbTrendsTry(func() { summary = dbSmallTTLSummary(c, period) }) != "" {
			summary = dbSmallTTLDict(strconv.Itoa(period)+"d: unavailable", period, 0, 0, 0)
		}
		list = append(list, summary)
	}
	return jsonObj{{"ttl_period_summary", list}}, nil
}

func dbSmallTTLDict(label string, period int, mixed, five, hour int64) jsonObj {
	return jsonObj{
		{"label", label},
		{"period_days", int64(period)},
		{"mixed_sessions", mixed},
		{"five_only_sessions", five},
		{"one_hour_only_sessions", hour},
	}
}

// dbSmallTTLSummary is dashboard._build_ttl_period_summary(period_days).
func dbSmallTTLSummary(c *dbCtx, period int) jsonObj {
	p := strconv.Itoa(period)
	trends := dbTrendsBase(c, period)
	if len(trends) == 0 {
		return dbSmallTTLDict(p+"d: no cache-write data", period, 0, 0, 0)
	}
	var mixed, five, hour int64
	daily, has := jsonObjGet(trends, "daily")
	days, _ := daily.([]any)
	if has && days == nil && daily != nil {
		ptQFail("db_small_ttl_daily_not_list")
	}
	for _, day := range days {
		details, _ := jsonObjGet(dbTrendsDict(day), "session_details")
		list, _ := details.([]any)
		for _, s := range list {
			session := dbTrendsDict(s)
			if ptQTruthy(ssStructObjVal(session, "continuation")) {
				continue
			}
			h := ptQTruthy(ssStructObjVal(session, "cache_create_1h_tokens"))
			m := ptQTruthy(ssStructObjVal(session, "cache_create_5m_tokens"))
			switch {
			case h && m:
				mixed++
			case m:
				five++
			case h:
				hour++
			}
		}
	}
	label := p + "d: all 1h-only"
	if mixed != 0 || five != 0 {
		var parts []string
		if mixed != 0 {
			parts = append(parts, strconv.FormatInt(mixed, 10)+" mixed")
		}
		if five != 0 {
			parts = append(parts, strconv.FormatInt(five, 10)+" 5m-only")
		}
		label = p + "d: " + strings.Join(parts, ", ")
	}
	return dbSmallTTLDict(label, period, mixed, five, hour)
}

package analytics

// db_small_ttl_windows.go: the small-ttl unit (dashboard-contract.md, unit "small-ttl"):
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "small-ttl", Keys: []string{"ttl_period_summary"}, Deps: []string{"snapshot"}, Build: dbSmallTTLBuild})
}

func dbSmallTTLBuild(c *dbcore.DbCtx) (out pyx.JsonObj, err error) {
	defer dbcore.DbGuard(dbcore.DbTrendsGuard)
	var list []any
	for _, period := range []int{7, 30} {
		var summary pyx.JsonObj
		if dbTrendsTry(func() { summary = dbSmallTTLSummary(c, period) }) != "" {
			summary = dbSmallTTLDict(strconv.Itoa(period)+"d: unavailable", period, 0, 0, 0)
		}
		list = append(list, summary)
	}
	return pyx.JsonObj{{K: "ttl_period_summary", V: list}}, nil
}

func dbSmallTTLDict(label string, period int, mixed, five, hour int64) pyx.JsonObj {
	return pyx.JsonObj{
		{K: "label", V: label},
		{K: "period_days", V: int64(period)},
		{K: "mixed_sessions", V: mixed},
		{K: "five_only_sessions", V: five},
		{K: "one_hour_only_sessions", V: hour},
	}
}

// dbSmallTTLSummary is dashboard._build_ttl_period_summary(period_days).
func dbSmallTTLSummary(c *dbcore.DbCtx, period int) pyx.JsonObj {
	p := strconv.Itoa(period)
	trends := dbTrendsBase(c, period)
	if len(trends) == 0 {
		return dbSmallTTLDict(p+"d: no cache-write data", period, 0, 0, 0)
	}
	var mixed, five, hour int64
	daily, has := pyx.JsonObjGet(trends, "daily")
	days, _ := daily.([]any)
	if has && days == nil && daily != nil {
		pyx.PtQFail("db_small_ttl_daily_not_list")
	}
	for _, day := range days {
		details, _ := pyx.JsonObjGet(dbTrendsDict(day), "session_details")
		list, _ := details.([]any)
		for _, s := range list {
			session := dbTrendsDict(s)
			if pyx.PtQTruthy(settings.SsStructObjVal(session, "continuation")) {
				continue
			}
			h := pyx.PtQTruthy(settings.SsStructObjVal(session, "cache_create_1h_tokens"))
			m := pyx.PtQTruthy(settings.SsStructObjVal(session, "cache_create_5m_tokens"))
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

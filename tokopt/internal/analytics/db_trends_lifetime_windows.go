//go:build windows

package analytics

// db_trends_lifetime_windows.go: the whole logged history, for the dashboard's
// always-visible "All logged history" card (no Python twin).
//
// trends.db keeps a session's row after its transcript is rotated away, with
// the per-day, per-model usage (daily_usage_json: the main thread and its
// subagents, each request once), so the totals since the first logged day
// survive the rotation. The tokens and the cost use that one basis, the one
// the per-day costs of the trends window are priced from.

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// dbTrendsLifetime is the trends dict's "lifetime" block: sessions, the four
// token classes, the cost at tier and the first and last logged day. Sessions
// with no per-day usage (rows from before it was stored) are counted apart:
// their tokens cannot be priced by day.
func dbTrendsLifetime(c *dbcore.Ctx, db *platform.SQLDB, tier string) pyx.Dict {
	cols := dbTrendsColumns(db)
	if !cols["daily_usage_json"] {
		return nil
	}
	parent, side := "NULL", "0"
	if cols["parent_daily_usage_json"] {
		parent = "parent_daily_usage_json"
	}
	if cols["is_sidechain"] {
		side = "COALESCE(is_sidechain,0)"
	}
	var sessions, undated, fresh, cacheWrite, cacheRead, output, priced, unpriced int64
	cost := 0.0
	first, last := "", ""
	for _, r := range dbTrendsQ(db, "SELECT daily_usage_json, "+parent+" FROM session_log WHERE "+side+"=0 ORDER BY id") {
		du := dbcore.PricingSafeJSONDict(r[0])
		if len(du) == 0 {
			du = dbcore.PricingSafeJSONDict(r[1])
		}
		days := store.ColActivityDays(du)
		if len(days) == 0 {
			undated++
			continue
		}
		sessions++
		valid := map[string]bool{}
		for _, d := range days {
			valid[d] = true
			if first == "" || d < first {
				first = d
			}
			if d > last {
				last = d
			}
		}
		for _, kv := range du {
			models, ok := kv.V.(pyx.Dict)
			if !ok || !valid[kv.K] {
				continue
			}
			cost += dbcore.PricingCostFromBreakdown(c, models, tier, nil, nil)
			p, u := DbTrendsPriceBuckets(c, models, tier)
			priced, unpriced = priced+p, unpriced+u
			for _, m := range models {
				b, ok := m.V.(pyx.Dict)
				if !ok {
					continue
				}
				fresh += dbTrendsInt(pyx.DictGetOr(b, "fresh_input", nil))
				cacheWrite += dbTrendsInt(pyx.DictGetOr(b, "cache_create", nil))
				cacheRead += dbTrendsInt(pyx.DictGetOr(b, "cache_read", nil))
				output += dbTrendsInt(pyx.DictGetOr(b, "output", nil))
			}
		}
	}
	if sessions == 0 {
		return nil
	}
	return pyx.Dict{
		{K: "first_day", V: first},
		{K: "last_day", V: last},
		{K: "sessions", V: sessions},
		{K: "undated_sessions", V: undated},
		{K: "fresh_input", V: fresh},
		{K: "cache_write", V: cacheWrite},
		{K: "cache_read", V: cacheRead},
		{K: "output", V: output},
		{K: "total_tokens", V: fresh + cacheWrite + cacheRead + output},
		{K: "cost_usd", V: pyx.RoundN(pyx.Fl(cost), 2).Value()},
		{K: "cost_priced_tokens", V: priced},
		{K: "cost_unpriced_tokens", V: unpriced},
		{K: "basis", V: "per-day usage of every logged session, its subagents included, each request once"},
	}
}

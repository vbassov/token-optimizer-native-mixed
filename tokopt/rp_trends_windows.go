//go:build windows

package main

// rp_trends_windows.go: `trends`, `compression-stats` and `cache-report`
// (skills/token-optimizer/scripts/_measure/cli.py main() branches;
// dashboard.py usage_trends; trends.py _get_compression_coverage,
// _coverage_feature_label, _cohort_tripwire_state, _read_tripwire_sidecar,
// _valid_tripwire_payload). The data comes from the dashboard units:
// dbTrendsCollectData (trends), dbSvCoreCompressionSummary (savings-core),
// dbCacheTTLWasteCached (cache).
//
// Hand-offs: a --days value outside int64, a compression-coverage query error (Python prints its
// message), and whatever the reused units refuse. The trends read path writes
// what Python writes (migrations, upkeep) before it can hand off.

import (
	"math/big"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// rpDaysJSON is the shared --days/--json loop of `trends` and `savings`;
// exit >= 0 ends the command (the error is already in o).
func rpDaysJSON(o *rpOut, args []string) (days int64, asJSON bool, exit int) {
	days = 30
	for i := 1; i < len(args); {
		switch {
		case args[i] == "--days" && i+1 < len(args):
			n, ok := exPyInt(args[i+1])
			if !ok {
				o.P("[Error] Invalid --days value: " + args[i+1])
				return 0, false, 1
			}
			if n.Cmp(big.NewInt(1)) < 0 {
				o.P("[Error] --days must be a positive integer.")
				return 0, false, 1
			}
			if !n.IsInt64() || n.Int64() > 3_000_000 {
				pyx.PtQFail("--days beyond the date range")
			}
			days = n.Int64()
			i += 2
		case args[i] == "--json":
			asJSON = true
			i++
		default:
			o.P("[Error] Unknown flag: " + args[i])
			return 0, false, 1
		}
	}
	return days, asJSON, -1
}

// rpDaysLoose is the `--days N` scan of compression-stats / cache-report /
// keepwarm-*: every pair is tried, a bad value is ignored.
func rpDaysLoose(args []string, def int64) int64 {
	days := def
	for i, a := range args {
		if a == "--days" && i+1 < len(args) {
			n, ok := exPyInt(args[i+1])
			if !ok {
				continue
			}
			if !n.IsInt64() {
				pyx.PtQFail("--days outside int64")
			}
			days = n.Int64()
		}
	}
	return days
}

// ---- trends ------------------------------------------------------------------------------------

func runTrendsCmd(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		days, asJSON, exit := rpDaysJSON(o, append([]string{"trends"}, args...))
		if exit >= 0 {
			return exit
		}
		c := rpDbCtx()
		defer c.Close()
		c.Days = int(days)
		res := dbTrendsCollectData(c, int(days))
		if res == nil {
			o.P("\nNo session logs found in the last " + rpStr(days) + " days.")
			o.P("Looked in: " + filepath.Join(c.ClaudeDir, "projects", "*", "*.jsonl"))
			return 0
		}
		trends, ok := res.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("trends that are not a dict")
		}
		if asJSON {
			o.P(quality.JsonDumpsIndent(settings.SsStructObjDel(append(pyx.JsonObj{}, trends...), "trajectory"), true))
			return 0
		}
		rpTrendsText(o, trends, days)
		return 0
	})
}

// rpFmtTokens is usage_trends._fmt_tokens(n).
func rpFmtTokens(v any) string {
	n := rpNum(v)
	switch {
	case pyx.GE(n, pyx.I(1_000_000)):
		return rpF(pyx.DivN(n, pyx.I(1_000_000)).Value(), ".1f") + "M"
	case pyx.GE(n, pyx.I(1_000)):
		return rpF(pyx.DivN(n, pyx.I(1_000)).Value(), ".0f") + "K"
	}
	if n.IsF {
		return rpStr(pyx.TruncInt(n.F))
	}
	return rpStr(n.I)
}

// rpSortedByCountDesc is sorted(d.items(), key=lambda x: -x[1]) (stable).
func rpSortedByCountDesc(d pyx.JsonObj) pyx.JsonObj {
	items := append(pyx.JsonObj{}, d...)
	sort.SliceStable(items, func(i, j int) bool { return pyx.GT(rpNum(items[i].V), rpNum(items[j].V)) })
	return items
}

func rpDots(name string, width int) string {
	return strings.Repeat(".", max(2, width-pyx.RuneLen(name)))
}

func rpTrendsText(o *rpOut, t pyx.JsonObj, days int64) {
	sessions := rpIdx(t, "session_count")
	avgDur := rpIdx(t, "avg_duration_minutes")
	avgIn := rpIdx(t, "avg_input_tokens")
	avgOut := rpIdx(t, "avg_output_tokens")
	o.P("\nUSAGE TRENDS (last " + rpStr(days) + " days)")
	o.P(strings.Repeat("=", 55))
	o.P("\n  Sessions: " + rpStr(sessions) + " | Avg duration: " + rpF(avgDur, ".0f") + " min | Avg tokens/session: " +
		rpFmtTokens(avgIn) + " in (incl. cache reads) / " + rpFmtTokens(avgOut) + " out")

	skills := rpIdx(t, "skills")
	used := rpIdx(skills, "used")
	installed := rpIdx(skills, "installed_count")
	never := rpIdx(skills, "never_used")
	o.P("\nSKILLS")
	if pyx.PtQTruthy(used) {
		u := rpDict(used)
		o.P("  Used (" + rpStr(int64(len(u))) + " of " + rpStr(installed) + " installed):")
		items := rpSortedByCountDesc(u)
		if len(items) > 15 {
			items = items[:15]
		}
		for _, kv := range items {
			cnt := rpNum(kv.V)
			s := "s"
			if !cnt.IsF && cnt.I == 1 || cnt.IsF && cnt.F == 1 {
				s = ""
			}
			o.P("    " + ledger.ColStripANSI(kv.K) + " " + rpDots(kv.K, 30) + " " + cnt.Str() + " session" + s)
		}
		if len(u) > 15 {
			o.P("    ... and " + rpStr(int64(len(u)-15)) + " more")
		}
	} else {
		o.P("  No skill invocations found in " + rpStr(sessions) + " sessions.")
	}

	if pyx.PtQTruthy(never) {
		var names []string
		for _, n := range rpListAny(never) {
			s, ok := n.(string)
			if !ok {
				pyx.PtQFail("skill name that is not a str")
			}
			names = append(names, s)
		}
		sort.Strings(names)
		o.P("\n  Never used (last " + rpStr(days) + " days):")
		line := "    "
		for i, name := range names {
			add := name
			if i < len(names)-1 {
				add += ", "
			}
			if pyx.RuneLen(line)+pyx.RuneLen(add) > 72 {
				o.P(strings.TrimRight(line, ", "))
				line = "    " + add
			} else {
				line += add
			}
		}
		if pyx.StripSpace(line) != "" {
			o.P(strings.TrimRight(line, ", "))
		}
		o.P("    (" + rpStr(int64(len(names))) + " skills, ~" + rpF(int64(len(names))*100, ",") + " tokens overhead)")
	}

	if sub := rpIdx(t, "subagents"); pyx.PtQTruthy(sub) {
		o.P("\nSUBAGENTS")
		for _, kv := range rpSortedByCountDesc(rpDict(sub)) {
			o.P("  " + ledger.ColStripANSI(kv.K) + " " + rpDots(kv.K, 30) + " " + rpNum(kv.V).Str() + " spawned")
		}
	}

	if mix := rpIdx(t, "model_mix"); pyx.PtQTruthy(mix) {
		o.P("\nMODEL MIX (share of tokens, excl. cache reads)")
		m := rpDict(mix)
		vals := make([]pyx.Num, len(m))
		for i, kv := range m {
			vals[i] = rpNum(kv.V)
		}
		grand := pyx.SumN(vals...)
		for _, kv := range rpSortedByCountDesc(m) {
			var pct any = int64(0)
			if grand.Truthy() {
				pct = pyx.MulN(pyx.DivN(rpNum(kv.V), grand), pyx.I(100)).Value()
			}
			o.P("  " + ledger.ColStripANSI(kv.K) + " " + rpDots(kv.K, 26) + " " + rpF(pct, ".0f") + "% of tokens (" + rpFmtTokens(kv.V) + ")")
		}
	}

	traj := rpGet(t, "trajectory", pyx.JsonObj{})
	if snaps := rpListAny(rpGet(traj, "snapshots", []any{})); len(snaps) > 0 {
		o.P("\nOVERHEAD TRAJECTORY (from saved snapshots)")
		for _, s := range snaps {
			ts := "unknown"
			if v := rpIdx(s, "timestamp"); pyx.PtQTruthy(v) {
				str, ok := v.(string)
				if !ok {
					pyx.PtQFail("snapshot timestamp that is not a str")
				}
				ts = pyx.RuneHead(str, 10)
			}
			o.P("  " + ts + ": " + rpF(rpIdx(s, "total"), ",") + " tokens (" + rpStr(rpIdx(s, "label")) + ")")
		}
		if cur := rpGet(traj, "current_total", int64(0)); pyx.PtQTruthy(cur) {
			latest := rpNum(rpIdx(snaps[len(snaps)-1], "total"))
			drift := pyx.SubN(rpNum(cur), latest)
			if pyx.GT(pyx.AbsN(drift), pyx.I(500)) {
				dir := ""
				if pyx.GT(drift, pyx.I(0)) {
					dir = "+"
				}
				o.P("  Today:  " + rpF(cur, ",") + " tokens (current)")
				o.P("  Drift since last snapshot: " + dir + rpF(drift.Value(), ",") + " tokens")
			}
		}
	}
	o.P("")
}

// ---- compression-stats -----------------------------------------------------------------------

var rpCompressionTiers = []string{"measured", "estimated", "opportunity"}

var rpTierDisplay = map[string]string{
	"measured":    "Measured (active compression)",
	"estimated":   "Estimated",
	"opportunity": "Opportunity (shadow, not active)",
}

// measure._COVERAGE_FEATURE_LABELS
var rpCoverageLabels = map[string]string{
	"bash_generic":             "Bash (unmatched output)",
	"first_read_skeleton":      "First-read skeleton",
	"first_read_edit_followup": "First-read edit follow-up",
	"cohort_demoted":           "Cohort auto-demoted (tripwire)",
	"loop_detection":           "Loop detection (warning)",
}

// rpCoverageLabel is trends._coverage_feature_label(feature).
func rpCoverageLabel(feature string) string {
	if feature == "agent_result_skeleton" {
		// measure._AGENT_RESULT_LABEL with archive_result._AGENT_RESULT_HARM_PCT = 39.1 (":.0f"
		// gives 39). Python falls back to "Agent/Task result (measure-only)" only when importing
		// archive_result fails, which a working install does not.
		return "Agent/Task result (measure-only, harm 39%)"
	}
	if l := rpCoverageLabels[feature]; l != "" {
		return l
	}
	if dbSvCoreV5[feature] || feature == "quality_nudge" {
		if l := dbSvCoreLabels[feature]; l != "" {
			return l
		}
	}
	return feature
}

// rpCompressionCoverage is trends._get_compression_coverage(days).
func rpCompressionCoverage(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	dbCountedInitDB(c)
	db, err := c.DB()
	if err != nil {
		pyx.PtQFail("trends.db unreadable") // Python reports the exception text under "error"
	}
	table := store.ColCountedTable(db, "compression_events")
	cutoff := dbSvCoreCutoffISO(c, days)
	rows, err := db.Query("SELECT feature, tier, COUNT(*) as cnt, "+
		"SUM(original_tokens) as orig, SUM(compressed_tokens) as comp, "+
		"AVG(compression_ratio) as avg_ratio, "+
		"SUM(CASE WHEN verified = 1 THEN 1 ELSE 0 END) as vcnt "+
		"FROM "+table+" WHERE timestamp >= ? "+
		"GROUP BY feature, tier", cutoff)
	if err != nil {
		pyx.PtQFail("compression coverage query failed") // Python: {"error": str(exc)}
	}
	tiers := map[string][]pyx.JsonObj{}
	available := false
	orZero := func(v any) pyx.Num {
		if v == nil {
			return pyx.I(0)
		}
		n, ok := pyx.PtQNumOf(v)
		if !ok {
			pyx.PtQFail("coverage aggregate that is not a number")
		}
		if !n.Truthy() {
			return pyx.I(0)
		}
		return n
	}
	for _, r := range rows {
		feature, isStr := r[0].(string)
		if !isStr {
			pyx.PtQFail("compression feature that is not a str")
		}
		if dbCoachNonSavingsFeatures[feature] {
			continue
		}
		cnt, orig, comp := orZero(r[2]), orZero(r[3]), orZero(r[4])
		tier := "estimated"
		if ts, isStr := r[1].(string); feature != "quality_nudge" && isStr &&
			(ts == "measured" || ts == "estimated" || ts == "opportunity") {
			tier = ts
		}
		realized := tier == "measured"
		avg := pyx.Fl(0.0)
		if r[5] != nil {
			a, ok := pyx.PtQNumOf(r[5])
			if !ok {
				pyx.PtQFail("avg ratio that is not a number")
			}
			if a.Truthy() {
				avg = a
			}
		}
		kind := "would_be"
		if realized {
			kind = "realized"
		}
		den := pyx.MaxN(cnt, pyx.I(1))
		tiers[tier] = append(tiers[tier], pyx.JsonObj{
			{K: "feature", V: feature},
			{K: "label", V: rpCoverageLabel(feature)},
			{K: "events", V: cnt.Value()},
			{K: "tokens_saved", V: pyx.MaxN(pyx.SubN(orig, comp), pyx.I(0)).Value()},
			{K: "ratio", V: pyx.RoundN(avg, 4).Value()},
			{K: "ratio_kind", V: kind},
			{K: "verified_pct", V: pyx.RoundN(pyx.DivN(pyx.MulN(pyx.I(100), orZero(r[6])), den), 1).Value()},
			{K: "shadow", V: !realized},
		})
		available = true
	}
	tierObj := pyx.JsonObj{}
	for _, t := range rpCompressionTiers {
		list := tiers[t]
		sort.SliceStable(list, func(i, j int) bool {
			return pyx.GT(rpNum(rpIdx(list[i], "events")), rpNum(rpIdx(list[j], "events")))
		})
		items := make([]any, len(list))
		for i, e := range list {
			items[i] = e
		}
		tierObj = append(tierObj, pyx.JsonKV{K: t, V: items})
	}
	return pyx.JsonObj{{K: "period_days", V: days}, {K: "tiers", V: tierObj}, {K: "first_read_proxy", V: nil}, {K: "available", V: available}}
}

// rpCohortTripwireState is trends._cohort_tripwire_state().
func rpCohortTripwireState(snapDir string) pyx.JsonObj {
	path := filepath.Join(snapDir, "cohort_tripwire.json")
	var demoted []any
	f := platform.PtQReadJSON(path, false)
	if f.State == platform.JsonFileOK {
		if d, ok := f.V.(pyx.JsonObj); ok && rpValidTripwire(d) {
			seen := map[[2]string]bool{}
			var pairs [][2]string
			for _, p := range rpGet(d, "demoted", []any{}).([]any) {
				l := p.([]any)
				k := [2]string{l[0].(string), l[1].(string)}
				if !seen[k] {
					seen[k] = true
					pairs = append(pairs, k)
				}
			}
			sort.Slice(pairs, func(i, j int) bool {
				if pairs[i][0] != pairs[j][0] {
					return pairs[i][0] < pairs[j][0]
				}
				return pairs[i][1] < pairs[j][1]
			})
			for _, p := range pairs {
				demoted = append(demoted, []any{p[0], p[1]})
			}
		}
	} else if f.State == platform.JsonFileNotRegular {
		pyx.PtQFail("tripwire sidecar that is not a regular file")
	}
	if demoted == nil {
		demoted = []any{}
	}
	return pyx.JsonObj{{K: "cohorts", V: []any{}}, {K: "demoted", V: demoted}}
}

// rpValidTripwire is trends._valid_tripwire_payload(data) for a dict.
func rpValidTripwire(d pyx.JsonObj) bool {
	dem, ok := rpGet(d, "demoted", []any{}).([]any)
	if !ok {
		return false
	}
	for _, p := range dem {
		l, ok := p.([]any)
		if !ok || len(l) != 2 {
			return false
		}
		for _, x := range l {
			if _, ok := x.(string); !ok {
				return false
			}
		}
	}
	if _, ok := rpGet(d, "edit_rates", pyx.JsonObj{}).(pyx.JsonObj); !ok {
		return false
	}
	if _, ok := rpGet(d, "promoted_at", pyx.JsonObj{}).(pyx.JsonObj); !ok {
		return false
	}
	return true
}

func runCompressionStats(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		asJSON := settings.ContainsStr(args, "--json")
		days := rpDaysLoose(args, 30)
		if days < -3_000_000 || days > 3_000_000 {
			pyx.PtQFail("--days beyond the date range")
		}
		c := rpDbCtx()
		defer c.Close()
		summary := dbSvCoreCompressionSummary(c, days, "")
		coverage := rpCompressionCoverage(c, days)
		trip := rpCohortTripwireState(c.SnapshotDir)
		if asJSON {
			o.P(quality.JsonDumpsIndent(pyx.JsonObj{{K: "summary", V: summary}, {K: "coverage", V: coverage}, {K: "cohort_tripwire", V: trip}}, true))
			return 0
		}
		o.P("\n  Compression Stats (" + rpStr(days) + "d)")
		o.P("  " + strings.Repeat("=", 50))
		o.P("  Total events:       " + rpStr(rpIdx(summary, "total_events")))
		o.P("  Tokens saved:       " + rpF(rpIdx(summary, "total_tokens_saved"), ","))
		o.P("  Overall ratio:      " + rpF(rpIdx(summary, "overall_ratio"), ".1%"))
		if bf := rpIdx(summary, "by_feature"); pyx.PtQTruthy(bf) {
			o.P("\n  By feature:")
			for _, kv := range rpDict(bf) {
				d := kv.V
				o.P("    " + rpF(kv.K, "25s") + "  " + rpF(rpIdx(d, "events"), "5d") + " events  " +
					rpF(rpIdx(d, "tokens_saved"), ">8,") + " tokens saved  " +
					"ratio: " + rpF(rpIdx(d, "avg_ratio"), ".1%") + "  " +
					"quality: " + rpF(rpIdx(d, "quality_preserved_pct"), ".0f") + "%")
			}
		} else {
			o.P("  No compression events yet. Enable v5 features to start tracking.")
		}
		tiers := rpGet(coverage, "tiers", pyx.JsonObj{})
		for _, t := range rpCompressionTiers {
			bucket := rpListAny(rpGet(tiers, t, []any{}))
			if len(bucket) == 0 {
				continue
			}
			o.P("\n  " + rpTierDisplay[t] + ":")
			for _, e := range bucket {
				kind := "would-be"
				if rpEq(rpIdx(e, "ratio_kind"), "realized") {
					kind = "realized"
				}
				o.P("    " + rpF(rpIdx(e, "label"), "28s") + "  " + rpF(rpIdx(e, "events"), "5d") + " events  " +
					kind + " ratio: " + rpF(rpIdx(e, "ratio"), ".1%"))
			}
		}
		// first_read_proxy is always None in _get_compression_coverage.
		cohorts := rpListAny(rpGet(trip, "cohorts", []any{}))
		dem := rpListAny(rpGet(trip, "demoted", []any{}))
		if len(cohorts) > 0 || len(dem) > 0 {
			o.P("\n  First-read cohort tripwire (live edit-rate, auto-demote):")
			if len(dem) > 0 {
				parts := make([]string, len(dem))
				for i, p := range dem {
					l := p.([]any)
					parts[i] = l[0].(string) + ":" + l[1].(string)
				}
				o.P("    demoted -> measure-only: " + strings.Join(parts, ", "))
				o.P(keepwarm.McCmdText(dbcore.ExFindPluginRoot(), "    re-promote via: measure.py cohorts promote <lang:band>"))
			}
		}
		o.P("")
		return 0
	})
}

// ---- cache-report ----------------------------------------------------------------------------

func runCacheReport(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		asJSON := settings.ContainsStr(args, "--json")
		fresh := settings.ContainsStr(args, "--fresh")
		verbose := settings.ContainsStr(args, "--verbose")
		days := rpDaysLoose(args, 30)
		if days < 1 || days > 365 {
			clamped := min(int64(365), max(int64(1), days))
			o.E("[Token Optimizer] --days " + rpStr(days) + " out of range; clamped to " + rpStr(clamped) + " (valid 1-365).")
			days = clamped
		}
		c := rpDbCtx()
		defer c.Close()
		var report pyx.JsonObj
		func() {
			defer dbcore.DbGuard(dbcore.DbCacheGuard)
			if verbose {
				// --verbose: always fresh, never through the sidecar.
				report = dbCacheTTLWasteDetail(c, days, true)
			} else {
				report = dbCacheTTLWasteCached(c, days, fresh)
			}
		}()
		report = settings.SsStructObjDel(append(pyx.JsonObj{}, report...), "_cached_ts")
		if asJSON {
			o.P(quality.JsonDumpsIndent(report, true))
			return 0
		}
		o.P("\n  Cache Health — TTL/cache-expiry watchdog (" + rpStr(days) + "d)")
		o.P("  " + strings.Repeat("=", 56))
		o.P("  Platform:            " + rpStr(rpGet(report, "platform", "unknown")))
		if !pyx.PtQTruthy(rpGet(report, "available", nil)) {
			o.P("  No measurable sessions found in window.")
			o.P("\n  Recommendation:\n    " + rpStr(rpGet(report, "recommendation", "")))
		} else {
			o.P("  Sessions scanned:    " + rpStr(rpIdx(report, "scanned_sessions")))
			o.P("  Overall cache hits:  " + rpF(rpIdx(report, "overall_cache_hit_rate"), ".1%"))
			o.P("  Affected sessions:   " + rpStr(rpIdx(report, "affected_sessions")))
			o.P("  Cache-expiry waste:  " + rpF(rpIdx(report, "wasted_tokens"), ",") + " tokens " +
				"($" + rpF(rpIdx(report, "wasted_cost_usd"), ".2f") + " over " + rpStr(days) + "d)")
			rec1h := rpGet(report, "would_be_savings_1h_usd", 0.0)
			avoid := rpGet(report, "avoidable_behavioral_usd", 0.0)
			if pyx.PtQTruthy(rec1h) {
				o.P("  Recoverable (1h):    $" + rpF(rec1h, ".2f") + " (API/SDK cache_control counterfactual, opportunity)")
			}
			if pyx.PtQTruthy(avoid) {
				o.P("  Avoidable (behavioral): $" + rpF(avoid, ".2f") + " (resume within the hour; no setting extends the cache)")
			}
			if !pyx.PtQTruthy(rec1h) && !pyx.PtQTruthy(avoid) {
				o.P("  Recoverable:         $0.00")
			}
			if nc := rpGet(report, "no_cache_economics_sessions", int64(0)); pyx.PtQTruthy(nc) {
				o.P("  No cache economics:  " + rpStr(nc) + " session(s) on models with no prompt cache")
			}
			if provs := rpListAny(rpGet(report, "by_provider", []any{})); len(provs) > 0 {
				o.P("\n  By provider (cache_kind | sessions | affected | waste $ | confidence):")
				for _, p := range provs {
					label, ok := rpIdx(p, "label").(string)
					if !ok {
						pyx.PtQFail("provider label that is not a str")
					}
					o.P("    " + rpF(pyx.RuneHead(label, 34), "34s") + " " + rpF(rpIdx(p, "cache_kind"), "18s") + " " +
						rpF(rpIdx(p, "sessions"), "4d") + " " + rpF(rpIdx(p, "affected_sessions"), "4d") + "  " +
						"$" + rpF(rpIdx(p, "wasted_cost_usd"), "8.2f") + "  " + rpStr(rpIdx(p, "confidence")))
					o.P("        remedy: " + rpStr(rpIdx(p, "remedy")))
				}
			}
			if verbose {
				detail := rpListAny(rpGet(report, "session_detail", nil))
				o.P("\n  Per-session detail (affected sessions, biggest waste first):")
				if len(detail) == 0 {
					o.P("    (no affected sessions in window)")
				} else {
					o.P("    " + rpF("session", "40s") + " " + rpF("gap(s)", ">8s") + " " + rpF("rewritten tok", ">14s") +
						" " + rpF("est $", ">9s"))
					for _, d := range detail {
						sess, ok := rpIdx(d, "session").(string)
						if !ok {
							pyx.PtQFail("session name that is not a str")
						}
						o.P("    " + rpF(pyx.RuneHead(sess, 40), "40s") + " " + rpF(rpIdx(d, "gap_seconds"), ">8d") + " " +
							rpF(rpIdx(d, "rewritten_tokens"), ">14,") + " $" + rpF(rpIdx(d, "est_cost_usd"), ">8.2f"))
					}
				}
			}
			o.P("\n  Headline remedy:\n    " + rpStr(rpIdx(report, "recommendation")))
		}
		if gaps := rpListAny(rpGet(report, "coverage_gaps", []any{})); len(gaps) > 0 {
			o.P("\n  Not measurable (documented coverage gaps):")
			for _, g := range gaps {
				o.P("    " + rpF(rpIdx(g, "platform"), "10s") + " " + rpStr(rpIdx(g, "reason")))
			}
		}
		o.P("\n  [opportunity tier — observed waste, potential recovery; NOT counted in realized savings]\n")
		return 0
	})
}

//go:build windows

package advice

// av_change_list_windows.go: the itemized list `tokopt next` prints (upstream
// change_list.py). It prints values other commands already computed (`next`,
// `apply-safe` and the usage recommendations record) and prices nothing itself.
// Its total never adds two lines that can claim the same dollars.

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// avChangeRecordMaxDays is the oldest usage recommendations record worth quoting;
// it refreshes daily while in use.
const avChangeRecordMaxDays = 7

// avChangeKindPool maps a safe-plan item kind to the pool its dollars come from.
// Items of one pool are separate components, so they add up.
var avChangeKindPool = map[string]string{
	"unused_skill": "skills", "duplicate_skill": "skills", "unused_mcp": "mcp",
	"autocompact_window": "window", "cold_guard": "cold_fresh", "keepwarm_auto": "keepwarm",
}

// avChangeOverlaps holds the pool pairs that price the same tokens:
//   - archiving skills is part of trimming the skill list;
//   - a smaller context (setup trims, earlier compaction) re-reads less and
//     rebuilds less after a pause; warm-ups avoid those same rebuilds;
//   - routing reprices the fresh input and output the other two avoid;
//   - the plan total, used when its items are unknown, can hold any plan pool.
var avChangeOverlaps = func() map[[2]string]bool {
	pairs := [][2]string{
		{"skills", "skill_list"},
		{"skills", "window"}, {"mcp", "window"}, {"skill_list", "window"},
		{"skills", "cold_fresh"}, {"mcp", "cold_fresh"}, {"skill_list", "cold_fresh"},
		{"skills", "keepwarm"}, {"mcp", "keepwarm"}, {"skill_list", "keepwarm"},
		{"window", "cold_fresh"}, {"window", "keepwarm"}, {"cold_fresh", "keepwarm"},
		{"routing", "writes"}, {"routing", "stale_reads"},
	}
	for _, pool := range []string{"skills", "mcp", "skill_list", "window", "cold_fresh", "keepwarm"} {
		pairs = append(pairs, [2]string{"apply_safe", pool})
	}
	m := map[[2]string]bool{}
	for _, p := range pairs {
		m[p], m[[2]string{p[1], p[0]}] = true, true
	}
	return m
}()

// avChangeUncounted pools are shown but never counted: the plan total may already
// add overlapping items.
var avChangeUncounted = map[string]bool{"apply_safe": true}

type avChangeLine struct {
	id, pool, label string
	usd             float64
	priced          bool
	bound, how      string
	n               int
	inTotal         bool
	overlaps        []int
}

type avChanges struct {
	asOf    any
	lines   []*avChangeLine
	total   float64
	isUpper bool
}

func avChangeOverlap(a, b string) bool { return avChangeOverlaps[[2]string{a, b}] }

// avChangePlanLines is one line per safe change, or nil when the items cannot be
// split by pool or do not add up to the plan total.
func avChangePlanLines(report analytics.AvNextReportT) []*avChangeLine {
	if len(report.Items) == 0 {
		return nil
	}
	for _, it := range report.Items {
		label, _ := pyx.DictGetOr(it, "label", nil).(string)
		kind, _ := pyx.DictGetOr(it, "kind", nil).(string)
		if label == "" || avChangeKindPool[kind] == "" {
			return nil
		}
	}
	total, ok := 0.0, false
	for _, c := range report.Cands {
		if ledger.SsPyEq(c.Id, "apply_safe") {
			total, ok = analytics.AvNumber(c.Value)
			break
		}
	}
	if !ok {
		return nil
	}
	sum := 0.0
	for _, it := range report.Items {
		if v, ok := analytics.AvNumber(pyx.DictGetOr(it, "net_usd_month", nil)); ok {
			sum += v
		}
	}
	if math.Abs(sum-total) > 0.01 {
		return nil
	}
	var lines []*avChangeLine
	for _, it := range report.Items {
		v, priced := analytics.AvNumber(pyx.DictGetOr(it, "net_usd_month", nil))
		if priced && v <= 0 {
			continue
		}
		kind := pyx.DictGetOr(it, "kind", nil).(string)
		lines = append(lines, &avChangeLine{id: pyx.Str(pyx.DictGetOr(it, "id", nil)), pool: avChangeKindPool[kind],
			label: pyx.DictGetOr(it, "label", nil).(string), usd: v, priced: priced, bound: "firm", how: "Run /token-optimizer:apply-safe."})
	}
	return lines
}

// avChangeRecordLines is the priced settings advice of the usage recommendations
// record, when it is complete, covers 30 days and is at most a week old.
func avChangeRecordLines(x *analytics.AvCtx, now float64, taken map[string]bool) []*avChangeLine {
	rec := ledger.SsRecsReadRecord(x.C)
	if rec == nil || !pyx.PtQTruthy(pyx.DictGetOr(rec, "complete", nil)) || !avEqInt(pyx.DictGetOr(rec, "window_days", nil), 30) {
		return nil
	}
	measured, _ := analytics.AvNumber(pyx.DictGetOr(rec, "measured_ts", nil))
	if age := now - measured; !(0 <= age && age < avChangeRecordMaxDays*86400) {
		return nil
	}
	items, _ := pyx.DictGetOr(rec, "items", nil).([]any)
	var lines []*avChangeLine
	for _, v := range items {
		it, ok := v.(pyx.Dict)
		if !ok || pyx.DictGetOr(it, "state", nil) != "recommend" {
			continue
		}
		numbers := analytics.AvDictOr(pyx.DictGetOr(it, "numbers", nil))
		id, _ := pyx.DictGetOr(it, "id", nil).(string)
		var value float64
		var priced bool
		var label, pool string
		switch {
		case id == "compact_window" && !taken["window"]:
			value, priced = analytics.AvNumber(pyx.DictGetOr(numbers, "net_usd", nil))
			label, pool = "Compact earlier", "window"
		case id == "subagent_cache":
			value, priced = analytics.AvNumber(pyx.DictGetOr(numbers, "measure", nil))
			dir := "on"
			if pyx.DictGetOr(it, "direction", nil) == "off" {
				// Turning it off is worth what it currently costs.
				value, dir = -value, "off"
			}
			label, pool = "Turn "+dir+" the 1-hour subagent cache", "subagent_cache"
		default:
			continue
		}
		if !priced || value <= 0 {
			continue
		}
		how := "See /token-optimizer:quick."
		if cmd, _ := pyx.DictGetOr(it, "command", nil).(string); cmd != "" {
			how = "Run " + cmd
		} else if t, _ := pyx.DictGetOr(it, "tradeoff", nil).(string); t != "" {
			how = t
		}
		lines = append(lines, &avChangeLine{id: id, pool: pool, label: label, usd: value, priced: true, bound: "firm", how: how})
	}
	return lines
}

// avChangePick is the highest-value set of pools in which no two overlap. There
// are few pools, so every subset is tried.
func avChangePick(pools map[string]float64) (map[string]bool, float64) {
	names := make([]string, 0, len(pools))
	for name := range pools {
		names = append(names, name)
	}
	sort.Strings(names)
	var best []string
	bestValue := 0.0
	for mask := 0; mask < 1<<len(names); mask++ {
		var chosen []string
		for bit, name := range names {
			if mask>>bit&1 == 1 {
				chosen = append(chosen, name)
			}
		}
		clash := false
		for i := 0; i < len(chosen) && !clash; i++ {
			for _, b := range chosen[i+1:] {
				if avChangeOverlap(chosen[i], b) {
					clash = true
					break
				}
			}
		}
		if clash {
			continue
		}
		value := 0.0
		for _, name := range chosen {
			value += pools[name]
		}
		if value > bestValue {
			best, bestValue = chosen, value
		}
	}
	set := map[string]bool{}
	for _, name := range best {
		set[name] = true
	}
	return set, bestValue
}

// avChangeBuild is the list sorted by value, with the overlap-free total. hidden is
// the `hidden` list of analytics.AvNextResult.
func avChangeBuild(x *analytics.AvCtx, report analytics.AvNextReportT, hidden []any, now float64) avChanges {
	why := map[string]string{}
	for _, v := range hidden {
		if h, ok := v.(pyx.Dict); ok {
			id, _ := pyx.DictGetOr(h, "id", nil).(string)
			reason, _ := pyx.DictGetOr(h, "why", nil).(string)
			why[id] = reason
		}
	}
	var lines []*avChangeLine
	plan := avChangePlanLines(report)
	if why["apply_safe"] != "declined" {
		lines = append(lines, plan...)
	}
	for _, c := range report.Cands {
		id := pyx.Str(c.Id)
		if r := why[id]; r == "declined" || r == "routing-off" || (id == "apply_safe" && plan != nil) {
			continue
		}
		value, priced := analytics.AvNumber(c.Value)
		unpricedPlan := id == "apply_safe" && report.HasPlanItems
		priced = priced && value > 0
		if !priced {
			value = 0
		}
		if priced || unpricedPlan {
			lines = append(lines, &avChangeLine{id: id, pool: id, label: pyx.Str(c.Label), usd: value,
				priced: priced, bound: pyx.Str(c.Bound), how: pyx.Str(c.How)})
		}
	}
	taken := map[string]bool{}
	for _, l := range lines {
		taken[l.pool] = true
	}
	if taken["apply_safe"] {
		taken["window"] = true
	}
	lines = append(lines, avChangeRecordLines(x, now, taken)...)
	// Unpriced lines go last: never ranked by a value nobody computed.
	sort.SliceStable(lines, func(i, j int) bool {
		a, b := lines[i], lines[j]
		if a.priced != b.priced {
			return a.priced
		}
		if a.usd != b.usd && a.priced {
			return a.usd > b.usd
		}
		return a.id < b.id
	})
	pools := map[string]float64{}
	for _, l := range lines {
		if l.priced && !avChangeUncounted[l.pool] {
			pools[l.pool] += l.usd
		}
	}
	chosen, total := avChangePick(pools)
	out := avChanges{asOf: report.AsOf, lines: lines, total: total}
	for i, l := range lines {
		l.n = i + 1
		l.inTotal = l.priced && chosen[l.pool]
		out.isUpper = out.isUpper || l.inTotal && l.bound == "upper"
	}
	for _, l := range lines {
		if l.inTotal || !l.priced {
			continue
		}
		for _, o := range lines {
			if o.inTotal && avChangeOverlap(l.pool, o.pool) {
				l.overlaps = append(l.overlaps, o.n)
			}
		}
	}
	return out
}

// json is the `changes` value of `next --json`.
func (c avChanges) json() pyx.Dict {
	lines := []any{}
	for _, l := range c.lines {
		var usd any
		if l.priced {
			usd = l.usd
		}
		overlaps := []any{}
		for _, n := range l.overlaps {
			overlaps = append(overlaps, int64(n))
		}
		lines = append(lines, pyx.Dict{{K: "id", V: l.id}, {K: "pool", V: l.pool}, {K: "label", V: l.label}, {K: "usd_month", V: usd},
			{K: "bound", V: l.bound}, {K: "how", V: l.how}, {K: "n", V: int64(l.n)}, {K: "in_total", V: l.inTotal}, {K: "overlaps", V: overlaps}})
	}
	return pyx.Dict{{K: "schema", V: int64(1)}, {K: "as_of", V: c.asOf}, {K: "estimated", V: true}, {K: "window_days", V: int64(30)},
		{K: "lines", V: lines}, {K: "total_usd_month", V: math.Round(c.total*100) / 100}, {K: "total_is_upper", V: c.isUpper}}
}

// avChangeUSD shows cents below $10, so small lines do not all read $0.
func avChangeUSD(v float64) string {
	if v < 10 {
		return "$" + analytics.AvCommaFixed(v, 2)
	}
	return "$" + analytics.AvCommaFixed(v, 0)
}

// render is one text line per change, then the total.
func (c avChanges) render() []string {
	if len(c.lines) == 0 {
		return nil
	}
	out := []string{"What to change, worth per month at API prices. Every figure is an estimate from your last 30 days."}
	counted := 0
	for _, l := range c.lines {
		amount := "not priced"
		if l.priced {
			amount = "est. "
			if l.bound == "upper" {
				amount = "est. up to "
			}
			amount += avChangeUSD(l.usd)
		}
		note := ""
		if len(l.overlaps) > 0 {
			refs := make([]string, 0, 3)
			for _, n := range l.overlaps[:min(3, len(l.overlaps))] {
				refs = append(refs, "#"+strconv.Itoa(n))
			}
			more := ""
			if len(l.overlaps) > 3 {
				more = " and more"
			}
			note = " (same dollars as " + strings.Join(refs, ", ") + more + ", not in the total)"
		} else if l.priced && !l.inTotal {
			note = " (not in the total)"
		}
		n := strconv.Itoa(l.n)
		out = append(out, strings.Repeat(" ", max(0, 3-len(n)))+n+". "+amount+"  "+l.label+". "+l.how+note)
		if l.inTotal {
			counted++
		}
	}
	if counted > 0 {
		upTo := ""
		if c.isUpper {
			upTo = "up to "
		}
		out = append(out, "Counting each dollar once: est. "+upTo+avChangeUSD(math.Round(c.total*100)/100)+"/mo from "+
			strconv.Itoa(counted)+" of "+strconv.Itoa(len(c.lines))+" lines.")
	}
	return out
}

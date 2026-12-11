//go:build windows

package advice

// av_pilot_windows.go: `tokopt pilot-report [--json]` (pilot_report.main,
// collect, render). The savings figures come from the dashboard savings units,
// built once per window (dbcore.DbCtx.SavDays).

import (
	"io"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func RunPilotReport(args []string) int {
	_, rest := keepwarm.DmCLIFlags(args)
	asJSON := false
	for _, a := range rest {
		switch a {
		case "--json":
			asJSON = true
		case "-h", "--help":
			return avPilotSay(keepwarm.McCmdText(dbcore.ExFindPluginRoot(), "Usage: python3 measure.py pilot-report [--json]\n")+
				"  Weekly pilot report for Slack. --json prints the same data as JSON.\n", 0)
		default:
			return avPilotSay("[Error] Unknown pilot-report option: "+a+"\n", 2)
		}
	}
	return cmdmisc.AvRun(args, func(x *analytics.AvCtx, _ []string) int {
		report := avPilotCollect(x)
		if asJSON {
			x.C.Print(quality.JsonDumpsIndent(avPilotSorted(report), true))
			return 0
		}
		for _, line := range avPilotRender(report) {
			x.C.Print(line)
		}
		return 0
	})
}

func avPilotSay(out string, code int) int {
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), out)
	return code
}

// avPilotSorted is json.dumps(sort_keys=True) key order.
func avPilotSorted(v any) any {
	o, ok := v.(pyx.JsonObj)
	if !ok {
		return v
	}
	out := make(pyx.JsonObj, len(o))
	for i, kv := range o {
		out[i] = pyx.JsonKV{K: kv.K, V: avPilotSorted(kv.V)}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].K < out[j].K })
	return out
}

// avPilotDict is `v or {}` for a value Python then calls .get on.
func avPilotDict(v any) pyx.JsonObj {
	if !pyx.PtQTruthy(v) {
		return pyx.JsonObj{}
	}
	d, ok := v.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("pilot report value that is not a dict")
	}
	return d
}

// avPilotNum is _num(value).
func avPilotNum(v any) float64 {
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		return 0
	}
	return f
}

// avPilotPct is int(round(f)).
func avPilotPct(f float64) int64 {
	if math.IsNaN(f) || math.Abs(f) > 1e15 {
		pyx.PtQFail("pilot percentage out of range")
	}
	return int64(math.RoundToEven(f))
}

// avPilotSplitT is one {saved, measured, estimated, routing} split; ok=false
// is _empty_split() (all None).
type avPilotSplitT struct {
	ok                                bool
	saved, measured, estimated, route float64
}

func (s avPilotSplitT) value(f float64) any {
	if !s.ok {
		return nil
	}
	return f
}

func (s avPilotSplitT) parts() pyx.JsonObj {
	return pyx.JsonObj{{K: "measured_usd", V: s.value(s.measured)}, {K: "estimated_usd", V: s.value(s.estimated)},
		{K: "routing_usd", V: s.value(s.route)}}
}

// avPilotSplit is _floor_saved(_split_amounts(measured, estimated, routing)):
// cent-rounded parts whose sum is the rounded exact total.
func avPilotSplit(measured, estimated, routing float64) avPilotSplitT {
	var exact [3]*big.Rat
	sum := new(big.Rat)
	for i, f := range []float64{measured, estimated, routing} {
		exact[i] = new(big.Rat)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			continue
		}
		if math.Abs(f) > 1e15 {
			pyx.PtQFail("pilot amount beyond the cent range")
		}
		// Decimal(repr(f)) * 100
		if _, ok := exact[i].SetString(strconv.FormatFloat(f, 'g', -1, 64)); !ok {
			pyx.PtQFail("pilot amount that does not parse")
		}
		exact[i].Mul(exact[i], big.NewRat(100, 1))
		sum.Add(sum, exact[i])
	}
	floor := func(r *big.Rat) int64 { return new(big.Int).Div(r.Num(), r.Denom()).Int64() }
	abs := new(big.Rat).Abs(sum)
	target := floor(abs.Add(abs, big.NewRat(1, 2))) // ROUND_HALF_UP: half away from zero
	if sum.Sign() < 0 {
		target = -target
	}
	var cents [3]int64
	var frac [3]*big.Rat
	left := target
	for i := range exact {
		cents[i] = floor(exact[i])
		frac[i] = new(big.Rat).Sub(exact[i], new(big.Rat).SetInt64(cents[i]))
		left -= cents[i]
	}
	order := []int{0, 1, 2}
	sort.SliceStable(order, func(a, b int) bool { return frac[order[a]].Cmp(frac[order[b]]) > 0 })
	for _, i := range order[:max(0, min(left, 3))] {
		cents[i]++
	}
	out := avPilotSplitT{ok: true, saved: float64(target) / 100, measured: float64(cents[0]) / 100,
		estimated: float64(cents[1]) / 100, route: float64(cents[2]) / 100}
	if out.saved < 0 {
		out.saved = 0
	}
	return out
}

// avPilotSum is sum(_num(v) for v in d.values()).
func avPilotSum(d pyx.JsonObj) float64 {
	total := 0.0
	for _, kv := range d {
		total += avPilotNum(kv.V)
	}
	return total
}

// avPilotMeasured is _measured_components_usd(container).
func avPilotMeasured(container pyx.JsonObj) (float64, bool) {
	components, ok := pyx.PtQGet(container, "components_usd", nil).(pyx.JsonObj)
	if !ok {
		return 0, false
	}
	total, found := 0.0, false
	for _, k := range []string{"logged", "class_premium", "reread"} {
		v, has := pyx.JsonObjGet(components, k)
		found = found || has
		total += avPilotNum(v)
	}
	return total, found
}

// avPilotBlocked is _routing_evidence_blocks_credit(routing).
func avPilotBlocked(routing pyx.JsonObj) bool {
	e := pyx.PtQGet(routing, "evidence", nil)
	return e == "pending" || e == "unavailable"
}

// avPilotActionEstimated is _action_estimated_usd(action).
func avPilotActionEstimated(action pyx.JsonObj) float64 {
	display := avPilotDict(pyx.PtQGet(action, "display", nil))
	if d, ok := pyx.PtQGet(display, "estimates_usd", nil).(pyx.JsonObj); ok {
		return avPilotSum(d)
	}
	if v := pyx.PtQGet(action, "estimated_usd", nil); v != nil {
		return avPilotNum(v)
	}
	v := pyx.PtQGet(action, "estimates_usd", nil)
	if d, ok := v.(pyx.JsonObj); ok {
		return avPilotSum(d)
	}
	return 0
}

// avPilotActionMeasured is _action_measured_usd(action, estimated).
func avPilotActionMeasured(action pyx.JsonObj, estimated float64) (float64, bool) {
	if m, ok := avPilotMeasured(avPilotDict(pyx.PtQGet(action, "display", nil))); ok {
		return m, true
	}
	total, found := 0.0, false
	for _, k := range []string{"logged_usd", "class_premium_usd", "reread_usd"} {
		v, has := pyx.JsonObjGet(action, k)
		found = found || has
		total += avPilotNum(v)
	}
	if found {
		return total, true
	}
	v := pyx.PtQGet(action, "net_total_usd", nil)
	if v == nil {
		v = pyx.PtQGet(action, "total_usd", nil)
	}
	if v == nil {
		return 0, false
	}
	return avPilotNum(v) - estimated, true
}

// avPilotWindow is _window_split(data).
func avPilotWindow(data pyx.JsonObj) avPilotSplitT {
	action := avPilotDict(pyx.PtQGet(data, "action_savings", nil))
	if len(action) == 0 {
		return avPilotSplitT{}
	}
	estimated := avPilotActionEstimated(action)
	measured, ok := avPilotActionMeasured(action, estimated)
	if !ok {
		return avPilotSplitT{}
	}
	routing := avPilotDict(pyx.PtQGet(data, "model_routing", nil))
	credit := 0.0
	if !avPilotBlocked(routing) {
		credit = avPilotNum(pyx.PtQGet(routing, "realized_cost_usd", nil))
	}
	return avPilotSplit(measured, estimated, credit)
}

// avPilotSinceInstall is _since_install(data).
func avPilotSinceInstall(data pyx.JsonObj) avPilotSplitT {
	si := avPilotDict(pyx.PtQGet(data, "since_install", nil))
	blocked := avPilotBlocked(avPilotDict(pyx.PtQGet(data, "model_routing", nil)))
	excludedRouting := func() any { return pyx.PtQGet(avPilotDict(pyx.PtQGet(si, "excluded_usd", nil)), "routing", nil) }
	if allIn, ok := pyx.PtQGet(si, "all_in", nil).(pyx.JsonObj); ok && len(allIn) > 0 {
		// _routing_credit_usd(si, all_in): the first non-zero source
		components := avPilotDict(pyx.PtQGet(allIn, "components_usd", nil))
		routing := 0.0
		for _, v := range []any{pyx.PtQGet(components, "routing_estimated", nil), excludedRouting(),
			pyx.PtQGet(allIn, "routing_usd", nil)} {
			if f := avPilotNum(v); f != 0 {
				routing = f
				break
			}
		}
		if blocked || pyx.PtQTruthy(pyx.PtQGet(allIn, "routing_pending", nil)) {
			routing = 0
		}
		measured, found := avPilotMeasured(allIn)
		for _, from := range []pyx.JsonObj{allIn, si} {
			if v := pyx.PtQGet(from, "measured_usd", nil); !found && v != nil {
				measured, found = avPilotNum(v), true
			}
		}
		if !found {
			return avPilotSplitT{}
		}
		return avPilotSplit(measured, avPilotNum(pyx.PtQGet(allIn, "estimated_usd", nil)), routing)
	}
	if len(si) == 0 {
		return avPilotSplitT{}
	}
	routing := 0.0
	if !blocked {
		routing = avPilotNum(excludedRouting())
	}
	return avPilotSplit(avPilotNum(pyx.PtQGet(si, "measured_usd", nil)), avPilotNum(pyx.PtQGet(si, "estimated_usd", nil)), routing)
}

// avPilotCapacity is _capacity(before_after).
func avPilotCapacity(v any) (pct, basis any) {
	ba, _ := v.(pyx.JsonObj)
	actual := avPilotNum(pyx.PtQGet(ba, "actual_monthly_usd", nil))
	before := avPilotNum(pyx.PtQGet(ba, "counterfactual_monthly_usd", nil))
	if pyx.PtQGet(ba, "transformation_state", nil) != "ok" || !(actual > 0 && before > actual) {
		return nil, nil
	}
	prov := avPilotDict(pyx.PtQGet(ba, "baseline_provenance", nil))
	basis = "your earliest tracked month (fallback window)"
	if pyx.PtQGet(prov, "coverage", nil) == "pre_install" {
		basis = "your 30 days before install"
	}
	return avPilotPct((before/actual - 1) * 100), basis
}

// avPilotCapacityAlt is _capacity_alt(data, days): the window's itemized saving over that
// same window's pooled spend, never scaled up, and nothing when the baseline clipped the
// compared days (dbSvCapAlt has the same rule).
func avPilotCapacityAlt(data pyx.JsonObj, days int64) any {
	ba := avPilotDict(pyx.PtQGet(data, "before_after", nil))
	actual := avPilotNum(pyx.PtQGet(ba, "actual_monthly_usd", nil))
	split := avPilotWindow(data)
	if actual <= 0 || !split.ok || split.saved <= 0 || analytics.DbSvCapClipped(ba, days, time.Now()) {
		return nil
	}
	saved := split.saved
	denominator := actual + saved
	if denominator <= 0 {
		return nil
	}
	share := saved / denominator
	if !(share > 0 && share < 1) {
		return nil
	}
	return pyx.JsonObj{{K: "capacity_pct", V: avPilotPct((1/(1-share) - 1) * 100)}, {K: "basis", V: "same budget, 1/(1-s) the work"},
		{K: "window_days", V: days}}
}

// avPilotUnitTail is pilot_report._unit_tail(report): the other units of the capacity
// figure, " (same comparison: ...)", or "" when there are none.
func avPilotUnitTail(units pyx.JsonObj) string {
	list, _ := pyx.PtQGet(units, "other_units", nil).([]any)
	var parts []string
	for _, x := range list {
		o, _ := x.(pyx.JsonObj)
		name := analytics.DbSvRouteUnitWord(pyx.PtQStr(pyx.PtQGet(o, "unit", nil)), "message")
		if pyx.PtQTruthy(pyx.PtQGet(o, "missing", nil)) {
			parts = append(parts, "per "+name+": not recorded in both periods")
			continue
		}
		n, _ := pyx.PtQGet(o, "capacity_pct", nil).(int64)
		text := strconv.FormatInt(n, 10)
		if n >= 0 {
			text = "+" + text
		}
		text += "% per " + name
		if pyx.PtQTruthy(pyx.PtQGet(o, "partial", nil)) {
			text += " (some days have no call counts)"
		}
		parts = append(parts, text)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (same comparison: " + strings.Join(parts, "; ") + ")"
}

// avPilotFiniteNum is _finite_num(value): float(value), 0.0 when that fails or is not finite.
func avPilotFiniteNum(v any) float64 {
	f := avPilotNum(v)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

// avPilotJSRound is _js_round(value): JavaScript's Math.round, floor(x + 0.5).
func avPilotJSRound(f float64) float64 { return math.Floor(f + 0.5) }

// avPilotTidy is _tidy_number(value): an int when the value is whole, else the float.
func avPilotTidy(f float64) any {
	if f == math.Trunc(f) && math.Abs(f) < 1<<53 {
		return int64(f)
	}
	return f
}

// avPilotTidyText is "%s" % _tidy_number(value).
func avPilotTidyText(v any) string {
	if n, ok := v.(int64); ok {
		return strconv.FormatInt(n, 10)
	}
	return strconv.FormatFloat(v.(float64), 'f', -1, 64)
}

// avPilotWeeklyLimit is _weekly_limit(data): the dashboard weekly-limit card's figure
// (weekly_limit_card.js) from the same savings payload, nil for None. Saved is the hero's
// stored since-install balance (overall_headline.usd) when positive, else
// since_install.total_usd; spend is since_install.spend_usd.
func avPilotWeeklyLimit(data pyx.JsonObj) any {
	since := avPilotDict(pyx.PtQGet(data, "since_install", nil))
	headline := avPilotDict(pyx.PtQGet(data, "overall_headline", nil))
	saved := avPilotFiniteNum(pyx.PtQGet(headline, "usd", nil))
	if saved <= 0 {
		saved = avPilotFiniteNum(pyx.PtQGet(since, "total_usd", nil))
	}
	spend := avPilotFiniteNum(pyx.PtQGet(since, "spend_usd", nil))
	if !(saved > 0 && spend > 0) {
		return nil
	}
	more := saved / spend
	hours := 168 * more
	if hours < 1 || math.IsInf(hours, 0) || hours > 1e15 {
		return nil
	}
	var amount any
	unit := "hours"
	if hours >= 36 {
		amount = avPilotTidy(avPilotJSRound(hours/24*10) / 10)
		unit = "days"
		if n, ok := amount.(int64); ok && n == 1 {
			unit = "day"
		}
	} else {
		n := int64(avPilotJSRound(hours))
		amount = n
		if n == 1 {
			unit = "hour"
		}
	}
	return pyx.JsonObj{{K: "hours", V: hours}, {K: "pct", V: avPilotTidy(avPilotJSRound(more*1000) / 10)},
		{K: "label", V: "+" + avPilotTidyText(amount) + " " + unit}}
}

// avPilotSavings is the part of _dashboard_savings_data(days) the report reads.
func avPilotSavings(x *analytics.AvCtx, days int64) pyx.JsonObj {
	d, err := dbcore.DbNewCtx(time.Now)
	if err != nil {
		pyx.PtQFail("pilot savings context")
	}
	defer d.Close()
	d.PluginRoot, d.Warn, d.SavDays = x.Db.PluginRoot, x.Db.Warn, days
	data := pyx.JsonObj{}
	// The closes first: they must run before the cold-guard refresh.
	for _, u := range []struct {
		unit string
		keys []string
	}{
		{"savings-closes", []string{"since_install", "overall_headline"}},
		{"savings-story", []string{"action_savings"}},
		{"savings-routing", []string{"model_routing", "before_after"}},
	} {
		res, err := d.Result(u.unit)
		if err != nil {
			pyx.PtQFail(err.Error())
		}
		out, _ := res.(pyx.JsonObj)
		for _, k := range u.keys {
			if v, ok := pyx.JsonObjGet(out, "savings."+k); ok {
				data = append(data, pyx.JsonKV{K: k, V: v})
			}
		}
	}
	return data
}

// avPilotRouting is _routing(facade).
func avPilotRouting(snap string) pyx.JsonObj {
	off := pyx.JsonObj{{K: "on", V: false}, {K: "since", V: nil}}
	if data, err := os.ReadFile(filepath.Join(snap, "routing_injection_failure")); err == nil {
		if !utf8.Valid(data) {
			return off // UnicodeDecodeError: collect's except
		}
		if failure := pyx.StripSpace(analytics.SsPyText(data)); failure != "" {
			return append(off, pyx.JsonKV{K: "failure", V: pyx.RuneHead(failure, 200)})
		}
	}
	injected, has := analytics.SsReadMarker(snap, "routing_injected_at")
	if _, removed := analytics.SsReadMarker(snap, "routing_removed_at"); !has || removed {
		return off
	}
	return pyx.JsonObj{{K: "on", V: true}, {K: "since", V: injected}}
}

// avPilotTrims is _trims(facade, data): the open trims, None on any exception.
func avPilotTrims(snap string) any {
	var n int64
	if analytics.AvCatch(func() {
		for _, t := range settings.SsStructLoadTrims(settings.SsStructReadJSONL(filepath.Join(snap, settings.SsStructTrimsFile))) {
			if !pyx.PtQTruthy(t.ClosedAt) {
				n++
			}
		}
	}) != "" {
		return nil
	}
	return n
}

// avPilotNudges is nudge_followthrough.weekly_counts(facade).
func avPilotNudges(path string) pyx.JsonObj {
	counts := func(followed, total any) pyx.JsonObj {
		return pyx.JsonObj{{K: "followed", V: followed}, {K: "total", V: total}}
	}
	if !settings.SsStructExists(path) {
		return counts(int64(0), int64(0))
	}
	db, ok := platform.SqlConnectRO(path, time.Second)
	if !ok {
		return counts(nil, nil)
	}
	defer db.Close()
	table, err := db.Query("SELECT 1 FROM sqlite_master WHERE type='table' AND name='nudge_events'")
	if err != nil {
		return counts(nil, nil)
	}
	if len(table) == 0 {
		return counts(int64(0), int64(0))
	}
	cutoff := avPyTime() - 7*86400
	rows, err := db.Query("SELECT ts, status FROM nudge_events")
	if err != nil {
		return counts(nil, nil)
	}
	var followed, total int64
	for _, r := range rows {
		if at, ok := collect.ColLREpoch(r[0]); ok && at >= cutoff {
			total++
			if r[1] == "followed" {
				followed++
			}
		}
	}
	return counts(followed, total)
}

// avPilotCollect is collect().
func avPilotCollect(x *analytics.AvCtx) pyx.JsonObj {
	version, err := dbcore.DbVersion(x.Db)
	if err != nil {
		version = "unknown"
	}
	var installDate, installSource, daysInstalled any
	capacityDays := int64(30)
	if date, source := analytics.DbSvRouteInstallEvidence(x.Db); date != "" {
		installDate = date
		if source != "" {
			installSource = source
		}
		at, err := time.Parse("2006-01-02", date)
		if err != nil {
			pyx.PtQFail("install date that is not a plain date")
		}
		days := max(1, int64(dbcore.DbDate(time.Now(), x.Db.Loc).Sub(at)/(24*time.Hour))+1)
		daysInstalled = days
		capacityDays = min(30, days)
	}

	data := avPilotSavings(x, capacityDays)
	weekly := avPilotWeeklyLimit(data)
	ba := pyx.PtQGet(data, "before_after", nil)
	pct, basis := avPilotCapacity(ba)
	var alt any
	units := pyx.JsonObj{}
	if pct == nil {
		alt = avPilotCapacityAlt(data, capacityDays)
	} else {
		units = analytics.DbSvCapUnitDisclosure(ba)
	}
	state := pyx.PtQGet(avPilotDict(ba), "transformation_state", nil)
	routing := avPilotRouting(x.C.Snap)
	since := avPilotSinceInstall(data)

	data7 := data
	if capacityDays != 7 {
		data7 = avPilotSavings(x, 7)
	}
	seven := avPilotWindow(data7)
	var routingBasis any
	for _, d := range []pyx.JsonObj{data7, data} {
		if v := pyx.PtQGet(avPilotDict(pyx.PtQGet(d, "model_routing", nil)), "realized_basis", nil); pyx.PtQTruthy(v) {
			routingBasis = v
			break
		}
	}
	// Why the last 7 days can show more routing than since install.
	routingNote := ""
	if since.ok {
		installed, _ := daysInstalled.(int64)
		allIn := avPilotDict(pyx.PtQGet(avPilotDict(pyx.PtQGet(data, "since_install", nil)), "all_in", nil))
		analytics.AvCatch(func() {
			routingNote = analytics.DbSvRouteWindowNote(avPilotDict(pyx.PtQGet(data7, "model_routing", nil)), 7, allIn, installed, since.route)
		})
	}

	return pyx.JsonObj{
		{K: "version", V: version}, {K: "install_date", V: installDate}, {K: "install_source", V: installSource},
		{K: "days_installed", V: daysInstalled},
		{K: "capacity_pct", V: pct}, {K: "capacity_basis", V: basis}, {K: "capacity_alt", V: alt},
		{K: "capacity_days", V: capacityDays}, {K: "capacity_units", V: units},
		{K: "capacity_units_disagree", V: state == "methods_disagree"},
		{K: "capacity_units_insufficient", V: state == "insufficient_coverage"},
		{K: "weekly_limit", V: weekly},
		{K: "saved_since_install_usd", V: since.value(since.saved)},
		{K: "saved_7d_usd", V: seven.value(seven.saved)},
		{K: "split", V: since.parts()},
		{K: "split_7d", V: seven.parts()},
		{K: "routing_basis", V: routingBasis},
		{K: "routing_note", V: routingNote},
		{K: "routing", V: routing},
		{K: "setup_trims_applied", V: avPilotTrims(x.C.Snap)},
		{K: "nudges", V: avPilotNudges(x.Db.TrendsDB)},
	}
}

// avPilotRender is render(report): plain lines, under 12, never a path.
func avPilotRender(report pyx.JsonObj) []string {
	get := func(o pyx.JsonObj, k string) any { return pyx.PtQGet(o, k, nil) }
	obj := func(k string) pyx.JsonObj { d, _ := get(report, k).(pyx.JsonObj); return d }
	money := func(v any) (string, bool) {
		if v == nil {
			return "", false
		}
		return "$" + analytics.AvCommaFixed(avPilotNum(v), 2), true
	}
	signed := func(v any) string {
		n, _ := v.(int64)
		if n < 0 {
			return analytics.DbPlanItoa(n)
		}
		return "+" + analytics.DbPlanItoa(n)
	}

	install := "date not recorded"
	if s, ok := get(report, "install_date").(string); ok {
		install = s
	}
	lines := []string{"Token Optimizer " + pyx.PtQStr(get(report, "version")) + ", installed " + install}

	if pct := get(report, "capacity_pct"); pct != nil {
		// A before/after figure: shown only when messages and API calls agree.
		days, _ := get(report, "capacity_days").(int64)
		if days == 0 {
			days = 30
		}
		units := obj("capacity_units")
		per := ""
		if u, ok := get(units, "unit").(string); ok && u != "" {
			per = ", per " + analytics.DbSvRouteUnitWord(u, "message")
		}
		against := "your baseline period"
		if b, ok := get(report, "capacity_basis").(string); ok && b != "" {
			against = b
		}
		lines = append(lines, "Capacity, last "+analytics.DbPlanItoa(days)+" days: "+signed(pct)+"% more work from the same budget"+
			per+", vs "+against+avPilotUnitTail(units)+
			", range not measured. A difference between two periods, not attributed to Token Optimizer")
	} else {
		if alt := obj("capacity_alt"); alt != nil {
			days, _ := get(alt, "window_days").(int64)
			lines = append(lines, "Capacity, last "+analytics.DbPlanItoa(days)+" days: "+signed(get(alt, "capacity_pct"))+
				"% more work for the same budget ("+pyx.PtQStr(get(alt, "basis"))+")")
		} else if weekly := obj("weekly_limit"); weekly != nil {
			lines = append(lines, "Weekly limit since install: "+pyx.PtQStr(get(weekly, "label"))+
				" of work in every weekly limit (about +"+avPilotTidyText(get(weekly, "pct"))+"% more work, estimated)")
		} else {
			lines = append(lines, "Capacity since install: not measured yet")
		}
		switch {
		case get(report, "capacity_units_disagree") == true:
			lines = append(lines, "Before/after: can't tell yet, cost per message and cost per API call disagree")
		case get(report, "capacity_units_insufficient") == true:
			lines = append(lines, "Before/after: can't tell yet, only one way of counting work has complete coverage")
		}
	}

	saved := func(label, key, note string) {
		text, ok := money(get(report, key))
		if !ok {
			text = "not available yet"
		}
		lines = append(lines, label+text+note)
	}
	saved("Saved since install: ", "saved_since_install_usd", " (all-in, API-price equivalent)")
	saved("Saved in the last 7 days: ", "saved_7d_usd", "")

	label := " (estimated)"
	if v := get(report, "routing_basis"); v != nil {
		basis, ok := v.(string)
		if !ok {
			pyx.PtQFail("routing basis that is not a str")
		}
		words := strings.ReplaceAll(basis, "_", " ")
		if basis == "standardized_reference_card" {
			words = "priced on one standard model price card"
		}
		label = " (estimated, " + words + ")"
	}
	split := func(prefix, key string) bool {
		var parts [3]string
		any := false
		for i, k := range []string{"measured_usd", "estimated_usd", "routing_usd"} {
			text, ok := money(get(obj(key), k))
			if !ok {
				text = "$0.00"
			}
			parts[i], any = text, any || ok
		}
		if any {
			lines = append(lines, prefix+" split - measured "+parts[0]+" / estimated "+parts[1]+" / routing "+parts[2]+label)
		}
		return any
	}
	split("Last 7 days", "split_7d")
	if !split("Since install", "split") {
		lines = append(lines, "Since install split: not available yet")
	} else if note, _ := get(report, "routing_note").(string); note != "" {
		lines[len(lines)-1] += ". Less routing than the last 7 days: " + note
	}

	routing := obj("routing")
	switch {
	case pyx.PtQTruthy(get(routing, "failure")):
		lines = append(lines, "Routing guidance: failed ("+pyx.PtQStr(get(routing, "failure"))+")")
	case pyx.PtQTruthy(get(routing, "on")):
		since := ""
		if s, ok := get(routing, "since").(string); ok && s != "" {
			since = " since " + s
		}
		lines = append(lines, "Routing guidance: on"+since)
	default:
		lines = append(lines, "Routing guidance: off")
	}

	switch n, ok := get(report, "setup_trims_applied").(int64); {
	case !ok:
		lines = append(lines, "Setup trims: not counted yet")
	case n != 0:
		lines = append(lines, "Setup trims: "+analytics.DbPlanItoa(n)+" applied")
	default:
		lines = append(lines, "Setup trims: none yet (run /token-optimizer)")
	}

	nudges := obj("nudges")
	followed, ok1 := get(nudges, "followed").(int64)
	total, ok2 := get(nudges, "total").(int64)
	if ok1 && ok2 {
		lines = append(lines, "Nudges: followed "+analytics.DbPlanItoa(followed)+" of "+analytics.DbPlanItoa(total)+" this week")
	} else {
		lines = append(lines, "Nudges: follow-up not resolved yet")
	}
	return lines[:min(12, len(lines))]
}

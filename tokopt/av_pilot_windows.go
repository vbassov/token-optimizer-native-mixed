//go:build windows

package main

// av_pilot_windows.go: `tokopt pilot-report [--json]` (pilot_report.main,
// collect, render). The savings figures come from the dashboard savings units,
// built once per window (dbCtx.SavDays).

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
)

func runPilotReport(args []string) int {
	_, rest := dmCLIFlags(args)
	asJSON := false
	for _, a := range rest {
		switch a {
		case "--json":
			asJSON = true
		case "-h", "--help":
			return avPilotSay(mcCmdText(exFindPluginRoot(), "Usage: python3 measure.py pilot-report [--json]\n")+
				"  Weekly pilot report for Slack. --json prints the same data as JSON.\n", 0)
		default:
			return avPilotSay("[Error] Unknown pilot-report option: "+a+"\n", 2)
		}
	}
	return avRun(args, func(x *avCtx, _ []string) int {
		report := avPilotCollect(x)
		if asJSON {
			x.c.Print(jsonDumpsIndent(avPilotSorted(report), true))
			return 0
		}
		for _, line := range avPilotRender(report) {
			x.c.Print(line)
		}
		return 0
	})
}

func avPilotSay(out string, code int) int {
	_, _ = io.WriteString(ptTextStdout(os.Stdout), out)
	return code
}

// avPilotSorted is json.dumps(sort_keys=True) key order.
func avPilotSorted(v any) any {
	o, ok := v.(jsonObj)
	if !ok {
		return v
	}
	out := make(jsonObj, len(o))
	for i, kv := range o {
		out[i] = jsonKV{kv.k, avPilotSorted(kv.v)}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].k < out[j].k })
	return out
}

// avPilotDict is `v or {}` for a value Python then calls .get on.
func avPilotDict(v any) jsonObj {
	if !ptQTruthy(v) {
		return jsonObj{}
	}
	d, ok := v.(jsonObj)
	if !ok {
		ptQFail("pilot report value that is not a dict")
	}
	return d
}

// avPilotNum is _num(value).
func avPilotNum(v any) float64 {
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		return 0
	}
	return f
}

// avPilotPct is int(round(f)).
func avPilotPct(f float64) int64 {
	if math.IsNaN(f) || math.Abs(f) > 1e15 {
		ptQFail("pilot percentage out of range")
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

func (s avPilotSplitT) parts() jsonObj {
	return jsonObj{{"measured_usd", s.value(s.measured)}, {"estimated_usd", s.value(s.estimated)},
		{"routing_usd", s.value(s.route)}}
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
			ptQFail("pilot amount beyond the cent range")
		}
		// Decimal(repr(f)) * 100
		if _, ok := exact[i].SetString(strconv.FormatFloat(f, 'g', -1, 64)); !ok {
			ptQFail("pilot amount that does not parse")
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
func avPilotSum(d jsonObj) float64 {
	total := 0.0
	for _, kv := range d {
		total += avPilotNum(kv.v)
	}
	return total
}

// avPilotMeasured is _measured_components_usd(container).
func avPilotMeasured(container jsonObj) (float64, bool) {
	components, ok := ptQGet(container, "components_usd", nil).(jsonObj)
	if !ok {
		return 0, false
	}
	total, found := 0.0, false
	for _, k := range []string{"logged", "class_premium", "reread"} {
		v, has := jsonObjGet(components, k)
		found = found || has
		total += avPilotNum(v)
	}
	return total, found
}

// avPilotBlocked is _routing_evidence_blocks_credit(routing).
func avPilotBlocked(routing jsonObj) bool {
	e := ptQGet(routing, "evidence", nil)
	return e == "pending" || e == "unavailable"
}

// avPilotActionEstimated is _action_estimated_usd(action).
func avPilotActionEstimated(action jsonObj) float64 {
	display := avPilotDict(ptQGet(action, "display", nil))
	if d, ok := ptQGet(display, "estimates_usd", nil).(jsonObj); ok {
		return avPilotSum(d)
	}
	if v := ptQGet(action, "estimated_usd", nil); v != nil {
		return avPilotNum(v)
	}
	v := ptQGet(action, "estimates_usd", nil)
	if d, ok := v.(jsonObj); ok {
		return avPilotSum(d)
	}
	return 0
}

// avPilotActionMeasured is _action_measured_usd(action, estimated).
func avPilotActionMeasured(action jsonObj, estimated float64) (float64, bool) {
	if m, ok := avPilotMeasured(avPilotDict(ptQGet(action, "display", nil))); ok {
		return m, true
	}
	total, found := 0.0, false
	for _, k := range []string{"logged_usd", "class_premium_usd", "reread_usd"} {
		v, has := jsonObjGet(action, k)
		found = found || has
		total += avPilotNum(v)
	}
	if found {
		return total, true
	}
	v := ptQGet(action, "net_total_usd", nil)
	if v == nil {
		v = ptQGet(action, "total_usd", nil)
	}
	if v == nil {
		return 0, false
	}
	return avPilotNum(v) - estimated, true
}

// avPilotWindow is _window_split(data).
func avPilotWindow(data jsonObj) avPilotSplitT {
	action := avPilotDict(ptQGet(data, "action_savings", nil))
	if len(action) == 0 {
		return avPilotSplitT{}
	}
	estimated := avPilotActionEstimated(action)
	measured, ok := avPilotActionMeasured(action, estimated)
	if !ok {
		return avPilotSplitT{}
	}
	routing := avPilotDict(ptQGet(data, "model_routing", nil))
	credit := 0.0
	if !avPilotBlocked(routing) {
		credit = avPilotNum(ptQGet(routing, "realized_cost_usd", nil))
	}
	return avPilotSplit(measured, estimated, credit)
}

// avPilotSinceInstall is _since_install(data).
func avPilotSinceInstall(data jsonObj) avPilotSplitT {
	si := avPilotDict(ptQGet(data, "since_install", nil))
	blocked := avPilotBlocked(avPilotDict(ptQGet(data, "model_routing", nil)))
	excludedRouting := func() any { return ptQGet(avPilotDict(ptQGet(si, "excluded_usd", nil)), "routing", nil) }
	if allIn, ok := ptQGet(si, "all_in", nil).(jsonObj); ok && len(allIn) > 0 {
		// _routing_credit_usd(si, all_in): the first non-zero source
		components := avPilotDict(ptQGet(allIn, "components_usd", nil))
		routing := 0.0
		for _, v := range []any{ptQGet(components, "routing_estimated", nil), excludedRouting(),
			ptQGet(allIn, "routing_usd", nil)} {
			if f := avPilotNum(v); f != 0 {
				routing = f
				break
			}
		}
		if blocked || ptQTruthy(ptQGet(allIn, "routing_pending", nil)) {
			routing = 0
		}
		measured, found := avPilotMeasured(allIn)
		for _, from := range []jsonObj{allIn, si} {
			if v := ptQGet(from, "measured_usd", nil); !found && v != nil {
				measured, found = avPilotNum(v), true
			}
		}
		if !found {
			return avPilotSplitT{}
		}
		return avPilotSplit(measured, avPilotNum(ptQGet(allIn, "estimated_usd", nil)), routing)
	}
	if len(si) == 0 {
		return avPilotSplitT{}
	}
	routing := 0.0
	if !blocked {
		routing = avPilotNum(excludedRouting())
	}
	return avPilotSplit(avPilotNum(ptQGet(si, "measured_usd", nil)), avPilotNum(ptQGet(si, "estimated_usd", nil)), routing)
}

// avPilotCapacity is _capacity(before_after).
func avPilotCapacity(v any) (pct, basis any) {
	ba, _ := v.(jsonObj)
	actual := avPilotNum(ptQGet(ba, "actual_monthly_usd", nil))
	before := avPilotNum(ptQGet(ba, "counterfactual_monthly_usd", nil))
	if ptQGet(ba, "transformation_state", nil) != "ok" || !(actual > 0 && before > actual) {
		return nil, nil
	}
	prov := avPilotDict(ptQGet(ba, "baseline_provenance", nil))
	basis = "your earliest tracked month (fallback window)"
	if ptQGet(prov, "coverage", nil) == "pre_install" {
		basis = "your 30 days before install"
	}
	return avPilotPct((before/actual - 1) * 100), basis
}

// avPilotCapacityAlt is _capacity_alt(data, days): the window's itemized saving over that
// same window's pooled spend, never scaled up, and nothing when the baseline clipped the
// compared days (dbSvCapAlt has the same rule).
func avPilotCapacityAlt(data jsonObj, days int64) any {
	ba := avPilotDict(ptQGet(data, "before_after", nil))
	actual := avPilotNum(ptQGet(ba, "actual_monthly_usd", nil))
	split := avPilotWindow(data)
	if actual <= 0 || !split.ok || split.saved <= 0 || dbSvCapClipped(ba, days, time.Now()) {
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
	return jsonObj{{"capacity_pct", avPilotPct((1/(1-share) - 1) * 100)}, {"basis", "same budget, 1/(1-s) the work"},
		{"window_days", days}}
}

// avPilotUnitTail is pilot_report._unit_tail(report): the other units of the capacity
// figure, " (same comparison: ...)", or "" when there are none.
func avPilotUnitTail(units jsonObj) string {
	list, _ := ptQGet(units, "other_units", nil).([]any)
	var parts []string
	for _, x := range list {
		o, _ := x.(jsonObj)
		name := dbSvRouteUnitWord(ptQStr(ptQGet(o, "unit", nil)), "message")
		if ptQTruthy(ptQGet(o, "missing", nil)) {
			parts = append(parts, "per "+name+": not recorded in both periods")
			continue
		}
		n, _ := ptQGet(o, "capacity_pct", nil).(int64)
		text := strconv.FormatInt(n, 10)
		if n >= 0 {
			text = "+" + text
		}
		text += "% per " + name
		if ptQTruthy(ptQGet(o, "partial", nil)) {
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
func avPilotWeeklyLimit(data jsonObj) any {
	since := avPilotDict(ptQGet(data, "since_install", nil))
	headline := avPilotDict(ptQGet(data, "overall_headline", nil))
	saved := avPilotFiniteNum(ptQGet(headline, "usd", nil))
	if saved <= 0 {
		saved = avPilotFiniteNum(ptQGet(since, "total_usd", nil))
	}
	spend := avPilotFiniteNum(ptQGet(since, "spend_usd", nil))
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
	return jsonObj{{"hours", hours}, {"pct", avPilotTidy(avPilotJSRound(more*1000) / 10)},
		{"label", "+" + avPilotTidyText(amount) + " " + unit}}
}

// avPilotSavings is the part of _dashboard_savings_data(days) the report reads.
func avPilotSavings(x *avCtx, days int64) jsonObj {
	d, err := dbNewCtx(time.Now)
	if err != nil {
		ptQFail("pilot savings context")
	}
	defer d.close()
	d.PluginRoot, d.Warn, d.SavDays = x.db.PluginRoot, x.db.Warn, days
	data := jsonObj{}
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
			ptQFail(err.Error())
		}
		out, _ := res.(jsonObj)
		for _, k := range u.keys {
			if v, ok := jsonObjGet(out, "savings."+k); ok {
				data = append(data, jsonKV{k, v})
			}
		}
	}
	return data
}

// avPilotRouting is _routing(facade).
func avPilotRouting(snap string) jsonObj {
	off := jsonObj{{"on", false}, {"since", nil}}
	if data, err := os.ReadFile(filepath.Join(snap, "routing_injection_failure")); err == nil {
		if !utf8.Valid(data) {
			return off // UnicodeDecodeError: collect's except
		}
		if failure := stripSpace(ssPyText(data)); failure != "" {
			return append(off, jsonKV{"failure", runeHead(failure, 200)})
		}
	}
	injected, has := ssReadMarker(snap, "routing_injected_at")
	if _, removed := ssReadMarker(snap, "routing_removed_at"); !has || removed {
		return off
	}
	return jsonObj{{"on", true}, {"since", injected}}
}

// avPilotTrims is _trims(facade, data): the open trims, None on any exception.
func avPilotTrims(snap string) any {
	var n int64
	if avCatch(func() {
		for _, t := range ssStructLoadTrims(ssStructReadJSONL(filepath.Join(snap, ssStructTrimsFile))) {
			if !ptQTruthy(t.closedAt) {
				n++
			}
		}
	}) != "" {
		return nil
	}
	return n
}

// avPilotNudges is nudge_followthrough.weekly_counts(facade).
func avPilotNudges(path string) jsonObj {
	counts := func(followed, total any) jsonObj { return jsonObj{{"followed", followed}, {"total", total}} }
	if !ssStructExists(path) {
		return counts(int64(0), int64(0))
	}
	db, ok := sqlConnectRO(path, time.Second)
	if !ok {
		return counts(nil, nil)
	}
	defer db.close()
	table, err := db.query("SELECT 1 FROM sqlite_master WHERE type='table' AND name='nudge_events'")
	if err != nil {
		return counts(nil, nil)
	}
	if len(table) == 0 {
		return counts(int64(0), int64(0))
	}
	cutoff := avPyTime() - 7*86400
	rows, err := db.query("SELECT ts, status FROM nudge_events")
	if err != nil {
		return counts(nil, nil)
	}
	var followed, total int64
	for _, r := range rows {
		if at, ok := colLREpoch(r[0]); ok && at >= cutoff {
			total++
			if r[1] == "followed" {
				followed++
			}
		}
	}
	return counts(followed, total)
}

// avPilotCollect is collect().
func avPilotCollect(x *avCtx) jsonObj {
	version, err := dbVersion(x.db)
	if err != nil {
		version = "unknown"
	}
	var installDate, installSource, daysInstalled any
	capacityDays := int64(30)
	if date, source := dbSvRouteInstallEvidence(x.db); date != "" {
		installDate = date
		if source != "" {
			installSource = source
		}
		at, err := time.Parse("2006-01-02", date)
		if err != nil {
			ptQFail("install date that is not a plain date")
		}
		days := max(1, int64(dbDate(time.Now(), x.db.Loc).Sub(at)/(24*time.Hour))+1)
		daysInstalled = days
		capacityDays = min(30, days)
	}

	data := avPilotSavings(x, capacityDays)
	weekly := avPilotWeeklyLimit(data)
	ba := ptQGet(data, "before_after", nil)
	pct, basis := avPilotCapacity(ba)
	var alt any
	units := jsonObj{}
	if pct == nil {
		alt = avPilotCapacityAlt(data, capacityDays)
	} else {
		units = dbSvCapUnitDisclosure(ba)
	}
	state := ptQGet(avPilotDict(ba), "transformation_state", nil)
	routing := avPilotRouting(x.c.snap)
	since := avPilotSinceInstall(data)

	data7 := data
	if capacityDays != 7 {
		data7 = avPilotSavings(x, 7)
	}
	seven := avPilotWindow(data7)
	var routingBasis any
	for _, d := range []jsonObj{data7, data} {
		if v := ptQGet(avPilotDict(ptQGet(d, "model_routing", nil)), "realized_basis", nil); ptQTruthy(v) {
			routingBasis = v
			break
		}
	}
	// Why the last 7 days can show more routing than since install.
	routingNote := ""
	if since.ok {
		installed, _ := daysInstalled.(int64)
		allIn := avPilotDict(ptQGet(avPilotDict(ptQGet(data, "since_install", nil)), "all_in", nil))
		avCatch(func() {
			routingNote = dbSvRouteWindowNote(avPilotDict(ptQGet(data7, "model_routing", nil)), 7, allIn, installed, since.route)
		})
	}

	return jsonObj{
		{"version", version}, {"install_date", installDate}, {"install_source", installSource},
		{"days_installed", daysInstalled},
		{"capacity_pct", pct}, {"capacity_basis", basis}, {"capacity_alt", alt},
		{"capacity_days", capacityDays}, {"capacity_units", units},
		{"capacity_units_disagree", state == "methods_disagree"},
		{"capacity_units_insufficient", state == "insufficient_coverage"},
		{"weekly_limit", weekly},
		{"saved_since_install_usd", since.value(since.saved)},
		{"saved_7d_usd", seven.value(seven.saved)},
		{"split", since.parts()},
		{"split_7d", seven.parts()},
		{"routing_basis", routingBasis},
		{"routing_note", routingNote},
		{"routing", routing},
		{"setup_trims_applied", avPilotTrims(x.c.snap)},
		{"nudges", avPilotNudges(x.db.TrendsDB)},
	}
}

// avPilotRender is render(report): plain lines, under 12, never a path.
func avPilotRender(report jsonObj) []string {
	get := func(o jsonObj, k string) any { return ptQGet(o, k, nil) }
	obj := func(k string) jsonObj { d, _ := get(report, k).(jsonObj); return d }
	money := func(v any) (string, bool) {
		if v == nil {
			return "", false
		}
		return "$" + avCommaFixed(avPilotNum(v), 2), true
	}
	signed := func(v any) string {
		n, _ := v.(int64)
		if n < 0 {
			return dbPlanItoa(n)
		}
		return "+" + dbPlanItoa(n)
	}

	install := "date not recorded"
	if s, ok := get(report, "install_date").(string); ok {
		install = s
	}
	lines := []string{"Token Optimizer " + ptQStr(get(report, "version")) + ", installed " + install}

	if pct := get(report, "capacity_pct"); pct != nil {
		// A before/after figure: shown only when messages and API calls agree.
		days, _ := get(report, "capacity_days").(int64)
		if days == 0 {
			days = 30
		}
		units := obj("capacity_units")
		per := ""
		if u, ok := get(units, "unit").(string); ok && u != "" {
			per = ", per " + dbSvRouteUnitWord(u, "message")
		}
		against := "your baseline period"
		if b, ok := get(report, "capacity_basis").(string); ok && b != "" {
			against = b
		}
		lines = append(lines, "Capacity, last "+dbPlanItoa(days)+" days: "+signed(pct)+"% more work from the same budget"+
			per+", vs "+against+avPilotUnitTail(units)+
			", range not measured. A difference between two periods, not attributed to Token Optimizer")
	} else {
		if alt := obj("capacity_alt"); alt != nil {
			days, _ := get(alt, "window_days").(int64)
			lines = append(lines, "Capacity, last "+dbPlanItoa(days)+" days: "+signed(get(alt, "capacity_pct"))+
				"% more work for the same budget ("+ptQStr(get(alt, "basis"))+")")
		} else if weekly := obj("weekly_limit"); weekly != nil {
			lines = append(lines, "Weekly limit since install: "+ptQStr(get(weekly, "label"))+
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
			ptQFail("routing basis that is not a str")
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
	case ptQTruthy(get(routing, "failure")):
		lines = append(lines, "Routing guidance: failed ("+ptQStr(get(routing, "failure"))+")")
	case ptQTruthy(get(routing, "on")):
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
		lines = append(lines, "Setup trims: "+dbPlanItoa(n)+" applied")
	default:
		lines = append(lines, "Setup trims: none yet (run /token-optimizer)")
	}

	nudges := obj("nudges")
	followed, ok1 := get(nudges, "followed").(int64)
	total, ok2 := get(nudges, "total").(int64)
	if ok1 && ok2 {
		lines = append(lines, "Nudges: followed "+dbPlanItoa(followed)+" of "+dbPlanItoa(total)+" this week")
	} else {
		lines = append(lines, "Nudges: follow-up not resolved yet")
	}
	return lines[:min(12, len(lines))]
}

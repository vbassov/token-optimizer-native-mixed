//go:build windows

package main

// db_sv_route_note_windows.go: why a shorter window can show more model routing
// than since install (upstream routing_credit.window_net / comparison /
// window_note). Every window is one signed sum (starting-mix cost minus actual
// cost), floored at zero only when shown, so a longer window is smaller when its
// older days ran costlier models than the starting mix. The note names that
// cost, or says why the two windows cannot be subtracted. It changes no figure.

import "sort"

// dbSvRouteWindowNet is the signed routing of a window before the floor at zero;
// ok=false when the window was not computed.
func dbSvRouteWindowNet(routing jsonObj) (float64, bool) {
	if ptQGet(routing, "evidence", nil) != "estimated" {
		return 0, false
	}
	base, ok := avNumber(ptQGet(routing, "standardized_baseline_cost_usd", nil))
	if !ok {
		return 0, false
	}
	actual, _ := avNumber(ptQGet(routing, "standardized_actual_cost_usd", nil))
	return pyRoundN(pyFl(base-actual), 4).f, true
}

// dbSvRouteWindowNetValue is dbSvRouteWindowNet as a payload value (nil: not computed).
func dbSvRouteWindowNetValue(routing jsonObj) any {
	if v, ok := dbSvRouteWindowNet(routing); ok {
		return v
	}
	return nil
}

// dbSvRouteComparison is what a window was compared on; two windows subtract only
// when these match.
func dbSvRouteComparison(routing jsonObj) []any {
	var premium []string
	if list, ok := ptQGet(routing, "premium_models", nil).([]any); ok {
		for _, m := range list {
			premium = append(premium, ptQStr(m))
		}
	}
	sort.Strings(premium)
	premiumAny := []any{}
	for _, m := range premium {
		premiumAny = append(premiumAny, m)
	}
	basis := avDictOr(ptQGet(routing, "baseline_rate_basis", nil))
	priced := []any{}
	if list, ok := ptQGet(routing, "baseline_reference_priced", nil).([]any); ok {
		for _, f := range list {
			priced = append(priced, []any{f, ptQGet(basis, ptQStr(f), nil)})
		}
	}
	return []any{ptQGet(routing, "baseline_source", nil), ptQGet(routing, "baseline_opus_share", nil), premiumAny, priced}
}

// dbSvRouteWindowNote is why a window of `days` shows more routing than since
// install, or "". allIn is since_install.all_in, longDays the since-install day
// count (0: unknown), shown the since-install routing figure on the page.
func dbSvRouteWindowNote(routing jsonObj, days int64, allIn jsonObj, longDays int64, shown float64) string {
	short, ok := dbSvRouteWindowNet(routing)
	round2 := func(f float64) float64 { return pyRoundN(pyFl(f), 2).f }
	if !ok || round2(short) <= round2(shown) {
		return ""
	}
	if ptQTruthy(ptQGet(allIn, "routing_pending", nil)) {
		return "older sessions are still being re-read, so since install shows no routing yet"
	}
	net, ok := avNumber(ptQGet(allIn, "routing_net_usd", nil))
	if !ok {
		return ""
	}
	// The cutoff day is inside the window, so it spans days + 1 dates.
	if longDays > 0 && longDays < days+1 {
		return "the last " + itoa64(days) + " days start before the install date"
	}
	if round2(net) > round2(shown) && net > 0 {
		return "the since-install total leaves routing out here"
	}
	if jsonDumps(dbSvRouteComparison(routing), false, false) != jsonDumps(ptQGet(allIn, "routing_comparison", nil), false, false) {
		return "the two windows compare different models, so they do not add up"
	}
	tail := ""
	if net < 0 {
		tail = "; a negative total is shown as $0.00"
	}
	return "older days ran costlier models than your starting mix and cost $" + avCommaFixed(short-net, 2) + " more" + tail
}

// dbSvRouteSinceInstallNote is the note for the page that shows both windows:
// the window's model_routing against since_install.
func dbSvRouteSinceInstallNote(windowRouting jsonObj, days int64, since jsonObj) string {
	allIn := avDictOr(ptQGet(since, "all_in", nil))
	shown, _ := avNumber(ptQGet(avDictOr(ptQGet(allIn, "components_usd", nil)), "routing_estimated", nil))
	longDays, _ := avNumber(ptQGet(since, "days", nil))
	if days <= 0 {
		days = 30
	}
	return dbSvRouteWindowNote(windowRouting, days, allIn, int64(longDays), shown)
}

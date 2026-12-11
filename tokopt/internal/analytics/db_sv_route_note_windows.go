//go:build windows

package analytics

// db_sv_route_note_windows.go: why a shorter window can show more model routing
// than since install (upstream routing_credit.window_net / comparison /
// window_note). Every window is one signed sum (starting-mix cost minus actual
// cost), floored at zero only when shown, so a longer window is smaller when its
// older days ran costlier models than the starting mix. The note names that
// cost, or says why the two windows cannot be subtracted. It changes no figure.

import (
	"sort"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbSvRouteWindowNet is the signed routing of a window before the floor at zero;
// ok=false when the window was not computed.
func dbSvRouteWindowNet(routing pyx.Dict) (float64, bool) {
	if pyx.DictGetOr(routing, "evidence", nil) != "estimated" {
		return 0, false
	}
	base, ok := AvNumber(pyx.DictGetOr(routing, "standardized_baseline_cost_usd", nil))
	if !ok {
		return 0, false
	}
	actual, _ := AvNumber(pyx.DictGetOr(routing, "standardized_actual_cost_usd", nil))
	return pyx.RoundN(pyx.Fl(base-actual), 4).F, true
}

// dbSvRouteWindowNetValue is dbSvRouteWindowNet as a payload value (nil: not computed).
func dbSvRouteWindowNetValue(routing pyx.Dict) any {
	if v, ok := dbSvRouteWindowNet(routing); ok {
		return v
	}
	return nil
}

// dbSvRouteComparison is what a window was compared on; two windows subtract only
// when these match.
func dbSvRouteComparison(routing pyx.Dict) []any {
	var premium []string
	if list, ok := pyx.DictGetOr(routing, "premium_models", nil).([]any); ok {
		for _, m := range list {
			premium = append(premium, pyx.Str(m))
		}
	}
	sort.Strings(premium)
	premiumAny := []any{}
	for _, m := range premium {
		premiumAny = append(premiumAny, m)
	}
	basis := AvDictOr(pyx.DictGetOr(routing, "baseline_rate_basis", nil))
	priced := []any{}
	if list, ok := pyx.DictGetOr(routing, "baseline_reference_priced", nil).([]any); ok {
		for _, f := range list {
			priced = append(priced, []any{f, pyx.DictGetOr(basis, pyx.Str(f), nil)})
		}
	}
	return []any{pyx.DictGetOr(routing, "baseline_source", nil), pyx.DictGetOr(routing, "baseline_opus_share", nil), premiumAny, priced}
}

// DbSvRouteWindowNote is why a window of `days` shows more routing than since
// install, or "". allIn is since_install.all_in, longDays the since-install day
// count (0: unknown), shown the since-install routing figure on the page.
func DbSvRouteWindowNote(routing pyx.Dict, days int64, allIn pyx.Dict, longDays int64, shown float64) string {
	short, ok := dbSvRouteWindowNet(routing)
	round2 := func(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 2).F }
	if !ok || round2(short) <= round2(shown) {
		return ""
	}
	if pyx.PtQTruthy(pyx.DictGetOr(allIn, "routing_pending", nil)) {
		return "older sessions are still being re-read, so since install shows no routing yet"
	}
	net, ok := AvNumber(pyx.DictGetOr(allIn, "routing_net_usd", nil))
	if !ok {
		return ""
	}
	// The cutoff day is inside the window, so it spans days + 1 dates.
	if longDays > 0 && longDays < days+1 {
		return "the last " + pyx.Itoa64(days) + " days start before the install date"
	}
	if round2(net) > round2(shown) && net > 0 {
		return "the since-install total leaves routing out here"
	}
	if pyx.Dumps(dbSvRouteComparison(routing), false, false) != pyx.Dumps(pyx.DictGetOr(allIn, "routing_comparison", nil), false, false) {
		return "the two windows compare different models, so they do not add up"
	}
	tail := ""
	if net < 0 {
		tail = "; a negative total is shown as $0.00"
	}
	return "older days ran costlier models than your starting mix and cost $" + AvCommaFixed(short-net, 2) + " more" + tail
}

// dbSvRouteSinceInstallNote is the note for the page that shows both windows:
// the window's model_routing against since_install.
func dbSvRouteSinceInstallNote(windowRouting pyx.Dict, days int64, since pyx.Dict) string {
	allIn := AvDictOr(pyx.DictGetOr(since, "all_in", nil))
	shown, _ := AvNumber(pyx.DictGetOr(AvDictOr(pyx.DictGetOr(allIn, "components_usd", nil)), "routing_estimated", nil))
	longDays, _ := AvNumber(pyx.DictGetOr(since, "days", nil))
	if days <= 0 {
		days = 30
	}
	return DbSvRouteWindowNote(windowRouting, days, allIn, int64(longDays), shown)
}

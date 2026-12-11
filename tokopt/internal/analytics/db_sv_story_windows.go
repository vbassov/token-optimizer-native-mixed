//go:build windows

package analytics

// db_sv_story_windows.go: the savings story lines of the savings payload (unit
// "savings-story"): cost_per_message_trend, token_headline, action_savings,
// savings_headline and billing_mode, as savings._dashboard_savings_data(days=30,
// include_billing_mode=True) and generate_standalone_dashboard set them.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings._dashboard_savings_data (the lines of these keys)   dbSvStoryBuild
//	_measure/headline.token_headline / _number                          DbSvStoryTokenHeadline
//	_measure/savings._action_savings_components / _action_savings_display /
//	  _allocate_cents, _measure/savings_story.verbosity_logged            DbSvStoryAction
//	_measure/savings_headline.build / _display / _usd / _count / _usd_text /
//	  _token_text                                                        dbSvStoryHeadline
//	_measure/cache_policy.keepwarm_billing_mode                          keepwarm.DkModCtx.KwBillingMode
//	_measure/cost_per_message_trend, like_for_like.model_key / empty_classes /
//	  add_parts / value_model_classes                                    db_sv_story_trend_windows.go
//
// The values come from the other savings units (their Result is the payload as Python has
// it once _dashboard_savings_data returns). cold_guard.on_savings_refresh re-takes the
// cold-guard estimate after resolving the held prompts and, when it changed, rebuilds
// action_savings and savings_headline: so both are built from the post-refresh estimate
// (the savings-estimators unit publishes that one).
//
// Hand-offs (pyx.PtQFail): a value these lines would raise on (they run outside any try in
// _dashboard_savings_data, so Python's whole build would fail), and a failed dependency.

import (
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbSvStoryKeys are the keys this unit publishes.
var dbSvStoryKeys = []string{
	"savings.cost_per_message_trend", "savings.token_headline", "savings.action_savings",
	"savings.savings_headline", "savings.billing_mode",
}

// dbSvStoryDeps are the savings units whose payload lines these keys read.
var dbSvStoryDeps = []string{
	"savings-core", "savings-structural", "savings-estimators", "savings-routing",
	"savings-counted", "savings-effect",
}

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "savings-story", Keys: dbSvStoryKeys, Deps: dbSvStoryDeps, Build: dbSvStoryBuild})
}

func dbSvStoryBuild(c *dbcore.DbCtx) (out pyx.JsonObj, err error) {
	defer dbcore.DbGuard(dbcore.DbSvStoryGuard)
	s, err := dbSvStorySummary(c)
	if err != nil {
		return nil, err
	}
	trend := dbSvStoryCostTrend(c)
	headline := DbSvStoryTokenHeadline(s)
	s = quality.JsonObjSet(s, "token_headline", headline)
	period, _ := pyx.JsonObjGet(s, "counted_period")
	action := DbSvStoryAction(s, period)
	s = quality.JsonObjSet(s, "action_savings", action)
	return pyx.JsonObj{
		{K: "savings.cost_per_message_trend", V: trend},
		{K: "savings.token_headline", V: headline},
		{K: "savings.action_savings", V: action},
		{K: "savings.savings_headline", V: dbSvStoryHeadline(s)},
		{K: "savings.billing_mode", V: dbSvStoryBillingMode(c)},
	}, nil
}

// dbSvStorySummary is the 30-day savings payload as the earlier units built it, in
// Python's key order (cold_guard_estimated is the post-refresh value).
func dbSvStorySummary(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	parts := map[string]any{}
	for _, dep := range dbSvStoryDeps {
		res, err := c.Result(dep)
		if err != nil {
			return nil, err
		}
		o, _ := res.(pyx.JsonObj)
		for _, kv := range o {
			parts[kv.K] = kv.V
		}
	}
	var s pyx.JsonObj
	for _, k := range dbcore.DbSavingsKeys {
		if v, ok := parts["savings."+k]; ok {
			s = append(s, pyx.JsonKV{K: k, V: v})
		}
	}
	return s, nil
}

// ---- value helpers ---------------------------------------------------------------------------

// dbSvStoryDict is `v or {}` for a value Python then calls .get on (AttributeError otherwise:
// outside any try, so a hand-off).
func dbSvStoryDict(v any) pyx.JsonObj {
	if !pyx.PtQTruthy(v) {
		return pyx.JsonObj{}
	}
	d, ok := v.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("db_sv_story_not_a_dict")
	}
	return d
}

// dbSvStoryFloat is float(v or 0) where a raise would escape (hand-off).
func dbSvStoryFloat(v any) float64 {
	if !pyx.PtQTruthy(v) {
		return 0.0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		pyx.PtQFail("db_sv_story_float_raises")
	}
	return f
}

// dbSvStoryInt is int(v or 0) where a raise would escape (hand-off).
func dbSvStoryInt(v any) int64 {
	if !pyx.PtQTruthy(v) {
		return 0
	}
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			pyx.PtQFail("db_sv_story_int_raises")
		}
		return pyx.TruncInt(x)
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		if err != nil {
			pyx.PtQFail("db_sv_story_int_of_str")
		}
		return n
	}
	n, ok := pyx.PtQNumOf(v)
	if !ok {
		pyx.PtQFail("db_sv_story_int_raises")
	}
	if n.IsF {
		return dbSvStoryInt(n.F)
	}
	return n.I
}

// dbSvStoryNumber is headline._number(v): int(float(v or 0)), 0 where that raises.
func dbSvStoryNumber(v any) int64 {
	if !pyx.PtQTruthy(v) {
		return 0
	}
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return pyx.TruncInt(f)
}

// DbSvStoryGet is d.get(k) of a payload dict (nil when absent).
func DbSvStoryGet(d pyx.JsonObj, k string) any {
	v, _ := pyx.JsonObjGet(d, k)
	return v
}

// dbSvStoryVerbosityLogged is savings_story.verbosity_logged(summary).
func dbSvStoryVerbosityLogged(s pyx.JsonObj) pyx.Num {
	var items []pyx.Num
	for _, kv := range dbSvStoryDict(DbSvStoryGet(s, "by_category")) {
		row, isDict := kv.V.(pyx.JsonObj)
		if !strings.HasPrefix(kv.K, "verbosity") || !isDict {
			continue
		}
		items = append(items, pyx.Fl(dbSvStoryFloat(DbSvStoryGet(row, "cost_saved_usd"))))
	}
	return pyx.SumN(items...)
}

// ---- headline.token_headline ---------------------------------------------------------------

// DbSvStoryTokenHeadline mirrors headline.token_headline(summary).
func DbSvStoryTokenHeadline(s pyx.JsonObj) pyx.JsonObj {
	var verbosity int64
	for _, kv := range dbSvStoryDict(DbSvStoryGet(s, "by_category")) {
		row, isDict := kv.V.(pyx.JsonObj)
		if !strings.HasPrefix(kv.K, "verbosity") || !isDict {
			continue
		}
		verbosity = pyx.AddN(pyx.I(verbosity), pyx.I(max(0, dbSvStoryNumber(DbSvStoryGet(row, "tokens_saved"))))).I
	}
	removed := max(0, pyx.SubN(pyx.I(dbSvStoryNumber(DbSvStoryGet(s, "total_tokens"))), pyx.I(verbosity)).I)
	parts := map[string]int64{}
	for _, name := range []string{"hint_followed", "resume_lean_verified"} {
		pool := DbSvStoryGet(s, name)
		if !pyx.PtQTruthy(pool) {
			pool = DbSvStoryGet(s, name+"_estimated")
		}
		if !pyx.PtQTruthy(pool) {
			pool = pyx.JsonObj{}
		}
		if d, isDict := pool.(pyx.JsonObj); isDict {
			parts[name] = max(0, dbSvStoryNumber(DbSvStoryGet(d, "tokens_saved")))
			removed = pyx.AddN(pyx.I(removed), pyx.I(parts[name])).I
		}
	}
	output := int64(0)
	reload := parts["resume_lean_verified"]
	counted := dbSvStoryDict(DbSvStoryGet(s, "counted_period"))
	available := pyx.PtQTruthy(DbSvStoryGet(counted, "available"))
	reread := int64(0)
	if available {
		reread = dbSvStoryNumber(DbSvStoryGet(counted, "reread_tokens"))
	}
	ifAvail := func(k string) any {
		if available {
			return DbSvStoryGet(counted, k)
		}
		return nil
	}
	priced := int64(0)
	if available {
		priced = dbSvStoryNumber(DbSvStoryGet(counted, "removed_tokens"))
	}
	return pyx.JsonObj{
		{K: "removed_tokens", V: removed}, {K: "reread_tokens", V: reread},
		{K: "context_removed_tokens", V: max(0, removed-output-reload)},
		{K: "output_not_generated_tokens", V: min(output, removed)},
		{K: "reload_avoided_tokens", V: min(reload, max(0, removed-output))},
		{K: "total_tokens", V: max(0, pyx.AddN(pyx.I(removed), pyx.I(reread)).I)}, {K: "reread_available", V: available},
		{K: "removed_priced_tokens", V: priced},
		{K: "removed_usd", V: ifAvail("oneshot_usd")},
		{K: "reread_usd", V: ifAvail("reread_usd")},
		{K: "oneshot_prices_available", V: pyx.PtQGet(counted, "oneshot_prices_available", true)},
		{K: "reread_prices_available", V: pyx.PtQGet(counted, "reread_prices_available", true)},
		{K: "refresh_incomplete_events", V: dbSvStoryNumber(DbSvStoryGet(counted, "refresh_incomplete_events"))},
		{K: "unmeasured_events", V: dbSvStoryNumber(DbSvStoryGet(counted, "unmeasured_events"))},
		{K: "pricing_note", V: pyx.PtQGet(counted, "pricing_note", "")},
		{K: "oneshot_floor_note", V: pyx.PtQGet(counted, "oneshot_floor_note", "")},
	}
}

// ---- _action_savings_components ------------------------------------------------------------

// dbSvStoryEstimateKeys are the fixed estimate lines of _action_savings_components, in order;
// the zero ones are never read.
var dbSvStoryEstimateKeys = []string{
	"behavioral_estimate", "uncaptured_runtime", "contamination_exit", "handover_rerun",
	"resume_lean_estimated", "resume_lean_verified", "checkpoint_restore_estimated", "verbosity_steer",
	"verbosity_output_estimated", "structural_estimated", "keepwarm_estimated", "autocompact_window_estimated",
}

var dbSvStoryZeroEstimates = map[string]bool{
	"verbosity_steer": true, "verbosity_output_estimated": true, "resume_lean_estimated": true,
	"checkpoint_restore_estimated": true,
}

// DbSvStoryAction mirrors savings._action_savings_components(summary, reread).
func DbSvStoryAction(s pyx.JsonObj, rereadV any) pyx.JsonObj {
	type est struct {
		k string
		v float64
	}
	var estimates []est
	set := func(k string, v float64) {
		for i := range estimates {
			if estimates[i].k == k {
				estimates[i].v = v
				return
			}
		}
		estimates = append(estimates, est{k, v})
	}
	for _, key := range dbSvStoryEstimateKeys {
		if dbSvStoryZeroEstimates[key] {
			set(key, 0.0)
			continue
		}
		var row any
		if key == "structural_estimated" {
			row = DbSvStoryGet(dbSvStoryDict(DbSvStoryGet(s, "structural_detail")), "estimated")
		} else {
			row = DbSvStoryGet(s, key)
		}
		set(key, dbSvStoryFloat(pyx.PtQGet(dbSvStoryDict(row), "cost_saved_usd", int64(0))))
	}
	for _, key := range []string{"nudge_followed", "cold_guard_estimated"} {
		if v := DbSvStoryGet(s, key); v != nil {
			d, isDict := v.(pyx.JsonObj)
			if !isDict {
				pyx.PtQFail("db_sv_story_estimate_not_a_dict")
			}
			set(key, dbSvStoryFloat(DbSvStoryGet(d, "cost_saved_usd")))
		}
	}
	overhead := dbSvStoryDict(DbSvStoryGet(dbSvStoryDict(DbSvStoryGet(s, "session_effect")), "overhead"))
	set("mod_fresh_estimated", dbSvEstModFreshAdditive(DbSvStoryGet(s, "mod_fresh_estimated"), DbSvStoryGet(s, "handover_rerun")))
	set("expand_overhead", -pyx.MaxN(pyx.Fl(0.0), pyx.Fl(dbSvStoryFloat(DbSvStoryGet(overhead, "expand_usd")))).F)
	hints := dbSvStoryDict(DbSvStoryGet(s, "hint_followed"))
	avoided := "retrieval_serve"
	if dbSvStoryInt(DbSvStoryGet(hints, "events")) > 0 {
		avoided = "hint_followed"
	}
	set(avoided, dbSvStoryFloat(pyx.PtQGet(dbSvStoryDict(DbSvStoryGet(s, avoided)), "cost_saved_usd", int64(0))))

	logged := pyx.SubN(pyx.Fl(dbSvStoryFloat(pyx.PtQGet(s, "total_cost_usd", int64(0)))), dbSvStoryVerbosityLogged(s)).F
	routingData := dbSvStoryDict(DbSvStoryGet(s, "model_routing"))
	routing := dbSvStoryFloat(pyx.PtQGet(routingData, "realized_cost_usd", int64(0)))
	measured := 0.0
	if ev, _ := pyx.PtQGet(routingData, "evidence", "measured").(string); ev == "measured" {
		measured = routing
	}
	reread := pyx.JsonObj{}
	if pyx.PtQTruthy(rereadV) {
		d, isDict := rereadV.(pyx.JsonObj)
		if !isDict {
			pyx.PtQFail("db_sv_story_reread_not_a_dict")
		}
		reread = d
	}
	available := pyx.PtQTruthy(DbSvStoryGet(reread, "available"))
	repeat := 0.0
	if available {
		repeat = dbSvStoryFloat(pyx.PtQGet(reread, "reread_usd", int64(0)))
	}
	premium := dbCountedClassPremiumUSD(reread)
	vals := make([]pyx.Num, len(estimates))
	estObj := make(pyx.JsonObj, len(estimates))
	for i, e := range estimates {
		vals[i] = pyx.Fl(e.v)
		estObj[i] = pyx.JsonKV{K: e.k, V: e.v}
	}
	estimated := pyx.SumN(vals...).Float()
	net := float64(float64(float64(logged+premium)+repeat) + estimated)
	premiumEvents := int64(0)
	if premium != 0 {
		premiumEvents = dbSvStoryInt(pyx.PtQGet(reread, "oneshot_class_events", int64(0)))
	}
	total := 0.0
	if net > 0.0 {
		total = net
	}
	return pyx.JsonObj{
		{K: "logged_usd", V: logged},
		{K: "class_premium_usd", V: premium},
		{K: "class_premium_events", V: premiumEvents},
		{K: "routing_usd", V: routing},
		{K: "routing_measured_usd", V: measured},
		{K: "routing_estimated_usd", V: float64(routing - measured)},
		{K: "reread_usd", V: repeat},
		{K: "reread_available", V: available},
		{K: "reread_prices_available", V: pyx.PtQTruthy(pyx.PtQGet(reread, "reread_prices_available", available))},
		{K: "reread_pricing_complete", V: pyx.PtQTruthy(pyx.PtQGet(reread, "reread_pricing_complete", available))},
		{K: "reread_unpriced_tokens", V: dbSvStoryInt(pyx.PtQGet(reread, "reread_unpriced_tokens", int64(0)))},
		{K: "reread_pricing_note", V: pyx.PtQGet(reread, "reread_pricing_note", "")},
		{K: "estimates_usd", V: estObj},
		{K: "estimated_usd", V: estimated},
		{K: "avoided_search_source", V: avoided},
		{K: "net_total_usd", V: net},
		{K: "total_usd", V: total},
		{K: "total_clamped", V: net < 0},
		{K: "display", V: DbSvStoryDisplay(logged, 0.0, 0.0, repeat, estObj, net < 0, premium)},
	}
}

// DbSvStoryDisplay mirrors _action_savings_display(logged, routing_measured,
// routing_estimated, repeat_reads, estimates, total_clamped, class_premium).
func DbSvStoryDisplay(logged, routingMeasured, routingEstimated, repeat float64, estimates pyx.JsonObj,
	clamped bool, premium float64) pyx.JsonObj {
	names := []string{"logged", "class_premium", "routing_measured", "routing_estimated", "reread"}
	values := []float64{logged, premium, routingMeasured, routingEstimated, repeat} // class_premium or 0.0
	for _, kv := range estimates {
		names = append(names, "estimate:"+kv.K)
		values = append(values, kv.V.(float64))
	}
	parts, total := dbSvStoryAllocateCents(values)
	if clamped {
		total = 0
	}
	var comps, compsUSD, ests, estsUSD pyx.JsonObj
	comps, compsUSD, ests, estsUSD = pyx.JsonObj{}, pyx.JsonObj{}, pyx.JsonObj{}, pyx.JsonObj{}
	for i, name := range names {
		if k, isEst := strings.CutPrefix(name, "estimate:"); isEst {
			ests = quality.JsonObjSet(ests, k, parts[i])
			estsUSD = quality.JsonObjSet(estsUSD, k, float64(parts[i])/100)
			continue
		}
		comps = quality.JsonObjSet(comps, name, parts[i])
		compsUSD = quality.JsonObjSet(compsUSD, name, float64(parts[i])/100)
	}
	return pyx.JsonObj{
		{K: "total_cents", V: total},
		{K: "total_usd", V: float64(total) / 100},
		{K: "components_cents", V: comps},
		{K: "components_usd", V: compsUSD},
		{K: "estimates_cents", V: ests},
		{K: "estimates_usd", V: estsUSD},
	}
}

// DbSvStoryCents is Decimal(repr(float(v))) * 100 (Decimal(0) for a non-finite value).
func DbSvStoryCents(v float64) *big.Rat {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return new(big.Rat)
	}
	r, ok := new(big.Rat).SetString(pyx.Repr(v))
	if !ok {
		pyx.PtQFail("db_sv_story_decimal_repr")
	}
	return r.Mul(r, big.NewRat(100, 1))
}

// DbSvStoryFloor is int(x.to_integral_value(ROUND_FLOOR)).
func DbSvStoryFloor(x *big.Rat) *big.Int {
	return new(big.Int).Div(x.Num(), x.Denom()) // Euclidean: the floor for a positive denominator
}

// DbSvStoryHalfUp is int(x.quantize(Decimal(1), rounding=ROUND_HALF_UP)).
func DbSvStoryHalfUp(x *big.Rat) *big.Int {
	half := big.NewRat(1, 2)
	if x.Sign() >= 0 {
		return DbSvStoryFloor(new(big.Rat).Add(x, half))
	}
	return new(big.Int).Neg(DbSvStoryFloor(new(big.Rat).Add(new(big.Rat).Neg(x), half)))
}

func DbSvStoryInt64(n *big.Int) int64 {
	if !n.IsInt64() {
		pyx.PtQFail("db_sv_story_cents_overflow")
	}
	return n.Int64()
}

// dbSvStoryAllocateCents mirrors savings._allocate_cents(amounts) (total None): the cents of
// each amount and of their exact sum, the parts adding up to the total. The leftover always
// lies in [0, len] here, so the plain-rounding fallback is unreachable.
func dbSvStoryAllocateCents(amounts []float64) ([]int64, int64) {
	exact := make([]*big.Rat, len(amounts))
	sum := new(big.Rat)
	for i, a := range amounts {
		exact[i] = DbSvStoryCents(a)
		sum.Add(sum, exact[i])
	}
	target := DbSvStoryInt64(DbSvStoryHalfUp(sum))
	floors := make([]int64, len(exact))
	rems := make([]*big.Rat, len(exact))
	var floorSum int64
	for i, x := range exact {
		f := DbSvStoryFloor(x)
		floors[i] = DbSvStoryInt64(f)
		rems[i] = new(big.Rat).Sub(x, new(big.Rat).SetInt(f))
		floorSum = pyx.AddN(pyx.I(floorSum), pyx.I(floors[i])).I
	}
	leftover := target - floorSum
	if leftover < 0 || leftover > int64(len(exact)) {
		pyx.PtQFail("db_sv_story_cents_fallback")
	}
	order := make([]int, len(exact))
	for i := range order {
		order[i] = i
	}
	// sorted(key=(remainder, -i), reverse=True): larger remainders first, then the lower index.
	sort.SliceStable(order, func(a, b int) bool {
		if c := rems[order[a]].Cmp(rems[order[b]]); c != 0 {
			return c > 0
		}
		return order[a] < order[b]
	})
	for _, i := range order[:leftover] {
		floors[i]++
	}
	return floors, target
}

// ---- savings_headline.build ----------------------------------------------------------------

const dbSvStoryDashboardURL = "http://localhost:24842/token-optimizer#savings"

// dbSvStoryUSD is savings_headline._usd(v): a finite float, ok=false for None.
func dbSvStoryUSD(v any) (float64, bool) {
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// dbSvStoryCount is savings_headline._count(v).
func dbSvStoryCount(v any) int64 { return max(0, dbSvStoryNumber(v)) }

// dbSvStoryGrouped is "{:,.0f}" / "{:,.1f}"-style text: the fixed-point digits with comma
// thousands separators (Python's float formatting rounds half to even on the exact value,
// as strconv does).
func dbSvStoryGrouped(v float64, prec int) string {
	s := strconv.FormatFloat(v, 'f', prec, 64)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, hasFrac := strings.Cut(s, ".")
	var b strings.Builder
	for i, ch := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	out := b.String()
	if hasFrac {
		out += "." + frac
	}
	if neg {
		out = "-" + out
	}
	return out
}

// dbSvStoryTokenText is savings_headline._token_text(v) for an int count.
func dbSvStoryTokenText(n int64) string {
	v := pyx.I(n).Float()
	switch {
	case v >= 1e9:
		return strconv.FormatFloat(v/1e9, 'f', 1, 64) + "B"
	case v >= 1e6:
		return strconv.FormatFloat(v/1e6, 'f', 1, 64) + "M"
	case v >= 1e3:
		return strconv.FormatFloat(v/1e3, 'f', 1, 64) + "K"
	}
	return dbSvStoryGrouped(v, 0)
}

// dbSvStoryHeadlineDisplay mirrors savings_headline._display(usd_30d, None, tokens_30d, url).
func dbSvStoryHeadlineDisplay(usd float64, tokens int64, url string) any {
	var kind, short, long string
	switch {
	case usd >= 60.0:
		kind = "30d"
		amount := "$" + dbSvStoryGrouped(usd, 0)
		tok := dbSvStoryTokenText(tokens)
		short = "Saved " + amount + " in the last 30 days"
		long = amount + " saved in the last 30 days"
		if tokens > 0 {
			short += " · " + tok + " kept out"
			long += " · " + tok + " tokens kept out of context"
		}
	case tokens >= 1_000_000:
		kind = "tokens"
		short = dbSvStoryTokenText(tokens) + " tokens kept out of context"
		long = short
	default:
		return nil
	}
	return pyx.JsonObj{{K: "kind", V: kind}, {K: "short", V: short}, {K: "long", V: long}, {K: "url", V: url}}
}

// dbSvStoryHeadline mirrors savings_headline.build(summary) on the dashboard payload (it has
// no runway key yet).
func dbSvStoryHeadline(s pyx.JsonObj) pyx.JsonObj {
	action, isDict := DbSvStoryGet(s, "action_savings").(pyx.JsonObj)
	if !isDict {
		action = pyx.JsonObj{}
	}
	headline, isDict := DbSvStoryGet(s, "token_headline").(pyx.JsonObj)
	if !isDict {
		headline = pyx.JsonObj{}
	}
	realized, has := 0.0, false
	if routing, isDict := DbSvStoryGet(s, "model_routing").(pyx.JsonObj); isDict {
		realized, has = dbSvStoryUSD(DbSvStoryGet(routing, "realized_cost_usd"))
	}
	if !has {
		realized, has = dbSvStoryUSD(DbSvStoryGet(action, "routing_usd"))
	}
	usd, ok := dbSvStoryUSD(DbSvStoryGet(action, "total_usd"))
	if !ok || usd == 0 {
		usd = 0.0
	}
	if has && realized > 0 {
		base := usd
		if net, ok := dbSvStoryUSD(DbSvStoryGet(action, "net_total_usd")); ok {
			base = net
		}
		usd = pyx.MaxN(pyx.Fl(0.0), pyx.Fl(float64(base+realized))).F
	}
	tokens := dbSvStoryCount(DbSvStoryGet(headline, "total_tokens"))
	return pyx.JsonObj{
		{K: "label", V: "last 30 days"},
		{K: "usd_30d", V: usd},
		{K: "usd_week", V: nil},
		{K: "tokens_30d", V: tokens},
		{K: "display", V: dbSvStoryHeadlineDisplay(usd, tokens, dbSvStoryDashboardURL)},
	}
}

// ---- keepwarm_billing_mode -----------------------------------------------------------------

// dbSvStoryBillingMode is cache_policy.keepwarm_billing_mode().
func dbSvStoryBillingMode(c *dbcore.DbCtx) string {
	return (&keepwarm.DkModCtx{E: dbDetectColEnv(c), Snap: c.SnapshotDir}).KwBillingMode()
}

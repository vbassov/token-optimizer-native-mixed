//go:build windows

package main

// db_sv_story_windows.go: the savings story lines of the savings payload (unit
// "savings-story"): cost_per_message_trend, token_headline, action_savings,
// savings_headline and billing_mode, as savings._dashboard_savings_data(days=30,
// include_billing_mode=True) and generate_standalone_dashboard set them.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings._dashboard_savings_data (the lines of these keys)   dbSvStoryBuild
//	_measure/headline.token_headline / _number                          dbSvStoryTokenHeadline
//	_measure/savings._action_savings_components / _action_savings_display /
//	  _allocate_cents, _measure/savings_story.verbosity_logged            dbSvStoryAction
//	_measure/savings_headline.build / _display / _usd / _count / _usd_text /
//	  _token_text                                                        dbSvStoryHeadline
//	_measure/cache_policy.keepwarm_billing_mode                          dkModCtx.kwBillingMode
//	_measure/cost_per_message_trend, like_for_like.model_key / empty_classes /
//	  add_parts / value_model_classes                                    db_sv_story_trend_windows.go
//
// The values come from the other savings units (their Result is the payload as Python has
// it once _dashboard_savings_data returns). cold_guard.on_savings_refresh re-takes the
// cold-guard estimate after resolving the held prompts and, when it changed, rebuilds
// action_savings and savings_headline: so both are built from the post-refresh estimate
// (the savings-estimators unit publishes that one).
//
// Hand-offs (ptQFail): a value these lines would raise on (they run outside any try in
// _dashboard_savings_data, so Python's whole build would fail), and a failed dependency.

import (
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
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
	dbRegister(dbUnit{ID: "savings-story", Keys: dbSvStoryKeys, Deps: dbSvStoryDeps, Build: dbSvStoryBuild})
}

func dbSvStoryBuild(c *dbCtx) (out jsonObj, err error) {
	defer dbSvStoryGuard()
	s, err := dbSvStorySummary(c)
	if err != nil {
		return nil, err
	}
	trend := dbSvStoryCostTrend(c)
	headline := dbSvStoryTokenHeadline(s)
	s = jsonObjSet(s, "token_headline", headline)
	period, _ := jsonObjGet(s, "counted_period")
	action := dbSvStoryAction(s, period)
	s = jsonObjSet(s, "action_savings", action)
	return jsonObj{
		{"savings.cost_per_message_trend", trend},
		{"savings.token_headline", headline},
		{"savings.action_savings", action},
		{"savings.savings_headline", dbSvStoryHeadline(s)},
		{"savings.billing_mode", dbSvStoryBillingMode(c)},
	}, nil
}

// dbSvStoryGuard turns a hand-off of the reused code into ptQFail.
func dbSvStoryGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_sv_story_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_sv_story_db_error")
	case fallbackErr:
		ptQFail("db_sv_story_" + colReasonSlug(r.reason))
	case dbSvCoreRaise:
		ptQFail("db_sv_story_uncaught_" + colReasonSlug(r.what))
	case dbCacheRaise:
		ptQFail("db_sv_story_uncaught_" + colReasonSlug(r.why))
	case dbSvRouteRaise:
		ptQFail("db_sv_story_uncaught_" + r.kind)
	default:
		panic(r)
	}
}

// dbSvStorySummary is the 30-day savings payload as the earlier units built it, in
// Python's key order (cold_guard_estimated is the post-refresh value).
func dbSvStorySummary(c *dbCtx) (jsonObj, error) {
	parts := map[string]any{}
	for _, dep := range dbSvStoryDeps {
		res, err := c.Result(dep)
		if err != nil {
			return nil, err
		}
		o, _ := res.(jsonObj)
		for _, kv := range o {
			parts[kv.k] = kv.v
		}
	}
	var s jsonObj
	for _, k := range dbSavingsKeys {
		if v, ok := parts["savings."+k]; ok {
			s = append(s, jsonKV{k, v})
		}
	}
	return s, nil
}

// ---- value helpers ---------------------------------------------------------------------------

// dbSvStoryDict is `v or {}` for a value Python then calls .get on (AttributeError otherwise:
// outside any try, so a hand-off).
func dbSvStoryDict(v any) jsonObj {
	if !ptQTruthy(v) {
		return jsonObj{}
	}
	d, ok := v.(jsonObj)
	if !ok {
		ptQFail("db_sv_story_not_a_dict")
	}
	return d
}

// dbSvStoryFloat is float(v or 0) where a raise would escape (hand-off).
func dbSvStoryFloat(v any) float64 {
	if !ptQTruthy(v) {
		return 0.0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		ptQFail("db_sv_story_float_raises")
	}
	return f
}

// dbSvStoryInt is int(v or 0) where a raise would escape (hand-off).
func dbSvStoryInt(v any) int64 {
	if !ptQTruthy(v) {
		return 0
	}
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			ptQFail("db_sv_story_int_raises")
		}
		return pyTruncInt(x)
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		if err != nil {
			ptQFail("db_sv_story_int_of_str")
		}
		return n
	}
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("db_sv_story_int_raises")
	}
	if n.isF {
		return dbSvStoryInt(n.f)
	}
	return n.i
}

// dbSvStoryNumber is headline._number(v): int(float(v or 0)), 0 where that raises.
func dbSvStoryNumber(v any) int64 {
	if !ptQTruthy(v) {
		return 0
	}
	f, st := pyFloatAny(v)
	if st != pyFloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return pyTruncInt(f)
}

// dbSvStoryGet is d.get(k) of a payload dict (nil when absent).
func dbSvStoryGet(d jsonObj, k string) any {
	v, _ := jsonObjGet(d, k)
	return v
}

// dbSvStoryVerbosityLogged is savings_story.verbosity_logged(summary).
func dbSvStoryVerbosityLogged(s jsonObj) pyNum {
	var items []pyNum
	for _, kv := range dbSvStoryDict(dbSvStoryGet(s, "by_category")) {
		row, isDict := kv.v.(jsonObj)
		if !strings.HasPrefix(kv.k, "verbosity") || !isDict {
			continue
		}
		items = append(items, pyFl(dbSvStoryFloat(dbSvStoryGet(row, "cost_saved_usd"))))
	}
	return pySumN(items...)
}

// ---- headline.token_headline ---------------------------------------------------------------

// dbSvStoryTokenHeadline mirrors headline.token_headline(summary).
func dbSvStoryTokenHeadline(s jsonObj) jsonObj {
	var verbosity int64
	for _, kv := range dbSvStoryDict(dbSvStoryGet(s, "by_category")) {
		row, isDict := kv.v.(jsonObj)
		if !strings.HasPrefix(kv.k, "verbosity") || !isDict {
			continue
		}
		verbosity = pyAddN(pyI(verbosity), pyI(max(0, dbSvStoryNumber(dbSvStoryGet(row, "tokens_saved"))))).i
	}
	removed := max(0, pySubN(pyI(dbSvStoryNumber(dbSvStoryGet(s, "total_tokens"))), pyI(verbosity)).i)
	parts := map[string]int64{}
	for _, name := range []string{"hint_followed", "resume_lean_verified"} {
		pool := dbSvStoryGet(s, name)
		if !ptQTruthy(pool) {
			pool = dbSvStoryGet(s, name+"_estimated")
		}
		if !ptQTruthy(pool) {
			pool = jsonObj{}
		}
		if d, isDict := pool.(jsonObj); isDict {
			parts[name] = max(0, dbSvStoryNumber(dbSvStoryGet(d, "tokens_saved")))
			removed = pyAddN(pyI(removed), pyI(parts[name])).i
		}
	}
	output := int64(0)
	reload := parts["resume_lean_verified"]
	counted := dbSvStoryDict(dbSvStoryGet(s, "counted_period"))
	available := ptQTruthy(dbSvStoryGet(counted, "available"))
	reread := int64(0)
	if available {
		reread = dbSvStoryNumber(dbSvStoryGet(counted, "reread_tokens"))
	}
	ifAvail := func(k string) any {
		if available {
			return dbSvStoryGet(counted, k)
		}
		return nil
	}
	priced := int64(0)
	if available {
		priced = dbSvStoryNumber(dbSvStoryGet(counted, "removed_tokens"))
	}
	return jsonObj{
		{"removed_tokens", removed}, {"reread_tokens", reread},
		{"context_removed_tokens", max(0, removed-output-reload)},
		{"output_not_generated_tokens", min(output, removed)},
		{"reload_avoided_tokens", min(reload, max(0, removed-output))},
		{"total_tokens", max(0, pyAddN(pyI(removed), pyI(reread)).i)}, {"reread_available", available},
		{"removed_priced_tokens", priced},
		{"removed_usd", ifAvail("oneshot_usd")},
		{"reread_usd", ifAvail("reread_usd")},
		{"oneshot_prices_available", ptQGet(counted, "oneshot_prices_available", true)},
		{"reread_prices_available", ptQGet(counted, "reread_prices_available", true)},
		{"refresh_incomplete_events", dbSvStoryNumber(dbSvStoryGet(counted, "refresh_incomplete_events"))},
		{"unmeasured_events", dbSvStoryNumber(dbSvStoryGet(counted, "unmeasured_events"))},
		{"pricing_note", ptQGet(counted, "pricing_note", "")},
		{"oneshot_floor_note", ptQGet(counted, "oneshot_floor_note", "")},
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

// dbSvStoryAction mirrors savings._action_savings_components(summary, reread).
func dbSvStoryAction(s jsonObj, rereadV any) jsonObj {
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
			row = dbSvStoryGet(dbSvStoryDict(dbSvStoryGet(s, "structural_detail")), "estimated")
		} else {
			row = dbSvStoryGet(s, key)
		}
		set(key, dbSvStoryFloat(ptQGet(dbSvStoryDict(row), "cost_saved_usd", int64(0))))
	}
	for _, key := range []string{"nudge_followed", "cold_guard_estimated"} {
		if v := dbSvStoryGet(s, key); v != nil {
			d, isDict := v.(jsonObj)
			if !isDict {
				ptQFail("db_sv_story_estimate_not_a_dict")
			}
			set(key, dbSvStoryFloat(dbSvStoryGet(d, "cost_saved_usd")))
		}
	}
	overhead := dbSvStoryDict(dbSvStoryGet(dbSvStoryDict(dbSvStoryGet(s, "session_effect")), "overhead"))
	set("mod_fresh_estimated", dbSvEstModFreshAdditive(dbSvStoryGet(s, "mod_fresh_estimated"), dbSvStoryGet(s, "handover_rerun")))
	set("expand_overhead", -pyMaxN(pyFl(0.0), pyFl(dbSvStoryFloat(dbSvStoryGet(overhead, "expand_usd")))).f)
	hints := dbSvStoryDict(dbSvStoryGet(s, "hint_followed"))
	avoided := "retrieval_serve"
	if dbSvStoryInt(dbSvStoryGet(hints, "events")) > 0 {
		avoided = "hint_followed"
	}
	set(avoided, dbSvStoryFloat(ptQGet(dbSvStoryDict(dbSvStoryGet(s, avoided)), "cost_saved_usd", int64(0))))

	logged := pySubN(pyFl(dbSvStoryFloat(ptQGet(s, "total_cost_usd", int64(0)))), dbSvStoryVerbosityLogged(s)).f
	routingData := dbSvStoryDict(dbSvStoryGet(s, "model_routing"))
	routing := dbSvStoryFloat(ptQGet(routingData, "realized_cost_usd", int64(0)))
	measured := 0.0
	if ev, _ := ptQGet(routingData, "evidence", "measured").(string); ev == "measured" {
		measured = routing
	}
	reread := jsonObj{}
	if ptQTruthy(rereadV) {
		d, isDict := rereadV.(jsonObj)
		if !isDict {
			ptQFail("db_sv_story_reread_not_a_dict")
		}
		reread = d
	}
	available := ptQTruthy(dbSvStoryGet(reread, "available"))
	repeat := 0.0
	if available {
		repeat = dbSvStoryFloat(ptQGet(reread, "reread_usd", int64(0)))
	}
	premium := dbCountedClassPremiumUSD(reread)
	vals := make([]pyNum, len(estimates))
	estObj := make(jsonObj, len(estimates))
	for i, e := range estimates {
		vals[i] = pyFl(e.v)
		estObj[i] = jsonKV{e.k, e.v}
	}
	estimated := pySumN(vals...).float()
	net := float64(float64(float64(logged+premium)+repeat) + estimated)
	premiumEvents := int64(0)
	if premium != 0 {
		premiumEvents = dbSvStoryInt(ptQGet(reread, "oneshot_class_events", int64(0)))
	}
	total := 0.0
	if net > 0.0 {
		total = net
	}
	return jsonObj{
		{"logged_usd", logged},
		{"class_premium_usd", premium},
		{"class_premium_events", premiumEvents},
		{"routing_usd", routing},
		{"routing_measured_usd", measured},
		{"routing_estimated_usd", float64(routing - measured)},
		{"reread_usd", repeat},
		{"reread_available", available},
		{"reread_prices_available", ptQTruthy(ptQGet(reread, "reread_prices_available", available))},
		{"reread_pricing_complete", ptQTruthy(ptQGet(reread, "reread_pricing_complete", available))},
		{"reread_unpriced_tokens", dbSvStoryInt(ptQGet(reread, "reread_unpriced_tokens", int64(0)))},
		{"reread_pricing_note", ptQGet(reread, "reread_pricing_note", "")},
		{"estimates_usd", estObj},
		{"estimated_usd", estimated},
		{"avoided_search_source", avoided},
		{"net_total_usd", net},
		{"total_usd", total},
		{"total_clamped", net < 0},
		{"display", dbSvStoryDisplay(logged, 0.0, 0.0, repeat, estObj, net < 0, premium)},
	}
}

// dbSvStoryDisplay mirrors _action_savings_display(logged, routing_measured,
// routing_estimated, repeat_reads, estimates, total_clamped, class_premium).
func dbSvStoryDisplay(logged, routingMeasured, routingEstimated, repeat float64, estimates jsonObj,
	clamped bool, premium float64) jsonObj {
	names := []string{"logged", "class_premium", "routing_measured", "routing_estimated", "reread"}
	values := []float64{logged, premium, routingMeasured, routingEstimated, repeat} // class_premium or 0.0
	for _, kv := range estimates {
		names = append(names, "estimate:"+kv.k)
		values = append(values, kv.v.(float64))
	}
	parts, total := dbSvStoryAllocateCents(values)
	if clamped {
		total = 0
	}
	var comps, compsUSD, ests, estsUSD jsonObj
	comps, compsUSD, ests, estsUSD = jsonObj{}, jsonObj{}, jsonObj{}, jsonObj{}
	for i, name := range names {
		if k, isEst := strings.CutPrefix(name, "estimate:"); isEst {
			ests = jsonObjSet(ests, k, parts[i])
			estsUSD = jsonObjSet(estsUSD, k, float64(parts[i])/100)
			continue
		}
		comps = jsonObjSet(comps, name, parts[i])
		compsUSD = jsonObjSet(compsUSD, name, float64(parts[i])/100)
	}
	return jsonObj{
		{"total_cents", total},
		{"total_usd", float64(total) / 100},
		{"components_cents", comps},
		{"components_usd", compsUSD},
		{"estimates_cents", ests},
		{"estimates_usd", estsUSD},
	}
}

// dbSvStoryCents is Decimal(repr(float(v))) * 100 (Decimal(0) for a non-finite value).
func dbSvStoryCents(v float64) *big.Rat {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return new(big.Rat)
	}
	r, ok := new(big.Rat).SetString(pyRepr(v))
	if !ok {
		ptQFail("db_sv_story_decimal_repr")
	}
	return r.Mul(r, big.NewRat(100, 1))
}

// dbSvStoryFloor is int(x.to_integral_value(ROUND_FLOOR)).
func dbSvStoryFloor(x *big.Rat) *big.Int {
	return new(big.Int).Div(x.Num(), x.Denom()) // Euclidean: the floor for a positive denominator
}

// dbSvStoryHalfUp is int(x.quantize(Decimal(1), rounding=ROUND_HALF_UP)).
func dbSvStoryHalfUp(x *big.Rat) *big.Int {
	half := big.NewRat(1, 2)
	if x.Sign() >= 0 {
		return dbSvStoryFloor(new(big.Rat).Add(x, half))
	}
	return new(big.Int).Neg(dbSvStoryFloor(new(big.Rat).Add(new(big.Rat).Neg(x), half)))
}

func dbSvStoryInt64(n *big.Int) int64 {
	if !n.IsInt64() {
		ptQFail("db_sv_story_cents_overflow")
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
		exact[i] = dbSvStoryCents(a)
		sum.Add(sum, exact[i])
	}
	target := dbSvStoryInt64(dbSvStoryHalfUp(sum))
	floors := make([]int64, len(exact))
	rems := make([]*big.Rat, len(exact))
	var floorSum int64
	for i, x := range exact {
		f := dbSvStoryFloor(x)
		floors[i] = dbSvStoryInt64(f)
		rems[i] = new(big.Rat).Sub(x, new(big.Rat).SetInt(f))
		floorSum = pyAddN(pyI(floorSum), pyI(floors[i])).i
	}
	leftover := target - floorSum
	if leftover < 0 || leftover > int64(len(exact)) {
		ptQFail("db_sv_story_cents_fallback")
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
	f, st := pyFloatAny(v)
	if st != pyFloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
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
	v := pyI(n).float()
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
	return jsonObj{{"kind", kind}, {"short", short}, {"long", long}, {"url", url}}
}

// dbSvStoryHeadline mirrors savings_headline.build(summary) on the dashboard payload (it has
// no runway key yet).
func dbSvStoryHeadline(s jsonObj) jsonObj {
	action, isDict := dbSvStoryGet(s, "action_savings").(jsonObj)
	if !isDict {
		action = jsonObj{}
	}
	headline, isDict := dbSvStoryGet(s, "token_headline").(jsonObj)
	if !isDict {
		headline = jsonObj{}
	}
	realized, has := 0.0, false
	if routing, isDict := dbSvStoryGet(s, "model_routing").(jsonObj); isDict {
		realized, has = dbSvStoryUSD(dbSvStoryGet(routing, "realized_cost_usd"))
	}
	if !has {
		realized, has = dbSvStoryUSD(dbSvStoryGet(action, "routing_usd"))
	}
	usd, ok := dbSvStoryUSD(dbSvStoryGet(action, "total_usd"))
	if !ok || usd == 0 {
		usd = 0.0
	}
	if has && realized > 0 {
		base := usd
		if net, ok := dbSvStoryUSD(dbSvStoryGet(action, "net_total_usd")); ok {
			base = net
		}
		usd = pyMaxN(pyFl(0.0), pyFl(float64(base+realized))).f
	}
	tokens := dbSvStoryCount(dbSvStoryGet(headline, "total_tokens"))
	return jsonObj{
		{"label", "last 30 days"},
		{"usd_30d", usd},
		{"usd_week", nil},
		{"tokens_30d", tokens},
		{"display", dbSvStoryHeadlineDisplay(usd, tokens, dbSvStoryDashboardURL)},
	}
}

// ---- keepwarm_billing_mode -----------------------------------------------------------------

// dbSvStoryBillingMode is cache_policy.keepwarm_billing_mode().
func dbSvStoryBillingMode(c *dbCtx) string {
	return (&dkModCtx{e: dbDetectColEnv(c), snap: c.SnapshotDir}).kwBillingMode()
}

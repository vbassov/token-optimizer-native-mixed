//go:build windows

package main

// rp_savings_text_windows.go: the text of `savings` (savings.savings_report after its
// `if as_json` return), rendered from the summary rp_savings_windows.go builds. Pure: it
// reads the summary, the install date and the clock, and writes nothing.

import (
	"math"
	"strconv"
	"strings"
)

// rpN is a count with its noun: "1 event", "1,200 events". many defaults to one + "s".
func rpN(v any, one string, many ...string) string {
	n := int64(0)
	if ptQTruthy(v) {
		n = rpSvInt(v)
	}
	word := one + "s"
	if len(many) > 0 {
		word = many[0]
	}
	if n == 1 {
		word = one
	}
	return rpF(n, ",") + " " + word
}

// rpSvText renders savings_report's text; trip is _headline_tripwire's message ("" is None).
func rpSvText(c *dbCtx, s jsonObj, days int64, trip string) string {
	var b strings.Builder
	P := func(line string) { b.WriteString(line + "\n") }
	g := rpSvG
	f64 := func(v any) float64 { return rpNum(v).float() }

	act := rpSvObj(rpIdx(s, "action_savings"))
	src := rpSvG(s, "overall_headline")
	if !ptQTruthy(src) {
		src = rpIdx(s, "counted_headline")
	}
	since := rpIdx(src, "display")

	now := dbSmallNaive(c)
	start := now.AddDate(0, 0, -int(days)).Format("2006-01-02")
	end := now.Format("2006-01-02")

	// Young-install guard: under 30 tracked days print cumulative sums ("so far").
	tracked := days
	if inst, _ := dbSvRouteInstallEvidence(c); inst != "" {
		day, ok := colBfDay(inst)
		if !ok || dbSvRouteISO(day) != inst {
			ptQFail("savings_install_date") // install_evidence returns a canonical date
		}
		tracked = min(days, max(1, dbSvRouteDaysBetween(day, now)+1))
	}
	runRate := tracked >= 30
	per := " so far"
	if runRate {
		per = "/mo"
	}
	mo := func(x float64) float64 {
		if runRate {
			return float64(x/float64(max(days, 1))) * 30
		}
		return x
	}
	moN := func(n pyNum) pyNum {
		if runRate {
			return pyMulN(pyDivN(n, pyI(max(days, 1))), pyI(30))
		}
		return n
	}

	// Every dollar line below is a whole-cent share of the same total.
	estMo := jsonObj{}
	for _, kv := range rpSvObj(rpIdx(act, "estimates_usd")) {
		estMo = append(estMo, jsonKV{kv.k, mo(f64(kv.v))})
	}
	clamped, ok := rpIdx(act, "total_clamped").(bool)
	if !ok {
		ptQFail("savings total_clamped that is not a bool")
	}
	shown := dbSvStoryDisplay(mo(f64(rpIdx(act, "logged_usd"))), 0.0, 0.0, mo(f64(rpIdx(act, "reread_usd"))), estMo,
		clamped, mo(f64(ptQGet(act, "class_premium_usd", 0.0))))
	cents := rpSvObj(rpIdx(shown, "components_cents"))
	estCents := rpSvObj(rpIdx(shown, "estimates_cents"))
	money := rpSvMoney

	if ptQTruthy(since) {
		P(rpStr(rpIdx(since, "long")))
	} else {
		P("Since-install savings are still being counted.")
	}
	P("\n  Last " + rpN(days, "day") + " (" + start + " to " + end + ")")
	P("  " + strings.Repeat("=", 58))
	P(rpSvCLIHeadline(rpIdx(s, "token_headline"), days, g(s, "session_effect")))
	if kw := g(s, "keepwarm_estimated"); ptQTruthy(kw) && ptQTruthy(rpGet(kw, "events", nil)) {
		P("  Keep-warm net, last " + rpN(days, "day") + ": " + rpSvSignedUSD(rpIdx(kw, "cost_saved_usd")) + " estimated at API rates.")
	}

	rpSvTransformation(P, rpDict(g(s, "before_after")), days)

	P("  Pricing: known model rates, API equivalent")
	st := rpDict(g(s, "structural_detail"))
	if g(st, "baseline_source") == "trim_ledger" {
		trims := g(st, "trims")
		n := 0
		if ptQTruthy(trims) {
			n = rpLen(trims)
		}
		P("  Setup trims: " + rpStr(int64(n)) + " recorded since " + runeHead(rpSvStrOrEmpty(g(st, "baseline_date")), 10) +
			" (" + rpF(ptQGet(st, "overhead_delta", int64(0)), ",") + " tokens per call still trimmed)")
	} else {
		P("  Setup trims: " + rpStr(rpOr(g(st, "message"), "no trims recorded yet")))
	}

	P("")
	sep := "  " + strings.Repeat("-", 25) + "  " + strings.Repeat("-", 8) + "  " + strings.Repeat("-", 14) + "  " + strings.Repeat("-", 11)
	P("  " + rpF("Category", "<28s") + " " + rpF("Events", ">8s") + " " + rpF("Tokens Saved", ">14s") + " " + rpF("Cost Saved", ">11s"))
	P(sep)

	byCat := rpSvObj(ptQGet(s, "by_category", jsonObj{}))
	if len(rpSvLabelOrder) != len(dbSvCoreLabels) {
		ptQFail("savings_label_order_drift")
	}
	type tableRow struct {
		label string
		data  jsonObj
	}
	var rows []tableRow
	for _, k := range rpSvLabelOrder {
		if rpSvRelocated[k] {
			continue
		}
		rows = append(rows, tableRow{dbSvCoreLabel(k), rpSvObj(ptQGet(byCat, k, jsonObj{}))})
	}
	for _, kv := range byCat {
		if _, known := dbSvCoreLabels[kv.k]; !known {
			rows = append(rows, tableRow{kv.k, rpSvObj(kv.v)})
		}
	}
	var tableTotal any = ptQGet(s, "total_cost_usd", 0.0)
	if mo(1.0) == 1.0 && !clamped {
		tableTotal = float64(rpSvCentsAt(cents, "logged")) / 100
	}
	amounts := make([]any, len(rows))
	for i, r := range rows {
		amounts[i] = ptQGet(r.data, "cost_saved_usd", 0.0)
	}
	rowCents, tableTotalCents := rpSvAllocate(amounts, tableTotal, tableTotal != nil)
	for i, r := range rows {
		P("  " + rpF(r.label, "<28s") + " " + rpF(ptQGet(r.data, "events", int64(0)), ">8,") + " " +
			rpF(ptQGet(r.data, "tokens_saved", int64(0)), ">14,") + " " + rpF("$"+money(rowCents[i]), ">11s"))
	}
	P(sep)

	totalEvents := ptQGet(s, "total_events", int64(0))
	totalTokens := ptQGet(s, "total_tokens", int64(0))
	rr := rpDict(g(s, "reread_avoided"))
	rrUSD := f64(rpIdx(act, "reread_usd"))
	dailyAvg := ptQGet(s, "daily_avg_usd", 0.0)

	P("  " + rpF("TOTAL (measured)", "<28s") + " " + rpF(totalEvents, ">8,") + " " + rpF(totalTokens, ">14,") + " " +
		rpF("$"+money(tableTotalCents), ">11s"))
	if unpriced := rpInt(ptQGet(s, "compression_unpriced_tokens", int64(0))); unpriced != 0 {
		credit := rpInt(ptQGet(s, "compression_unpriced_credit_tokens", int64(0)))
		debit := rpInt(ptQGet(s, "compression_unpriced_debit_tokens", int64(0)))
		split := ""
		if credit != 0 || debit != 0 {
			split = " (" + rpF(credit, ",") + " credits, " + rpF(debit, ",") + " debits)"
		}
		P("  " + rpF(unpriced, ",") + " compression tokens are counted but have no known model rate" + split + ";")
		P("  their dollar value is not included.")
	}
	if n := rpInt(ptQGet(rpDict(g(s, "reprice_detail")), "unpriced_tokens", int64(0))); n != 0 {
		P("  " + rpF(n, ",") + " logged tokens ran on models with no known rate; their dollar value is not included.")
	}
	oneshot := rpDict(g(s, "oneshot_pricing"))
	if ptQTruthy(g(oneshot, "removal_events")) {
		P("  Initial removals above are priced at the input rate, a minimum.")
		if rpSvCentsAt(cents, "class_premium") != 0 {
			P("  The next call billed new context at a cache-write rate for " +
				rpN(ptQGet(oneshot, "class_events", int64(0)), "removal") + "; that premium is its own line below.")
		}
	}
	if trip != "" {
		P("")
		for _, line := range rpWrap("CHECK: "+trip, 72) {
			P("  " + line)
		}
	}
	P("")
	P("  Daily average: $" + rpF(dailyAvg, ".2f") + " saved (measured)")
	if runRate {
		P("  Estimated monthly: $" + money(rpSvCentsAt(cents, "logged")) + " (measured)")
	} else {
		P("  Total so far (" + rpStr(tracked) + " day" + rpPlural(tracked) + " tracked): $" + money(rpSvCentsAt(cents, "logged")) + " (measured)")
	}
	if cp := rpSvCentsAt(cents, "class_premium"); cp != 0 {
		P("  + write-class premium: ~$" + money(cp) + per + " (" + rpN(ptQGet(act, "class_premium_events", int64(0)), "removal") +
			" whose next call wrote to the cache, priced at that write rate) [measured]")
	}

	// Model routing is an assumption, shown on its own line and kept out of ALL IN.
	routing := rpDict(g(s, "model_routing"))
	routingRealized := rpFloat(ptQGet(routing, "realized_cost_usd", 0.0))
	routingPending := int64(0)
	if g(routing, "evidence") == "pending" {
		routingPending = rpInt(ptQGet(routing, "pending_sessions", int64(0)))
	}
	if routingPending != 0 {
		P("  i  model routing: re-measuring (" + rpF(routingPending, ",") + " session" + rpPlural(routingPending) + " left), not in ALL IN")
	}
	if routingRealized > 0 {
		rc, _ := rpSvAllocate([]any{mo(routingRealized)}, nil, false)
		bShare := pyMulN(rpNum(ptQGet(routing, "baseline_opus_share", 0.0)), pyI(100))
		cShare := pyMulN(rpNum(ptQGet(routing, "current_opus_share", 0.0)), pyI(100))
		label := "measured"
		if g(routing, "evidence") == "estimated" {
			label = "estimated"
		}
		basis := rpSvG(rpDict(g(routing, "baseline_provenance")), "short")
		if !ptQTruthy(basis) {
			if g(routing, "baseline_source") == "pretool_baseline" {
				basis = "assuming " + rpF(bShare.value(), ".0f") + "% Opus before Token Optimizer"
			} else {
				basis = "against a measured " + rpF(bShare.value(), ".0f") + "% Opus baseline"
			}
		}
		P("  i  Model routing (not in ALL IN): ~$" + money(rc[0]) + per + " " + rpStr(basis) + " (now " +
			rpF(cShare.value(), ".0f") + "%) [" + label + "]")
		if mb := g(routing, "measured_baseline_opus_share"); mb != nil {
			mc, _ := rpSvAllocate([]any{mo(rpFloat(g(routing, "measured_baseline_realized_cost_usd")))}, nil, false)
			P("  i    measured alternative: your earliest tracked month had " + rpF(rpSvFloat(mb)*100, ".1f") +
				"% Opus -> ~$" + money(mc[0]) + per)
		}
		var refPriced []string
		for _, x := range rpList(g(routing, "baseline_reference_priced")) {
			refPriced = append(refPriced, rpSvCap(x))
		}
		if len(refPriced) > 0 {
			P("  i  routing compares your earlier and current mix on one price list, the newest card of each family (" +
				strings.Join(refPriced, ", ") + "), because your earlier mix records no model generations, so this figure is an estimate")
		}
		gen := rpFloat(ptQGet(routing, "generation_price_delta_usd", 0.0))
		if math.Abs(mo(gen)) >= 0.01 {
			dir := "less"
			if gen > 0 {
				dir = "more"
			}
			P("  i  at the exact cards you ran, the same work cost ~$" + rpF(math.Abs(mo(gen)), ".2f") + per + " " + dir +
				" than on that price list; that gap is model generation pricing, not routing")
		}
	}
	if rpFloat(ptQGet(routing, "premium_share", 0.0)) > 0 {
		var names []string
		for _, x := range rpList(g(routing, "premium_models")) {
			names = append(names, rpSvCap(x))
		}
		P("  i  premium models you chose (" + strings.Join(names, ", ") + ", " + rpF(rpSvFloat(rpIdx(routing, "premium_share"))*100, ".0f") +
			"% of tokens, ~$" + rpF(mo(rpFloat(ptQGet(routing, "premium_cost_usd", 0.0))), ".2f") + per +
			" at API rates) are left out of the routing comparison")
	}
	// free_tokens is read either way: in the condition or in the line.
	unpricedTok := rpInt(ptQGet(routing, "unpriced_tokens", int64(0)))
	freeTok := rpInt(ptQGet(routing, "free_tokens", int64(0)))
	if unpricedTok > 0 || freeTok > 0 {
		var leftOut []string
		for _, x := range append(rpList(g(routing, "unpriced_models")), rpList(g(routing, "free_models"))...) {
			leftOut = append(leftOut, rpStr(x))
		}
		shownNames := strings.Join(leftOut[:min(3, len(leftOut))], ", ")
		if len(leftOut) > 3 {
			shownNames += " and " + rpStr(int64(len(leftOut)-3)) + " more"
		}
		P("  i  models without a known price (" + shownNames + "; " + rpF(pyAddN(pyI(unpricedTok), pyI(freeTok)).i, ",") +
			" tokens) are left out of the routing comparison, not counted as free")
	}
	if n := rpInt(ptQGet(routing, "unsplit_tokens", int64(0))); n > 0 {
		P("  i  " + rpF(n, ",") + " tokens without a token-class split are left out of model routing")
	}
	allIn := money(rpSvCentsAt(shown, "total_cents"))
	if rrUSD != 0 {
		P("  + repeat reads avoided: ~$" + money(rpSvCentsAt(cents, "reread")) + per + " (" +
			rpF(rpInt(ptQGet(rr, "reread_tokens", int64(0))), ",") + " tokens of removed context not re-read before the next compaction) [modeled]")
	} else if !ptQTruthy(rpIdx(act, "reread_available")) {
		P("  i  repeat reads avoided: unavailable (counted ledger unavailable)")
	}
	if note := g(rr, "reread_pricing_note"); ptQTruthy(note) {
		ns, isStr := note.(string)
		if !isStr {
			ptQFail("savings reread_pricing_note that is not a str")
		}
		P("  i  " + ns)
	}

	// Estimated tier.
	unc := rpDict(g(s, "uncaptured_runtime"))
	if rpFloat(ptQGet(unc, "cost_saved_usd", 0.0)) > 0 {
		P("  + est. uncaptured runtime: ~$" + money(rpSvCentsAt(estCents, "uncaptured_runtime")) + per +
			" (sub-agent compression, " + rpN(ptQGet(unc, "subagent_dispatches", int64(0)), "dispatch", "dispatches") + ") [estimated]")
	}
	beh := rpDict(g(s, "behavioral_estimate"))
	if rpFloat(ptQGet(beh, "cost_saved_usd", 0.0)) > 0 {
		P("  + est. behavioral (loops prevented): ~$" + money(rpSvCentsAt(estCents, "behavioral_estimate")) + per +
			" (" + rpN(ptQGet(beh, "loop_events", int64(0)), "loop") + " caught, repeated ~" +
			rpStr(ptQGet(beh, "prevented_iterations", int64(0))) + "x before catch; avoided continuation estimated at one more span) [estimated]")
	}
	cre := rpDict(g(s, "checkpoint_restore_estimated"))
	if rpFloat(ptQGet(cre, "cost_saved_usd", 0.0)) > 0 {
		P("  + est. checkpoint restores: ~$" + money(rpSvCentsAt(estCents, "checkpoint_restore_estimated")) + per +
			" (" + rpN(ptQGet(cre, "events", int64(0)), "restore") + ", inferred working-set re-reads) [estimated]")
	}
	ce := rpDict(g(s, "contamination_exit"))
	if rpFloat(ptQGet(ce, "cost_saved_usd", 0.0)) > 0 {
		P("  + est. avoided rework (heeded nudges): ~$" + money(rpSvCentsAt(estCents, "contamination_exit")) + per +
			" (" + rpF(ptQGet(ce, "heeded_sessions", int64(0)), ",") + " heeded vs " + rpF(ptQGet(ce, "ignored_sessions", int64(0)), ",") +
			" ignored, ~" + rpF(ptQGet(ce, "delta_tokens_per_session", int64(0)), ",") + " tok/session less rework, confidence: " +
			rpStr(ptQGet(ce, "confidence", "?")) + ") [estimated]")
	}
	hr := rpDict(g(s, "handover_rerun"))
	if rpFloat(ptQGet(hr, "cost_saved_usd", 0.0)) > 0 {
		P("  + est. avoided rework (continuity handover): ~$" + money(rpSvCentsAt(estCents, "handover_rerun")) + per +
			" (" + rpF(ptQGet(hr, "restored_sessions", int64(0)), ",") + " restored vs " + rpF(ptQGet(hr, "baseline_sessions", int64(0)), ",") +
			" baseline, confidence: " + rpStr(ptQGet(hr, "confidence", "?")) + ") [estimated]")
	}
	avoidedSource, ok := rpIdx(act, "avoided_search_source").(string)
	if !ok {
		ptQFail("savings avoided_search_source that is not a str")
	}
	avoided := rpDict(g(s, avoidedSource))
	if f64(rpIdx(rpSvObj(rpIdx(act, "estimates_usd")), avoidedSource)) > 0 {
		detail, label := rpN(ptQGet(avoided, "served_sessions", int64(0)), "served session"), "retrieval"
		if avoidedSource == "hint_followed" {
			detail, label = rpN(ptQGet(avoided, "events", int64(0)), "hint used", "hints used"), "hints"
		}
		P("  + est. avoided search (" + label + "): ~$" + money(rpSvCentsAt(estCents, avoidedSource)) + per + " (" + detail + ") [estimated]")
	}
	// cold_guard.print_estimate(summary, cents, format_cents, period)
	cold := rpDict(g(s, "cold_guard_estimated"))
	if ptQTruthy(g(cold, "events")) {
		amount := int64(0)
		if v, has := jsonObjGet(estCents, "cold_guard_estimated"); has {
			amount, ok = v.(int64)
			if !ok {
				ptQFail("savings cold-guard cents that are not an int")
			}
		}
		sign, abs := "", amount
		if amount < 0 {
			sign, abs = "-", -amount
		}
		P("  + est. " + dbSvEstColdLabel + ": " + sign + "$" + money(abs) + per + " (" + rpN(rpIdx(cold, "events"), "fresh start") +
			", net of handover writes) [estimated]")
	}
	if ptQTruthy(g(cold, "unpriced_events")) {
		P("  i  " + dbSvEstColdLabel + ": " + rpN(rpIdx(cold, "unpriced_events"), "fresh start") + " without complete cache-write pricing")
	}
	// autocompact_advice.print_savings_line(summary, cents, period, money)
	if ptQTruthy(g(rpDict(g(s, "autocompact_window_estimated")), "events")) {
		amount := int64(0)
		if v, has := jsonObjGet(estCents, "autocompact_window_estimated"); has {
			amount, ok = v.(int64)
			if !ok {
				ptQFail("savings auto-compact cents that are not an int")
			}
		}
		P("  + est. " + dbSvEstAutocompactLabel + ": ~$" + money(amount) + per + " [estimated]")
	}
	P("  = ALL IN: ~$" + allIn + per + " (measured + modeled + estimated)")
	if routingPending != 0 {
		P("  i  ALL IN leaves out model routing; the assumption stays separate.")
	}
	if v, has := jsonObjGet(act, "reread_pricing_complete"); has && v == false {
		P("  i  ALL IN is a priced subtotal; unpriced repeat-read credits and debits are not included.")
	}
	if clamped {
		P("  i  signed adjustments give a net total of ~$" + rpF(moN(rpNum(rpIdx(act, "net_total_usd"))).value(), ".2f") + per +
			"; the headline has a $0 floor")
	}
	oneTime := rpDict(g(s, "one_time_setup"))
	if rpInt(ptQGet(oneTime, "tokens_saved", int64(0))) > 0 {
		P("  i  first-trim (one-time): " + rpF(ptQGet(oneTime, "tokens_saved", int64(0)), ",") +
			" tokens off your prefix (counted as ongoing structural savings above, shown here once)")
	}
	pd := rpDict(g(s, "progressive_disclosure"))
	if rpInt(ptQGet(pd, "archived", int64(0))) > 0 {
		P("  i  progressive disclosure: " + rpN(ptQGet(pd, "archived", int64(0)), "tool result") + " archived, " +
			rpF(ptQGet(pd, "reexpanded", int64(0)), ",") + " re-expanded, " + rpF(ptQGet(pd, "net_collapsed_tokens", int64(0)), ",") +
			" tokens stayed collapsed")
	}

	rpSvOpportunity(P, s, routing, mo, moN, per)

	P("  " + strings.Repeat("=", 58))
	P("  Tiers are separate: measured (billed events), estimated (your own")
	P("  cohorts), opportunity (not yet realized). They are never summed.")
	if n, isNum := ptQNumOf(totalEvents); isNum && n.float() == 0 {
		P("")
		P("  No savings events recorded yet. Savings are tracked when you:")
		P("    - Run 'compare' after optimizing your setup")
		P("    - Restore from progressive checkpoints (Smart Compaction)")
		P("    - Archive unused tools or skills")
	}
	return b.String()
}

// rpSvTransformation is the YOUR TRANSFORMATION block of savings_report.
func rpSvTransformation(P func(string), ba jsonObj, days int64) {
	g := rpSvG
	wrap := func(v any, width int, indent string) {
		for _, line := range rpSvWrapStr(v, width) {
			P(indent + line)
		}
	}
	if rpFloat(ptQGet(ba, "monthly_savings_usd", 0.0)) > 0 {
		wpV := g(ba, "session_weight_pool")
		P("")
		P("  YOUR TRANSFORMATION: ~$" + rpF(rpIdx(ba, "monthly_savings_usd"), ",.0f") + " over " + rpN(days, "day") + ", range not measured")
		if ptQTruthy(g(ba, "savings_capped")) {
			if note := rpOr(g(ba, "savings_cap_note"), ""); ptQTruthy(note) {
				wrap(note, 72, "    ")
			}
		}
		switch g(ba, "compression_reprice_basis") {
		case "routing_pending":
			P("    Note: model-mix repricing is paused while sessions finish re-measuring, so the add-backs show their measured value.")
		case "routing_unavailable":
			P("    Note: model-mix repricing could not be measured, so the add-backs show their measured value.")
		}
		if ptQTruthy(wpV) {
			wp := rpSvObj(wpV)
			unit := "message"
			if g(wp, "work_unit") == "api_call" {
				unit = "API call"
			}
			P("    Each " + unit + " now carries less billed context than in " + rpStr(g(wp, "anchor_month")) + ": $" +
				rpF(ptQGet(wp, "after_cost_per_unit", int64(0)), ".4f") + " vs $" + rpF(ptQGet(wp, "before_cost_per_unit", int64(0)), ".4f") +
				" at constant token prices, x " + rpF(rpSvInt(ptQGet(wp, "now_units", int64(0))), ",") + " " + unit + "s this period (est. $" +
				rpF(ptQGet(ba, "actual_monthly_usd", int64(0)), ",.0f") + " now vs $" + rpF(ptQGet(ba, "counterfactual_monthly_usd", int64(0)), ",.0f") +
				" the old way) [estimated]")
			wrap(rpOr(g(rpDict(g(ba, "baseline_provenance")), "note"), ""), 72, "    ")
			drift := rpFloat(ptQGet(wp, "price_mix_drift_usd", 0.0))
			if math.Abs(drift) >= 1.0 {
				dir := "costlier"
				if drift >= 0 {
					dir = "cheaper"
				}
				P("    Not claimed: ~$" + rpF(math.Abs(drift), ",.0f") + " this period of model price/mix drift (" + dir +
					" models would have moved your bill on their own).")
			}
			cross := rpDict(g(wp, "crosscheck"))
			if g(cross, "transformation_usd") != nil {
				crossUSD := rpFloat(g(cross, "transformation_usd"))
				crossUnit := "messages"
				if g(cross, "unit") == "api_call" {
					crossUnit = "API calls"
				}
				gapTxt := ""
				if gap, isNum := ptQNumOf(g(cross, "gap_pct")); isNum {
					gapTxt = ", " + rpF(gap.float(), ".1f") + "% apart"
				}
				verdict := "does not agree"
				if rpSvCrosscheck(wp) {
					verdict = "agrees within ~10%"
				}
				P("    Cross-check on " + crossUnit + ": " + rpSvSignedUSD(crossUSD) + " this period (independent unit, " + verdict + gapTxt + ").")
			}
			rpSvOtherUnits(P, ba)
			P("    A difference between two periods, not attributed to Token Optimizer.")
		} else {
			P("    At the model mix and context of your baseline (~" +
				rpF(pyMulN(rpNum(ptQGet(ba, "before_opus", int64(0))), pyI(100)).value(), ".0f") + "% Opus main work), you'd have paid ~$" +
				rpF(rpIdx(ba, "monthly_savings_usd"), ",.0f") + " more (est. $" + rpF(ptQGet(ba, "actual_monthly_usd", int64(0)), ",.0f") +
				" now vs $" + rpF(ptQGet(ba, "counterfactual_monthly_usd", int64(0)), ",.0f") + " the old way) [estimated]")
		}
		if breakdown := rpList(g(ba, "breakdown")); len(breakdown) > 0 {
			P("    Where it comes from:")
			for _, x := range breakdown {
				lev := rpSvObj(x)
				amt := rpFloat(ptQGet(lev, "monthly_usd", int64(0)))
				sign := " "
				if amt < 0 {
					sign = "-"
				}
				label := ptQGet(lev, "label", ptQGet(lev, "key", ""))
				P("      " + sign + "$" + rpF(math.Abs(amt), ">8,.0f") + " this period  " + rpStr(label))
			}
			if caveat := rpOr(g(ba, "breakdown_caveat"), ""); ptQTruthy(caveat) {
				wrap(caveat, 72, "      ")
			}
		}
		if prem := rpFloat(ptQGet(ba, "premium_delegation_cost_usd", 0.0)); prem > 0 {
			tail := "Included in the sidechain net above."
			if ptQTruthy(wpV) {
				tail = "Not added again above (delegated work is already in the work-normalized arms)."
			}
			P("    Costlier delegation: $" + rpF(prem, ",.0f") + " this period of premium-model subagent spend. " + tail)
		}
		return
	}
	money := func(k string) string { return rpF(ptQGet(ba, k, int64(0)), ",.0f") }
	switch g(ba, "reason") {
	case "net_negative":
		unit := "session"
		if wp := rpDict(g(ba, "session_weight_pool")); len(wp) > 0 {
			unit = dbSvRouteUnitWord(rpStr(g(wp, "work_unit")), "message")
		}
		P("")
		P("  YOUR TRANSFORMATION: none to headline this period")
		P("    Each " + unit + " now carries more context than at your baseline (est. $" + money("actual_monthly_usd") +
			" now vs $" + money("counterfactual_monthly_usd") + " this period at the baseline's cost per " + unit + "), " +
			"so there is no whole-workload saving to headline. The measured savings below are real and counted.")
		rpSvOtherUnits(P, ba)
	case "insufficient_coverage":
		// Only one unit of work (or none) has complete coverage: nothing to check it
		// against, so no direction. The available evidence stays in view.
		wp := rpDict(g(ba, "session_weight_pool"))
		P("")
		P("  YOUR TRANSFORMATION: not headlined this period")
		P("    Can't tell yet whether your budget goes further: only one way of " +
			"counting work has complete coverage, so there is nothing to check it against.")
		if len(wp) > 0 {
			P("    Available evidence (" + dbSvRouteUnitWord(rpStr(g(wp, "work_unit")), "message") + "s only): " +
				rpSvSignedUSD(rpFloat(ptQGet(wp, "transformation_usd", 0.0))) + " this period (est. $" + money("actual_monthly_usd") +
				" now vs $" + money("counterfactual_monthly_usd") + " at the baseline's cost per unit), not headlined.")
		}
		P("    The measured savings below are real and counted.")
		rpSvOtherUnits(P, ba)
	case "flat":
		P("")
		P("  YOUR TRANSFORMATION: no measurable change this period")
		P("    Cost per unit of work is about the same as at your baseline (est. $" + money("actual_monthly_usd") +
			" now vs $" + money("counterfactual_monthly_usd") + " this period the old way). " +
			"The savings below are counted action by action.")
		rpSvOtherUnits(P, ba)
	case "methods_disagree":
		wp := rpDict(g(ba, "session_weight_pool"))
		cross := rpDict(g(wp, "crosscheck"))
		mainUSD := rpFloat(ptQGet(wp, "transformation_usd", 0.0))
		crossUSD := rpFloat(ptQGet(cross, "transformation_usd", 0.0))
		mainUnit, crossUnit := "per-message", "per-message"
		if g(wp, "work_unit") == "api_call" {
			mainUnit = "per-API-call"
		}
		if g(cross, "unit") == "api_call" {
			crossUnit = "per-API-call"
		}
		P("")
		P("  YOUR TRANSFORMATION: not headlined this period")
		P("    Can't tell yet whether your budget goes further.")
		P("    The " + mainUnit + " and " + crossUnit + " methods disagree (" + rpSvSignedUSD(mainUSD) + " vs " + rpSvSignedUSD(crossUSD) +
			" this period), so neither is headlined. The measured savings below are real and counted.")
		rpSvOtherUnits(P, ba)
	}
}

// rpSvOtherUnits is pilot_report.print_other_units(ba): the same comparison under every
// other unit, printed wherever the headline unit is.
func rpSvOtherUnits(P func(string), ba jsonObj) {
	wp := rpDict(rpSvG(ba, "session_weight_pool"))
	for _, x := range rpList(rpSvG(wp, "other_units")) {
		other := rpDict(x)
		unit := dbSvRouteUnitWord(rpStr(rpSvG(other, "unit")), "message")
		if ptQTruthy(rpSvG(other, "missing")) {
			P("    Same comparison per " + unit + ": not recorded in both periods.")
			continue
		}
		tail := "."
		if ptQTruthy(rpSvG(other, "partial")) {
			tail = " (some days have no call counts)."
		}
		P("    Same comparison per " + unit + ": " + rpF(rpFloat(ptQGet(other, "capacity_pct", 0.0)), "+.0f") +
			"% work for the same budget" + tail)
	}
}

// rpSvOpportunity is the COULD SAVE block of savings_report.
func rpSvOpportunity(P func(string), s, routing jsonObj, mo func(float64) float64, moN func(pyNum) pyNum, per string) {
	g := rpSvG
	potential := rpDict(g(s, "structural_potential"))
	potCost := rpFloat(ptQGet(potential, "cost_saved_usd", 0.0))
	routingPotential := rpFloat(ptQGet(routing, "potential_cost_usd", 0.0))
	recl := rpDict(g(s, "stale_reads_reclaimable"))
	reclCost := rpFloat(ptQGet(recl, "cost_usd", 0.0))
	cacheDrop := rpDict(g(s, "cache_drop"))
	cdTokens := pyMulN(pyI(rpInt(ptQGet(cacheDrop, "est_drops", int64(0)))), pyI(rpInt(ptQGet(cacheDrop, "prefix_tokens", int64(0)))))
	cdCost := rpFloat(ptQGet(cacheDrop, "cost_saved_usd", 0.0))
	ow := rpDict(g(s, "output_waste"))
	owCost := rpFloat(ptQGet(ow, "cost_saved_usd", 0.0))
	if !(potCost > 0 || routingPotential > 0 || reclCost > 0 || pyGT(cdTokens, pyI(0)) || owCost > 0) {
		return
	}
	P("")
	P("  " + strings.Repeat("-", 58))
	P("  COULD SAVE (opportunity — act to realize, not counted above):")
	var items []any
	for _, c := range []float64{potCost, owCost, reclCost} {
		if c > 0 {
			items = append(items, mo(c))
		}
	}
	itemCents, itemsTotal := rpSvAllocate(items, nil, false)
	next := 0
	item := func() string { t := rpSvMoney(itemCents[next]); next++; return t }
	if potCost > 0 {
		P("    ~$" + item() + per + " structural: prune " + rpN(ptQGet(potential, "unused_skills", int64(0)), "unused skill") + " (~" +
			rpF(ptQGet(potential, "recoverable_tokens", int64(0)), ",") + " tokens), compounds every session.")
	}
	if owCost > 0 {
		edits := "targeted Edits"
		if n, isNum := ptQNumOf(ptQGet(ow, "avoidable_writes", nil)); isNum && n.float() == 1 {
			edits = "a targeted Edit"
		}
		P("    ~$" + item() + per + " output: " + rpF(ptQGet(ow, "avoidable_writes", int64(0)), ",") + " of " +
			rpN(ptQGet(ow, "writes", int64(0)), "full-file Write") + " could be " + edits + ".")
	}
	if reclCost > 0 {
		P("    ~$" + item() + per + " reclaimable: " + rpN(ptQGet(recl, "tokens", int64(0)), "token") + " of stale re-reads across " +
			rpN(ptQGet(recl, "sessions", int64(0)), "session") + " — avoid re-reading or use .contextignore.")
	}
	if len(items) > 1 {
		P("    = ~$" + rpSvMoney(itemsTotal) + per + " from the items above (API-rate equivalent)")
	}
	if pyGT(cdTokens, pyI(0)) {
		ttl := rpFloat(g(cacheDrop, "ttl_seconds"))
		cacheName, resume := "the cache window", "the hour"
		switch {
		case 0 < ttl && ttl < 3600:
			cacheName, resume = "the 5-minute cache", "5 minutes"
		case ttl >= 3600:
			cacheName = "the 1-hour cache"
		}
		dollars := ""
		if cdCost > 0 {
			dollars = ", about $" + rpF(mo(cdCost), ".2f") + per + " at API rates"
		}
		moTok := moN(cdTokens)
		tok := moTok.i
		if moTok.isF {
			if math.IsNaN(moTok.f) || math.IsInf(moTok.f, 0) {
				ptQFail("savings int() of a non-finite float")
			}
			tok = pyTruncInt(moTok.f)
		}
		P("")
		P("    Cache drops (an opportunity, not a measurement): " + rpN(ptQGet(cacheDrop, "drop_sessions", int64(0)), "session") +
			" idled past " + cacheName + " and re-wrote ~" + rpF(tok, ",") + " tokens" + per + " of prefix" + dollars +
			". Resume within " + resume + ", or batch related work before stepping away.")
	}
	if routingPotential > 0 {
		frac := pyRoundN(pyFl(rpSvFloat(ptQGet(routing, "routable_fraction", 0.2))*100), 2).f
		if math.IsNaN(frac) || math.IsInf(frac, 0) {
			ptQFail("savings :g of a non-finite float")
		}
		target := rpStr(rpOr(g(routing, "target_model"), "Sonnet"))
		unsplitN := moN(pyI(rpInt(ptQGet(routing, "potential_unsplit_excluded_tokens", int64(0)))))
		unsplit := unsplitN.i
		if unsplitN.isF {
			unsplit = pyTruncInt(unsplitN.f)
		}
		note := ""
		if unsplit > 0 {
			note = " (~" + rpF(unsplit, ",") + " Opus tokens" + per + " without a class split are left out)"
		}
		P("")
		P("    Routing (an assumption, not a measurement): if about " + rpSvFmtG(frac) + "% of your Opus work (grunt tasks) ran on " +
			target + ": new input and output only" + note + ", about $" + rpF(mo(routingPotential), ".2f") + per + " at API rates.")
	}
}

// rpSvFmtG is format(f, "g") for a finite float (6 significant digits, trailing zeros
// dropped, an exponent below 1e-4 or from 1e6 on: strconv's 'g' follows the same rules).
func rpSvFmtG(f float64) string {
	return strconv.FormatFloat(f, 'g', 6, 64)
}

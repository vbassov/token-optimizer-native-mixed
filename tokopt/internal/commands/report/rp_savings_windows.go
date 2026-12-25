//go:build windows

package report

// rp_savings_windows.go: `savings [--days N] [--json]` (skills/token-optimizer/scripts/
// _measure/cli.py main(), the shared trends/savings branch; savings.savings_report).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	savings.savings_report                                   RunSavingsCmd, rpSvSummary, rpSvText
//	autocompact_advice.refresh_if_allowed(explicit=True)     rpSvAutocompactRefresh
//	                                                         (rp_autocompact_windows.go)
//	cold_guard.on_savings_refresh (no action_savings yet)    analytics.DbSvEstColdRefresh
//	headline.attach / cli_headline, session_effect.cli_lines rpSvSummary, rpSvCLIHeadline,
//	                                                         rpSvEffectLines
//	savings._headline_tripwire / _write_baseline_state       rpSvTripPlan, collect.TailWriteBaselineState
//	savings._signed_usd / _crosscheck_verdict /
//	  _crosscheck_agrees / _format_cents / _allocate_cents   rpSvSignedUSD, rpSvCrosscheck,
//	                                                         rpSvMoney, rpSvAllocate
//	cold_guard.print_estimate, autocompact_advice.print_savings_line   rpSvText
//	measure._SAVINGS_CATEGORY_LABELS (its order)             rpSvLabelOrder
//
// The data comes from the dashboard's savings units over the --days window (dbcore.Ctx.SavDays):
// analytics.DbSvCoreMerged, the savings-structural unit, analytics.DbSvEstMerged, analytics.DbSvRouteMerged,
// analytics.DbCountedSummary, analytics.DbEffectAttach, analytics.DbSvStoryTokenHeadline / analytics.DbSvStoryAction /
// analytics.DbSvStoryDisplay and analytics.DbSvCloseHeadline. They write what Python's merged view writes
// (trends.db upkeep, baseline_state.json, subagent_pool.json, keep-warm bookings, the
// effect scan cache, cold-guard markers) as they go. The text run then writes
// headline_history.json, last, once its text is built.
//
// Hand-offs (exit 75): --days of 700,000 or more (Python's datetime range), a non-zero
// --context-size, what the auto-compact booking cannot judge before its first write, and
// whatever the reused units refuse.

import (
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// rpSvMaxDays: from here on `now - timedelta(days)` leaves Python's datetime range.
const rpSvMaxDays = 700_000

func RunSavingsCmd(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		days, asJSON, exit := rpDaysJSON(o, append([]string{"savings"}, args...))
		if exit >= 0 {
			return exit
		}
		if days >= rpSvMaxDays {
			pyx.Fail("savings --days beyond the date range")
		}
		c := rpDbCtx()
		defer c.Close()
		c.SavDays = days
		rpSvAutocompactRefresh(c)
		s := rpSvSummary(c, days)
		if asJSON {
			o.P(quality.JsonDumpsIndent(s, true))
			return 0
		}
		rpSvTextRun(o, c, s, days)
		return 0
	})
}

// rpSvSummary is the summary savings_report builds before it prints, in its key order.
func rpSvSummary(c *dbcore.Ctx, days int64) pyx.Dict {
	parts := map[string]any{}
	add := func(o pyx.Dict) {
		for _, kv := range o {
			parts[kv.K] = kv.V
		}
	}
	// _get_merged_savings(days)
	add(analytics.DbSvCoreMerged(c, days, ""))
	res, err := c.Result("savings-structural")
	if err != nil {
		pyx.Fail("savings_structural_unit_failed")
	}
	for _, k := range []string{"structural_detail", "structural_potential"} {
		v, _ := dbcore.DbGet(res, "savings."+k)
		parts[k] = v
	}
	add(analytics.DbSvEstMerged(c, days, ""))
	add(analytics.DbSvRouteMerged(c, days, ""))
	var s pyx.Dict
	for _, k := range dbcore.SavingsKeys {
		if v, ok := parts[k]; ok {
			s = append(s, pyx.DictItem{K: k, V: v})
		}
	}
	if len(s) != 42 || len(parts) != 42 { // the keys of _merged_savings_uncached
		pyx.Fail("savings_merged_keys")
	}
	// cold_guard.on_savings_refresh: the held prompts resolved, the estimate taken again.
	s = quality.JsonObjSet(s, "cold_guard_estimated", analytics.DbSvEstColdRefresh(c))
	// _counted_cumulative_summary(days) (its except branch is inside analytics.DbCountedSummary).
	counted := analytics.DbCountedSummary(c, days, true)
	s = append(s, pyx.DictItem{K: "counted_period", V: counted}, pyx.DictItem{K: "reread_avoided", V: counted})
	// _headline.attach(summary, days); the token headline takes the effect's own-notes cost off
	s = append(s, pyx.DictItem{K: "session_effect", V: analytics.DbEffectAttach(c, int(days))})
	s = append(s, pyx.DictItem{K: "token_headline", V: analytics.DbSvStoryTokenHeadline(s)})
	s = analytics.DbCountedApplyOneshotPricing(s, counted)
	s = append(s, pyx.DictItem{K: "action_savings", V: analytics.DbSvStoryAction(s, counted)})
	s = append(s, pyx.DictItem{K: "counted_headline", V: analytics.DbSvCloseHeadline(c, false)})
	return append(s, pyx.DictItem{K: "overall_headline", V: analytics.DbSvCloseHeadline(c, true)})
}

// ---- value helpers ---------------------------------------------------------------------------

// rpSvObj is a value Python calls .get on (AttributeError otherwise).
func rpSvObj(v any) pyx.Dict {
	o, ok := v.(pyx.Dict)
	if !ok {
		pyx.Fail("savings .get on a value that is not a dict")
	}
	return o
}

// rpSvG is d.get(k) (None when absent).
func rpSvG(d pyx.Dict, k string) any {
	v, _ := pyx.DictGet(d, k)
	return v
}

// rpSvFloat is float(v) (no `or 0`): TypeError / ValueError hand off.
func rpSvFloat(v any) float64 {
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		pyx.Fail("savings float() raises")
	}
	return f
}

// rpSvInt is int(v) (no `or 0`): TypeError / ValueError / OverflowError hand off.
func rpSvInt(v any) int64 {
	if s, isStr := v.(string); isStr {
		n, valid, sure := pyx.IntStr(s)
		if !valid || !sure {
			pyx.Fail("savings int() of a str")
		}
		return n
	}
	n, ok := pyx.NumOf(v)
	if !ok {
		pyx.Fail("savings int() raises")
	}
	if n.IsF {
		if math.IsNaN(n.F) || math.IsInf(n.F, 0) {
			pyx.Fail("savings int() of a non-finite float")
		}
		return pyx.TruncInt(n.F)
	}
	return n.I
}

// rpSvStrOrEmpty is `(v or "")` for a value that is then sliced (a str).
func rpSvStrOrEmpty(v any) string {
	if !pyx.PtQTruthy(v) {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		pyx.Fail("savings slice of a value that is not a str")
	}
	return s
}

// rpSvWrapStr is textwrap.wrap(v, width) for a value that must be a str.
func rpSvWrapStr(v any, width int) []string {
	s, ok := v.(string)
	if !ok {
		pyx.Fail("savings textwrap of a value that is not a str")
	}
	return rpWrap(s, width)
}

// rpSvCap is str(f)[:1].upper() + str(f)[1:].
func rpSvCap(v any) string {
	s := rpStr(v)
	if s == "" {
		return ""
	}
	_, n := utf8.DecodeRuneInString(s)
	return cases.Upper(language.Und).String(s[:n]) + s[n:] // str.upper(): ß is SS
}

// rpSvMoney is savings._format_cents(cents).
func rpSvMoney(c int64) string {
	sign := ""
	a := c
	if c < 0 {
		sign, a = "-", -c
	}
	frac := strconv.FormatInt(a%100, 10)
	if len(frac) < 2 {
		frac = "0" + frac
	}
	return sign + strconv.FormatInt(a/100, 10) + "." + frac
}

// rpSvDollars is whole cents as dollars, the sign before the currency: "$3.20", "-$3.20".
func rpSvDollars(c int64) string {
	if c < 0 {
		return "-$" + rpSvMoney(-c)
	}
	return "$" + rpSvMoney(c)
}

// rpSvSignedUSD is savings._signed_usd(value).
func rpSvSignedUSD(v any) string {
	f := rpFloat(v)
	if f < 0 {
		return "-$" + rpF(math.Abs(f), ",.0f")
	}
	return "$" + rpF(f, ",.0f")
}

// rpSvCrosscheck is savings._crosscheck_verdict(pool) on a payload: the same agreement
// rule as analytics.DbSvRoutePool.verdict (no covered second unit is no verdict).
func rpSvCrosscheck(pool pyx.Dict) bool {
	cross := rpDict(rpSvG(pool, "crosscheck"))
	if len(cross) == 0 {
		return false
	}
	a, st1 := pyx.FloatAny(rpSvG(pool, "transformation_usd"))
	b, st2 := pyx.FloatAny(rpSvG(cross, "transformation_usd"))
	if st1 != pyx.FloatOK || st2 != pyx.FloatOK {
		return false
	}
	ok, _ := analytics.DbSvRouteAgrees(a, b)
	return ok
}

// rpSvCents is _allocate_cents' cents(value): Decimal(repr(float(value))) * 100, 0 when
// float() raises or the value is not finite.
func rpSvCents(v any) *big.Rat {
	f, st := pyx.FloatAny(v)
	if st != pyx.FloatOK {
		return new(big.Rat)
	}
	return analytics.DbSvStoryCents(f)
}

// rpSvAllocate is savings._allocate_cents(amounts, total) (hasTotal false: total None).
func rpSvAllocate(amounts []any, total any, hasTotal bool) ([]int64, int64) {
	exact := make([]*big.Rat, len(amounts))
	sum := new(big.Rat)
	for i, a := range amounts {
		exact[i] = rpSvCents(a)
		sum.Add(sum, exact[i])
	}
	if hasTotal {
		sum = rpSvCents(total)
	}
	target := analytics.DbSvStoryInt64(analytics.DbSvStoryHalfUp(sum))
	floors := make([]int64, len(exact))
	rems := make([]*big.Rat, len(exact))
	var floorSum int64
	for i, x := range exact {
		f := analytics.DbSvStoryFloor(x)
		floors[i] = analytics.DbSvStoryInt64(f)
		rems[i] = new(big.Rat).Sub(x, new(big.Rat).SetInt(f))
		floorSum = pyx.AddN(pyx.I(floorSum), pyx.I(floors[i])).I
	}
	leftover := target - floorSum
	if leftover < 0 || leftover > int64(len(exact)) {
		out := make([]int64, len(exact))
		for i, x := range exact {
			out[i] = analytics.DbSvStoryInt64(analytics.DbSvStoryHalfUp(x))
		}
		return out, target
	}
	order := make([]int, len(exact))
	for i := range order {
		order[i] = i
	}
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

// rpSvCentsAt is d[k] of a whole-cent dict built by analytics.DbSvStoryDisplay.
func rpSvCentsAt(d pyx.Dict, k string) int64 {
	n, ok := rpIdx(d, k).(int64)
	if !ok {
		pyx.Fail("savings cents that are not an int")
	}
	return n
}

// rpSvLabelOrder is the key order of measure._SAVINGS_CATEGORY_LABELS
// ({**_LEGACY_SAVINGS_LABELS, **_V5_COMPRESSION_LABELS, **_STRUCTURAL_SAVINGS_LABELS};
// big_read_preview keeps its legacy place). The labels are analytics.DbSvCoreLabels.
var rpSvLabelOrder = []string{
	"setup_optimization", "checkpoint_restore", "resume_lean", "tool_archive", "bash_archive_reexpand",
	"builtin_grep", "builtin_glob", "structure_map", "codemap_outline", "codemap_lookup", "big_read_preview",
	"mcp_cap", "contextignore_block", "redundant_block", "verbosity_steer", "verbosity_steer_measured",
	"tool_archive_refetch_block", "keepwarm",
	"delta_read", "quality_nudge", "bash_compress_git", "bash_compress_pytest", "bash_compress_jest",
	"bash_compress_npm", "bash_compress_ls", "bash_compress_lint", "bash_compress_logs", "bash_compress_tree",
	"bash_compress_progress", "bash_compress_list", "bash_compress_build", "bash_compress_test_exts",
	"bash_compress_search", "bash_search_noise_fold", "bash_compress_stack", "bash_compress_k8s",
	"bash_compress_cloud", "bash_generic", "first_read_skeleton", "bash_compress_pipeline", "crossturn_dedup",
	"bash_compress_json", "bash_compress_csv", "build_output_compress", "mod_clean", "mod_clean_first",
	"cmd_git_diff_stat", "cmd_git_ls", "cmd_gh_log", "cmd_gh_list", "cmd_terraform", "cmd_kubectl_describe",
	"cmd_pkg_install", "cmd_mypy", "pipe_compress", "bash_reread_unchanged", "large_output_policy",
	"structural_savings",
}

// rpSvRelocated is savings_report's _RELOCATED.
var rpSvRelocated = map[string]bool{
	"setup_optimization": true, "mcp_cap": true, "verbosity_steer": true, "resume_lean": true,
	"checkpoint_restore": true, "verbosity_steer_measured": true,
}

// ---- headline.cli_headline / session_effect.cli_lines -------------------------------------------

// rpSvPct is session_effect._pct(x).
func rpSvPct(x any) string {
	n, ok := pyx.NumOf(x)
	if !ok {
		return "n/a"
	}
	return rpF(pyx.MulN(pyx.I(100), n).Value(), ".1f") + "%"
}

// rpSvEffectLines is session_effect.cli_lines(effect).
func rpSvEffectLines(effect any) []string {
	e, ok := effect.(pyx.Dict)
	if !ok || !pyx.PtQTruthy(rpSvG(e, "available")) {
		return nil
	}
	ps, cov := rpSvObj(rpIdx(e, "per_session")), rpIdx(e, "coverage")
	lines := []string{"  Token Optimizer ran in " + rpF(rpIdx(cov, "ran_sessions"), ",") + " of your " +
		rpF(rpIdx(cov, "sessions"), ",") + " sessions."}
	if v := rpIdx(cov, "ran_no_ledger_sessions"); pyx.PtQTruthy(v) {
		lines = append(lines, "  "+rpF(v, ",")+" sessions ran Token Optimizer but are missing from the ledger; the total understates.")
	}
	if v := rpIdx(cov, "unknown_sessions"); pyx.PtQTruthy(v) {
		lines = append(lines, "  "+rpF(v, ",")+" sessions not scanned yet (transcript missing).")
	}
	places := rpDict(rpSvG(ps, "by_place"))
	type row struct {
		label string
		v     pyx.Dict
	}
	var rows []row
	for _, p := range [][2]string{{"local", "this computer"}, {"cloud", "cloud"}} {
		v := rpDict(rpSvG(places, p[0]))
		if pyx.PtQTruthy(rpSvG(v, "sessions")) {
			rows = append(rows, row{p[1], v})
		}
	}
	if len(rows) == 0 && pyx.PtQTruthy(rpSvG(ps, "sessions")) {
		rows = []row{{"all", ps}}
	}
	if len(rows) > 0 {
		lines = append(lines, "  Per session, share of that session's own context never sent (net of Token Optimizer's own notes):")
		for _, r := range rows {
			lines = append(lines, "    "+r.label+": typical "+rpSvPct(rpIdx(r.v, "net_median"))+", top quarter "+
				rpSvPct(rpIdx(r.v, "net_p75"))+"+ ("+rpF(rpIdx(r.v, "sessions"), ",")+" sessions)")
		}
	}
	return lines
}

// rpSvAbout is an approximate token count: "~1,200", "-~1,200" below zero.
func rpSvAbout(v any) string {
	if n := rpSvInt(v); n < 0 {
		return "-~" + rpF(-n, ",")
	}
	return "~" + rpF(v, ",")
}

// rpSvCLIHeadline is headline.cli_headline(h, days, effect).
func rpSvCLIHeadline(hv any, days int64, effect any) string {
	h := rpSvObj(hv)
	cached := "re-reads unavailable"
	if pyx.PtQTruthy(rpIdx(h, "reread_available")) {
		cached = rpSvAbout(rpIdx(h, "reread_tokens")) + " re-reads avoided"
	}
	ctx, has := pyx.DictGet(h, "context_removed_tokens")
	if !has {
		ctx = rpIdx(h, "removed_tokens")
	}
	text := "  " + rpSvAbout(rpIdx(h, "total_tokens")) + " tokens kept out of context (" + rpStr(days) + " days) · " +
		rpSvAbout(ctx) + " context removed · " + rpSvAbout(pyx.DictGetOr(h, "output_not_generated_tokens", int64(0))) +
		" output not generated · " + rpSvAbout(pyx.DictGetOr(h, "reload_avoided_tokens", int64(0))) + " reload avoided · " + cached +
		" (net of Token Optimizer's own notes)"
	if pyx.PtQTruthy(effect) {
		for _, line := range rpSvEffectLines(effect) {
			text += "\n" + line
		}
	}
	if pyx.PtQTruthy(rpIdx(h, "refresh_incomplete_events")) || pyx.PtQTruthy(rpIdx(h, "unmeasured_events")) {
		text += "\n  Estimated; some transcript coverage or refreshes are incomplete."
	}
	if note := rpIdx(h, "pricing_note"); pyx.PtQTruthy(note) {
		s, isStr := note.(string)
		if !isStr {
			pyx.Fail("savings pricing_note that is not a str")
		}
		text += "\n  " + s
	}
	return text
}

// ---- _headline_tripwire --------------------------------------------------------------------------

// rpSvTrip is what _headline_tripwire does: the history it writes (nil: it raised before
// the write) and the message it returns once the write succeeded ("" is None).
type rpSvTrip struct {
	path string
	hist pyx.Dict
	msg  string
}

// rpSvTripPlan is _headline_tripwire(measured_usd, events, days) up to the write.
func rpSvTripPlan(c *dbcore.Ctx, measured float64, events int64, days int64) *rpSvTrip {
	path := filepath.Join(c.SnapshotDir, "headline_history.json")
	hist := pyx.Dict{}
	if _, err := os.Stat(path); err == nil {
		raw, err := os.ReadFile(path)
		if err != nil || !utf8.Valid(raw) {
			return nil
		}
		v, jerr := pyx.Loads(string(raw))
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.Fail("savings_headline_history_json")
		}
		if jerr != nil {
			return nil
		}
		if o, isObj := v.(pyx.Dict); isObj {
			hist = o
		}
	}
	key := "d" + strconv.FormatInt(days, 10)
	var rows []pyx.Dict
	if cur, has := pyx.DictGet(hist, key); has {
		switch x := cur.(type) {
		case []any:
			for _, r := range x {
				if o, isObj := r.(pyx.Dict); isObj {
					rows = append(rows, o)
				}
			}
		case string, pyx.Dict:
			// iterating a str or a dict yields no dict rows
		default:
			return nil // TypeError: not iterable
		}
	}
	today := analytics.DbSmallNaive(c).Format("2006-01-02")
	isToday := func(r pyx.Dict) bool { d, isStr := rpSvG(r, "date").(string); return isStr && d == today }
	var prior pyx.Dict
	for i := len(rows) - 1; i >= 0; i-- {
		if !isToday(rows[i]) {
			prior = rows[i]
			break
		}
	}
	var kept []any
	for _, r := range rows {
		if !isToday(r) {
			kept = append(kept, r)
		}
	}
	kept = append(kept, pyx.Dict{{K: "date", V: today}, {K: "usd", V: pyx.RoundN(pyx.Fl(measured), 2).F}, {K: "events", V: events}})
	if len(kept) > 14 {
		kept = kept[len(kept)-14:]
	}
	hist = quality.JsonObjSet(hist, key, kept)
	return &rpSvTrip{path: path, hist: hist, msg: rpSvTripMessage(prior, measured, events)}
}

// rpSvTripMessage is the comparison after the write ("" for None, also where it raises).
func rpSvTripMessage(prior pyx.Dict, measured float64, events int64) string {
	if len(prior) == 0 {
		return ""
	}
	usdV := rpSvG(prior, "usd")
	usd := 0.0
	if pyx.PtQTruthy(usdV) {
		f, st := pyx.FloatAny(usdV)
		if st != pyx.FloatOK {
			return ""
		}
		usd = f
	}
	if !(usd >= 20) || !(measured < 0.9*usd) {
		return ""
	}
	var n int64
	if ev := rpSvG(prior, "events"); pyx.PtQTruthy(ev) {
		switch x := ev.(type) {
		case string:
			v, valid, sure := pyx.IntStr(x)
			if !sure {
				pyx.Fail("savings_tripwire_events_str")
			}
			if !valid {
				return ""
			}
			n = v
		default:
			num, ok := pyx.NumOf(ev)
			if !ok {
				return ""
			}
			if num.IsF {
				if math.IsNaN(num.F) || math.IsInf(num.F, 0) {
					return ""
				}
				n = pyx.TruncInt(num.F)
			} else {
				n = num.I
			}
		}
	}
	if !(pyx.I(events).Float() >= 0.9*pyx.I(n).Float()) {
		return ""
	}
	date, has := pyx.DictGet(prior, "date")
	if !has {
		return "" // KeyError
	}
	return "Measured savings fell from $" + rpF(usd, ",.0f") + " (" + rpStr(date) + ") to $" + rpF(measured, ",.0f") +
		" while activity held steady. That usually means a calculation change, not less saving. Please report it."
}

// rpSvTextRun renders the text, writes headline_history.json (the tripwire's write) and
// prints. A failed write makes the tripwire return None: the text is rendered again
// without its message.
func rpSvTextRun(o *rpOut, c *dbcore.Ctx, s pyx.Dict, days int64) {
	action := rpSvObj(rpIdx(s, "action_savings"))
	totalCost := rpNum(pyx.DictGetOr(s, "total_cost_usd", 0.0))
	measured := pyx.AddN(totalCost, rpNum(rpIdx(action, "reread_usd"))).Float()
	events := pyx.DictGetOr(s, "total_events", int64(0))
	evN, ok := events.(int64)
	if !ok {
		pyx.Fail("savings total_events that is not an int")
	}
	trip := rpSvTripPlan(c, measured, evN, days)
	msg := ""
	if trip != nil {
		msg = trip.msg
	}
	text := rpSvText(c, s, days, msg)
	if trip != nil {
		if err := collect.TailWriteBaselineState(trip.path, trip.hist); err != nil && msg != "" {
			text = rpSvText(c, s, days, "")
		}
	}
	o.out.WriteString(text)
}

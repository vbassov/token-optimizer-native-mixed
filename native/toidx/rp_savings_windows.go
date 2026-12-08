//go:build windows

package main

// rp_savings_windows.go: `savings [--days N] [--json]` (skills/token-optimizer/scripts/
// _measure/cli.py main(), the shared trends/savings branch; savings.savings_report).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	savings.savings_report                                   runSavingsCmd, rpSvSummary, rpSvText
//	autocompact_advice.refresh_if_allowed(explicit=True) /
//	  _applications / apply_safe._receipts                   rpSvAutocompactGate (hand-off gate)
//	cold_guard.on_savings_refresh (no action_savings yet)    dbSvEstColdRefresh
//	headline.attach / cli_headline, session_effect.cli_lines rpSvSummary, rpSvCLIHeadline,
//	                                                         rpSvEffectLines
//	savings._headline_tripwire / _write_baseline_state       rpSvTripPlan, colTailWriteBaselineState
//	savings._signed_usd / _crosscheck_verdict /
//	  _crosscheck_agrees / _format_cents / _allocate_cents   rpSvSignedUSD, rpSvCrosscheck,
//	                                                         rpSvMoney, rpSvAllocate
//	cold_guard.print_estimate, autocompact_advice.print_savings_line   rpSvText
//	measure._SAVINGS_CATEGORY_LABELS (its order)             rpSvLabelOrder
//
// The data comes from the dashboard's savings units over the --days window (dbCtx.SavDays):
// dbSvCoreMerged, the savings-structural unit, dbSvEstMerged, dbSvRouteMerged,
// dbCountedSummary, dbEffectAttach, dbSvStoryTokenHeadline / dbSvStoryAction /
// dbSvStoryDisplay and dbSvCloseHeadline. They write what Python's merged view writes
// (trends.db upkeep, baseline_state.json, subagent_pool.json, keep-warm bookings, the
// effect scan cache, cold-guard markers) as they go. The text run then writes
// headline_history.json, last, once its text is built.
//
// Hand-offs (exit 75): an apply-safe receipt that may book an earlier auto-compact
// (refresh_bookings is not ported), --days of 700,000 or more (Python's datetime range),
// a non-zero --context-size, and whatever the reused units refuse.

import (
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// rpSvMaxDays: from here on `now - timedelta(days)` leaves Python's datetime range.
const rpSvMaxDays = 700_000

func runSavingsCmd(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		days, asJSON, exit := rpDaysJSON(o, append([]string{"savings"}, args...))
		if exit >= 0 {
			return exit
		}
		if days >= rpSvMaxDays {
			ptQFail("savings --days beyond the date range")
		}
		c := rpDbCtx()
		defer c.close()
		c.SavDays = days
		rpSvAutocompactGate(c)
		s := rpSvSummary(c, days)
		if asJSON {
			o.P(pyDumpsIndent(s, true))
			return 0
		}
		rpSvTextRun(o, c, s, days)
		return 0
	})
}

// rpSvAutocompactGate is autocompact_advice.refresh_if_allowed(explicit=True) as far as it
// can be judged here: with no apply-safe receipt that applied the auto-compact window,
// refresh_bookings books nothing and writes nothing. Any such receipt (or one this port
// cannot read the way Python does) hands off.
func rpSvAutocompactGate(c *dbCtx) {
	for _, k := range []string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW", "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"} {
		if c.Getenv(k) != "" {
			return // _applications returns [] (an empty value is handed off below, if it matters)
		}
	}
	raw, err := os.ReadFile(filepath.Join(c.SnapshotDir, "apply_safe_receipts.jsonl"))
	if err != nil || !utf8.Valid(raw) {
		return // OSError: no receipts; UnicodeDecodeError: refresh_if_allowed swallows it
	}
	for _, line := range pySplitlines(string(raw)) {
		v, jerr := pyJSONLoads(line)
		if jerr == errPyJSONUnsure {
			ptQFail("savings_receipt_json")
		}
		row, isRow := v.(pyObj)
		if jerr != nil || !isRow {
			continue
		}
		if st, _ := pyObjGet(row, "status"); st != "complete" {
			continue
		}
		items, has := pyObjGet(row, "items")
		if !has {
			continue
		}
		list, isList := items.([]any)
		if !isList {
			ptQFail("savings_receipt_items_shape")
		}
		for _, it := range list {
			item, isItem := it.(pyObj)
			if !isItem {
				ptQFail("savings_receipt_item_shape")
			}
			if k, _ := pyObjGet(item, "kind"); k == "autocompact_window" && ptQTruthy(ptQGet(item, "ok", nil)) {
				ptQFail("savings_autocompact_refresh_bookings") // refresh_bookings is not ported
			}
		}
	}
}

// rpSvSummary is the summary savings_report builds before it prints, in its key order.
func rpSvSummary(c *dbCtx, days int64) pyObj {
	parts := map[string]any{}
	add := func(o pyObj) {
		for _, kv := range o {
			parts[kv.k] = kv.v
		}
	}
	// _get_merged_savings(days)
	add(dbSvCoreMerged(c, days, ""))
	res, err := c.Result("savings-structural")
	if err != nil {
		ptQFail("savings_structural_unit_failed")
	}
	for _, k := range []string{"structural_detail", "structural_potential"} {
		v, _ := dbGet(res, "savings."+k)
		parts[k] = v
	}
	add(dbSvEstMerged(c, days, ""))
	add(dbSvRouteMerged(c, days, ""))
	var s pyObj
	for _, k := range dbSavingsKeys {
		if v, ok := parts[k]; ok {
			s = append(s, pyKV{k, v})
		}
	}
	if len(s) != 44 || len(parts) != 44 { // the keys of _merged_savings_uncached
		ptQFail("savings_merged_keys")
	}
	// cold_guard.on_savings_refresh: the held prompts resolved, the estimate taken again.
	s = pyObjSet(s, "cold_guard_estimated", dbSvEstColdRefresh(c))
	// _counted_cumulative_summary(days) (its except branch is inside dbCountedSummary).
	counted := dbCountedSummary(c, days, true)
	s = append(s, pyKV{"counted_period", counted}, pyKV{"reread_avoided", counted})
	// _headline.attach(summary, days)
	s = append(s, pyKV{"token_headline", dbSvStoryTokenHeadline(s)})
	s = append(s, pyKV{"session_effect", dbEffectAttach(c, int(days))})
	s = dbCountedApplyOneshotPricing(s, counted)
	s = append(s, pyKV{"action_savings", dbSvStoryAction(s, counted)})
	s = append(s, pyKV{"counted_headline", dbSvCloseHeadline(c, false)})
	return append(s, pyKV{"overall_headline", dbSvCloseHeadline(c, true)})
}

// ---- value helpers ---------------------------------------------------------------------------

// rpSvObj is a value Python calls .get on (AttributeError otherwise).
func rpSvObj(v any) pyObj {
	o, ok := v.(pyObj)
	if !ok {
		ptQFail("savings .get on a value that is not a dict")
	}
	return o
}

// rpSvG is d.get(k) (None when absent).
func rpSvG(d pyObj, k string) any {
	v, _ := pyObjGet(d, k)
	return v
}

// rpSvFloat is float(v) (no `or 0`): TypeError / ValueError hand off.
func rpSvFloat(v any) float64 {
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		ptQFail("savings float() raises")
	}
	return f
}

// rpSvInt is int(v) (no `or 0`): TypeError / ValueError / OverflowError hand off.
func rpSvInt(v any) int64 {
	if s, isStr := v.(string); isStr {
		n, valid, sure := pyIntStr(s)
		if !valid || !sure {
			ptQFail("savings int() of a str")
		}
		return n
	}
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("savings int() raises")
	}
	if n.isF {
		if math.IsNaN(n.f) || math.IsInf(n.f, 0) {
			ptQFail("savings int() of a non-finite float")
		}
		return pyTruncInt(n.f)
	}
	return n.i
}

// rpSvStrOrEmpty is `(v or "")` for a value that is then sliced (a str).
func rpSvStrOrEmpty(v any) string {
	if !ptQTruthy(v) {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		ptQFail("savings slice of a value that is not a str")
	}
	return s
}

// rpSvWrapStr is textwrap.wrap(v, width) for a value that must be a str.
func rpSvWrapStr(v any, width int) []string {
	s, ok := v.(string)
	if !ok {
		ptQFail("savings textwrap of a value that is not a str")
	}
	return rpWrap(s, width)
}

// rpSvCap is str(f)[:1].upper() + str(f)[1:].
func rpSvCap(v any) string {
	s := rpStr(v)
	if s == "" {
		return ""
	}
	if s[0] >= 0x80 {
		ptQFail("savings upper() of a non-ASCII letter")
	}
	return strings.ToUpper(s[:1]) + s[1:]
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

// rpSvSignedUSD is savings._signed_usd(value).
func rpSvSignedUSD(v any) string {
	f := rpFloat(v)
	if f < 0 {
		return "-$" + rpF(math.Abs(f), ",.0f")
	}
	return "$" + rpF(f, ",.0f")
}

// rpSvCrosscheck is savings._crosscheck_verdict(pool) (_crosscheck_agrees inlined).
func rpSvCrosscheck(pool pyObj) bool {
	cross := rpDict(rpSvG(pool, "crosscheck"))
	if len(cross) == 0 {
		return true
	}
	a, st1 := pyFloatAny(rpSvG(pool, "transformation_usd"))
	if st1 != pyFloatOK {
		return false
	}
	b, st2 := pyFloatAny(rpSvG(cross, "transformation_usd"))
	if st2 != pyFloatOK {
		return false
	}
	if math.IsNaN(a) || math.IsInf(a, 0) || math.IsNaN(b) || math.IsInf(b, 0) {
		return false
	}
	denom := math.Max(math.Abs(a), math.Abs(b))
	gap := 0.0
	if denom > 0 {
		gap = math.Abs(a-b) / denom
	}
	return (a >= 0) == (b >= 0) && gap <= 0.10
}

// rpSvCents is _allocate_cents' cents(value): Decimal(repr(float(value))) * 100, 0 when
// float() raises or the value is not finite.
func rpSvCents(v any) *big.Rat {
	f, st := pyFloatAny(v)
	if st != pyFloatOK {
		return new(big.Rat)
	}
	return dbSvStoryCents(f)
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
		out := make([]int64, len(exact))
		for i, x := range exact {
			out[i] = dbSvStoryInt64(dbSvStoryHalfUp(x))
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

// rpSvCentsAt is d[k] of a whole-cent dict built by dbSvStoryDisplay.
func rpSvCentsAt(d pyObj, k string) int64 {
	n, ok := rpIdx(d, k).(int64)
	if !ok {
		ptQFail("savings cents that are not an int")
	}
	return n
}

// rpSvLabelOrder is the key order of measure._SAVINGS_CATEGORY_LABELS
// ({**_LEGACY_SAVINGS_LABELS, **_V5_COMPRESSION_LABELS, **_STRUCTURAL_SAVINGS_LABELS};
// big_read_preview keeps its legacy place). The labels are dbSvCoreLabels.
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
	n, ok := ptQNumOf(x)
	if !ok {
		return "n/a"
	}
	return rpF(pyMulN(pyI(100), n).value(), ".1f") + "%"
}

// rpSvEffectLines is session_effect.cli_lines(effect).
func rpSvEffectLines(effect any) []string {
	e, ok := effect.(pyObj)
	if !ok || !ptQTruthy(rpSvG(e, "available")) {
		return nil
	}
	ps, cov := rpSvObj(rpIdx(e, "per_session")), rpIdx(e, "coverage")
	lines := []string{"  Token Optimizer ran in " + rpF(rpIdx(cov, "ran_sessions"), ",") + " of your " +
		rpF(rpIdx(cov, "sessions"), ",") + " sessions."}
	if v := rpIdx(cov, "ran_no_ledger_sessions"); ptQTruthy(v) {
		lines = append(lines, "  "+rpF(v, ",")+" sessions ran Token Optimizer but are missing from the ledger; the total understates.")
	}
	if v := rpIdx(cov, "unknown_sessions"); ptQTruthy(v) {
		lines = append(lines, "  "+rpF(v, ",")+" sessions not scanned yet (transcript missing).")
	}
	places := rpDict(rpSvG(ps, "by_place"))
	type row struct {
		label string
		v     pyObj
	}
	var rows []row
	for _, p := range [][2]string{{"local", "this computer"}, {"cloud", "cloud"}} {
		v := rpDict(rpSvG(places, p[0]))
		if ptQTruthy(rpSvG(v, "sessions")) {
			rows = append(rows, row{p[1], v})
		}
	}
	if len(rows) == 0 && ptQTruthy(rpSvG(ps, "sessions")) {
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

// rpSvCLIHeadline is headline.cli_headline(h, days, effect).
func rpSvCLIHeadline(hv any, days int64, effect any) string {
	h := rpSvObj(hv)
	cached := "re-reads unavailable"
	if ptQTruthy(rpIdx(h, "reread_available")) {
		cached = "~" + rpF(rpIdx(h, "reread_tokens"), ",") + " re-reads avoided"
	}
	ctx, has := pyObjGet(h, "context_removed_tokens")
	if !has {
		ctx = rpIdx(h, "removed_tokens")
	}
	text := "  ~" + rpF(rpIdx(h, "total_tokens"), ",") + " tokens kept out of context (" + rpStr(days) + " days) · ~" +
		rpF(ctx, ",") + " context removed · ~" + rpF(ptQGet(h, "output_not_generated_tokens", int64(0)), ",") +
		" output not generated · ~" + rpF(ptQGet(h, "reload_avoided_tokens", int64(0)), ",") + " reload avoided · " + cached
	if ptQTruthy(effect) {
		for _, line := range rpSvEffectLines(effect) {
			text += "\n" + line
		}
	}
	if ptQTruthy(rpIdx(h, "refresh_incomplete_events")) || ptQTruthy(rpIdx(h, "unmeasured_events")) {
		text += "\n  Estimated; some transcript coverage or refreshes are incomplete."
	}
	if note := rpIdx(h, "pricing_note"); ptQTruthy(note) {
		s, isStr := note.(string)
		if !isStr {
			ptQFail("savings pricing_note that is not a str")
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
	hist pyObj
	msg  string
}

// rpSvTripPlan is _headline_tripwire(measured_usd, events, days) up to the write.
func rpSvTripPlan(c *dbCtx, measured float64, events int64, days int64) *rpSvTrip {
	path := filepath.Join(c.SnapshotDir, "headline_history.json")
	hist := pyObj{}
	if _, err := os.Stat(path); err == nil {
		raw, err := os.ReadFile(path)
		if err != nil || !utf8.Valid(raw) {
			return nil
		}
		v, jerr := pyJSONLoads(string(raw))
		if jerr == errPyJSONUnsure {
			ptQFail("savings_headline_history_json")
		}
		if jerr != nil {
			return nil
		}
		if o, isObj := v.(pyObj); isObj {
			hist = o
		}
	}
	key := "d" + strconv.FormatInt(days, 10)
	var rows []pyObj
	if cur, has := pyObjGet(hist, key); has {
		switch x := cur.(type) {
		case []any:
			for _, r := range x {
				if o, isObj := r.(pyObj); isObj {
					rows = append(rows, o)
				}
			}
		case string, pyObj:
			// iterating a str or a dict yields no dict rows
		default:
			return nil // TypeError: not iterable
		}
	}
	today := dbSmallNaive(c).Format("2006-01-02")
	isToday := func(r pyObj) bool { d, isStr := rpSvG(r, "date").(string); return isStr && d == today }
	var prior pyObj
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
	kept = append(kept, pyObj{{"date", today}, {"usd", pyRoundN(pyFl(measured), 2).f}, {"events", events}})
	if len(kept) > 14 {
		kept = kept[len(kept)-14:]
	}
	hist = pyObjSet(hist, key, kept)
	return &rpSvTrip{path: path, hist: hist, msg: rpSvTripMessage(prior, measured, events)}
}

// rpSvTripMessage is the comparison after the write ("" for None, also where it raises).
func rpSvTripMessage(prior pyObj, measured float64, events int64) string {
	if len(prior) == 0 {
		return ""
	}
	usdV := rpSvG(prior, "usd")
	usd := 0.0
	if ptQTruthy(usdV) {
		f, st := pyFloatAny(usdV)
		if st != pyFloatOK {
			return ""
		}
		usd = f
	}
	if !(usd >= 20) || !(measured < 0.9*usd) {
		return ""
	}
	var n int64
	if ev := rpSvG(prior, "events"); ptQTruthy(ev) {
		switch x := ev.(type) {
		case string:
			v, valid, sure := pyIntStr(x)
			if !sure {
				ptQFail("savings_tripwire_events_str")
			}
			if !valid {
				return ""
			}
			n = v
		default:
			num, ok := ptQNumOf(ev)
			if !ok {
				return ""
			}
			if num.isF {
				if math.IsNaN(num.f) || math.IsInf(num.f, 0) {
					return ""
				}
				n = pyTruncInt(num.f)
			} else {
				n = num.i
			}
		}
	}
	if !(pyI(events).float() >= 0.9*pyI(n).float()) {
		return ""
	}
	date, has := pyObjGet(prior, "date")
	if !has {
		return "" // KeyError
	}
	return "Measured savings fell from $" + rpF(usd, ",.0f") + " (" + rpStr(date) + ") to $" + rpF(measured, ",.0f") +
		" while activity held steady. That usually means a calculation change, not less saving. Please report it."
}

// rpSvTextRun renders the text, writes headline_history.json (the tripwire's write) and
// prints. A failed write makes the tripwire return None: the text is rendered again
// without its message.
func rpSvTextRun(o *rpOut, c *dbCtx, s pyObj, days int64) {
	action := rpSvObj(rpIdx(s, "action_savings"))
	totalCost := rpNum(ptQGet(s, "total_cost_usd", 0.0))
	measured := pyAddN(totalCost, rpNum(rpIdx(action, "reread_usd"))).float()
	events := ptQGet(s, "total_events", int64(0))
	evN, ok := events.(int64)
	if !ok {
		ptQFail("savings total_events that is not an int")
	}
	trip := rpSvTripPlan(c, measured, evN, days)
	msg := ""
	if trip != nil {
		msg = trip.msg
	}
	text := rpSvText(c, s, days, msg)
	if trip != nil {
		if err := colTailWriteBaselineState(trip.path, trip.hist); err != nil && msg != "" {
			text = rpSvText(c, s, days, "")
		}
	}
	o.out.WriteString(text)
}

//go:build windows

package main

// mc_recs_windows.go: `toidx recommendations [status|refresh] [--json]`, the
// port of `measure.py recommendations`
// (skills/token-optimizer/scripts/_measure/cache_policy.py):
//
//	_recs_cli                       mcRecsCLI
//	usage_recommendations_refresh   mcRecsRefresh (+ _recs_refresh_locked,
//	                                _recs_write_provisional)
//	_recs_compact_item              mcRecsCompactItem (compact_advice: mc_advice_windows.go)
//	_recs_subagent_item             mcRecsSubagentItem
//	_recs_history_append / _read_history, _recs_wins, _recs_win_line,
//	_recs_setting_matches, _recs_measure_improved, _recs_usd
//	_recs_block / _recs_item_line / _recs_covers
//
// The refresh measures everything first and writes after (provisional
// record, verdict, history line, record, in Python's order), so a hand-off
// (exit 75) happens before anything is written. The lock it took is freed
// again on a hand-off.

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	mcRecsHistoryName    = "usage_recommendations_history.jsonl" // _RECS_HISTORY_NAME
	mcRecsHistoryCap     = 180                                   // _RECS_HISTORY_CAP
	mcRecsWinMinDays     = 7                                     // _RECS_WIN_MIN_DAYS
	mcRecsMaxExtraPerDay = 5.0                                   // _RECS_MAX_EXTRA_COMPACTIONS_PER_DAY
	mcRecsCompactBudget  = 120.0                                 // _RECS_COMPACT_BUDGET_SECONDS
	mcRecsMinSharePct    = 10.0                                  // _RECS_MIN_CACHE_READ_SHARE_PCT
	mcRecsWindowDays     = 30                                    // _RECS_WINDOW_DAYS
	mcRecsAdviceMinSess  = 3                                     // _ADVICE_MIN_SESSIONS
)

var mcRecsLabels = map[string]string{"compact_window": "Compact window", "subagent_cache": "Subagent cache"}

// mcRecsRaise is a Python exception inside a recs helper (caught, or not,
// where Python's try is).
type mcRecsRaise struct{}

func mcRecsRaiseNow() { panic(mcRecsRaise{}) }

// mcRecsStrict runs fn where Python has no try: the exception is a traceback.
func mcRecsStrict(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(mcRecsRaise); ok {
				mcFail("a malformed recommendations record or history entry")
			}
			panic(r)
		}
	}()
	fn()
}

// ---- block / item line / covers ------------------------------------------------------

// mcRecsBlock is _recs_block() (a local Claude host: never None).
func mcRecsBlock(x *mcScEnv) jsonObj {
	if rec := ssRecsReadRecord(x.c); rec != nil {
		or := func(k string, def any) any {
			if v := ptQGet(rec, k, nil); ptQTruthy(v) {
				return v
			}
			return def
		}
		return jsonObj{{"present", true}, {"schema", int64(1)},
			{"measured_ts", ptQGet(rec, "measured_ts", nil)},
			{"window_days", or("window_days", int64(mcRecsWindowDays))},
			{"complete", ptQTruthy(ptQGet(rec, "complete", nil))},
			{"items", or("items", []any{})},
			{"wins", or("wins", []any{})}}
	}
	return jsonObj{{"present", false}, {"schema", int64(1)}, {"measured_ts", nil},
		{"window_days", int64(mcRecsWindowDays)}, {"complete", false},
		{"items", []any{}}, {"wins", []any{}}}
}

// mcRecsItemLine is _recs_item_line(it): ok=false for None. A Python
// exception panics mcRecsRaise.
func mcRecsItemLine(itV any) (string, bool) {
	it, isObj := itV.(jsonObj)
	if !isObj {
		mcRecsRaiseNow() // it.get: AttributeError
	}
	state, _ := ptQGet(it, "state", nil).(string)
	if state == "not_applicable" {
		return "", false
	}
	idV := ptQGet(it, "id", nil)
	switch idV.(type) {
	case []any, jsonObj:
		mcRecsRaiseNow() // an unhashable dict key: TypeError
	}
	def := idV
	if !ptQTruthy(def) {
		def = "?"
	}
	label := ptQStr(def)
	if s, isStr := idV.(string); isStr {
		if l, has := mcRecsLabels[s]; has {
			label = l
		}
	}
	headV := ptQGet(it, "headline", nil)
	if !ptQTruthy(headV) {
		headV = ptQGet(it, "state", nil)
	}
	if !ptQTruthy(headV) {
		headV = "no data"
	}
	head, isStr := headV.(string)
	if !isStr {
		mcRecsRaiseNow() // .rstrip: AttributeError
	}
	head = strings.TrimRight(head, ".")
	if cmd := ptQGet(it, "command", nil); state == "recommend" && ptQTruthy(cmd) {
		return label + ": " + head + ". Run: `" + ptQStr(cmd) + "`", true
	}
	return label + ": " + head + ".", true
}

// mcRecsCovers is _recs_covers(item_id).
func mcRecsCovers(x *mcScEnv, id string) (res bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(mcRecsRaise); !ok {
				panic(r)
			}
			res = false
		}
	}()
	items, _ := ptQGet(mcRecsBlock(x), "items", nil).([]any)
	for _, itV := range items {
		it, isObj := itV.(jsonObj)
		if !isObj {
			mcRecsRaiseNow()
		}
		if s, isStr := ptQGet(it, "id", nil).(string); isStr && s == id {
			return true
		}
	}
	return false
}

// ---- items ---------------------------------------------------------------------------

// mcRecsWith is dict(base, **kw) where kw may replace base keys in place.
func mcRecsWith(base jsonObj, kw ...jsonKV) jsonObj {
	out := ssObjCopy(base)
	for _, kv := range kw {
		out = jsonObjSet(out, kv.k, kv.v)
	}
	return out
}

// mcRecsCompactItem is _recs_compact_item(now).
func mcRecsCompactItem(x *mcScEnv) jsonObj {
	base := jsonObj{{"id", "compact_window"}, {"direction", "smaller"}, {"command", ""},
		{"tradeoff", "Compaction can drop early instructions."}}
	rep := mcCompactAdviceDL(x.e, mcRecsWindowDays,
		time.Now().Add(time.Duration(mcRecsCompactBudget*float64(time.Second))))
	obj := rep.obj
	days := max(1, ssPyIntOr(ptQGet(obj, "days", nil), mcRecsWindowDays))
	sessions := rep.replayed
	totalCR := rep.totalCacheRead
	var current any = rep.defaultTokens
	var measure any
	if sessions != 0 {
		measure = pyRoundN(pyFl(float64(totalCR)/float64(sessions)), 1).float()
	}
	truncated := ptQTruthy(ptQGet(obj, "truncated", nil))
	windows, _ := ptQGet(obj, "windows", nil).([]any)
	numbers := jsonObj{{"setting", current}, {"recommended", current}, {"measure", measure},
		{"sessions", sessions}, {"cache_read_tokens", totalCR}, {"window_days", days}}
	item := func(kw ...jsonKV) jsonObj {
		return mcRecsWith(append(ssObjCopy(base), jsonKV{"numbers", numbers}, jsonKV{"partial", truncated}), kw...)
	}
	if ptQTruthy(ptQGet(obj, "too_thin", nil)) || len(windows) == 0 {
		return item(jsonKV{"state", "not_enough_data"}, jsonKV{"enough_data", false},
			jsonKV{"headline", "not enough session history to judge yet"},
			jsonKV{"reason", itoa64(sessions) + " sessions replayed, need at least " +
				strconv.Itoa(mcRecsAdviceMinSess) + " and one compaction"})
	}
	if truncated {
		return item(jsonKV{"state", "not_enough_data"}, jsonKV{"enough_data", false},
			jsonKV{"headline", "the last measurement did not finish"},
			jsonKV{"reason", "the replay ran out of time before the whole window was read; it is retried tomorrow"})
	}
	type cand struct {
		w      jsonObj
		perDay float64
		net    float64
		window int64
	}
	var eligible []cand
	for _, wV := range windows {
		w, isObj := wV.(jsonObj)
		if !isObj {
			ptQFail("compact_advice window that is not a dict")
		}
		if ptQTruthy(ptQGet(w, "reference", nil)) {
			continue
		}
		net := ssPyFloatOr(ptQGet(w, "net_usd_unrounded", nil))
		if net <= 0 {
			continue
		}
		perDay := float64(ssPyIntOr(ptQGet(w, "extra_compactions", nil), 0)) / float64(days)
		if perDay > mcRecsMaxExtraPerDay {
			continue
		}
		if ssPyFloatOr(ptQGet(w, "avoided_share_pct", nil)) < mcRecsMinSharePct {
			continue
		}
		win, isInt := ptQGet(w, "window", nil).(int64)
		if !isInt {
			ptQFail("compact_advice window size that is not an int")
		}
		eligible = append(eligible, cand{w, perDay, net, win})
	}
	if len(eligible) == 0 {
		return item(jsonKV{"state", "keep"}, jsonKV{"enough_data", true},
			jsonKV{"headline", "your current setting fits your usage"},
			jsonKV{"reason", "no candidate cleared the bar: positive priced net, <=5 extra compactions a day, >=10% of cache reads avoided"})
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if a.net != b.net {
			return -a.net < -b.net
		}
		if a.perDay != b.perDay {
			return a.perDay < b.perDay
		}
		return -a.window < -b.window
	})
	best := eligible[0]
	share := ptQGet(best.w, "avoided_share_pct", nil)
	netUSD := ptQGet(best.w, "net_usd", nil)
	numbers = jsonObjSet(numbers, "recommended", best.window)
	numbers = append(numbers, jsonKV{"avoided_share_pct", share}, jsonKV{"net_usd", netUSD},
		jsonKV{"extra_compactions_per_day", pyRoundN(pyFl(best.perDay), 2).float()})
	curK := "your current window"
	if ptQTruthy(current) {
		curK = itoa64(mcScFloorDiv(rep.defaultTokens, 1000)) + "K"
	}
	shareF, st := pyFloatAny(share)
	netF, st2 := pyFloatAny(netUSD)
	if st != pyFloatOK || st2 != pyFloatOK {
		ptQFail("compact_advice numbers that are not floats")
	}
	headline := "compacting at " + itoa64(mcScFloorDiv(best.window, 1000)) + "K instead of " + curK +
		" would have avoided about " + strconv.FormatFloat(shareF, 'f', 0, 64) + "% of cache-read tokens (" +
		mcAdviceUSD(netF) + " net, ~" + strconv.FormatFloat(best.perDay, 'f', 1, 64) +
		" extra compactions a day; estimate, last " + itoa64(days) + " days)"
	return item(jsonKV{"state", "recommend"}, jsonKV{"enough_data", true},
		jsonKV{"command", "/autocompact " + itoa64(best.window)},
		jsonKV{"headline", headline},
		jsonKV{"reason", "best priced net among candidates inside the caps"})
}

// mcRecsStatus is subagent_cache_status(now, use_cache=True): the class name
// of the exception that escapes it, "" when it returned.
func mcRecsStatus(x *mcScEnv, now float64) (st jsonObj, exc string) {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(mcScExc)
			if !ok {
				panic(r)
			}
			st, exc = nil, e.class
		}
	}()
	return mcScStatus(x, now, true), ""
}

// mcRecsSubagentItem is _recs_subagent_item(now). A scan it runs is left in
// *scan (its verdict not yet written; x judges as if it were).
func mcRecsSubagentItem(x *mcScEnv, now float64, scan **mcScScan) jsonObj {
	c := x.c
	base := jsonObj{{"id", "subagent_cache"}, {"direction", ""}, {"command", ""}, {"tradeoff", ""}}
	marker := ssSCReadMarker(c)
	var current any
	if v, _ := ssReadSettingsChecked(c); v != nil {
		if o, isObj := v.(jsonObj); isObj {
			current, _ = jsonObjGet(o, ssSCKey)
		}
	}
	var since *float64
	if ssSCState(marker) == "set" && mcScIs1h(current) {
		v, has := jsonObjGet(marker, "set_ts")
		if !has { // marker["set_ts"]: KeyError, caught by _recs_refresh_locked
			return jsonObj{{"id", "unknown"}, {"state", "not_enough_data"}, {"headline", ""},
				{"numbers", jsonObj{}}, {"command", ""}, {"direction", ""}, {"enough_data", false},
				{"reason", "builder failed: KeyError"}}
		}
		if f, st := pyFloatAny(v); st == pyFloatOK {
			since = &f
		}
	}
	partial := false
	vstate, vrec := mcScVerdictFor(x, now, since)
	if vstate != "fresh" {
		partial = true
		if s := mcScScanCompute(x, now, since, ""); s != nil {
			*scan = s
			x.verdict, x.haveVerdict = s.rec, true
			partial = !ptQTruthy(ptQGet(s.rec, "complete", nil))
		}
	} else if !ptQTruthy(ptQGet(vrec, "complete", nil)) {
		partial = true
	}
	st, exc := mcRecsStatus(x, now)
	if exc != "" {
		return mcRecsWith(base, jsonKV{"state", "not_enough_data"}, jsonKV{"enough_data", false},
			jsonKV{"headline", "the cache payoff could not be read"}, jsonKV{"numbers", jsonObj{}},
			jsonKV{"partial", true}, jsonKV{"reason", "status unavailable: " + exc})
	}
	var payoff jsonObj
	switch ptQGet(st, "payoff_source", nil) {
	case "live", "cached":
		payoff, _ = ptQGet(st, "payoff", nil).(jsonObj)
	}
	recV, _ := ptQGet(st, "recommendation", nil).(jsonObj)
	action, _ := ptQGet(recV, "action", nil).(string)
	line := ""
	if l := ptQGet(recV, "line", nil); ptQTruthy(l) {
		s, isStr := l.(string)
		if !isStr {
			ptQFail("recommendation line that is not a str")
		}
		line = s
	}
	cli := "python3 " + chShlexQuote(ssDmnMeasurePy(c))
	if rpScriptGone(c.plan.root, "measure.py") {
		cli = chShlexQuote(rpToidxPath(c.plan.root))
	}
	numbers := jsonObj{{"setting", current}, {"recommended", nil}, {"measure", nil}}
	if payoff != nil {
		numbers = jsonObjSet(numbers, "measure", ptQGet(payoff, "net_usd_est", nil))
		numbers = append(numbers, jsonKV{"subagent_requests", ptQGet(payoff, "subagent_requests", nil)},
			jsonKV{"savings_usd_est", ptQGet(payoff, "savings_usd_est", nil)},
			jsonKV{"premium_usd_est", ptQGet(payoff, "extra_write_cost_usd_est", nil)})
	}
	item := func(recommended any, kw ...jsonKV) jsonObj {
		nums := jsonObjSet(ssObjCopy(numbers), "recommended", recommended)
		return mcRecsWith(append(ssObjCopy(base), jsonKV{"numbers", nums}, jsonKV{"partial", partial}), kw...)
	}
	if payoff == nil {
		reason := line
		if reason == "" {
			reason = "the payoff scan has not finished yet"
		}
		return item(nil, jsonKV{"state", "not_enough_data"}, jsonKV{"enough_data", false},
			jsonKV{"headline", "not enough data yet"}, jsonKV{"reason", reason})
	}
	decision := mcScJudgeStrict(payoff)
	dReason := ptQGet(decision, "reason", nil)
	if s, _ := ptQGet(decision, "decision", nil).(string); s == "not-enough-data" {
		return item(nil, jsonKV{"state", "not_enough_data"}, jsonKV{"enough_data", false},
			jsonKV{"headline", "not enough subagent history to judge yet"}, jsonKV{"reason", dReason})
	}
	head := func(sep string) string {
		h, _, _ := strings.Cut(line, sep)
		return stripSpaceRight(h)
	}
	if action == "enable" {
		return item("1h", jsonKV{"state", "recommend"}, jsonKV{"enough_data", true},
			jsonKV{"direction", "on"}, jsonKV{"command", cli + " subagent-cache enable"},
			jsonKV{"headline", head("; turn on:")}, jsonKV{"reason", dReason})
	}
	if action == "disable" && ptQTruthy(ptQGet(recV, "manual", nil)) {
		return item("off", jsonKV{"state", "recommend"}, jsonKV{"enough_data", true},
			jsonKV{"direction", "off"}, jsonKV{"command", ""},
			jsonKV{"headline", head("; remove ")},
			jsonKV{"tradeoff", "Token Optimizer did not set this key, so it cannot remove it: delete " +
				ssSCKey + " from settings.json by hand."},
			jsonKV{"reason", dReason})
	}
	if action == "disable" {
		return item("off", jsonKV{"state", "recommend"}, jsonKV{"enough_data", true},
			jsonKV{"direction", "off"}, jsonKV{"command", cli + " subagent-cache disable"},
			jsonKV{"headline", head("; turn off:")}, jsonKV{"reason", dReason})
	}
	recommended := "off"
	if mcScIs1h(current) {
		recommended = "1h"
	}
	if recV == nil {
		stateName := ptQGet(st, "state", nil)
		if !ptQTruthy(stateName) {
			stateName = ""
		}
		reason := ptQGet(st, "reason", nil)
		switch stateName {
		case "opted-out", "env-override", "external-setting":
			if !ptQTruthy(reason) {
				reason = stateName
			}
			return item(recommended, jsonKV{"state", "not_applicable"}, jsonKV{"enough_data", true},
				jsonKV{"headline", ""}, jsonKV{"reason", reason})
		}
		if !ptQTruthy(reason) {
			reason = "user-set"
		}
		return item(recommended, jsonKV{"state", "keep"}, jsonKV{"enough_data", true},
			jsonKV{"headline", "you set the key yourself; left alone"}, jsonKV{"reason", reason})
	}
	headline := head("; nothing to do")
	if headline == "" {
		headline = "your current setting fits your usage"
	}
	if rest, ok := strings.CutPrefix(headline, "would not pay: "); ok {
		headline = "a 1 hour cache would not pay on your usage (" + rest + ")"
	}
	return item(recommended, jsonKV{"state", "keep"}, jsonKV{"enough_data", true},
		jsonKV{"headline", headline}, jsonKV{"reason", dReason})
}

// ---- history -------------------------------------------------------------------------

// mcRecsParseHistory is the json.loads list of _recs_read_history over the
// non-blank lines: an empty history when any line does not decode. A line
// json.loads may read differently (deep nesting: RecursionError, a huge int:
// ValueError) is never written by this tool and also reads as an empty history.
func mcRecsParseHistory(lines []string) []any {
	out := []any{}
	for _, l := range lines {
		v, err := jsonLoads(l)
		if err != nil {
			return []any{}
		}
		out = append(out, v)
	}
	return out
}

// mcRecsNonBlank is [l for l in text.splitlines() if l.strip()].
func mcRecsNonBlank(text string) []string {
	var out []string
	for _, l := range splitLines(text) {
		if stripSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// mcRecsReadHistory is _recs_read_history().
func mcRecsReadHistory(x *mcScEnv) []any {
	data, err := os.ReadFile(filepath.Join(x.e.SnapDir, mcRecsHistoryName))
	if err != nil || !utf8.Valid(data) {
		return []any{}
	}
	return mcRecsParseHistory(mcRecsNonBlank(string(data)))
}

// mcRecsHistPlan is what _recs_history_append(entry) will do, and what
// _recs_read_history() then reads.
type mcRecsHistPlan struct {
	line    string   // the compact JSON line
	skip    bool     // the append raises inside its try (undecodable file): nothing written
	rewrite []string // non-nil: the capped atomic rewrite, else a plain append
	after   []any    // the history the wins read
}

func mcRecsPlanHistory(x *mcScEnv, entry jsonObj) mcRecsHistPlan {
	var b strings.Builder
	cmDumpsCompact(&b, entry)
	plan := mcRecsHistPlan{line: b.String()}
	data, err := os.ReadFile(filepath.Join(x.e.SnapDir, mcRecsHistoryName))
	var existing []string
	readable := true
	switch {
	case err == nil:
		if !utf8.Valid(data) {
			plan.skip, plan.after = true, []any{} // UnicodeDecodeError: no append, read_history -> []
			return plan
		}
		existing = mcRecsNonBlank(string(data))
	case errors.Is(err, fs.ErrNotExist):
	default:
		readable = false // OSError: existing = []; the read after fails the same way
	}
	all := append(existing, plan.line)
	if len(all) > mcRecsHistoryCap {
		plan.rewrite = all[len(all)-mcRecsHistoryCap:]
		all = plan.rewrite
	}
	if !readable {
		plan.after = []any{}
	} else {
		plan.after = mcRecsParseHistory(all)
	}
	return plan
}

// commit writes the plan: text mode, so every line ends "\r\n".
func (p mcRecsHistPlan) commit(x *mcScEnv) {
	if p.skip {
		return
	}
	path := filepath.Join(x.e.SnapDir, mcRecsHistoryName)
	if os.MkdirAll(x.e.SnapDir, 0o777) != nil {
		return
	}
	if p.rewrite == nil {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
		if err != nil {
			return
		}
		_, _ = f.WriteString(p.line + "\r\n")
		_ = f.Close()
		return
	}
	_ = writeStringAtomic(path, strings.Join(p.rewrite, "\r\n")+"\r\n", 0o600)
}

// ---- wins ----------------------------------------------------------------------------

// mcRecsSettingMatches is _recs_setting_matches(iid, setting, recommended).
func mcRecsSettingMatches(iid string, setting, recommended any) bool {
	if recommended == nil {
		return false
	}
	if iid == "subagent_cache" {
		switch s, _ := recommended.(string); s {
		case "1h":
			return mcScIs1h(setting)
		case "off":
			return !mcScIs1h(setting)
		}
		return false
	}
	return ssPyEq(setting, recommended)
}

// mcRecsImproved is _recs_measure_improved(iid, recommended, before, after).
func mcRecsImproved(iid string, recommended any, before, after float64) bool {
	switch iid {
	case "compact_window":
		return after < before
	case "subagent_cache":
		switch s, _ := recommended.(string); s {
		case "1h":
			return after > 0
		case "off":
			return after <= 0
		}
	}
	return false
}

// mcRecsUSD is _recs_usd(value, plus).
func mcRecsUSD(value float64, plus bool) string {
	v := pyRoundN(pyFl(value), 2).float()
	if v == 0 {
		v = 0
	}
	sign := ""
	if v < 0 {
		sign = "-"
	} else if plus && v > 0 {
		sign = "+"
	}
	return sign + "$" + ssFmt2(math.Abs(v))
}

// mcRecsCommaF0 is f"{x:,.0f}".
func mcRecsCommaF0(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	s := strconv.FormatFloat(f, 'f', 0, 64)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return sign + b.String()
}

// mcRecsDate is datetime.fromtimestamp(ts).date().isoformat(), or "the
// change" where it raises (Windows localtime: no negative or far-future time).
func mcRecsDate(ts float64) string {
	if math.IsNaN(ts) || math.IsInf(ts, 0) {
		return "the change"
	}
	sec := math.Floor(ts)
	if sec < 0 || sec > 32536850399 {
		return "the change"
	}
	return time.Unix(int64(sec), 0).In(time.Local).Format("2006-01-02")
}

// mcRecsWinLine is _recs_win_line(iid, recommended, before, after, improved, since_ts).
func mcRecsWinLine(iid string, recommended any, before, after float64, improved bool, since float64) string {
	date := mcRecsDate(since)
	tail := "estimate from your own sessions"
	switch iid {
	case "compact_window":
		rk := mcRecsKLabel(recommended)
		moved := "cache-read tokens per session went from " + mcRecsCommaF0(before) +
			" to " + mcRecsCommaF0(after)
		if improved {
			return "Compact window: since you set it to " + rk + " on " + date + ", " + moved + " (" + tail + ")."
		}
		return "Compact window: since you set it to " + rk + " on " + date + ", " + moved +
			" -- no saving to claim (" + tail + ")."
	case "subagent_cache":
		if s, _ := recommended.(string); s == "1h" {
			if improved {
				return "Subagent cache: since you set it to 1 hour on " + date + ", the measured net is " +
					mcRecsUSD(after, true) + " over the last 30 days (projected " +
					mcRecsUSD(before, true) + "; " + tail + ")."
			}
			return "Subagent cache: since you set it to 1 hour on " + date + ", the measured net is " +
				mcRecsUSD(after, true) + " over the last 30 days -- the projected " +
				mcRecsUSD(before, true) + " did not hold (" + tail + ")."
		}
		if improved {
			return "Subagent cache: since you turned it off on " + date + ", the 1-hour cache still " +
				"would not pay (net " + mcRecsUSD(after, false) + "; " + tail + ")."
		}
		return "Subagent cache: since you turned it off on " + date + ", the estimate moved to " +
			mcRecsUSD(after, true) + " -- the 1-hour cache may be worth another look (" + tail + ")."
	}
	return ""
}

// mcRecsKLabel is f"{int(recommended) // 1000}K", or str(recommended) where
// int() raises TypeError / ValueError.
func mcRecsKLabel(v any) string {
	k := func(n int64) string { return itoa64(mcScFloorDiv(n, 1000)) + "K" }
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return k(1)
		}
		return k(0)
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure {
			ptQFail("int() of an unusual str")
		}
		if !valid {
			return x
		}
		return k(n)
	case []any, jsonObj:
		ptQFail("str() of a container") // TypeError, then its repr
	}
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("int() of an unexpected type")
	}
	if !n.isF {
		return k(n.i)
	}
	f := n.float()
	switch {
	case math.IsNaN(f):
		return "nan" // ValueError: str(nan)
	case math.IsInf(f, 0) || math.Abs(f) >= 9.2e18:
		ptQFail("int() of a float beyond int64") // OverflowError escapes
	}
	return k(pyTruncInt(f))
}

// mcRecsWins is _recs_wins(items, now) over the history lines. A Python
// exception panics mcRecsRaise.
func mcRecsWins(items []jsonObj, lines []any, now float64) []any {
	wins := []any{}
	for _, it := range items {
		iid, _ := ptQGet(it, "id", nil).(string)
		nums, _ := ptQGet(it, "numbers", nil).(jsonObj)
		var pending jsonObj
		var adopted *float64
		for _, lnV := range lines {
			ln, isObj := lnV.(jsonObj)
			if !isObj {
				mcRecsRaiseNow() // ln.get: AttributeError
			}
			var entries jsonObj
			if v := ptQGet(ln, "items", nil); ptQTruthy(v) {
				o, isObj := v.(jsonObj)
				if !isObj {
					mcRecsRaiseNow()
				}
				entries = o
			}
			ent, isObj := ptQGet(entries, iid, nil).(jsonObj)
			if !isObj {
				continue
			}
			ts, st := pyFloatAny(ptQGet(ln, "ts", nil))
			if st != pyFloatOK {
				continue
			}
			if pending == nil {
				state, _ := ptQGet(ent, "state", nil).(string)
				rec := ptQGet(ent, "recommended", nil)
				if state == "recommend" && rec != nil && !mcRecsSettingMatches(iid, ptQGet(ent, "setting", nil), rec) {
					pending = ent
				}
				continue
			}
			if adopted == nil && mcRecsSettingMatches(iid, ptQGet(ent, "setting", nil), ptQGet(pending, "recommended", nil)) {
				t := ts
				adopted = &t
			}
		}
		if pending == nil || adopted == nil {
			continue
		}
		if now-*adopted < mcRecsWinMinDays*86400 {
			continue
		}
		recommended := ptQGet(pending, "recommended", nil)
		if !mcRecsSettingMatches(iid, ptQGet(nums, "setting", nil), recommended) {
			continue
		}
		if !ptQTruthy(ptQGet(it, "enough_data", nil)) {
			continue
		}
		before, st := pyFloatAny(ptQGet(pending, "measure", nil))
		if st != pyFloatOK {
			continue
		}
		after, st := pyFloatAny(ptQGet(nums, "measure", nil))
		if st != pyFloatOK {
			continue
		}
		improved := mcRecsImproved(iid, recommended, before, after)
		wins = append(wins, jsonObj{{"id", iid}, {"since_ts", *adopted}, {"before", before},
			{"after", after}, {"improved", improved},
			{"line", mcRecsWinLine(iid, recommended, before, after, improved, *adopted)}})
	}
	return wins
}

// ---- refresh -------------------------------------------------------------------------

// mcRecsRefresh is usage_recommendations_refresh(token=env or None): the
// record, or nil when another refresh holds the lock.
func mcRecsRefresh(x *mcScEnv) jsonObj {
	c := x.c
	now := mcScNow()
	lock := filepath.Join(x.e.SnapDir, ssRecsLockName)
	token, _ := c.env.env(ssRecsToken)
	owned := false
	if token != "" {
		data, err := os.ReadFile(lock)
		if err != nil {
			return nil
		}
		if !utf8.Valid(data) {
			mcFail("the recommendations refresh lock file is not UTF-8") // UnicodeDecodeError: a traceback
		}
		if stripSpace(string(data)) != token {
			return nil
		}
	} else {
		t, ok := ssMiscLockAcquire(lock, ssRecsLockStale, now)
		if !ok {
			return nil
		}
		token, owned = t, true
	}
	var scan *mcScScan
	writing := false
	defer func() {
		if r := recover(); r != nil {
			if !writing {
				if scan != nil {
					scan.abandon()
				}
				if owned {
					func() {
						defer func() { _ = recover() }()
						ssMiscLockRelease(lock, token)
					}()
				}
			}
			panic(r)
		}
	}()

	// Measure: nothing is written before this block ends.
	var items []jsonObj
	partial := false
	for _, build := range []func() jsonObj{
		func() jsonObj { return mcRecsCompactItem(x) },
		func() jsonObj { return mcRecsSubagentItem(x, now, &scan) },
	} {
		it := build()
		partial = partial || ptQTruthy(ptQGet(it, "partial", nil))
		items = append(items, ssObjDel(it, "partial"))
	}
	hist := jsonObj{}
	for _, it := range items {
		nums, _ := ptQGet(it, "numbers", nil).(jsonObj)
		id, _ := ptQGet(it, "id", nil).(string)
		hist = jsonObjSet(hist, id, jsonObj{{"state", ptQGet(it, "state", nil)},
			{"setting", ptQGet(nums, "setting", nil)},
			{"recommended", ptQGet(nums, "recommended", nil)},
			{"measure", ptQGet(nums, "measure", nil)}})
	}
	plan := mcRecsPlanHistory(x, jsonObj{{"ts", now}, {"items", hist}})
	var wins []any
	mcRecsStrict(func() { wins = mcRecsWins(items, plan.after, now) })

	// Write, in Python's order.
	writing = true
	recordPath := filepath.Join(x.e.SnapDir, ssRecsRecordName)
	if ssRecsReadRecord(c) == nil {
		ssMiscWriteJSONAtomic(recordPath, jsonObj{{"schema", int64(1)}, {"measured_ts", now},
			{"window_days", int64(mcRecsWindowDays)}, {"complete", false}, {"provisional", true},
			{"items", []any{}}, {"wins", []any{}}}, ".usage_recs.")
	}
	if scan != nil {
		scan.commit(x)
	}
	plan.commit(x)
	func() { // the wins read the history as it now is
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(mcRecsRaise); !ok {
					if _, ok := r.(ptQUnsure); !ok {
						panic(r)
					}
				}
			}
		}()
		wins = mcRecsWins(items, mcRecsReadHistory(x), now)
	}()
	itemsAny := make([]any, len(items))
	for i, it := range items {
		itemsAny[i] = it
	}
	rec := jsonObj{{"schema", int64(1)}, {"measured_ts", now}, {"window_days", int64(mcRecsWindowDays)},
		{"complete", !partial}, {"items", itemsAny}, {"wins", wins}}
	ssMiscWriteJSONAtomic(recordPath, rec, ".usage_recs.")
	ssMiscLockRelease(lock, token)
	return rec
}

// ---- the command ---------------------------------------------------------------------

func runRecommendations(args []string) int {
	return mcScWith(args, mcRecsCLI)
}

// mcRecsCLI is _recs_cli(["recommendations", *rest]).
func mcRecsCLI(x *mcScEnv, rest []string) int {
	argv := append([]string{"recommendations"}, rest...)
	asJSON := containsStr(argv, "--json")
	sub := "status"
	if len(argv) > 1 && !strings.HasPrefix(argv[1], "--") {
		sub = argv[1]
	}
	switch sub {
	case "status", "refresh":
	default:
		x.line(mcCmdText(x.c.plan.root, "usage: measure.py recommendations [status|refresh] [--json]"))
		return 2
	}
	if sub == "refresh" {
		rec := mcRecsRefresh(x)
		if asJSON {
			x.line(jsonDumpsIndent(mcScNoneObj(rec), true))
			return 0
		}
		switch {
		case rec == nil:
			x.line("[Token Optimizer] usage recommendations: skipped (another refresh is running)")
		case ptQTruthy(ptQGet(rec, "complete", nil)):
			x.line("[Token Optimizer] usage recommendations: measured")
		default:
			x.line("[Token Optimizer] usage recommendations: incomplete; it retries tomorrow")
		}
		return 0
	}
	blk := mcRecsBlock(x)
	if asJSON {
		x.line(jsonDumpsIndent(blk, true))
		return 0
	}
	x.line("\n[Token Optimizer] usage recommendations (measured daily; estimates only)")
	printed := false
	mcRecsStrict(func() {
		items, isList := ptQGet(blk, "items", nil).([]any)
		if !isList {
			ptQFail("record items that are not a list")
		}
		for _, it := range items {
			if ln, ok := mcRecsItemLine(it); ok {
				x.line("  " + ln)
				printed = true
			}
		}
		wins, isList := ptQGet(blk, "wins", nil).([]any)
		if !isList {
			ptQFail("record wins that are not a list")
		}
		for _, wV := range wins {
			w, isObj := wV.(jsonObj)
			if !isObj {
				mcRecsRaiseNow() // w.get: AttributeError
			}
			if l := ptQGet(w, "line", nil); ptQTruthy(l) {
				x.line("  " + ptQStr(l))
				printed = true
			}
		}
	})
	if !printed {
		x.line("  no usage recommendations yet -- the daily measurement runs in the background")
	}
	x.line("")
	return 0
}

// mcScNoneObj is `rec or {}`.
func mcScNoneObj(o jsonObj) jsonObj {
	if len(o) == 0 {
		return jsonObj{}
	}
	return o
}

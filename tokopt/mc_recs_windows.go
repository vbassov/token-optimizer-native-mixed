//go:build windows

package main

// mc_recs_windows.go: `tokopt recommendations [status|refresh] [--json]`, the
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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

// errRecsMalformed is the Python exception a recs helper raises on a record or
// history entry of the wrong shape (AttributeError / TypeError). Where Python
// has no try it is a traceback: the command fails with it (mcFail).
var errRecsMalformed = errors.New("a malformed recommendations record or history entry")

// ---- block / item line / covers ------------------------------------------------------

// mcRecsBlock is _recs_block() (a local Claude host: never None).
func mcRecsBlock(x *mcScEnv) pyx.JsonObj {
	if rec := ssRecsReadRecord(x.c); rec != nil {
		or := func(k string, def any) any {
			if v := pyx.PtQGet(rec, k, nil); pyx.PtQTruthy(v) {
				return v
			}
			return def
		}
		return pyx.JsonObj{{K: "present", V: true}, {K: "schema", V: int64(1)},
			{K: "measured_ts", V: pyx.PtQGet(rec, "measured_ts", nil)},
			{K: "window_days", V: or("window_days", int64(mcRecsWindowDays))},
			{K: "complete", V: pyx.PtQTruthy(pyx.PtQGet(rec, "complete", nil))},
			{K: "items", V: or("items", []any{})},
			{K: "wins", V: or("wins", []any{})}}
	}
	return pyx.JsonObj{{K: "present", V: false}, {K: "schema", V: int64(1)}, {K: "measured_ts", V: nil},
		{K: "window_days", V: int64(mcRecsWindowDays)}, {K: "complete", V: false},
		{K: "items", V: []any{}}, {K: "wins", V: []any{}}}
}

// mcRecsItemLine is _recs_item_line(it): ok=false for None. A Python
// exception is errRecsMalformed.
func mcRecsItemLine(itV any) (string, bool, error) {
	it, isObj := itV.(pyx.JsonObj)
	if !isObj {
		return "", false, errRecsMalformed // it.get: AttributeError
	}
	state, _ := pyx.PtQGet(it, "state", nil).(string)
	if state == "not_applicable" {
		return "", false, nil
	}
	idV := pyx.PtQGet(it, "id", nil)
	switch idV.(type) {
	case []any, pyx.JsonObj:
		return "", false, errRecsMalformed // an unhashable dict key: TypeError
	}
	def := idV
	if !pyx.PtQTruthy(def) {
		def = "?"
	}
	label := pyx.PtQStr(def)
	if s, isStr := idV.(string); isStr {
		if l, has := mcRecsLabels[s]; has {
			label = l
		}
	}
	headV := pyx.PtQGet(it, "headline", nil)
	if !pyx.PtQTruthy(headV) {
		headV = pyx.PtQGet(it, "state", nil)
	}
	if !pyx.PtQTruthy(headV) {
		headV = "no data"
	}
	head, isStr := headV.(string)
	if !isStr {
		return "", false, errRecsMalformed // .rstrip: AttributeError
	}
	head = strings.TrimRight(head, ".")
	if cmd := pyx.PtQGet(it, "command", nil); state == "recommend" && pyx.PtQTruthy(cmd) {
		return label + ": " + head + ". Run: `" + pyx.PtQStr(cmd) + "`", true, nil
	}
	return label + ": " + head + ".", true, nil
}

// mcRecsCovers is _recs_covers(item_id): false where its `except Exception`
// catches (an item that is not a dict).
func mcRecsCovers(x *mcScEnv, id string) bool {
	items, _ := pyx.PtQGet(mcRecsBlock(x), "items", nil).([]any)
	for _, itV := range items {
		it, isObj := itV.(pyx.JsonObj)
		if !isObj {
			return false
		}
		if s, isStr := pyx.PtQGet(it, "id", nil).(string); isStr && s == id {
			return true
		}
	}
	return false
}

// ---- items ---------------------------------------------------------------------------

// mcRecsWith is dict(base, **kw) where kw may replace base keys in place.
func mcRecsWith(base pyx.JsonObj, kw ...pyx.JsonKV) pyx.JsonObj {
	out := ssObjCopy(base)
	for _, kv := range kw {
		out = quality.JsonObjSet(out, kv.K, kv.V)
	}
	return out
}

// mcRecsCompactItem is _recs_compact_item(now).
func mcRecsCompactItem(x *mcScEnv) pyx.JsonObj {
	base := pyx.JsonObj{{K: "id", V: "compact_window"}, {K: "direction", V: "smaller"}, {K: "command", V: ""},
		{K: "tradeoff", V: "Compaction can drop early instructions."}}
	rep := mcCompactAdviceDL(x.e, mcRecsWindowDays,
		time.Now().Add(time.Duration(mcRecsCompactBudget*float64(time.Second))))
	obj := rep.obj
	days := max(1, ssPyIntOr(pyx.PtQGet(obj, "days", nil), mcRecsWindowDays))
	sessions := rep.replayed
	totalCR := rep.totalCacheRead
	var current any = rep.defaultTokens
	var measure any
	if sessions != 0 {
		measure = pyx.RoundN(pyx.Fl(float64(totalCR)/float64(sessions)), 1).Float()
	}
	truncated := pyx.PtQTruthy(pyx.PtQGet(obj, "truncated", nil))
	windows, _ := pyx.PtQGet(obj, "windows", nil).([]any)
	numbers := pyx.JsonObj{{K: "setting", V: current}, {K: "recommended", V: current}, {K: "measure", V: measure},
		{K: "sessions", V: sessions}, {K: "cache_read_tokens", V: totalCR}, {K: "window_days", V: days}}
	item := func(kw ...pyx.JsonKV) pyx.JsonObj {
		return mcRecsWith(append(ssObjCopy(base), pyx.JsonKV{K: "numbers", V: numbers}, pyx.JsonKV{K: "partial", V: truncated}), kw...)
	}
	if pyx.PtQTruthy(pyx.PtQGet(obj, "too_thin", nil)) || len(windows) == 0 {
		return item(pyx.JsonKV{K: "state", V: "not_enough_data"}, pyx.JsonKV{K: "enough_data", V: false},
			pyx.JsonKV{K: "headline", V: "not enough session history to judge yet"},
			pyx.JsonKV{K: "reason", V: pyx.Itoa64(sessions) + " sessions replayed, need at least " +
				strconv.Itoa(mcRecsAdviceMinSess) + " and one compaction"})
	}
	if truncated {
		return item(pyx.JsonKV{K: "state", V: "not_enough_data"}, pyx.JsonKV{K: "enough_data", V: false},
			pyx.JsonKV{K: "headline", V: "the last measurement did not finish"},
			pyx.JsonKV{K: "reason", V: "the replay ran out of time before the whole window was read; it is retried tomorrow"})
	}
	type cand struct {
		w      pyx.JsonObj
		perDay float64
		net    float64
		window int64
	}
	var eligible []cand
	for _, wV := range windows {
		w, isObj := wV.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("compact_advice window that is not a dict")
		}
		if pyx.PtQTruthy(pyx.PtQGet(w, "reference", nil)) {
			continue
		}
		net := ssPyFloatOr(pyx.PtQGet(w, "net_usd_unrounded", nil))
		if net <= 0 {
			continue
		}
		perDay := float64(ssPyIntOr(pyx.PtQGet(w, "extra_compactions", nil), 0)) / float64(days)
		if perDay > mcRecsMaxExtraPerDay {
			continue
		}
		if ssPyFloatOr(pyx.PtQGet(w, "avoided_share_pct", nil)) < mcRecsMinSharePct {
			continue
		}
		win, isInt := pyx.PtQGet(w, "window", nil).(int64)
		if !isInt {
			pyx.PtQFail("compact_advice window size that is not an int")
		}
		eligible = append(eligible, cand{w, perDay, net, win})
	}
	if len(eligible) == 0 {
		return item(pyx.JsonKV{K: "state", V: "keep"}, pyx.JsonKV{K: "enough_data", V: true},
			pyx.JsonKV{K: "headline", V: "your current setting fits your usage"},
			pyx.JsonKV{K: "reason", V: "no candidate cleared the bar: positive priced net, <=5 extra compactions a day, >=10% of cache reads avoided"})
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
	share := pyx.PtQGet(best.w, "avoided_share_pct", nil)
	netUSD := pyx.PtQGet(best.w, "net_usd", nil)
	numbers = quality.JsonObjSet(numbers, "recommended", best.window)
	numbers = append(numbers, pyx.JsonKV{K: "avoided_share_pct", V: share}, pyx.JsonKV{K: "net_usd", V: netUSD},
		pyx.JsonKV{K: "extra_compactions_per_day", V: pyx.RoundN(pyx.Fl(best.perDay), 2).Float()})
	curK := "your current window"
	if pyx.PtQTruthy(current) {
		curK = pyx.Itoa64(mcScFloorDiv(rep.defaultTokens, 1000)) + "K"
	}
	shareF, st := pyx.FloatAny(share)
	netF, st2 := pyx.FloatAny(netUSD)
	if st != pyx.FloatOK || st2 != pyx.FloatOK {
		pyx.PtQFail("compact_advice numbers that are not floats")
	}
	headline := "compacting at " + pyx.Itoa64(mcScFloorDiv(best.window, 1000)) + "K instead of " + curK +
		" would have avoided about " + strconv.FormatFloat(shareF, 'f', 0, 64) + "% of cache-read tokens (" +
		mcAdviceUSD(netF) + " net, ~" + strconv.FormatFloat(best.perDay, 'f', 1, 64) +
		" extra compactions a day; estimate, last " + pyx.Itoa64(days) + " days)"
	return item(pyx.JsonKV{K: "state", V: "recommend"}, pyx.JsonKV{K: "enough_data", V: true},
		pyx.JsonKV{K: "command", V: "/autocompact " + pyx.Itoa64(best.window)},
		pyx.JsonKV{K: "headline", V: headline},
		pyx.JsonKV{K: "reason", V: "best priced net among candidates inside the caps"})
}

// mcRecsStatus is subagent_cache_status(now, use_cache=True): the class name
// of the exception that escapes it, "" when it returned.
func mcRecsStatus(x *mcScEnv, now float64) (pyx.JsonObj, string) {
	st, err := mcScStatus(x, now, true)
	if err != nil {
		return nil, err.Error()
	}
	return st, ""
}

// mcRecsSubagentItem is _recs_subagent_item(now). A scan it runs is left in
// *scan (its verdict not yet written; x judges as if it were).
func mcRecsSubagentItem(x *mcScEnv, now float64, scan **mcScScan) pyx.JsonObj {
	c := x.c
	base := pyx.JsonObj{{K: "id", V: "subagent_cache"}, {K: "direction", V: ""}, {K: "command", V: ""}, {K: "tradeoff", V: ""}}
	marker := ssSCReadMarker(c)
	var current any
	if v, _ := ssReadSettingsChecked(c); v != nil {
		if o, isObj := v.(pyx.JsonObj); isObj {
			current, _ = pyx.JsonObjGet(o, ssSCKey)
		}
	}
	var since *float64
	if ssSCState(marker) == "set" && mcScIs1h(current) {
		v, has := pyx.JsonObjGet(marker, "set_ts")
		if !has { // marker["set_ts"]: KeyError, caught by _recs_refresh_locked
			return pyx.JsonObj{{K: "id", V: "unknown"}, {K: "state", V: "not_enough_data"}, {K: "headline", V: ""},
				{K: "numbers", V: pyx.JsonObj{}}, {K: "command", V: ""}, {K: "direction", V: ""}, {K: "enough_data", V: false},
				{K: "reason", V: "builder failed: KeyError"}}
		}
		if f, st := pyx.FloatAny(v); st == pyx.FloatOK {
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
			partial = !pyx.PtQTruthy(pyx.PtQGet(s.rec, "complete", nil))
		}
	} else if !pyx.PtQTruthy(pyx.PtQGet(vrec, "complete", nil)) {
		partial = true
	}
	st, exc := mcRecsStatus(x, now)
	if exc != "" {
		return mcRecsWith(base, pyx.JsonKV{K: "state", V: "not_enough_data"}, pyx.JsonKV{K: "enough_data", V: false},
			pyx.JsonKV{K: "headline", V: "the cache payoff could not be read"}, pyx.JsonKV{K: "numbers", V: pyx.JsonObj{}},
			pyx.JsonKV{K: "partial", V: true}, pyx.JsonKV{K: "reason", V: "status unavailable: " + exc})
	}
	var payoff pyx.JsonObj
	switch pyx.PtQGet(st, "payoff_source", nil) {
	case "live", "cached":
		payoff, _ = pyx.PtQGet(st, "payoff", nil).(pyx.JsonObj)
	}
	recV, _ := pyx.PtQGet(st, "recommendation", nil).(pyx.JsonObj)
	action, _ := pyx.PtQGet(recV, "action", nil).(string)
	line := ""
	if l := pyx.PtQGet(recV, "line", nil); pyx.PtQTruthy(l) {
		s, isStr := l.(string)
		if !isStr {
			pyx.PtQFail("recommendation line that is not a str")
		}
		line = s
	}
	cli := "python3 " + chShlexQuote(ssDmnMeasurePy(c))
	if dbcore.RpScriptGone(c.plan.root, "measure.py") {
		cli = chShlexQuote(rpBinPath(c.plan.root))
	}
	numbers := pyx.JsonObj{{K: "setting", V: current}, {K: "recommended", V: nil}, {K: "measure", V: nil}}
	if payoff != nil {
		numbers = quality.JsonObjSet(numbers, "measure", pyx.PtQGet(payoff, "net_usd_est", nil))
		numbers = append(numbers, pyx.JsonKV{K: "subagent_requests", V: pyx.PtQGet(payoff, "subagent_requests", nil)},
			pyx.JsonKV{K: "savings_usd_est", V: pyx.PtQGet(payoff, "savings_usd_est", nil)},
			pyx.JsonKV{K: "premium_usd_est", V: pyx.PtQGet(payoff, "extra_write_cost_usd_est", nil)})
	}
	item := func(recommended any, kw ...pyx.JsonKV) pyx.JsonObj {
		nums := quality.JsonObjSet(ssObjCopy(numbers), "recommended", recommended)
		return mcRecsWith(append(ssObjCopy(base), pyx.JsonKV{K: "numbers", V: nums}, pyx.JsonKV{K: "partial", V: partial}), kw...)
	}
	if payoff == nil {
		reason := line
		if reason == "" {
			reason = "the payoff scan has not finished yet"
		}
		return item(nil, pyx.JsonKV{K: "state", V: "not_enough_data"}, pyx.JsonKV{K: "enough_data", V: false},
			pyx.JsonKV{K: "headline", V: "not enough data yet"}, pyx.JsonKV{K: "reason", V: reason})
	}
	decision := mcScJudgeStrict(payoff)
	dReason := pyx.PtQGet(decision, "reason", nil)
	if s, _ := pyx.PtQGet(decision, "decision", nil).(string); s == "not-enough-data" {
		return item(nil, pyx.JsonKV{K: "state", V: "not_enough_data"}, pyx.JsonKV{K: "enough_data", V: false},
			pyx.JsonKV{K: "headline", V: "not enough subagent history to judge yet"}, pyx.JsonKV{K: "reason", V: dReason})
	}
	head := func(sep string) string {
		h, _, _ := strings.Cut(line, sep)
		return stripSpaceRight(h)
	}
	if action == "enable" {
		return item("1h", pyx.JsonKV{K: "state", V: "recommend"}, pyx.JsonKV{K: "enough_data", V: true},
			pyx.JsonKV{K: "direction", V: "on"}, pyx.JsonKV{K: "command", V: cli + " subagent-cache enable"},
			pyx.JsonKV{K: "headline", V: head("; turn on:")}, pyx.JsonKV{K: "reason", V: dReason})
	}
	if action == "disable" && pyx.PtQTruthy(pyx.PtQGet(recV, "manual", nil)) {
		return item("off", pyx.JsonKV{K: "state", V: "recommend"}, pyx.JsonKV{K: "enough_data", V: true},
			pyx.JsonKV{K: "direction", V: "off"}, pyx.JsonKV{K: "command", V: ""},
			pyx.JsonKV{K: "headline", V: head("; remove ")},
			pyx.JsonKV{K: "tradeoff", V: "Token Optimizer did not set this key, so it cannot remove it: delete " +
				ssSCKey + " from settings.json by hand."},
			pyx.JsonKV{K: "reason", V: dReason})
	}
	if action == "disable" {
		return item("off", pyx.JsonKV{K: "state", V: "recommend"}, pyx.JsonKV{K: "enough_data", V: true},
			pyx.JsonKV{K: "direction", V: "off"}, pyx.JsonKV{K: "command", V: cli + " subagent-cache disable"},
			pyx.JsonKV{K: "headline", V: head("; turn off:")}, pyx.JsonKV{K: "reason", V: dReason})
	}
	recommended := "off"
	if mcScIs1h(current) {
		recommended = "1h"
	}
	if recV == nil {
		stateName := pyx.PtQGet(st, "state", nil)
		if !pyx.PtQTruthy(stateName) {
			stateName = ""
		}
		reason := pyx.PtQGet(st, "reason", nil)
		switch stateName {
		case "opted-out", "env-override", "external-setting":
			if !pyx.PtQTruthy(reason) {
				reason = stateName
			}
			return item(recommended, pyx.JsonKV{K: "state", V: "not_applicable"}, pyx.JsonKV{K: "enough_data", V: true},
				pyx.JsonKV{K: "headline", V: ""}, pyx.JsonKV{K: "reason", V: reason})
		}
		if !pyx.PtQTruthy(reason) {
			reason = "user-set"
		}
		return item(recommended, pyx.JsonKV{K: "state", V: "keep"}, pyx.JsonKV{K: "enough_data", V: true},
			pyx.JsonKV{K: "headline", V: "you set the key yourself; left alone"}, pyx.JsonKV{K: "reason", V: reason})
	}
	headline := head("; nothing to do")
	if headline == "" {
		headline = "your current setting fits your usage"
	}
	if rest, ok := strings.CutPrefix(headline, "would not pay: "); ok {
		headline = "a 1 hour cache would not pay on your usage (" + rest + ")"
	}
	return item(recommended, pyx.JsonKV{K: "state", V: "keep"}, pyx.JsonKV{K: "enough_data", V: true},
		pyx.JsonKV{K: "headline", V: headline}, pyx.JsonKV{K: "reason", V: dReason})
}

// ---- history -------------------------------------------------------------------------

// mcRecsParseHistory is the json.loads list of _recs_read_history over the
// non-blank lines: an empty history when any line does not decode. A line
// json.loads may read differently (deep nesting: RecursionError, a huge int:
// ValueError) is never written by this tool and also reads as an empty history.
func mcRecsParseHistory(lines []string) []any {
	out := []any{}
	for _, l := range lines {
		v, err := pyx.JsonLoads(l)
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
	for _, l := range pyx.SplitLines(text) {
		if pyx.StripSpace(l) != "" {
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

func mcRecsPlanHistory(x *mcScEnv, entry pyx.JsonObj) mcRecsHistPlan {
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
	_ = platform.WriteStringAtomic(path, strings.Join(p.rewrite, "\r\n")+"\r\n", 0o600)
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
	v := pyx.RoundN(pyx.Fl(value), 2).Float()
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
	k := func(n int64) string { return pyx.Itoa64(mcScFloorDiv(n, 1000)) + "K" }
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return k(1)
		}
		return k(0)
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.PtQFail("int() of an unusual str")
		}
		if !valid {
			return x
		}
		return k(n)
	case []any, pyx.JsonObj:
		pyx.PtQFail("str() of a container") // TypeError, then its repr
	}
	n, ok := pyx.PtQNumOf(v)
	if !ok {
		pyx.PtQFail("int() of an unexpected type")
	}
	if !n.IsF {
		return k(n.I)
	}
	f := n.Float()
	switch {
	case math.IsNaN(f):
		return "nan" // ValueError: str(nan)
	case math.IsInf(f, 0) || math.Abs(f) >= 9.2e18:
		pyx.PtQFail("int() of a float beyond int64") // OverflowError escapes
	}
	return k(pyx.TruncInt(f))
}

// mcRecsWins is _recs_wins(items, now) over the history lines. A Python
// exception is errRecsMalformed.
func mcRecsWins(items []pyx.JsonObj, lines []any, now float64) ([]any, error) {
	wins := []any{}
	for _, it := range items {
		iid, _ := pyx.PtQGet(it, "id", nil).(string)
		nums, _ := pyx.PtQGet(it, "numbers", nil).(pyx.JsonObj)
		var pending pyx.JsonObj
		var adopted *float64
		for _, lnV := range lines {
			ln, isObj := lnV.(pyx.JsonObj)
			if !isObj {
				return nil, errRecsMalformed // ln.get: AttributeError
			}
			var entries pyx.JsonObj
			if v := pyx.PtQGet(ln, "items", nil); pyx.PtQTruthy(v) {
				o, isObj := v.(pyx.JsonObj)
				if !isObj {
					return nil, errRecsMalformed
				}
				entries = o
			}
			ent, isObj := pyx.PtQGet(entries, iid, nil).(pyx.JsonObj)
			if !isObj {
				continue
			}
			ts, st := pyx.FloatAny(pyx.PtQGet(ln, "ts", nil))
			if st != pyx.FloatOK {
				continue
			}
			if pending == nil {
				state, _ := pyx.PtQGet(ent, "state", nil).(string)
				rec := pyx.PtQGet(ent, "recommended", nil)
				if state == "recommend" && rec != nil && !mcRecsSettingMatches(iid, pyx.PtQGet(ent, "setting", nil), rec) {
					pending = ent
				}
				continue
			}
			if adopted == nil && mcRecsSettingMatches(iid, pyx.PtQGet(ent, "setting", nil), pyx.PtQGet(pending, "recommended", nil)) {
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
		recommended := pyx.PtQGet(pending, "recommended", nil)
		if !mcRecsSettingMatches(iid, pyx.PtQGet(nums, "setting", nil), recommended) {
			continue
		}
		if !pyx.PtQTruthy(pyx.PtQGet(it, "enough_data", nil)) {
			continue
		}
		before, st := pyx.FloatAny(pyx.PtQGet(pending, "measure", nil))
		if st != pyx.FloatOK {
			continue
		}
		after, st := pyx.FloatAny(pyx.PtQGet(nums, "measure", nil))
		if st != pyx.FloatOK {
			continue
		}
		improved := mcRecsImproved(iid, recommended, before, after)
		wins = append(wins, pyx.JsonObj{{K: "id", V: iid}, {K: "since_ts", V: *adopted}, {K: "before", V: before},
			{K: "after", V: after}, {K: "improved", V: improved},
			{K: "line", V: mcRecsWinLine(iid, recommended, before, after, improved, *adopted)}})
	}
	return wins, nil
}

// ---- refresh -------------------------------------------------------------------------

// mcRecsRefresh is usage_recommendations_refresh(token=env or None): the
// record, or nil when another refresh holds the lock.
func mcRecsRefresh(x *mcScEnv) pyx.JsonObj {
	c := x.c
	now := mcScNow()
	lock := filepath.Join(x.e.SnapDir, ssRecsLockName)
	token, _ := c.env.Getenv(ssRecsToken)
	owned := false
	if token != "" {
		data, err := os.ReadFile(lock)
		if err != nil {
			return nil
		}
		if !utf8.Valid(data) {
			mcFail("the recommendations refresh lock file is not UTF-8") // UnicodeDecodeError: a traceback
		}
		if pyx.StripSpace(string(data)) != token {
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
	var items []pyx.JsonObj
	partial := false
	for _, build := range []func() pyx.JsonObj{
		func() pyx.JsonObj { return mcRecsCompactItem(x) },
		func() pyx.JsonObj { return mcRecsSubagentItem(x, now, &scan) },
	} {
		it := build()
		partial = partial || pyx.PtQTruthy(pyx.PtQGet(it, "partial", nil))
		items = append(items, ssObjDel(it, "partial"))
	}
	hist := pyx.JsonObj{}
	for _, it := range items {
		nums, _ := pyx.PtQGet(it, "numbers", nil).(pyx.JsonObj)
		id, _ := pyx.PtQGet(it, "id", nil).(string)
		hist = quality.JsonObjSet(hist, id, pyx.JsonObj{{K: "state", V: pyx.PtQGet(it, "state", nil)},
			{K: "setting", V: pyx.PtQGet(nums, "setting", nil)},
			{K: "recommended", V: pyx.PtQGet(nums, "recommended", nil)},
			{K: "measure", V: pyx.PtQGet(nums, "measure", nil)}})
	}
	plan := mcRecsPlanHistory(x, pyx.JsonObj{{K: "ts", V: now}, {K: "items", V: hist}})
	wins, err := mcRecsWins(items, plan.after, now)
	if err != nil {
		mcFail(err.Error()) // no try: a traceback
	}

	// Write, in Python's order.
	writing = true
	recordPath := filepath.Join(x.e.SnapDir, ssRecsRecordName)
	if ssRecsReadRecord(c) == nil {
		ssMiscWriteJSONAtomic(recordPath, pyx.JsonObj{{K: "schema", V: int64(1)}, {K: "measured_ts", V: now},
			{K: "window_days", V: int64(mcRecsWindowDays)}, {K: "complete", V: false}, {K: "provisional", V: true},
			{K: "items", V: []any{}}, {K: "wins", V: []any{}}}, ".usage_recs.")
	}
	if scan != nil {
		scan.commit(x)
	}
	plan.commit(x)
	// The wins read the history as it now is; where that raises, or this port
	// cannot judge it, the wins measured before the write stand.
	_ = platform.CatchSkip(func() {
		if w, err := mcRecsWins(items, mcRecsReadHistory(x), now); err == nil {
			wins = w
		}
	})
	itemsAny := make([]any, len(items))
	for i, it := range items {
		itemsAny[i] = it
	}
	rec := pyx.JsonObj{{K: "schema", V: int64(1)}, {K: "measured_ts", V: now}, {K: "window_days", V: int64(mcRecsWindowDays)},
		{K: "complete", V: !partial}, {K: "items", V: itemsAny}, {K: "wins", V: wins}}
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
			x.line(quality.JsonDumpsIndent(mcScNoneObj(rec), true))
			return 0
		}
		switch {
		case rec == nil:
			x.line("[Token Optimizer] usage recommendations: skipped (another refresh is running)")
		case pyx.PtQTruthy(pyx.PtQGet(rec, "complete", nil)):
			x.line("[Token Optimizer] usage recommendations: measured")
		default:
			x.line("[Token Optimizer] usage recommendations: incomplete; it retries tomorrow")
		}
		return 0
	}
	blk := mcRecsBlock(x)
	if asJSON {
		x.line(quality.JsonDumpsIndent(blk, true))
		return 0
	}
	x.line("\n[Token Optimizer] usage recommendations (measured daily; estimates only)")
	printed := false
	items, isList := pyx.PtQGet(blk, "items", nil).([]any)
	if !isList {
		pyx.PtQFail("record items that are not a list")
	}
	for _, it := range items {
		ln, ok, err := mcRecsItemLine(it)
		if err != nil {
			mcFail(err.Error()) // no try: a traceback
		}
		if ok {
			x.line("  " + ln)
			printed = true
		}
	}
	wins, isList := pyx.PtQGet(blk, "wins", nil).([]any)
	if !isList {
		pyx.PtQFail("record wins that are not a list")
	}
	for _, wV := range wins {
		w, isObj := wV.(pyx.JsonObj)
		if !isObj {
			mcFail(errRecsMalformed.Error()) // w.get: AttributeError
		}
		if l := pyx.PtQGet(w, "line", nil); pyx.PtQTruthy(l) {
			x.line("  " + pyx.PtQStr(l))
			printed = true
		}
	}
	if !printed {
		x.line("  no usage recommendations yet -- the daily measurement runs in the background")
	}
	x.line("")
	return 0
}

// mcScNoneObj is `rec or {}`.
func mcScNoneObj(o pyx.JsonObj) pyx.JsonObj {
	if len(o) == 0 {
		return pyx.JsonObj{}
	}
	return o
}

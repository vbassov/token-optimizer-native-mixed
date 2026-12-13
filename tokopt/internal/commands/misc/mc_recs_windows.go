//go:build windows

package cmdmisc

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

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
	mcRecsAdviceMinSess  = 3                                     // _ADVICE_MIN_SESSIONS
)

// ---- block / item line / covers ------------------------------------------------------

// ---- items ---------------------------------------------------------------------------

// mcRecsWith is dict(base, **kw) where kw may replace base keys in place.
func mcRecsWith(base pyx.Dict, kw ...pyx.DictItem) pyx.Dict {
	out := settings.SsObjCopy(base)
	for _, kv := range kw {
		out = quality.JsonObjSet(out, kv.K, kv.V)
	}
	return out
}

// mcRecsCompactItem is _recs_compact_item(now).
func mcRecsCompactItem(x *keepwarm.McScEnv) pyx.Dict {
	base := pyx.Dict{{K: "id", V: "compact_window"}, {K: "direction", V: "smaller"}, {K: "command", V: ""},
		{K: "tradeoff", V: "Compaction can drop early instructions."}}
	rep := mcCompactAdviceDL(x.E, ledger.McRecsWindowDays,
		time.Now().Add(time.Duration(mcRecsCompactBudget*float64(time.Second))))
	obj := rep.Obj
	days := max(1, ledger.SsPyIntOr(pyx.DictGetOr(obj, "days", nil), ledger.McRecsWindowDays))
	sessions := rep.replayed
	totalCR := rep.totalCacheRead
	var current any = rep.defaultTokens
	var measure any
	if sessions != 0 {
		measure = pyx.RoundN(pyx.Fl(float64(totalCR)/float64(sessions)), 1).Float()
	}
	truncated := pyx.PtQTruthy(pyx.DictGetOr(obj, "truncated", nil))
	windows, _ := pyx.DictGetOr(obj, "windows", nil).([]any)
	numbers := pyx.Dict{{K: "setting", V: current}, {K: "recommended", V: current}, {K: "measure", V: measure},
		{K: "sessions", V: sessions}, {K: "cache_read_tokens", V: totalCR}, {K: "window_days", V: days}}
	item := func(kw ...pyx.DictItem) pyx.Dict {
		return mcRecsWith(append(settings.SsObjCopy(base), pyx.DictItem{K: "numbers", V: numbers}, pyx.DictItem{K: "partial", V: truncated}), kw...)
	}
	if pyx.PtQTruthy(pyx.DictGetOr(obj, "too_thin", nil)) || len(windows) == 0 {
		return item(pyx.DictItem{K: "state", V: "not_enough_data"}, pyx.DictItem{K: "enough_data", V: false},
			pyx.DictItem{K: "headline", V: "not enough session history to judge yet"},
			pyx.DictItem{K: "reason", V: pyx.Itoa64(sessions) + " sessions replayed, need at least " +
				strconv.Itoa(mcRecsAdviceMinSess) + " and one compaction"})
	}
	if truncated {
		return item(pyx.DictItem{K: "state", V: "not_enough_data"}, pyx.DictItem{K: "enough_data", V: false},
			pyx.DictItem{K: "headline", V: "the last measurement did not finish"},
			pyx.DictItem{K: "reason", V: "the replay ran out of time before the whole window was read; it is retried tomorrow"})
	}
	type cand struct {
		w      pyx.Dict
		perDay float64
		net    float64
		window int64
	}
	var eligible []cand
	for _, wV := range windows {
		w, isObj := wV.(pyx.Dict)
		if !isObj {
			pyx.Fail("compact_advice window that is not a dict")
		}
		if pyx.PtQTruthy(pyx.DictGetOr(w, "reference", nil)) {
			continue
		}
		net := ledger.SsPyFloatOr(pyx.DictGetOr(w, "net_usd_unrounded", nil))
		if net <= 0 {
			continue
		}
		perDay := float64(ledger.SsPyIntOr(pyx.DictGetOr(w, "extra_compactions", nil), 0)) / float64(days)
		if perDay > mcRecsMaxExtraPerDay {
			continue
		}
		if ledger.SsPyFloatOr(pyx.DictGetOr(w, "avoided_share_pct", nil)) < mcRecsMinSharePct {
			continue
		}
		win, isInt := pyx.DictGetOr(w, "window", nil).(int64)
		if !isInt {
			pyx.Fail("compact_advice window size that is not an int")
		}
		eligible = append(eligible, cand{w, perDay, net, win})
	}
	if len(eligible) == 0 {
		return item(pyx.DictItem{K: "state", V: "keep"}, pyx.DictItem{K: "enough_data", V: true},
			pyx.DictItem{K: "headline", V: "your current setting fits your usage"},
			pyx.DictItem{K: "reason", V: "no candidate cleared the bar: positive priced net, <=5 extra compactions a day, >=10% of cache reads avoided"})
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
	share := pyx.DictGetOr(best.w, "avoided_share_pct", nil)
	netUSD := pyx.DictGetOr(best.w, "net_usd", nil)
	numbers = quality.JsonObjSet(numbers, "recommended", best.window)
	numbers = append(numbers, pyx.DictItem{K: "avoided_share_pct", V: share}, pyx.DictItem{K: "net_usd", V: netUSD},
		pyx.DictItem{K: "extra_compactions_per_day", V: pyx.RoundN(pyx.Fl(best.perDay), 2).Float()})
	curK := "your current window"
	if pyx.PtQTruthy(current) {
		curK = pyx.Itoa64(ledger.McScFloorDiv(rep.defaultTokens, 1000)) + "K"
	}
	shareF, st := pyx.FloatAny(share)
	netF, st2 := pyx.FloatAny(netUSD)
	if st != pyx.FloatOK || st2 != pyx.FloatOK {
		pyx.Fail("compact_advice numbers that are not floats")
	}
	headline := "compacting at " + pyx.Itoa64(ledger.McScFloorDiv(best.window, 1000)) + "K instead of " + curK +
		" would have avoided about " + strconv.FormatFloat(shareF, 'f', 0, 64) + "% of cache-read tokens (" +
		mcAdviceUSD(netF) + " net, ~" + strconv.FormatFloat(best.perDay, 'f', 1, 64) +
		" extra compactions a day; estimate, last " + pyx.Itoa64(days) + " days)"
	return item(pyx.DictItem{K: "state", V: "recommend"}, pyx.DictItem{K: "enough_data", V: true},
		pyx.DictItem{K: "command", V: "/autocompact " + pyx.Itoa64(best.window)},
		pyx.DictItem{K: "headline", V: headline},
		pyx.DictItem{K: "reason", V: "best priced net among candidates inside the caps"})
}

// mcRecsStatus is subagent_cache_status(now, use_cache=True): the class name
// of the exception that escapes it, "" when it returned.
func mcRecsStatus(x *keepwarm.McScEnv, now float64) (pyx.Dict, string) {
	st, err := ledger.McScStatus(x, now, true)
	if err != nil {
		return nil, err.Error()
	}
	return st, ""
}

// mcRecsSubagentItem is _recs_subagent_item(now). A scan it runs is left in
// *scan (its verdict not yet written; x judges as if it were).
func mcRecsSubagentItem(x *keepwarm.McScEnv, now float64, scan **ledger.McScScan) pyx.Dict {
	c := x.C
	base := pyx.Dict{{K: "id", V: "subagent_cache"}, {K: "direction", V: ""}, {K: "command", V: ""}, {K: "tradeoff", V: ""}}
	marker := ledger.SsSCReadMarker(c)
	var current any
	if v, _ := settings.SsReadSettingsChecked(c); v != nil {
		if o, isObj := v.(pyx.Dict); isObj {
			current, _ = pyx.DictGet(o, ledger.SsSCKey)
		}
	}
	var since *float64
	if ledger.SsSCState(marker) == "set" && ledger.McScIs1h(current) {
		v, has := pyx.DictGet(marker, "set_ts")
		if !has { // marker["set_ts"]: KeyError, caught by _recs_refresh_locked
			return pyx.Dict{{K: "id", V: "unknown"}, {K: "state", V: "not_enough_data"}, {K: "headline", V: ""},
				{K: "numbers", V: pyx.Dict{}}, {K: "command", V: ""}, {K: "direction", V: ""}, {K: "enough_data", V: false},
				{K: "reason", V: "builder failed: KeyError"}}
		}
		if f, st := pyx.FloatAny(v); st == pyx.FloatOK {
			since = &f
		}
	}
	partial := false
	vstate, vrec := ledger.McScVerdictFor(x, now, since)
	if vstate != "fresh" {
		partial = true
		if s := ledger.McScScanCompute(x, now, since, ""); s != nil {
			*scan = s
			x.Verdict, x.HaveVerdict = s.Rec, true
			partial = !pyx.PtQTruthy(pyx.DictGetOr(s.Rec, "complete", nil))
		}
	} else if !pyx.PtQTruthy(pyx.DictGetOr(vrec, "complete", nil)) {
		partial = true
	}
	st, exc := mcRecsStatus(x, now)
	if exc != "" {
		return mcRecsWith(base, pyx.DictItem{K: "state", V: "not_enough_data"}, pyx.DictItem{K: "enough_data", V: false},
			pyx.DictItem{K: "headline", V: "the cache payoff could not be read"}, pyx.DictItem{K: "numbers", V: pyx.Dict{}},
			pyx.DictItem{K: "partial", V: true}, pyx.DictItem{K: "reason", V: "status unavailable: " + exc})
	}
	var payoff pyx.Dict
	switch pyx.DictGetOr(st, "payoff_source", nil) {
	case "live", "cached":
		payoff, _ = pyx.DictGetOr(st, "payoff", nil).(pyx.Dict)
	}
	recV, _ := pyx.DictGetOr(st, "recommendation", nil).(pyx.Dict)
	action, _ := pyx.DictGetOr(recV, "action", nil).(string)
	line := ""
	if l := pyx.DictGetOr(recV, "line", nil); pyx.PtQTruthy(l) {
		s, isStr := l.(string)
		if !isStr {
			pyx.Fail("recommendation line that is not a str")
		}
		line = s
	}
	cli := "python3 " + codemap.ChShlexQuote(sessionstart.DmnMeasurePy(c))
	if dbcore.RpScriptGone(c.Plan.Root, "measure.py") {
		cli = codemap.ChShlexQuote(settings.RpBinPath(c.Plan.Root))
	}
	numbers := pyx.Dict{{K: "setting", V: current}, {K: "recommended", V: nil}, {K: "measure", V: nil}}
	if payoff != nil {
		numbers = quality.JsonObjSet(numbers, "measure", pyx.DictGetOr(payoff, "net_usd_est", nil))
		numbers = append(numbers, pyx.DictItem{K: "subagent_requests", V: pyx.DictGetOr(payoff, "subagent_requests", nil)},
			pyx.DictItem{K: "savings_usd_est", V: pyx.DictGetOr(payoff, "savings_usd_est", nil)},
			pyx.DictItem{K: "premium_usd_est", V: pyx.DictGetOr(payoff, "extra_write_cost_usd_est", nil)})
	}
	item := func(recommended any, kw ...pyx.DictItem) pyx.Dict {
		nums := quality.JsonObjSet(settings.SsObjCopy(numbers), "recommended", recommended)
		return mcRecsWith(append(settings.SsObjCopy(base), pyx.DictItem{K: "numbers", V: nums}, pyx.DictItem{K: "partial", V: partial}), kw...)
	}
	if payoff == nil {
		reason := line
		if reason == "" {
			reason = "the payoff scan has not finished yet"
		}
		return item(nil, pyx.DictItem{K: "state", V: "not_enough_data"}, pyx.DictItem{K: "enough_data", V: false},
			pyx.DictItem{K: "headline", V: "not enough data yet"}, pyx.DictItem{K: "reason", V: reason})
	}
	decision := ledger.McScJudgeStrict(payoff)
	dReason := pyx.DictGetOr(decision, "reason", nil)
	if s, _ := pyx.DictGetOr(decision, "decision", nil).(string); s == "not-enough-data" {
		return item(nil, pyx.DictItem{K: "state", V: "not_enough_data"}, pyx.DictItem{K: "enough_data", V: false},
			pyx.DictItem{K: "headline", V: "not enough subagent history to judge yet"}, pyx.DictItem{K: "reason", V: dReason})
	}
	head := func(sep string) string {
		h, _, _ := strings.Cut(line, sep)
		return posttool.StripSpaceRight(h)
	}
	if action == "enable" {
		return item("1h", pyx.DictItem{K: "state", V: "recommend"}, pyx.DictItem{K: "enough_data", V: true},
			pyx.DictItem{K: "direction", V: "on"}, pyx.DictItem{K: "command", V: cli + " subagent-cache enable"},
			pyx.DictItem{K: "headline", V: head("; turn on:")}, pyx.DictItem{K: "reason", V: dReason})
	}
	if action == "disable" && pyx.PtQTruthy(pyx.DictGetOr(recV, "manual", nil)) {
		return item("off", pyx.DictItem{K: "state", V: "recommend"}, pyx.DictItem{K: "enough_data", V: true},
			pyx.DictItem{K: "direction", V: "off"}, pyx.DictItem{K: "command", V: ""},
			pyx.DictItem{K: "headline", V: head("; remove ")},
			pyx.DictItem{K: "tradeoff", V: "Token Optimizer did not set this key, so it cannot remove it: delete " +
				ledger.SsSCKey + " from settings.json by hand."},
			pyx.DictItem{K: "reason", V: dReason})
	}
	if action == "disable" {
		return item("off", pyx.DictItem{K: "state", V: "recommend"}, pyx.DictItem{K: "enough_data", V: true},
			pyx.DictItem{K: "direction", V: "off"}, pyx.DictItem{K: "command", V: cli + " subagent-cache disable"},
			pyx.DictItem{K: "headline", V: head("; turn off:")}, pyx.DictItem{K: "reason", V: dReason})
	}
	recommended := "off"
	if ledger.McScIs1h(current) {
		recommended = "1h"
	}
	if recV == nil {
		stateName := pyx.DictGetOr(st, "state", nil)
		if !pyx.PtQTruthy(stateName) {
			stateName = ""
		}
		reason := pyx.DictGetOr(st, "reason", nil)
		switch stateName {
		case "opted-out", "env-override", "external-setting":
			if !pyx.PtQTruthy(reason) {
				reason = stateName
			}
			return item(recommended, pyx.DictItem{K: "state", V: "not_applicable"}, pyx.DictItem{K: "enough_data", V: true},
				pyx.DictItem{K: "headline", V: ""}, pyx.DictItem{K: "reason", V: reason})
		}
		if !pyx.PtQTruthy(reason) {
			reason = "user-set"
		}
		return item(recommended, pyx.DictItem{K: "state", V: "keep"}, pyx.DictItem{K: "enough_data", V: true},
			pyx.DictItem{K: "headline", V: "you set the key yourself; left alone"}, pyx.DictItem{K: "reason", V: reason})
	}
	headline := head("; nothing to do")
	if headline == "" {
		headline = "your current setting fits your usage"
	}
	if rest, ok := strings.CutPrefix(headline, "would not pay: "); ok {
		headline = "a 1 hour cache would not pay on your usage (" + rest + ")"
	}
	return item(recommended, pyx.DictItem{K: "state", V: "keep"}, pyx.DictItem{K: "enough_data", V: true},
		pyx.DictItem{K: "headline", V: headline}, pyx.DictItem{K: "reason", V: dReason})
}

// ---- history -------------------------------------------------------------------------

// mcRecsParseHistory is the json.loads list of _recs_read_history over the
// non-blank lines: an empty history when any line does not decode. A line
// json.loads may read differently (deep nesting: RecursionError, a huge int:
// ValueError) is never written by this tool and also reads as an empty history.
func mcRecsParseHistory(lines []string) []any {
	out := []any{}
	for _, l := range lines {
		v, err := pyx.Loads(l)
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
func mcRecsReadHistory(x *keepwarm.McScEnv) []any {
	data, err := os.ReadFile(filepath.Join(x.E.SnapDir, mcRecsHistoryName))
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

func mcRecsPlanHistory(x *keepwarm.McScEnv, entry pyx.Dict) mcRecsHistPlan {
	var b strings.Builder
	codemap.DumpsCompact(&b, entry)
	plan := mcRecsHistPlan{line: b.String()}
	data, err := os.ReadFile(filepath.Join(x.E.SnapDir, mcRecsHistoryName))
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
func (p mcRecsHistPlan) commit(x *keepwarm.McScEnv) {
	if p.skip {
		return
	}
	path := filepath.Join(x.E.SnapDir, mcRecsHistoryName)
	if os.MkdirAll(x.E.SnapDir, 0o777) != nil {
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
			return ledger.McScIs1h(setting)
		case "off":
			return !ledger.McScIs1h(setting)
		}
		return false
	}
	return ledger.SsPyEq(setting, recommended)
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

// McRecsUSD is _recs_usd(value, plus).
func McRecsUSD(value float64, plus bool) string {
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
	return sign + "$" + ledger.SsFmt2(math.Abs(v))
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
					McRecsUSD(after, true) + " over the last 30 days (projected " +
					McRecsUSD(before, true) + "; " + tail + ")."
			}
			return "Subagent cache: since you set it to 1 hour on " + date + ", the measured net is " +
				McRecsUSD(after, true) + " over the last 30 days -- the projected " +
				McRecsUSD(before, true) + " did not hold (" + tail + ")."
		}
		if improved {
			return "Subagent cache: since you turned it off on " + date + ", the 1-hour cache still " +
				"would not pay (net " + McRecsUSD(after, false) + "; " + tail + ")."
		}
		return "Subagent cache: since you turned it off on " + date + ", the estimate moved to " +
			McRecsUSD(after, true) + " -- the 1-hour cache may be worth another look (" + tail + ")."
	}
	return ""
}

// mcRecsKLabel is f"{int(recommended) // 1000}K", or str(recommended) where
// int() raises TypeError / ValueError.
func mcRecsKLabel(v any) string {
	k := func(n int64) string { return pyx.Itoa64(ledger.McScFloorDiv(n, 1000)) + "K" }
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
			pyx.Fail("int() of an unusual str")
		}
		if !valid {
			return x
		}
		return k(n)
	case []any, pyx.Dict:
		pyx.Fail("str() of a container") // TypeError, then its repr
	}
	n, ok := pyx.NumOf(v)
	if !ok {
		pyx.Fail("int() of an unexpected type")
	}
	if !n.IsF {
		return k(n.I)
	}
	f := n.Float()
	switch {
	case math.IsNaN(f):
		return "nan" // ValueError: str(nan)
	case math.IsInf(f, 0) || math.Abs(f) >= 9.2e18:
		pyx.Fail("int() of a float beyond int64") // OverflowError escapes
	}
	return k(pyx.TruncInt(f))
}

// mcRecsWins is _recs_wins(items, now) over the history lines. A Python
// exception is ledger.ErrRecsMalformed.
func mcRecsWins(items []pyx.Dict, lines []any, now float64) ([]any, error) {
	wins := []any{}
	for _, it := range items {
		iid, _ := pyx.DictGetOr(it, "id", nil).(string)
		nums, _ := pyx.DictGetOr(it, "numbers", nil).(pyx.Dict)
		var pending pyx.Dict
		var adopted *float64
		for _, lnV := range lines {
			ln, isObj := lnV.(pyx.Dict)
			if !isObj {
				return nil, ledger.ErrRecsMalformed // ln.get: AttributeError
			}
			var entries pyx.Dict
			if v := pyx.DictGetOr(ln, "items", nil); pyx.PtQTruthy(v) {
				o, isObj := v.(pyx.Dict)
				if !isObj {
					return nil, ledger.ErrRecsMalformed
				}
				entries = o
			}
			ent, isObj := pyx.DictGetOr(entries, iid, nil).(pyx.Dict)
			if !isObj {
				continue
			}
			ts, st := pyx.FloatAny(pyx.DictGetOr(ln, "ts", nil))
			if st != pyx.FloatOK {
				continue
			}
			if pending == nil {
				state, _ := pyx.DictGetOr(ent, "state", nil).(string)
				rec := pyx.DictGetOr(ent, "recommended", nil)
				if state == "recommend" && rec != nil && !mcRecsSettingMatches(iid, pyx.DictGetOr(ent, "setting", nil), rec) {
					pending = ent
				}
				continue
			}
			if adopted == nil && mcRecsSettingMatches(iid, pyx.DictGetOr(ent, "setting", nil), pyx.DictGetOr(pending, "recommended", nil)) {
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
		recommended := pyx.DictGetOr(pending, "recommended", nil)
		if !mcRecsSettingMatches(iid, pyx.DictGetOr(nums, "setting", nil), recommended) {
			continue
		}
		if !pyx.PtQTruthy(pyx.DictGetOr(it, "enough_data", nil)) {
			continue
		}
		before, st := pyx.FloatAny(pyx.DictGetOr(pending, "measure", nil))
		if st != pyx.FloatOK {
			continue
		}
		after, st := pyx.FloatAny(pyx.DictGetOr(nums, "measure", nil))
		if st != pyx.FloatOK {
			continue
		}
		improved := mcRecsImproved(iid, recommended, before, after)
		wins = append(wins, pyx.Dict{{K: "id", V: iid}, {K: "since_ts", V: *adopted}, {K: "before", V: before},
			{K: "after", V: after}, {K: "improved", V: improved},
			{K: "line", V: mcRecsWinLine(iid, recommended, before, after, improved, *adopted)}})
	}
	return wins, nil
}

// ---- refresh -------------------------------------------------------------------------

// mcRecsRefresh is usage_recommendations_refresh(token=env or None): the
// record, or nil when another refresh holds the lock.
func mcRecsRefresh(x *keepwarm.McScEnv) pyx.Dict {
	c := x.C
	now := ledger.McScNow()
	lock := filepath.Join(x.E.SnapDir, analytics.SsRecsLockName)
	token, _ := c.Env.Getenv(analytics.SsRecsToken)
	owned := false
	if token != "" {
		data, err := os.ReadFile(lock)
		if err != nil {
			return nil
		}
		if !utf8.Valid(data) {
			ledger.McFail("the recommendations refresh lock file is not UTF-8") // UnicodeDecodeError: a traceback
		}
		if pyx.StripSpace(string(data)) != token {
			return nil
		}
	} else {
		t, ok := ledger.SsMiscLockAcquire(lock, analytics.SsRecsLockStale, now)
		if !ok {
			return nil
		}
		token, owned = t, true
	}
	// The heartbeat stops before each release: it never refreshes a lock
	// file another job created after the release.
	stopHeartbeat := ledger.SsMiscLockHeartbeat(lock, token)
	defer stopHeartbeat()
	var scan *ledger.McScScan
	writing := false
	defer func() {
		if r := recover(); r != nil {
			if !writing {
				if scan != nil {
					scan.Abandon()
				}
				if owned {
					func() {
						defer func() { _ = recover() }()
						stopHeartbeat()
						ledger.SsMiscLockRelease(lock, token)
					}()
				}
			}
			panic(r)
		}
	}()

	// Measure: nothing is written before this block ends.
	var items []pyx.Dict
	partial := false
	for _, build := range []func() pyx.Dict{
		func() pyx.Dict { return mcRecsCompactItem(x) },
		func() pyx.Dict { return mcRecsSubagentItem(x, now, &scan) },
	} {
		it := build()
		partial = partial || pyx.PtQTruthy(pyx.DictGetOr(it, "partial", nil))
		items = append(items, settings.SsObjDel(it, "partial"))
	}
	hist := pyx.Dict{}
	for _, it := range items {
		nums, _ := pyx.DictGetOr(it, "numbers", nil).(pyx.Dict)
		id, _ := pyx.DictGetOr(it, "id", nil).(string)
		hist = quality.JsonObjSet(hist, id, pyx.Dict{{K: "state", V: pyx.DictGetOr(it, "state", nil)},
			{K: "setting", V: pyx.DictGetOr(nums, "setting", nil)},
			{K: "recommended", V: pyx.DictGetOr(nums, "recommended", nil)},
			{K: "measure", V: pyx.DictGetOr(nums, "measure", nil)}})
	}
	plan := mcRecsPlanHistory(x, pyx.Dict{{K: "ts", V: now}, {K: "items", V: hist}})
	wins, err := mcRecsWins(items, plan.after, now)
	if err != nil {
		ledger.McFail(err.Error()) // no try: a traceback
	}

	// Write, in Python's order.
	writing = true
	recordPath := filepath.Join(x.E.SnapDir, ledger.SsRecsRecordName)
	if ledger.SsRecsReadRecord(c) == nil {
		ledger.SsMiscWriteJSONAtomic(recordPath, pyx.Dict{{K: "schema", V: int64(1)}, {K: "measured_ts", V: now},
			{K: "window_days", V: int64(ledger.McRecsWindowDays)}, {K: "complete", V: false}, {K: "provisional", V: true},
			{K: "items", V: []any{}}, {K: "wins", V: []any{}}}, ".usage_recs.")
	}
	if scan != nil {
		scan.Commit(x)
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
	rec := pyx.Dict{{K: "schema", V: int64(1)}, {K: "measured_ts", V: now}, {K: "window_days", V: int64(ledger.McRecsWindowDays)},
		{K: "complete", V: !partial}, {K: "items", V: itemsAny}, {K: "wins", V: wins}}
	ledger.SsMiscWriteJSONAtomic(recordPath, rec, ".usage_recs.")
	stopHeartbeat()
	ledger.SsMiscLockRelease(lock, token)
	return rec
}

// ---- the command ---------------------------------------------------------------------

func RunRecommendations(args []string) int {
	return keepwarm.McScWith(args, mcRecsCLI)
}

// mcRecsCLI is _recs_cli(["recommendations", *rest]).
func mcRecsCLI(x *keepwarm.McScEnv, rest []string) int {
	argv := append([]string{"recommendations"}, rest...)
	asJSON := settings.ContainsStr(argv, "--json")
	sub := "status"
	if len(argv) > 1 && !strings.HasPrefix(argv[1], "--") {
		sub = argv[1]
	}
	switch sub {
	case "status", "refresh":
	default:
		x.Line(keepwarm.McCmdText(x.C.Plan.Root, "usage: measure.py recommendations [status|refresh] [--json]"))
		return 2
	}
	if sub == "refresh" {
		rec := mcRecsRefresh(x)
		if asJSON {
			x.Line(quality.JsonDumpsIndent(mcScNoneObj(rec), true))
			return 0
		}
		switch {
		case rec == nil:
			x.Line("[Token Optimizer] usage recommendations: skipped (another refresh is running)")
		case pyx.PtQTruthy(pyx.DictGetOr(rec, "complete", nil)):
			x.Line("[Token Optimizer] usage recommendations: measured")
		default:
			x.Line("[Token Optimizer] usage recommendations: incomplete; it retries tomorrow")
		}
		return 0
	}
	blk := ledger.McRecsBlock(x)
	if asJSON {
		x.Line(quality.JsonDumpsIndent(blk, true))
		return 0
	}
	x.Line("\n[Token Optimizer] usage recommendations (measured daily; estimates only)")
	printed := false
	items, isList := pyx.DictGetOr(blk, "items", nil).([]any)
	if !isList {
		pyx.Fail("record items that are not a list")
	}
	for _, it := range items {
		ln, ok, err := ledger.McRecsItemLine(it)
		if err != nil {
			ledger.McFail(err.Error()) // no try: a traceback
		}
		if ok {
			x.Line("  " + ln)
			printed = true
		}
	}
	wins, isList := pyx.DictGetOr(blk, "wins", nil).([]any)
	if !isList {
		pyx.Fail("record wins that are not a list")
	}
	for _, wV := range wins {
		w, isObj := wV.(pyx.Dict)
		if !isObj {
			ledger.McFail(ledger.ErrRecsMalformed.Error()) // w.get: AttributeError
		}
		if l := pyx.DictGetOr(w, "line", nil); pyx.PtQTruthy(l) {
			x.Line("  " + pyx.Str(l))
			printed = true
		}
	}
	if !printed {
		x.Line("  no usage recommendations yet -- the daily measurement runs in the background")
	}
	x.Line("")
	return 0
}

// mcScNoneObj is `rec or {}`.
func mcScNoneObj(o pyx.Dict) pyx.Dict {
	if len(o) == 0 {
		return pyx.Dict{}
	}
	return o
}

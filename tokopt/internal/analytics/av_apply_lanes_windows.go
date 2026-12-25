//go:build windows

package analytics

// av_apply_lanes_windows.go: the plan lanes apply-safe adds after the skill and
// MCP items, and their apply / undo:
//
//	autocompact_advice.recommend / plan_item / apply_item / undo_item /
//	  _recent_sessions / _median_compaction_cost          avRecommend ... avCompactUndo
//	cold_guard.plan_item / apply_item / undo_item / _configured_mode
//	keepwarm_auto.plan_item / apply_item / undo_item / _mod_active /
//	  capped_forecast, keepwarm_economics.GapHistory      avKeepwarm*
//	lifecycle._settings_lock(user_initiated=True)          avSettingsLock

import (
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const (
	AvRecommendedWindow = 400000 // Claude Code's own default since 2.1.334: only a larger window gets the offer
	avSummaryTokens     = 20000
	avCompactText       = "Compacting earlier keeps less history in context. Token Optimizer saves a checkpoint before each compaction."
	AvEnvWindow         = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"
	AvEnvPct            = "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"
)

var (
	AvISOAwareRe = pyx.LazyRe(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d{1,6})?[+-]\d{2}:\d{2}$`)
	AvISONaiveRe = pyx.LazyRe(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d{1,6})?$`)
)

// AvParseAware parses an offset timestamp of the form AvISOAwareRe accepts.
func AvParseAware(s string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02T15:04:05.999999999-07:00", strings.Replace(s, " ", "T", 1))
	return t, err == nil
}

// avUTCNaiveUS is `_utc_naive(datetime.fromisoformat(s.replace('Z', '+00:00')))` as
// microseconds (a naive value is kept as it reads): ok=false is the ValueError the
// callers skip. A shape this port does not read hands off.
func avUTCNaiveUS(x *AvCtx, s string) (int64, bool) {
	s = strings.ReplaceAll(s, "Z", "+00:00")
	if AvISOAwareRe().MatchString(s) {
		if t, ok := AvParseAware(s); ok {
			return t.UnixMicro(), true
		}
	}
	if AvISONaiveRe().MatchString(s) {
		if t, err := time.Parse("2006-01-02T15:04:05.999999999", strings.Replace(s, " ", "T", 1)); err == nil {
			return t.UnixMicro(), true
		}
	}
	if _, st := quality.IsoEpoch(x.C.Env, s, false); st == quality.PtQISOInvalid {
		return 0, false
	}
	pyx.Fail("timestamp shape this port does not judge")
	return 0, false
}

type AvTurn struct {
	T       pyx.Dict
	Us      int64
	Context int64
	model   any
}

type AvSession struct {
	Turns  []AvTurn
	Bounds []int64
	Path   string
}

// avParseTurns is facade.parse_session_turns(path) as dicts.
func avParseTurns(x *AvCtx, path string) []pyx.Dict {
	if !quality.PtQExists(path) {
		return nil
	}
	v, ok := keepwarm.DmTurns(x.Sc.E, path)
	if !ok {
		pyx.Fail("parse_session_turns not answered natively")
	}
	list, ok := v.([]any)
	if !ok {
		pyx.Fail("parse_session_turns result that is not a list")
	}
	out := make([]pyx.Dict, 0, len(list))
	for _, e := range list {
		o, ok := e.(pyx.Dict)
		if !ok {
			pyx.Fail("turn that is not a dict")
		}
		out = append(out, o)
	}
	return out
}

// AvRecentSessions is autocompact_advice._recent_sessions(facade, days=days).
func AvRecentSessions(x *AvCtx, days int) []AvSession {
	cutoffT := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	cutoff := cutoffT.UnixMicro()
	db := avOpenTrendsRO(x, time.Second)
	rows, err := db.Query("SELECT DISTINCT jsonl_path FROM session_log WHERE COALESCE(last_activity_day,date) >= ? AND COALESCE(is_sidechain,0)=0",
		cutoffT.Format("2006-01-02"))
	db.Close()
	if err != nil {
		AvRaise("OperationalError")
	}
	var sessions []AvSession
	seen := map[string]bool{}
	for _, r := range rows {
		if !pyx.PtQTruthy(r[0]) {
			continue
		}
		path, ok := r[0].(string)
		if !ok {
			pyx.Fail("jsonl_path that is not a str")
		}
		var turns []AvTurn
		for _, t := range avParseTurns(x, path) {
			ts, has := pyx.DictGet(t, "timestamp")
			s, isStr := ts.(string)
			if !has || !isStr {
				continue // KeyError / AttributeError
			}
			us, ok := avUTCNaiveUS(x, s)
			if !ok || us < cutoff {
				continue
			}
			if rid := pyx.DictGetOr(t, "request_id", nil); pyx.PtQTruthy(rid) {
				key, isStr := rid.(string)
				if !isStr {
					pyx.Fail("request_id that is not a str")
				}
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			var ctx int64
			for _, k := range []string{"input_tokens", "cache_read", "cache_creation"} {
				ctx += max(0, AvIntOr0(pyx.DictGetOr(t, k, nil)))
			}
			turns = append(turns, AvTurn{T: t, Us: us, Context: ctx, model: pyx.DictGetOr(t, "model", nil)})
		}
		if len(turns) == 0 {
			continue
		}
		var bounds []int64
		for _, b := range ledger.ColCtdWalk(path, false).Compacts {
			if b >= cutoff {
				bounds = append(bounds, b)
			}
		}
		sessions = append(sessions, AvSession{Turns: turns, Bounds: bounds, Path: path})
	}
	return sessions
}

// avMedianCompactionCost is autocompact_advice._median_compaction_cost: has=false is None.
func avMedianCompactionCost(x *AvCtx) (float64, bool) {
	cutoff := dbcore.ISOFormat(avLocalDaysAgo(time.Now(), 30), time.Local)
	db := avOpenTrendsRO(x, time.Second)
	defer db.Close()
	var costs []float64
	for _, r := range avQuery(db, "SELECT cost_saved_usd FROM savings_events WHERE event_type='mod_compaction_cost' AND timestamp >= ? AND cost_saved_usd < 0", cutoff) {
		costs = append(costs, math.Abs(AvFloatOf(r[0])))
	}
	if len(costs) == 0 {
		return 0, false
	}
	sort.Float64s(costs)
	n := len(costs)
	if n%2 == 1 {
		return costs[n/2], true
	}
	return float64(costs[n/2-1]+costs[n/2]) / 2, true
}

// AvRecommend is autocompact_advice.recommend(facade): nil is None.
func AvRecommend(x *AvCtx) (advice pyx.Dict) {
	if _, has := os.LookupEnv(AvEnvWindow); has {
		return pyx.Dict{{K: "blocked", V: "env"}, {K: "text", V: "The environment override controls the compact window."}}
	}
	pctText := "The existing percentage override changes the effective compact window."
	if _, has := os.LookupEnv(AvEnvPct); has {
		return pyx.Dict{{K: "blocked", V: "env"}, {K: "text", V: pctText}}
	}
	if AvCatch(func() { advice = avRecommendBody(x, pctText) }) != "" {
		return nil
	}
	return advice
}

func avRecommendBody(x *AvCtx, pctText string) pyx.Dict {
	sessions := AvRecentSessions(x, 30)
	counts := map[string]int{}
	var order []string
	for _, s := range sessions {
		for _, t := range s.Turns {
			if !pyx.PtQTruthy(t.model) {
				continue
			}
			m, ok := t.model.(string)
			if !ok {
				pyx.Fail("model that is not a str")
			}
			if counts[m] == 0 {
				order = append(order, m)
			}
			counts[m]++
		}
	}
	if len(order) == 0 {
		return nil
	}
	model := order[0]
	for _, m := range order[1:] {
		if counts[m] > counts[model] {
			model = m
		}
	}
	if w := quality.ContextWindowForModelStr(x.C.Env, &model); w == nil || *w != 1000000 {
		return nil
	}
	var kept []AvSession
	for _, s := range sessions {
		var turns []AvTurn
		for _, t := range s.Turns {
			if m, _ := t.model.(string); m == model {
				turns = append(turns, t)
			}
		}
		if len(turns) > 0 {
			kept = append(kept, AvSession{Turns: turns, Bounds: s.Bounds, Path: s.Path})
		}
	}
	settings := quality.ReadSettingsJSON(x.C.Env)
	envV := pyx.DictGetOr(settings, "env", nil)
	if !pyx.PtQTruthy(envV) {
		envV = pyx.Dict{}
	}
	envO, ok := envV.(pyx.Dict)
	if !ok {
		AvRaise("AttributeError")
	}
	if pyx.DictGetOr(envO, AvEnvPct, nil) != nil {
		return pyx.Dict{{K: "blocked", V: "env"}, {K: "text", V: pctText}}
	}
	current := avSettingsOnlyWindow(x.C.Env, model, settings)
	if current <= AvRecommendedWindow {
		return nil
	}
	peaks := 0
	for _, s := range kept {
		peak := s.Turns[0].Context
		for _, t := range s.Turns[1:] {
			peak = max(peak, t.Context)
		}
		if peak >= AvRecommendedWindow {
			peaks++
		}
	}
	if peaks < 20 {
		return nil
	}
	target := int64(AvRecommendedWindow)
	gross := 0.0
	crossings, happened := int64(0), int64(0)
	for _, s := range kept {
		previous := int64(0)
		bi := 0
		for _, t := range s.Turns {
			for bi < len(s.Bounds) && s.Bounds[bi] <= t.Us {
				previous = 0
				bi++
			}
			ctx := t.Context
			if previous < target && target <= ctx {
				crossings++
			}
			previous = ctx
			if ctx > target {
				card := AvCard(x, t.model, true, float64(ctx))
				cr, ok := avRate(card, "cache_read")
				if card == nil || !ok {
					return nil
				}
				gross = float64(gross + float64(float64(ctx-target)*cr)/1000000)
			}
		}
		for _, b := range s.Bounds {
			for _, t := range s.Turns {
				if t.Us <= b {
					happened++
					break
				}
			}
		}
	}
	extra := max(0, crossings-happened)
	card := AvCard(x, model, true, float64(target))
	cost, haveCost := 0.0, true
	if extra != 0 {
		cost, haveCost = avMedianCompactionCost(x)
	}
	if !haveCost && card != nil {
		cr, ok1 := avRate(card, "cache_read")
		out, ok2 := avRate(card, "output")
		if ok1 && ok2 {
			cost = float64(float64(float64(target)*cr)+float64(avSummaryTokens*out)) / 1000000
			haveCost = true
		}
	}
	var write float64
	haveWrite := false
	if card != nil {
		if w, ok := avRate(card, "cache_write_1h"); ok {
			write, haveWrite = w, true
		} else if in, ok := avRate(card, "input"); ok {
			write, haveWrite = in*2, true
		}
	}
	if !haveWrite || !haveCost {
		return nil
	}
	own := float64(float64(extra) * float64(cost+float64(float64(float64(target)*.15)*write)/1000000))
	net := gross - own
	if net <= 0 {
		return nil
	}
	msV := pyx.DictGetOr(settings, "modelSettings", nil)
	if !pyx.PtQTruthy(msV) {
		msV = pyx.Dict{}
	}
	ms, ok := msV.(pyx.Dict)
	if !ok {
		AvRaise("AttributeError")
	}
	entryV := pyx.DictGetOr(ms, model, nil)
	if !pyx.PtQTruthy(entryV) {
		entryV = pyx.Dict{}
	}
	entry, ok := entryV.(pyx.Dict)
	if !ok {
		pyx.Fail("modelSettings entry that is not a dict")
	}
	_, perModel := pyx.DictGet(entry, "autoCompactWindow")
	return pyx.Dict{{K: "model", V: model}, {K: "target", V: target}, {K: "current", V: current}, {K: "gross_usd_month", V: gross},
		{K: "own_cost_usd_month", V: own}, {K: "net_usd_month", V: net}, {K: "per_model", V: perModel}, {K: "text", V: avCompactText}}
}

// avSettingsOnlyWindow is effective_compact_window(model, env=os.environ,
// settings=settings) as recommend calls it: for a 1M-context model, with neither
// compact variable in the process environment, so the settings.json env block is
// not read.
func avSettingsOnlyWindow(e *platform.Env, model string, settings pyx.Dict) int64 {
	const modelWindow = 1_000_000
	capped := func(n int64) int64 { return min(n, modelWindow) }
	byDefault := quality.CompactWindowDefault(e, model, false)
	msAll, _ := pyx.DictGet(settings, "modelSettings")
	msVal, _, found := quality.PtModelSettingsWindow(&model, msAll)
	if parsed := quality.PtParseCompactWindowValue(msVal, found); parsed != nil {
		return capped(quality.PtClampCompactWindow(parsed))
	}
	if s, ok := msVal.(string); found && ok && s == "auto" {
		return byDefault
	}
	topVal, hasTop := pyx.DictGet(settings, "autoCompactWindow")
	if parsed := quality.PtParseCompactWindowValue(topVal, hasTop); parsed != nil {
		return capped(quality.PtClampCompactWindow(parsed))
	}
	return byDefault
}

// avCompactPlanItem is autocompact_advice.plan_item(facade, advice) for advice that is not blocked.
func avCompactPlanItem(advice pyx.Dict) pyx.Dict {
	item := settingspkg.SsObjCopy(advice)
	label := "Compact at 400K (recommended)"
	if pyx.PtQTruthy(pyx.DictGetOr(advice, "per_model", nil)) {
		label += " for " + pyx.Str(pyx.DictGetOr(advice, "model", nil))
	}
	for _, kv := range []pyx.DictItem{{K: "id", V: "autocompact_window"}, {K: "kind", V: "autocompact_window"}, {K: "label", V: label},
		{K: "tokens_per_request", V: int64(0)}, {K: "basis", V: pyx.DictGetOr(advice, "text", nil)}, {K: "default_selected", V: true},
		{K: "undo", V: keepwarm.McCmdText(platform.PluginRoot, "measure.py apply-safe --undo <receipt_id>")}} {
		item = quality.JsonObjSet(item, kv.K, kv.V)
	}
	return item
}

var avColdModes = []string{"off", "warn", "ask"}

func AvIsColdMode(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	for _, m := range avColdModes {
		if s == m {
			return true
		}
	}
	return false
}

// AvColdConfigured is cold_guard._configured_mode(facade).
func AvColdConfigured(x *AvCtx) string {
	v := x.C.ReadConfigFlag("cold_guard_mode", "warn")
	if AvIsColdMode(v) {
		return v.(string)
	}
	return "warn"
}

// avColdPlanItem is cold_guard.plan_item(facade).
func avColdPlanItem(x *AvCtx) pyx.Dict {
	var mode string
	if v, ok := os.LookupEnv("TOKEN_OPTIMIZER_COLD_GUARD"); ok && AvIsColdMode(v) {
		mode = v
	} else {
		mode = AvColdConfigured(x)
	}
	if mode == "ask" {
		return nil
	}
	drops := DbSvCoreCacheDropSavings(x.Db, 30)
	events := AvIntOr0(pyx.DictGetOr(drops, "est_drops", nil))
	dollars := 0.0
	if v := pyx.DictGetOr(drops, "cost_saved_usd", nil); pyx.PtQTruthy(v) {
		dollars = AvFloatOf(v)
	}
	if events < 3 {
		return nil
	}
	return pyx.Dict{
		{K: "id", V: "cold_guard:ask"}, {K: "kind", V: "cold_guard"},
		{K: "label", V: "Ask before re-reading a cold session over 300K"},
		{K: "tokens_per_request", V: nil}, {K: "net_usd_month", V: nil}, {K: "own_cost_usd_month", V: 0.0},
		{K: "basis", V: ledger.DbDetectComma(events) + " cold resumes cost $" + AvCommaFixed(dollars, 2) +
			" in your last 30 days; the saving depends on what you choose each time"},
		{K: "undo", V: keepwarm.McCmdText(x.C.Plan.Root, "measure.py cold-guard set warn")}, {K: "default_selected", V: true},
	}
}

// AvCommaFixed is format(f, ",.Nf").
func AvCommaFixed(f float64, prec int) string {
	s := DbDetectFixed(f, prec)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	intPart, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i := range len(intPart) {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(intPart[i])
	}
	if prec > 0 {
		b.WriteString("." + frac)
	}
	return b.String()
}

const avDay = 86400.0

var avKwBuckets = []float64{3300, 6900, 10500}

// AvIsTrue is `value is True`.
func AvIsTrue(v any) bool { b, ok := v.(bool); return ok && b }

// avKwModActive is keepwarm_auto._mod_active(facade, now).
func avKwModActive(x *AvCtx, now float64) bool {
	cutoff := now - 30*avDay
	for _, row := range keepwarm.DbCacheLedgerRows(x.Db) {
		if pyx.DictGetOr(row, "source", nil) != "claude-code-mod" {
			continue
		}
		ts, has := pyx.DictGet(row, "ts")
		if !has {
			AvRaise("KeyError")
		}
		if AvFloatOf(ts) >= cutoff {
			return true
		}
	}
	db := avOpenTrendsRO(x, 200*time.Millisecond)
	defer db.Close()
	sec, frac := math.Modf(cutoff)
	at := time.Unix(int64(sec), int64(math.RoundToEven(frac*1e6))*1000).UTC()
	date := at.Format("2006-01-02T15:04:05")
	if us := at.Nanosecond() / 1000; us != 0 {
		date += "." + pyx.LeftPad6(us)
	}
	date += "+00:00"
	return len(avQuery(db, "SELECT 1 FROM mod_action_observations WHERE timestamp >= ? LIMIT 1", date)) > 0
}

// avGapHistory is keepwarm_economics.GapHistory.
type avGapHistory struct {
	sessions [][]float64
	index    map[float64][2][]float64
}

func (h *avGapHistory) counts(now, elapsed, horizon float64) (int, int) {
	idx, ok := h.index[elapsed]
	if !ok {
		var atRisk, returned []float64
		for _, session := range h.sessions {
			times := append([]float64(nil), session...)
			sort.Float64s(times)
			for i, start := range times {
				hasEnd := i+1 < len(times)
				var end float64
				if hasEnd {
					end = times[i+1]
					if end <= start+elapsed {
						continue
					}
				}
				cut := start + elapsed + horizon
				atRisk = append(atRisk, cut)
				if hasEnd && end <= cut {
					returned = append(returned, cut)
				}
			}
		}
		sort.Float64s(atRisk)
		sort.Float64s(returned)
		idx = [2][]float64{atRisk, returned}
		h.index[elapsed] = idx
	}
	right := func(a []float64) int { return sort.Search(len(a), func(i int) bool { return a[i] > now }) }
	return right(idx[0]), right(idx[1])
}

func avKwBucket(elapsed float64) float64 {
	best := avKwBuckets[0]
	for _, b := range avKwBuckets[1:] {
		if math.Abs(b-elapsed) < math.Abs(best-elapsed) {
			best = b
		}
	}
	return best
}

// avKwPricedValue is keepwarm_auto._priced_value(facade, tokens, model).
func avKwPricedValue(x *AvCtx, tokens int64, model string) (float64, float64) {
	ping := keepwarm.DbCachePingCostEst(x.Db, tokens, model)
	full := dbcore.PricingModelCost(x.Db, model, 1000, 0, tokens, 0, "", nil, nil, true)
	if full > ping {
		ping = full
	}
	zero := int64(0)
	write := dbcore.PricingModelCost(x.Db, model, 0, 0, 0, tokens, "", &tokens, &zero, true)
	read := dbcore.PricingModelCost(x.Db, model, 0, 0, tokens, 0, "", nil, nil, true)
	return ping, write - read
}

type avKwPause struct {
	at, start float64
	path      string
	number    int
	model     string
	tokens    int64
	end       float64
	hasEnd    bool
}

// avKwCompare is Python's `a > b` for two numbers the turns hold.
func avKwNum(v any) float64 {
	n, ok := pyx.NumOf(v)
	if !ok {
		AvRaise("TypeError")
	}
	return n.Float()
}

// avKwForecast is keepwarm_auto.capped_forecast(facade, days, now).
func avKwForecast(x *AvCtx, days int, now float64) (positive bool, net, spend float64, credited, pings int) {
	cutoff := now - float64(days)*avDay
	var pauses []avKwPause
	var sessions [][]float64
	for _, f := range collect.FindAllJSONLDays(x.Sc.E, days) {
		type entry struct {
			ts float64
			t  pyx.Dict
		}
		var ordered []entry
		for _, t := range avParseTurns(x, f.Path) {
			ts := quality.KeepwarmEpoch(x.C.Env, pyx.DictGetOr(t, "timestamp", nil))
			if ts != nil && cutoff <= *ts && *ts <= now {
				ordered = append(ordered, entry{*ts, t})
			}
		}
		sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ts < ordered[j].ts })
		var stamps []float64
		for _, e := range ordered {
			stamps = append(stamps, e.ts)
		}
		sessions = append(sessions, stamps)
		ttl := ""
		for i, e := range ordered {
			if pyx.PtQTruthy(pyx.DictGetOr(e.t, "cache_creation_1h", nil)) || pyx.PtQTruthy(pyx.DictGetOr(e.t, "cache_creation_5m", nil)) {
				ttl = "5m"
				if avKwNum(pyx.DictGetOr(e.t, "cache_creation_1h", int64(0))) > avKwNum(pyx.DictGetOr(e.t, "cache_creation_5m", int64(0))) {
					ttl = "1h"
				}
			}
			var end float64
			hasEnd := i+1 < len(ordered)
			if hasEnd {
				end = ordered[i+1].ts
			}
			tokens := dbcore.PricingTurnPrefixCached(e.t)
			if ttl != "1h" || tokens < 100_000 {
				continue
			}
			model, isStr := pyx.DictGetOr(e.t, "model", nil).(string)
			if !isStr {
				pyx.Fail("keep-warm turn model that is not a str")
			}
			if !dbcore.PricingIsPriced(x.Db, model, "") {
				continue
			}
			for number, elapsed := range avKwBuckets[:2] {
				if e.ts+elapsed <= now && (!hasEnd || e.ts+elapsed < end) {
					pauses = append(pauses, avKwPause{at: e.ts + elapsed, start: e.ts, path: f.Path, number: number,
						model: model, tokens: tokens, end: end, hasEnd: hasEnd})
				}
			}
		}
	}
	history := &avGapHistory{sessions: sessions, index: map[float64][2][]float64{}}
	sort.SliceStable(pauses, func(i, j int) bool {
		a, b := pauses[i], pauses[j]
		switch {
		case a.at != b.at:
			return a.at < b.at
		case a.path != b.path:
			return a.path < b.path
		case a.start != b.start:
			return a.start < b.start
		}
		return a.number < b.number
	})
	type pauseKey struct {
		path  string
		start float64
	}
	var global []float64
	bySession := map[string][]float64{}
	creditedSet, first := map[pauseKey]bool{}, map[pauseKey]bool{}
	gross := 0.0
	prune := func(w []float64, at float64) []float64 {
		for len(w) > 0 && w[0] < at-avDay {
			w = w[1:]
		}
		return w
	}
	for _, p := range pauses {
		key := pauseKey{p.path, p.start}
		if p.number != 0 && !first[key] {
			continue
		}
		global = prune(global, p.at)
		bySession[p.path] = prune(bySession[p.path], p.at)
		if len(global) >= 8 || len(bySession[p.path]) >= 4 {
			continue
		}
		bucket := avKwBucket(p.at - p.start)
		r0, r1 := history.counts(p.at, bucket, 3600)
		o0, o1 := history.counts(p.at-30*avDay, bucket, 3600)
		atRisk, returned := r0-o0, r1-o1
		ping, saved := avKwPricedValue(x, p.tokens, p.model)
		if atRisk < 20 || !(0 <= returned && returned <= atRisk) {
			continue
		}
		probability := float64(returned) / float64(atRisk+10)
		if !(0 < 3*ping && 3*ping <= probability*saved) {
			continue
		}
		global = append(global, p.at)
		bySession[p.path] = append(bySession[p.path], p.at)
		first[key] = true
		spend += ping
		pings++
		if p.hasEnd && p.start+3600 < p.end && p.end <= p.at+3600 && !creditedSet[key] {
			creditedSet[key] = true
			gross += saved
		}
	}
	return gross > spend, gross - spend, spend, len(creditedSet), pings
}

// avKeepwarmPlanItem is keepwarm_auto.plan_item(facade).
func avKeepwarmPlanItem(x *AvCtx) (item pyx.Dict) {
	if AvCatch(func() {
		if AvIsTrue(x.C.ReadConfigFlag("keepwarm_auto", false)) || !avKwModActive(x, dbcore.Epoch(time.Now())) {
			return
		}
		var positive bool
		var net, spend float64
		var credited, pings int
		if AvCatch(func() { positive, net, spend, credited, pings = avKwForecast(x, 30, dbcore.Epoch(time.Now())) }) != "" {
			return // keepwarm_forecast never raises: an unavailable forecast is not positive
		}
		if !positive || net <= 0 {
			return
		}
		item = pyx.Dict{
			{K: "id", V: "keepwarm_auto:on"}, {K: "kind", V: "keepwarm_auto"},
			{K: "label", V: "Keep big sessions warm automatically (at most 2 per pause, 8 per day)"},
			{K: "tokens_per_request", V: nil}, {K: "net_usd_month", V: net}, {K: "own_cost_usd_month", V: spend},
			{K: "basis", V: "replay of your last 30 days: " + strconv.Itoa(credited) + " returns within the hour, " +
				strconv.Itoa(pings) + " pings"},
			{K: "undo", V: keepwarm.McCmdText(x.C.Plan.Root, "measure.py keepwarm-decide set off")}, {K: "default_selected", V: true},
		}
	}) != "" {
		return nil
	}
	return item
}

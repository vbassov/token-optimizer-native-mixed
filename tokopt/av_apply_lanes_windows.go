//go:build windows

package main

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
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	avRecommendedWindow = 300000
	avSummaryTokens     = 20000
	avCompactText       = "Compacting earlier keeps less history in context. Token Optimizer saves a checkpoint before each compaction."
	avEnvWindow         = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"
	avEnvPct            = "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"
)

// avSettingsLock is `with facade._settings_lock(user_initiated=True) as acquired`.
func avSettingsLock(c *ssCtx) (release func(), ok bool) {
	l := newPtLeaseOS(filepath.Join(filepath.Dir(ssSettingsPath(c)), ".settings.lease"), 2.0, false)
	l.reclaimReleased = true
	if !l.acquire() {
		return nil, false
	}
	return l.release, true
}

// ---- timestamps ------------------------------------------------------------------------------

var (
	avISOAwareRe = lazyRe(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d{1,6})?[+-]\d{2}:\d{2}$`)
	avISONaiveRe = lazyRe(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d{1,6})?$`)
)

// avParseAware parses an offset timestamp of the form avISOAwareRe accepts.
func avParseAware(s string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02T15:04:05.999999999-07:00", strings.Replace(s, " ", "T", 1))
	return t, err == nil
}

// avUTCNaiveUS is `_utc_naive(datetime.fromisoformat(s.replace('Z', '+00:00')))` as
// microseconds (a naive value is kept as it reads): ok=false is the ValueError the
// callers skip. A shape this port does not read hands off.
func avUTCNaiveUS(x *avCtx, s string) (int64, bool) {
	s = strings.ReplaceAll(s, "Z", "+00:00")
	if avISOAwareRe().MatchString(s) {
		if t, ok := avParseAware(s); ok {
			return t.UnixMicro(), true
		}
	}
	if avISONaiveRe().MatchString(s) {
		if t, err := time.Parse("2006-01-02T15:04:05.999999999", strings.Replace(s, " ", "T", 1)); err == nil {
			return t.UnixMicro(), true
		}
	}
	if _, st := isoEpoch(x.c.env, s, false); st == ptQISOInvalid {
		return 0, false
	}
	ptQFail("timestamp shape this port does not judge")
	return 0, false
}

// ---- autocompact_advice ------------------------------------------------------------------------

type avTurn struct {
	t       jsonObj
	us      int64
	context int64
	model   any
}

type avSession struct {
	turns  []avTurn
	bounds []int64
	path   string
}

// avParseTurns is facade.parse_session_turns(path) as dicts.
func avParseTurns(x *avCtx, path string) []jsonObj {
	if !ptQExists(path) {
		return nil
	}
	v, ok := dmTurns(x.sc.e, path)
	if !ok {
		ptQFail("parse_session_turns not answered natively")
	}
	list, ok := v.([]any)
	if !ok {
		ptQFail("parse_session_turns result that is not a list")
	}
	out := make([]jsonObj, 0, len(list))
	for _, e := range list {
		o, ok := e.(jsonObj)
		if !ok {
			ptQFail("turn that is not a dict")
		}
		out = append(out, o)
	}
	return out
}

// avRecentSessions is autocompact_advice._recent_sessions(facade, days=days).
func avRecentSessions(x *avCtx, days int) []avSession {
	cutoffT := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	cutoff := cutoffT.UnixMicro()
	db := avOpenTrendsRO(x, time.Second)
	rows, err := db.query("SELECT DISTINCT jsonl_path FROM session_log WHERE COALESCE(last_activity_day,date) >= ? AND COALESCE(is_sidechain,0)=0",
		cutoffT.Format("2006-01-02"))
	db.close()
	if err != nil {
		avRaise("OperationalError")
	}
	var sessions []avSession
	seen := map[string]bool{}
	for _, r := range rows {
		if !ptQTruthy(r[0]) {
			continue
		}
		path, ok := r[0].(string)
		if !ok {
			ptQFail("jsonl_path that is not a str")
		}
		var turns []avTurn
		for _, t := range avParseTurns(x, path) {
			ts, has := jsonObjGet(t, "timestamp")
			s, isStr := ts.(string)
			if !has || !isStr {
				continue // KeyError / AttributeError
			}
			us, ok := avUTCNaiveUS(x, s)
			if !ok || us < cutoff {
				continue
			}
			if rid := ptQGet(t, "request_id", nil); ptQTruthy(rid) {
				key, isStr := rid.(string)
				if !isStr {
					ptQFail("request_id that is not a str")
				}
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			var ctx int64
			for _, k := range []string{"input_tokens", "cache_read", "cache_creation"} {
				ctx += max(0, avIntOr0(ptQGet(t, k, nil)))
			}
			turns = append(turns, avTurn{t: t, us: us, context: ctx, model: ptQGet(t, "model", nil)})
		}
		if len(turns) == 0 {
			continue
		}
		var bounds []int64
		for _, b := range colCtdWalk(path, false).compacts {
			if b >= cutoff {
				bounds = append(bounds, b)
			}
		}
		sessions = append(sessions, avSession{turns: turns, bounds: bounds, path: path})
	}
	return sessions
}

// avMedianCompactionCost is autocompact_advice._median_compaction_cost: has=false is None.
func avMedianCompactionCost(x *avCtx) (float64, bool) {
	cutoff := dbISOFormat(avLocalDaysAgo(time.Now(), 30), time.Local)
	db := avOpenTrendsRO(x, time.Second)
	defer db.close()
	var costs []float64
	for _, r := range avQuery(db, "SELECT cost_saved_usd FROM savings_events WHERE event_type='mod_compaction_cost' AND timestamp >= ? AND cost_saved_usd < 0", cutoff) {
		costs = append(costs, math.Abs(avFloatOf(r[0])))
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

// avRecommend is autocompact_advice.recommend(facade): nil is None.
func avRecommend(x *avCtx) (advice jsonObj) {
	if _, has := os.LookupEnv(avEnvWindow); has {
		return jsonObj{{"blocked", "env"}, {"text", "The environment override controls the compact window."}}
	}
	pctText := "The existing percentage override changes the effective compact window."
	if _, has := os.LookupEnv(avEnvPct); has {
		return jsonObj{{"blocked", "env"}, {"text", pctText}}
	}
	if avCatch(func() { advice = avRecommendBody(x, pctText) }) != "" {
		return nil
	}
	return advice
}

func avRecommendBody(x *avCtx, pctText string) jsonObj {
	sessions := avRecentSessions(x, 30)
	counts := map[string]int{}
	var order []string
	for _, s := range sessions {
		for _, t := range s.turns {
			if !ptQTruthy(t.model) {
				continue
			}
			m, ok := t.model.(string)
			if !ok {
				ptQFail("model that is not a str")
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
	if w := contextWindowForModelStr(x.c.env, &model); w == nil || *w != 1000000 {
		return nil
	}
	var kept []avSession
	for _, s := range sessions {
		var turns []avTurn
		for _, t := range s.turns {
			if m, _ := t.model.(string); m == model {
				turns = append(turns, t)
			}
		}
		if len(turns) > 0 {
			kept = append(kept, avSession{turns: turns, bounds: s.bounds, path: s.path})
		}
	}
	settings := readSettingsJSON(x.c.env)
	envV := ptQGet(settings, "env", nil)
	if !ptQTruthy(envV) {
		envV = jsonObj{}
	}
	envO, ok := envV.(jsonObj)
	if !ok {
		avRaise("AttributeError")
	}
	if ptQGet(envO, avEnvPct, nil) != nil {
		return jsonObj{{"blocked", "env"}, {"text", pctText}}
	}
	current := avSettingsOnlyWindow(model, settings)
	if current <= avRecommendedWindow {
		return nil
	}
	peaks := 0
	for _, s := range kept {
		peak := s.turns[0].context
		for _, t := range s.turns[1:] {
			peak = max(peak, t.context)
		}
		if peak >= 300000 {
			peaks++
		}
	}
	if peaks < 20 {
		return nil
	}
	target := int64(avRecommendedWindow)
	gross := 0.0
	crossings, happened := int64(0), int64(0)
	for _, s := range kept {
		previous := int64(0)
		bi := 0
		for _, t := range s.turns {
			for bi < len(s.bounds) && s.bounds[bi] <= t.us {
				previous = 0
				bi++
			}
			ctx := t.context
			if previous < target && target <= ctx {
				crossings++
			}
			previous = ctx
			if ctx > target {
				card := avCard(x, t.model, true, float64(ctx))
				cr, ok := avRate(card, "cache_read")
				if card == nil || !ok {
					return nil
				}
				gross = float64(gross + float64(float64(ctx-target)*cr)/1000000)
			}
		}
		for _, b := range s.bounds {
			for _, t := range s.turns {
				if t.us <= b {
					happened++
					break
				}
			}
		}
	}
	extra := max(0, crossings-happened)
	card := avCard(x, model, true, float64(target))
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
	msV := ptQGet(settings, "modelSettings", nil)
	if !ptQTruthy(msV) {
		msV = jsonObj{}
	}
	ms, ok := msV.(jsonObj)
	if !ok {
		avRaise("AttributeError")
	}
	entryV := ptQGet(ms, model, nil)
	if !ptQTruthy(entryV) {
		entryV = jsonObj{}
	}
	entry, ok := entryV.(jsonObj)
	if !ok {
		ptQFail("modelSettings entry that is not a dict")
	}
	_, perModel := jsonObjGet(entry, "autoCompactWindow")
	return jsonObj{{"model", model}, {"target", target}, {"current", current}, {"gross_usd_month", gross},
		{"own_cost_usd_month", own}, {"net_usd_month", net}, {"per_model", perModel}, {"text", avCompactText}}
}

// avSettingsOnlyWindow is effective_compact_window(model, env=os.environ,
// settings=settings) as recommend calls it: for a 1M-context model, with neither
// compact variable in the process environment, so the settings.json env block is
// not read.
func avSettingsOnlyWindow(model string, settings jsonObj) int64 {
	const modelWindow = 1_000_000
	capped := func(n int64) int64 { return min(n, modelWindow) }
	msAll, _ := jsonObjGet(settings, "modelSettings")
	msVal, _, found := ptModelSettingsWindow(&model, msAll)
	if parsed := ptParseCompactWindowValue(msVal, found); parsed != nil {
		return capped(ptClampCompactWindow(parsed))
	}
	if s, ok := msVal.(string); found && ok && s == "auto" {
		return capped(ptQCompactWindow1MDefault)
	}
	topVal, hasTop := jsonObjGet(settings, "autoCompactWindow")
	if parsed := ptParseCompactWindowValue(topVal, hasTop); parsed != nil {
		return capped(ptClampCompactWindow(parsed))
	}
	return capped(ptQCompactWindow1MDefault)
}

// avCompactPlanItem is autocompact_advice.plan_item(facade, advice) for advice that is not blocked.
func avCompactPlanItem(advice jsonObj) jsonObj {
	item := ssObjCopy(advice)
	label := "Compact at 300K (recommended)"
	if ptQTruthy(ptQGet(advice, "per_model", nil)) {
		label += " for " + ptQStr(ptQGet(advice, "model", nil))
	}
	for _, kv := range []jsonKV{{"id", "autocompact_window"}, {"kind", "autocompact_window"}, {"label", label},
		{"tokens_per_request", int64(0)}, {"basis", ptQGet(advice, "text", nil)}, {"default_selected", true},
		{"undo", mcCmdText(ptPluginRoot, "measure.py apply-safe --undo <receipt_id>")}} {
		item = jsonObjSet(item, kv.k, kv.v)
	}
	return item
}

// avCompactApply is autocompact_advice.apply_item(facade, item, before_write).
func avCompactApply(x *avCtx, item jsonObj, beforeWrite func(jsonObj)) jsonObj {
	fail := jsonObj{{"ok", false}}
	target, model := ptQGet(item, "target", nil), ptQGet(item, "model", nil)
	n, isNum := ptQNumOf(target)
	m, isStr := model.(string)
	if !isNum || n.float() != avRecommendedWindow || !isStr || m == "" {
		return fail
	}
	release, ok := avSettingsLock(x.c)
	if !ok {
		return fail
	}
	defer release()
	identity := ssSettingsFileIdentity(ssSettingsPath(x.c))
	settings, ok := ssSettingsReadForWrite(x.c)
	if !ok {
		return fail
	}
	models, _ := ptQGet(settings, "modelSettings", nil).(jsonObj)
	modelSettings, isDict := ptQGet(models, m, nil).(jsonObj)
	_, hasKey := jsonObjGet(modelSettings, "autoCompactWindow")
	perModel := isDict && hasKey
	container := settings
	if perModel {
		container = modelSettings
	}
	previous, existed := jsonObjGet(container, "autoCompactWindow")
	var recModel any
	if perModel {
		recModel = m
	}
	receipt := jsonObj{{"ok", true}, {"before", previous}, {"before_exists", existed}, {"after", target}, {"model", recModel}}
	if beforeWrite != nil {
		beforeWrite(receipt)
	}
	if perModel {
		modelSettings = jsonObjSet(modelSettings, "autoCompactWindow", target)
		models = jsonObjSet(models, m, modelSettings)
		settings = jsonObjSet(settings, "modelSettings", models)
	} else {
		settings = jsonObjSet(settings, "autoCompactWindow", target)
	}
	if !ssWriteSettingsLocked(x.c, settings, false, &identity) {
		return fail
	}
	return receipt
}

// avCompactUndo is autocompact_advice.undo_item(facade, receipt).
func avCompactUndo(x *avCtx, receipt jsonObj) bool {
	release, ok := avSettingsLock(x.c)
	if !ok {
		return false
	}
	defer release()
	identity := ssSettingsFileIdentity(ssSettingsPath(x.c))
	settings, ok := ssSettingsReadForWrite(x.c)
	if !ok {
		return false
	}
	model := ptQGet(receipt, "model", nil)
	var container jsonObj
	var models jsonObj
	var key string
	if model != nil {
		models, _ = ptQGet(settings, "modelSettings", nil).(jsonObj)
		k, isStr := model.(string)
		if !isStr {
			ptQFail("receipt model that is not a str")
		}
		key = k
		c, isDict := ptQGet(models, k, nil).(jsonObj)
		if !isDict {
			return false
		}
		container = c
	} else {
		container = settings
	}
	if !ssPyEqual(ptQGet(container, "autoCompactWindow", nil), ptQGet(receipt, "after", nil)) {
		return false
	}
	beforeExists := ptQTruthy(ptQGet(receipt, "before_exists", nil))
	if beforeExists {
		before, has := jsonObjGet(receipt, "before")
		if !has {
			avRaise("KeyError")
		}
		container = jsonObjSet(container, "autoCompactWindow", before)
	} else {
		container = ssObjDel(container, "autoCompactWindow")
	}
	if model != nil {
		models = jsonObjSet(models, key, container)
		settings = jsonObjSet(settings, "modelSettings", models)
	} else {
		settings = container
	}
	if model == nil && !beforeExists {
		return ssMisc2WriteLocked(x.c, settings, "autoCompactWindow", &identity)
	}
	return ssWriteSettingsLocked(x.c, settings, false, &identity)
}

// ---- cold_guard --------------------------------------------------------------------------------

var avColdModes = []string{"off", "warn", "ask"}

func avIsColdMode(v any) bool {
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

// avColdConfigured is cold_guard._configured_mode(facade).
func avColdConfigured(x *avCtx) string {
	v := x.c.readConfigFlag("cold_guard_mode", "warn")
	if avIsColdMode(v) {
		return v.(string)
	}
	return "warn"
}

// avColdPlanItem is cold_guard.plan_item(facade).
func avColdPlanItem(x *avCtx) jsonObj {
	var mode string
	if v, ok := os.LookupEnv("TOKEN_OPTIMIZER_COLD_GUARD"); ok && avIsColdMode(v) {
		mode = v
	} else {
		mode = avColdConfigured(x)
	}
	if mode == "ask" {
		return nil
	}
	drops := dbSvCoreCacheDropSavings(x.db, 30)
	events := avIntOr0(ptQGet(drops, "est_drops", nil))
	dollars := 0.0
	if v := ptQGet(drops, "cost_saved_usd", nil); ptQTruthy(v) {
		dollars = avFloatOf(v)
	}
	if events < 3 {
		return nil
	}
	return jsonObj{
		{"id", "cold_guard:ask"}, {"kind", "cold_guard"},
		{"label", "Ask before re-reading a cold session over 300K"},
		{"tokens_per_request", nil}, {"net_usd_month", nil}, {"own_cost_usd_month", 0.0},
		{"basis", dbDetectComma(events) + " cold resumes cost $" + avCommaFixed(dollars, 2) +
			" in your last 30 days; the saving depends on what you choose each time"},
		{"undo", mcCmdText(x.c.plan.root, "measure.py cold-guard set warn")}, {"default_selected", true},
	}
}

// avColdSetMode is cold_guard._set_mode(facade, mode).
func avColdSetMode(x *avCtx, mode string) {
	x.c.writeConfigFlag("cold_guard_mode", mode)
	if v, _ := x.c.readConfigFlag("cold_guard_mode", nil).(string); v != mode {
		avRaise("OSError")
	}
}

// avColdApply is cold_guard.apply_item(facade, item).
func avColdApply(x *avCtx) jsonObj {
	previous := avColdConfigured(x)
	avColdSetMode(x, "ask")
	return jsonObj{{"ok", true}, {"before", previous}, {"after", "ask"}}
}

// avColdUndo is cold_guard.undo_item(facade, receipt).
func avColdUndo(x *avCtx, receipt jsonObj) bool {
	before := ptQGet(receipt, "before", nil)
	if !avIsColdMode(before) || !ssPyEqual(avColdConfigured(x), ptQGet(receipt, "after", nil)) {
		return false
	}
	avColdSetMode(x, before.(string))
	return true
}

// avCommaFixed is format(f, ",.Nf").
func avCommaFixed(f float64, prec int) string {
	s := dbDetectFixed(f, prec)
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

// ---- keepwarm_auto -----------------------------------------------------------------------------

const avDay = 86400.0

var avKwBuckets = []float64{3300, 6900, 10500}

// avIsTrue is `value is True`.
func avIsTrue(v any) bool { b, ok := v.(bool); return ok && b }

// avKwModActive is keepwarm_auto._mod_active(facade, now).
func avKwModActive(x *avCtx, now float64) bool {
	cutoff := now - 30*avDay
	for _, row := range dbCacheLedgerRows(x.db) {
		if ptQGet(row, "source", nil) != "claude-code-mod" {
			continue
		}
		ts, has := jsonObjGet(row, "ts")
		if !has {
			avRaise("KeyError")
		}
		if avFloatOf(ts) >= cutoff {
			return true
		}
	}
	db := avOpenTrendsRO(x, 200*time.Millisecond)
	defer db.close()
	sec, frac := math.Modf(cutoff)
	at := time.Unix(int64(sec), int64(math.RoundToEven(frac*1e6))*1000).UTC()
	date := at.Format("2006-01-02T15:04:05")
	if us := at.Nanosecond() / 1000; us != 0 {
		date += "." + leftPad6(us)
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
func avKwPricedValue(x *avCtx, tokens int64, model string) (float64, float64) {
	ping := dbCachePingCostEst(x.db, tokens, model)
	full := dbPricingModelCost(x.db, model, 1000, 0, tokens, 0, "", nil, nil, true)
	if full > ping {
		ping = full
	}
	zero := int64(0)
	write := dbPricingModelCost(x.db, model, 0, 0, 0, tokens, "", &tokens, &zero, true)
	read := dbPricingModelCost(x.db, model, 0, 0, tokens, 0, "", nil, nil, true)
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
	n, ok := ptQNumOf(v)
	if !ok {
		avRaise("TypeError")
	}
	return n.float()
}

// avKwForecast is keepwarm_auto.capped_forecast(facade, days, now).
func avKwForecast(x *avCtx, days int, now float64) (positive bool, net, spend float64, credited, pings int) {
	cutoff := now - float64(days)*avDay
	var pauses []avKwPause
	var sessions [][]float64
	for _, f := range colFindAllJSONLDays(x.sc.e, days) {
		type entry struct {
			ts float64
			t  jsonObj
		}
		var ordered []entry
		for _, t := range avParseTurns(x, f.Path) {
			ts := keepwarmEpoch(x.c.env, ptQGet(t, "timestamp", nil))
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
			if ptQTruthy(ptQGet(e.t, "cache_creation_1h", nil)) || ptQTruthy(ptQGet(e.t, "cache_creation_5m", nil)) {
				ttl = "5m"
				if avKwNum(ptQGet(e.t, "cache_creation_1h", int64(0))) > avKwNum(ptQGet(e.t, "cache_creation_5m", int64(0))) {
					ttl = "1h"
				}
			}
			var end float64
			hasEnd := i+1 < len(ordered)
			if hasEnd {
				end = ordered[i+1].ts
			}
			tokens := dbPricingTurnPrefixCached(e.t)
			if ttl != "1h" || tokens < 100_000 {
				continue
			}
			model, isStr := ptQGet(e.t, "model", nil).(string)
			if !isStr {
				ptQFail("keep-warm turn model that is not a str")
			}
			if !dbPricingIsPriced(x.db, model, "") {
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
func avKeepwarmPlanItem(x *avCtx) (item jsonObj) {
	if avCatch(func() {
		if avIsTrue(x.c.readConfigFlag("keepwarm_auto", false)) || !avKwModActive(x, dbEpoch(time.Now())) {
			return
		}
		var positive bool
		var net, spend float64
		var credited, pings int
		if avCatch(func() { positive, net, spend, credited, pings = avKwForecast(x, 30, dbEpoch(time.Now())) }) != "" {
			return // keepwarm_forecast never raises: an unavailable forecast is not positive
		}
		if !positive || net <= 0 {
			return
		}
		item = jsonObj{
			{"id", "keepwarm_auto:on"}, {"kind", "keepwarm_auto"},
			{"label", "Keep big sessions warm automatically (at most 2 per pause, 8 per day)"},
			{"tokens_per_request", nil}, {"net_usd_month", net}, {"own_cost_usd_month", spend},
			{"basis", "replay of your last 30 days: " + strconv.Itoa(credited) + " returns within the hour, " +
				strconv.Itoa(pings) + " pings"},
			{"undo", mcCmdText(x.c.plan.root, "measure.py keepwarm-decide set off")}, {"default_selected", true},
		}
	}) != "" {
		return nil
	}
	return item
}

// avKwSetFlag is keepwarm_auto._set_flag(facade, enabled): the previous value.
func avKwSetFlag(x *avCtx, enabled bool) any {
	previous := x.c.readConfigFlag("keepwarm_auto", false)
	x.c.writeConfigFlag("keepwarm_auto", enabled)
	if v, ok := x.c.readConfigFlag("keepwarm_auto", nil).(bool); !ok || v != enabled {
		avRaise("OSError")
	}
	return previous
}

// avKwApply is keepwarm_auto.apply_item(facade, item).
func avKwApply(x *avCtx, item jsonObj) jsonObj {
	if ptQGet(item, "id", nil) != "keepwarm_auto:on" {
		avRaise("ValueError")
	}
	previous := avKwSetFlag(x, true)
	return jsonObj{{"ok", true}, {"before", previous}, {"after", true}}
}

// avKwUndo is keepwarm_auto.undo_item(facade, receipt).
func avKwUndo(x *avCtx, receipt jsonObj) bool {
	// `flag is not receipt.get('after')`: the same bool, or both None.
	same := func(a, b any) bool {
		if a == nil && b == nil {
			return true
		}
		ab, ok1 := a.(bool)
		bb, ok2 := b.(bool)
		return ok1 && ok2 && ab == bb
	}
	if !avIsTrue(ptQGet(receipt, "ok", nil)) || !same(x.c.readConfigFlag("keepwarm_auto", false), ptQGet(receipt, "after", nil)) {
		return false
	}
	before, isBool := ptQGet(receipt, "before", nil).(bool)
	if !isBool {
		before = false
	}
	avKwSetFlag(x, before)
	return true
}

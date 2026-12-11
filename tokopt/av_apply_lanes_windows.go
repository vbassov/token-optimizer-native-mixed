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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	avRecommendedWindow = 300000
	avSummaryTokens     = 20000
	avCompactText       = "Compacting earlier keeps less history in context. Token Optimizer saves a checkpoint before each compaction."
	avEnvWindow         = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"
	avEnvPct            = "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"
)

// avSettingsLock is `with facade._settings_lock(user_initiated=True) as acquired`.
func avSettingsLock(c *settingspkg.SsCtx) (release func(), ok bool) {
	l := platform.NewPtLeaseOS(filepath.Join(filepath.Dir(settingspkg.SsSettingsPath(c)), ".settings.lease"), 2.0, false)
	l.ReclaimReleased = true
	if !l.Acquire() {
		return nil, false
	}
	return l.Release, true
}

// ---- timestamps ------------------------------------------------------------------------------

var (
	avISOAwareRe = pyx.LazyRe(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d{1,6})?[+-]\d{2}:\d{2}$`)
	avISONaiveRe = pyx.LazyRe(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d{1,6})?$`)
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
	if _, st := quality.IsoEpoch(x.c.Env, s, false); st == quality.PtQISOInvalid {
		return 0, false
	}
	pyx.PtQFail("timestamp shape this port does not judge")
	return 0, false
}

// ---- autocompact_advice ------------------------------------------------------------------------

type avTurn struct {
	t       pyx.JsonObj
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
func avParseTurns(x *avCtx, path string) []pyx.JsonObj {
	if !quality.PtQExists(path) {
		return nil
	}
	v, ok := keepwarm.DmTurns(x.sc.E, path)
	if !ok {
		pyx.PtQFail("parse_session_turns not answered natively")
	}
	list, ok := v.([]any)
	if !ok {
		pyx.PtQFail("parse_session_turns result that is not a list")
	}
	out := make([]pyx.JsonObj, 0, len(list))
	for _, e := range list {
		o, ok := e.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("turn that is not a dict")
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
	rows, err := db.Query("SELECT DISTINCT jsonl_path FROM session_log WHERE COALESCE(last_activity_day,date) >= ? AND COALESCE(is_sidechain,0)=0",
		cutoffT.Format("2006-01-02"))
	db.Close()
	if err != nil {
		avRaise("OperationalError")
	}
	var sessions []avSession
	seen := map[string]bool{}
	for _, r := range rows {
		if !pyx.PtQTruthy(r[0]) {
			continue
		}
		path, ok := r[0].(string)
		if !ok {
			pyx.PtQFail("jsonl_path that is not a str")
		}
		var turns []avTurn
		for _, t := range avParseTurns(x, path) {
			ts, has := pyx.JsonObjGet(t, "timestamp")
			s, isStr := ts.(string)
			if !has || !isStr {
				continue // KeyError / AttributeError
			}
			us, ok := avUTCNaiveUS(x, s)
			if !ok || us < cutoff {
				continue
			}
			if rid := pyx.PtQGet(t, "request_id", nil); pyx.PtQTruthy(rid) {
				key, isStr := rid.(string)
				if !isStr {
					pyx.PtQFail("request_id that is not a str")
				}
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			var ctx int64
			for _, k := range []string{"input_tokens", "cache_read", "cache_creation"} {
				ctx += max(0, avIntOr0(pyx.PtQGet(t, k, nil)))
			}
			turns = append(turns, avTurn{t: t, us: us, context: ctx, model: pyx.PtQGet(t, "model", nil)})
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
		sessions = append(sessions, avSession{turns: turns, bounds: bounds, path: path})
	}
	return sessions
}

// avMedianCompactionCost is autocompact_advice._median_compaction_cost: has=false is None.
func avMedianCompactionCost(x *avCtx) (float64, bool) {
	cutoff := dbcore.DbISOFormat(avLocalDaysAgo(time.Now(), 30), time.Local)
	db := avOpenTrendsRO(x, time.Second)
	defer db.Close()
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
func avRecommend(x *avCtx) (advice pyx.JsonObj) {
	if _, has := os.LookupEnv(avEnvWindow); has {
		return pyx.JsonObj{{K: "blocked", V: "env"}, {K: "text", V: "The environment override controls the compact window."}}
	}
	pctText := "The existing percentage override changes the effective compact window."
	if _, has := os.LookupEnv(avEnvPct); has {
		return pyx.JsonObj{{K: "blocked", V: "env"}, {K: "text", V: pctText}}
	}
	if avCatch(func() { advice = avRecommendBody(x, pctText) }) != "" {
		return nil
	}
	return advice
}

func avRecommendBody(x *avCtx, pctText string) pyx.JsonObj {
	sessions := avRecentSessions(x, 30)
	counts := map[string]int{}
	var order []string
	for _, s := range sessions {
		for _, t := range s.turns {
			if !pyx.PtQTruthy(t.model) {
				continue
			}
			m, ok := t.model.(string)
			if !ok {
				pyx.PtQFail("model that is not a str")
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
	if w := quality.ContextWindowForModelStr(x.c.Env, &model); w == nil || *w != 1000000 {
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
	settings := quality.ReadSettingsJSON(x.c.Env)
	envV := pyx.PtQGet(settings, "env", nil)
	if !pyx.PtQTruthy(envV) {
		envV = pyx.JsonObj{}
	}
	envO, ok := envV.(pyx.JsonObj)
	if !ok {
		avRaise("AttributeError")
	}
	if pyx.PtQGet(envO, avEnvPct, nil) != nil {
		return pyx.JsonObj{{K: "blocked", V: "env"}, {K: "text", V: pctText}}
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
	msV := pyx.PtQGet(settings, "modelSettings", nil)
	if !pyx.PtQTruthy(msV) {
		msV = pyx.JsonObj{}
	}
	ms, ok := msV.(pyx.JsonObj)
	if !ok {
		avRaise("AttributeError")
	}
	entryV := pyx.PtQGet(ms, model, nil)
	if !pyx.PtQTruthy(entryV) {
		entryV = pyx.JsonObj{}
	}
	entry, ok := entryV.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("modelSettings entry that is not a dict")
	}
	_, perModel := pyx.JsonObjGet(entry, "autoCompactWindow")
	return pyx.JsonObj{{K: "model", V: model}, {K: "target", V: target}, {K: "current", V: current}, {K: "gross_usd_month", V: gross},
		{K: "own_cost_usd_month", V: own}, {K: "net_usd_month", V: net}, {K: "per_model", V: perModel}, {K: "text", V: avCompactText}}
}

// avSettingsOnlyWindow is effective_compact_window(model, env=os.environ,
// settings=settings) as recommend calls it: for a 1M-context model, with neither
// compact variable in the process environment, so the settings.json env block is
// not read.
func avSettingsOnlyWindow(model string, settings pyx.JsonObj) int64 {
	const modelWindow = 1_000_000
	capped := func(n int64) int64 { return min(n, modelWindow) }
	msAll, _ := pyx.JsonObjGet(settings, "modelSettings")
	msVal, _, found := quality.PtModelSettingsWindow(&model, msAll)
	if parsed := quality.PtParseCompactWindowValue(msVal, found); parsed != nil {
		return capped(quality.PtClampCompactWindow(parsed))
	}
	if s, ok := msVal.(string); found && ok && s == "auto" {
		return capped(quality.PtQCompactWindow1MDefault)
	}
	topVal, hasTop := pyx.JsonObjGet(settings, "autoCompactWindow")
	if parsed := quality.PtParseCompactWindowValue(topVal, hasTop); parsed != nil {
		return capped(quality.PtClampCompactWindow(parsed))
	}
	return capped(quality.PtQCompactWindow1MDefault)
}

// avCompactPlanItem is autocompact_advice.plan_item(facade, advice) for advice that is not blocked.
func avCompactPlanItem(advice pyx.JsonObj) pyx.JsonObj {
	item := settingspkg.SsObjCopy(advice)
	label := "Compact at 300K (recommended)"
	if pyx.PtQTruthy(pyx.PtQGet(advice, "per_model", nil)) {
		label += " for " + pyx.PtQStr(pyx.PtQGet(advice, "model", nil))
	}
	for _, kv := range []pyx.JsonKV{{K: "id", V: "autocompact_window"}, {K: "kind", V: "autocompact_window"}, {K: "label", V: label},
		{K: "tokens_per_request", V: int64(0)}, {K: "basis", V: pyx.PtQGet(advice, "text", nil)}, {K: "default_selected", V: true},
		{K: "undo", V: keepwarm.McCmdText(platform.PtPluginRoot, "measure.py apply-safe --undo <receipt_id>")}} {
		item = quality.JsonObjSet(item, kv.K, kv.V)
	}
	return item
}

// avCompactApply is autocompact_advice.apply_item(facade, item, before_write).
func avCompactApply(x *avCtx, item pyx.JsonObj, beforeWrite func(pyx.JsonObj)) pyx.JsonObj {
	fail := pyx.JsonObj{{K: "ok", V: false}}
	target, model := pyx.PtQGet(item, "target", nil), pyx.PtQGet(item, "model", nil)
	n, isNum := pyx.PtQNumOf(target)
	m, isStr := model.(string)
	if !isNum || n.Float() != avRecommendedWindow || !isStr || m == "" {
		return fail
	}
	release, ok := avSettingsLock(x.c)
	if !ok {
		return fail
	}
	defer release()
	identity := settingspkg.SsSettingsFileIdentity(settingspkg.SsSettingsPath(x.c))
	settings, ok := settingspkg.SsSettingsReadForWrite(x.c)
	if !ok {
		return fail
	}
	models, _ := pyx.PtQGet(settings, "modelSettings", nil).(pyx.JsonObj)
	modelSettings, isDict := pyx.PtQGet(models, m, nil).(pyx.JsonObj)
	_, hasKey := pyx.JsonObjGet(modelSettings, "autoCompactWindow")
	perModel := isDict && hasKey
	container := settings
	if perModel {
		container = modelSettings
	}
	previous, existed := pyx.JsonObjGet(container, "autoCompactWindow")
	var recModel any
	if perModel {
		recModel = m
	}
	receipt := pyx.JsonObj{{K: "ok", V: true}, {K: "before", V: previous}, {K: "before_exists", V: existed}, {K: "after", V: target}, {K: "model", V: recModel}}
	if beforeWrite != nil {
		beforeWrite(receipt)
	}
	if perModel {
		modelSettings = quality.JsonObjSet(modelSettings, "autoCompactWindow", target)
		models = quality.JsonObjSet(models, m, modelSettings)
		settings = quality.JsonObjSet(settings, "modelSettings", models)
	} else {
		settings = quality.JsonObjSet(settings, "autoCompactWindow", target)
	}
	if !settingspkg.SsWriteSettingsLocked(x.c, settings, false, &identity) {
		return fail
	}
	return receipt
}

// avCompactUndo is autocompact_advice.undo_item(facade, receipt).
func avCompactUndo(x *avCtx, receipt pyx.JsonObj) bool {
	release, ok := avSettingsLock(x.c)
	if !ok {
		return false
	}
	defer release()
	identity := settingspkg.SsSettingsFileIdentity(settingspkg.SsSettingsPath(x.c))
	settings, ok := settingspkg.SsSettingsReadForWrite(x.c)
	if !ok {
		return false
	}
	model := pyx.PtQGet(receipt, "model", nil)
	var container pyx.JsonObj
	var models pyx.JsonObj
	var key string
	if model != nil {
		models, _ = pyx.PtQGet(settings, "modelSettings", nil).(pyx.JsonObj)
		k, isStr := model.(string)
		if !isStr {
			pyx.PtQFail("receipt model that is not a str")
		}
		key = k
		c, isDict := pyx.PtQGet(models, k, nil).(pyx.JsonObj)
		if !isDict {
			return false
		}
		container = c
	} else {
		container = settings
	}
	if !settingspkg.SsPyEqual(pyx.PtQGet(container, "autoCompactWindow", nil), pyx.PtQGet(receipt, "after", nil)) {
		return false
	}
	beforeExists := pyx.PtQTruthy(pyx.PtQGet(receipt, "before_exists", nil))
	if beforeExists {
		before, has := pyx.JsonObjGet(receipt, "before")
		if !has {
			avRaise("KeyError")
		}
		container = quality.JsonObjSet(container, "autoCompactWindow", before)
	} else {
		container = settingspkg.SsObjDel(container, "autoCompactWindow")
	}
	if model != nil {
		models = quality.JsonObjSet(models, key, container)
		settings = quality.JsonObjSet(settings, "modelSettings", models)
	} else {
		settings = container
	}
	if model == nil && !beforeExists {
		return settingspkg.SsMisc2WriteLocked(x.c, settings, "autoCompactWindow", &identity)
	}
	return settingspkg.SsWriteSettingsLocked(x.c, settings, false, &identity)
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
	v := x.c.ReadConfigFlag("cold_guard_mode", "warn")
	if avIsColdMode(v) {
		return v.(string)
	}
	return "warn"
}

// avColdPlanItem is cold_guard.plan_item(facade).
func avColdPlanItem(x *avCtx) pyx.JsonObj {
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
	events := avIntOr0(pyx.PtQGet(drops, "est_drops", nil))
	dollars := 0.0
	if v := pyx.PtQGet(drops, "cost_saved_usd", nil); pyx.PtQTruthy(v) {
		dollars = avFloatOf(v)
	}
	if events < 3 {
		return nil
	}
	return pyx.JsonObj{
		{K: "id", V: "cold_guard:ask"}, {K: "kind", V: "cold_guard"},
		{K: "label", V: "Ask before re-reading a cold session over 300K"},
		{K: "tokens_per_request", V: nil}, {K: "net_usd_month", V: nil}, {K: "own_cost_usd_month", V: 0.0},
		{K: "basis", V: ledger.DbDetectComma(events) + " cold resumes cost $" + avCommaFixed(dollars, 2) +
			" in your last 30 days; the saving depends on what you choose each time"},
		{K: "undo", V: keepwarm.McCmdText(x.c.Plan.Root, "measure.py cold-guard set warn")}, {K: "default_selected", V: true},
	}
}

// avColdSetMode is cold_guard._set_mode(facade, mode).
func avColdSetMode(x *avCtx, mode string) {
	x.c.WriteConfigFlag("cold_guard_mode", mode)
	if v, _ := x.c.ReadConfigFlag("cold_guard_mode", nil).(string); v != mode {
		avRaise("OSError")
	}
}

// avColdApply is cold_guard.apply_item(facade, item).
func avColdApply(x *avCtx) pyx.JsonObj {
	previous := avColdConfigured(x)
	avColdSetMode(x, "ask")
	return pyx.JsonObj{{K: "ok", V: true}, {K: "before", V: previous}, {K: "after", V: "ask"}}
}

// avColdUndo is cold_guard.undo_item(facade, receipt).
func avColdUndo(x *avCtx, receipt pyx.JsonObj) bool {
	before := pyx.PtQGet(receipt, "before", nil)
	if !avIsColdMode(before) || !settingspkg.SsPyEqual(avColdConfigured(x), pyx.PtQGet(receipt, "after", nil)) {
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
	for _, row := range keepwarm.DbCacheLedgerRows(x.db) {
		if pyx.PtQGet(row, "source", nil) != "claude-code-mod" {
			continue
		}
		ts, has := pyx.JsonObjGet(row, "ts")
		if !has {
			avRaise("KeyError")
		}
		if avFloatOf(ts) >= cutoff {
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
func avKwPricedValue(x *avCtx, tokens int64, model string) (float64, float64) {
	ping := keepwarm.DbCachePingCostEst(x.db, tokens, model)
	full := dbcore.DbPricingModelCost(x.db, model, 1000, 0, tokens, 0, "", nil, nil, true)
	if full > ping {
		ping = full
	}
	zero := int64(0)
	write := dbcore.DbPricingModelCost(x.db, model, 0, 0, 0, tokens, "", &tokens, &zero, true)
	read := dbcore.DbPricingModelCost(x.db, model, 0, 0, tokens, 0, "", nil, nil, true)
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
	n, ok := pyx.PtQNumOf(v)
	if !ok {
		avRaise("TypeError")
	}
	return n.Float()
}

// avKwForecast is keepwarm_auto.capped_forecast(facade, days, now).
func avKwForecast(x *avCtx, days int, now float64) (positive bool, net, spend float64, credited, pings int) {
	cutoff := now - float64(days)*avDay
	var pauses []avKwPause
	var sessions [][]float64
	for _, f := range colFindAllJSONLDays(x.sc.E, days) {
		type entry struct {
			ts float64
			t  pyx.JsonObj
		}
		var ordered []entry
		for _, t := range avParseTurns(x, f.Path) {
			ts := quality.KeepwarmEpoch(x.c.Env, pyx.PtQGet(t, "timestamp", nil))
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
			if pyx.PtQTruthy(pyx.PtQGet(e.t, "cache_creation_1h", nil)) || pyx.PtQTruthy(pyx.PtQGet(e.t, "cache_creation_5m", nil)) {
				ttl = "5m"
				if avKwNum(pyx.PtQGet(e.t, "cache_creation_1h", int64(0))) > avKwNum(pyx.PtQGet(e.t, "cache_creation_5m", int64(0))) {
					ttl = "1h"
				}
			}
			var end float64
			hasEnd := i+1 < len(ordered)
			if hasEnd {
				end = ordered[i+1].ts
			}
			tokens := dbcore.DbPricingTurnPrefixCached(e.t)
			if ttl != "1h" || tokens < 100_000 {
				continue
			}
			model, isStr := pyx.PtQGet(e.t, "model", nil).(string)
			if !isStr {
				pyx.PtQFail("keep-warm turn model that is not a str")
			}
			if !dbcore.DbPricingIsPriced(x.db, model, "") {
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
func avKeepwarmPlanItem(x *avCtx) (item pyx.JsonObj) {
	if avCatch(func() {
		if avIsTrue(x.c.ReadConfigFlag("keepwarm_auto", false)) || !avKwModActive(x, dbcore.DbEpoch(time.Now())) {
			return
		}
		var positive bool
		var net, spend float64
		var credited, pings int
		if avCatch(func() { positive, net, spend, credited, pings = avKwForecast(x, 30, dbcore.DbEpoch(time.Now())) }) != "" {
			return // keepwarm_forecast never raises: an unavailable forecast is not positive
		}
		if !positive || net <= 0 {
			return
		}
		item = pyx.JsonObj{
			{K: "id", V: "keepwarm_auto:on"}, {K: "kind", V: "keepwarm_auto"},
			{K: "label", V: "Keep big sessions warm automatically (at most 2 per pause, 8 per day)"},
			{K: "tokens_per_request", V: nil}, {K: "net_usd_month", V: net}, {K: "own_cost_usd_month", V: spend},
			{K: "basis", V: "replay of your last 30 days: " + strconv.Itoa(credited) + " returns within the hour, " +
				strconv.Itoa(pings) + " pings"},
			{K: "undo", V: keepwarm.McCmdText(x.c.Plan.Root, "measure.py keepwarm-decide set off")}, {K: "default_selected", V: true},
		}
	}) != "" {
		return nil
	}
	return item
}

// avKwSetFlag is keepwarm_auto._set_flag(facade, enabled): the previous value.
func avKwSetFlag(x *avCtx, enabled bool) any {
	previous := x.c.ReadConfigFlag("keepwarm_auto", false)
	x.c.WriteConfigFlag("keepwarm_auto", enabled)
	if v, ok := x.c.ReadConfigFlag("keepwarm_auto", nil).(bool); !ok || v != enabled {
		avRaise("OSError")
	}
	return previous
}

// avKwApply is keepwarm_auto.apply_item(facade, item).
func avKwApply(x *avCtx, item pyx.JsonObj) pyx.JsonObj {
	if pyx.PtQGet(item, "id", nil) != "keepwarm_auto:on" {
		avRaise("ValueError")
	}
	previous := avKwSetFlag(x, true)
	return pyx.JsonObj{{K: "ok", V: true}, {K: "before", V: previous}, {K: "after", V: true}}
}

// avKwUndo is keepwarm_auto.undo_item(facade, receipt).
func avKwUndo(x *avCtx, receipt pyx.JsonObj) bool {
	// `flag is not receipt.get('after')`: the same bool, or both None.
	same := func(a, b any) bool {
		if a == nil && b == nil {
			return true
		}
		ab, ok1 := a.(bool)
		bb, ok2 := b.(bool)
		return ok1 && ok2 && ab == bb
	}
	if !avIsTrue(pyx.PtQGet(receipt, "ok", nil)) || !same(x.c.ReadConfigFlag("keepwarm_auto", false), pyx.PtQGet(receipt, "after", nil)) {
		return false
	}
	before, isBool := pyx.PtQGet(receipt, "before", nil).(bool)
	if !isBool {
		before = false
	}
	avKwSetFlag(x, before)
	return true
}

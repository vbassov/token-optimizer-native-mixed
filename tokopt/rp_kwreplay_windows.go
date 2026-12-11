//go:build windows

package main

// rp_kwreplay_windows.go: the keep-warm transcript replay behind
// `keepwarm-forecast` and `keepwarm-backfill` (cli.py branches;
// cache_policy.keepwarm_backfill, _keepwarm_reconstruct_session_events,
// _keepwarm_replay_pause, _keepwarm_schedule_covers, keepwarm_policy_decision,
// _keepwarm_cadence_for, _keepwarm_ping_cost_est, _keepwarm_model_norm,
// _keepwarm_derive_pricing, keepwarm_backfill_reconcile,
// keepwarm_promotion_decide, _keepwarm_write_promotion_sidecar,
// keepwarm_backfill_run, keepwarm_forecast;
// keepwarm_economics.GapHistory / return_probability / decision).
//
// Transcripts are listed by col_files.go (_find_all_jsonl_files) and parsed by
// the native "turns" compute (parse_session_turns, through keepwarm.ColTurns).
//
// The three replay modes differ only in the history_stats they hand the policy
// ("predictor_continue" and the predictor's features); keepwarm_policy_decision
// passes them to keepwarm_economics.decision, which reads only "gap_sessions".
// Every mode therefore books the same pings, cost and saving: the replay runs
// once and its numbers fill all three modes (the predictor, the survival table
// and the project / machine resume indexes feed nothing that is printed).
//
// Hand-offs: a transcript the native compute cannot parse; a --days value
// beyond +-1e14; what keepwarm_backfill would raise (backfill prints it, the
// forecast reports it as unavailable): a turn that is not a dict, a model id
// that is not a str.

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// measure.py keep-warm constants the replay reads.
const (
	rpKWPrefixFloor = 10000
	rpKWHardCap     = 12 * 3600
	rpKW1hWindow    = 3600
	rpKW1hCadence   = 3600 - 300
	rpKW5mCadence   = 300 - 120
)

// rpKWPrices is _keepwarm_derive_pricing(): the anthropic tier's per-token rates.
type rpKWPrices struct {
	input, read map[string]float64
	premium     map[string]float64 // "1h", "5m", "unknown"
}

func rpKWDerivePricing(c *dbcore.DbCtx) *rpKWPrices {
	cards := dbcore.DbPricingTierData(c, "anthropic").Models
	p := &rpKWPrices{input: map[string]float64{}, read: map[string]float64{}, premium: map[string]float64{}}
	for k, r := range cards {
		p.input[k] = r["input"] / 1_000_000
		p.read[k] = r["cache_read"] / 1_000_000
	}
	s, ok := cards["sonnet"]
	if !ok {
		pyx.PtQFail("no sonnet card in the anthropic tier")
	}
	p.premium["5m"] = s["cache_write"] / s["input"]
	p.premium["1h"] = s["cache_write_1h"] / s["input"]
	p.premium["unknown"] = p.premium["5m"]
	return p
}

// norm is _keepwarm_model_norm(model) ("" = None).
func (p *rpKWPrices) norm(model string) string {
	if model != "" {
		if n, ok := prices.ColNormalizeModelName(model); ok {
			if _, priced := p.input[n]; priced {
				return n
			}
		}
	}
	return "sonnet"
}

func (p *rpKWPrices) prem(ttl string) float64 {
	if v, ok := p.premium[ttl]; ok {
		return v
	}
	return p.premium["unknown"]
}

// pingCost is _keepwarm_ping_cost_est(prefix, model).
func (p *rpKWPrices) pingCost(prefix int64, model string) float64 {
	key := p.norm(model)
	return float64(max(0, prefix))*p.read[key]*1.05 + 1000*p.input[key]
}

// rpKWGapHistory is keepwarm_economics.GapHistory (sessions sorted once).
type rpKWGapHistory struct {
	sessions [][]float64
	index    map[[2]float64][2][]float64
}

func rpKWNewGapHistory(sessions [][]float64) *rpKWGapHistory {
	h := &rpKWGapHistory{index: map[[2]float64][2][]float64{}}
	for _, s := range sessions {
		t := append([]float64(nil), s...)
		sort.Float64s(t)
		h.sessions = append(h.sessions, t)
	}
	return h
}

func (h *rpKWGapHistory) counts(now, elapsed, horizon float64) (int, int) {
	key := [2]float64{elapsed, horizon}
	idx, ok := h.index[key]
	if !ok {
		var atRisk, returned []float64
		for _, times := range h.sessions {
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
		h.index[key] = idx
	}
	right := func(a []float64) int { return sort.Search(len(a), func(i int) bool { return a[i] > now }) }
	return right(idx[0]), right(idx[1])
}

// returnProbability is keepwarm_economics.return_probability(history, now, elapsed, horizon).
func returnProbability(h *rpKWGapHistory, now, elapsed, horizon float64) float64 {
	if elapsed < 0 || horizon <= 0 {
		return 0.0
	}
	cand, succ := h.counts(now, elapsed, horizon)
	if cand < 20 {
		return 0.0
	}
	return float64(succ) / float64(cand+10)
}

// rpKWPause is one event (or the tail) of _keepwarm_reconstruct_session_events.
type rpKWPause struct {
	start, resume float64
	prefix        int64
	model         string // "" = None
	ttl           string
	rewrote       bool
}

// rpKWReconstruct is _keepwarm_reconstruct_session_events(turns, now): events and the tail.
func rpKWReconstruct(e *store.ColEnv, turns []pyx.JsonObj, now float64) (events []rpKWPause, tail *rpKWPause) {
	type stamped struct {
		ts float64
		t  pyx.JsonObj
	}
	var parsed []stamped
	for _, t := range turns {
		if ts := quality.KeepwarmEpoch(e.Env, pyx.PtQGet(t, "timestamp", nil)); ts != nil {
			parsed = append(parsed, stamped{*ts, t})
		}
	}
	if len(parsed) == 0 {
		return nil, nil
	}
	model := dbcore.DbPricingDominantTurnModel(turns)
	ttl := "unknown"
	if k, _ := dbcore.DbPricingResolveCacheProfile(model, "claude"); k == "claude_code" {
		ttl = "1h"
	}
	for i := 1; i < len(parsed); i++ {
		prev, cur := parsed[i-1], parsed[i]
		gap := cur.ts - prev.ts
		if gap <= rpKW1hWindow {
			continue
		}
		prevCached := dbcore.DbPricingTurnPrefixCached(prev.t)
		cc := dbcore.DbPricingTurnResumeWrite(cur.t)
		if prevCached <= 0 {
			continue
		}
		rewrote := pyx.GE(pyx.I(cc), pyx.MulN(pyx.Fl(dbcore.DbPricingRewritePrefixFraction), pyx.I(prevCached)))
		events = append(events, rpKWPause{start: prev.ts, resume: cur.ts, prefix: prevCached, model: model,
			ttl: ttl, rewrote: rewrote})
	}
	last := parsed[len(parsed)-1]
	if lc := dbcore.DbPricingTurnPrefixCached(last.t); lc > 0 && now-last.ts > rpKW1hWindow {
		tail = &rpKWPause{start: last.ts, prefix: lc, model: model, ttl: ttl}
	}
	return events, tail
}

// rpKWDecision is keepwarm_policy_decision's action for a replay record (with
// keepwarm_economics.decision): "stop", "wait" or "ping".
func rpKWDecision(p *rpKWPrices, h *rpKWGapHistory, pz *rpKWPause, pings []float64, now float64) string {
	armTS, last := pz.start, pz.start // record ts and last_turn_ts
	if pz.prefix < rpKWPrefixFloor {
		return "stop"
	}
	if pz.model == "" {
		return "stop"
	}
	if _, ok := prices.ColNormalizeModelName(pz.model); !ok {
		return "stop"
	}
	elapsed := math.Max(0.0, now-armTS)
	if elapsed >= 3*3600 || len(pings) >= 3 {
		return "stop"
	}
	key := p.norm(pz.model)
	avoided := float64(pz.prefix) * math.Max(0.0, p.input[key]*p.prem(pz.ttl)-p.read[key])
	pingCost := p.pingCost(pz.prefix, pz.model)
	if pingCost <= 0 || avoided < 10*pingCost {
		return "stop"
	}
	cadence := float64(rpKWCadence(pz.ttl))
	since := now - last
	if len(pings) > 0 {
		since = now - pings[len(pings)-1]
	}
	expiry := 300.0
	if pz.ttl == "1h" {
		expiry = 3600.0
	}
	if since >= expiry {
		return "stop"
	}
	if since < cadence {
		return "wait"
	}
	// keepwarm_economics.decision
	ttl := 300.0
	if pz.ttl == "1h" {
		ttl = 3600.0
	}
	cover := math.Max(0, ttl-since) + ttl
	prob := returnProbability(h, now, math.Max(0.0, now-last), cover)
	if prob*avoided <= 10*pingCost {
		return "stop"
	}
	return "ping"
}

// rpKWCadence is _keepwarm_cadence_for(ttl_kind).
func rpKWCadence(ttl string) int64 {
	if ttl == "1h" {
		return rpKW1hCadence
	}
	return rpKW5mCadence
}

// rpKWReplayPause is _keepwarm_replay_pause(pause, mode, now, ...): pings, cost, saving.
func rpKWReplayPause(p *rpKWPrices, h *rpKWGapHistory, pz *rpKWPause, now float64, isTail bool) (int64, float64, float64) {
	cad := rpKWCadence(pz.ttl)
	cadence := float64(cad)
	horizon := pz.resume
	if isTail {
		horizon = math.Min(now, pz.start+rpKWHardCap)
	}
	var pingTS []float64
	clock := pz.start
	maxSteps := rpKWHardCap/max(1, cad) + 4
	for steps := int64(0); clock <= horizon && steps < maxSteps; {
		steps++
		action := rpKWDecision(p, h, pz, pingTS, clock)
		if action == "stop" {
			break
		}
		if action == "ping" {
			pingTS = append(pingTS, clock)
			clock += cadence
			continue
		}
		var need float64
		if len(pingTS) == 0 {
			need = cadence - (clock - pz.start)
		} else {
			need = cadence - (clock - pingTS[len(pingTS)-1])
		}
		if need > 0 {
			clock += math.Max(cadence, need)
		} else {
			clock += cadence
		}
	}
	n := int64(len(pingTS))
	cost := float64(n) * p.pingCost(pz.prefix, pz.model)
	saving := 0.0
	if !isTail && pz.rewrote && n > 0 && rpKWCovers(pingTS, pz.start, pz.resume, cadence) {
		key := p.norm(pz.model)
		prefix := float64(max(0, pz.prefix))
		paid := prefix * p.input[key] * p.prem(pz.ttl)
		read := prefix * p.read[key]
		saving = math.Max(0.0, paid-read)
	}
	return n, cost, saving
}

// rpKWCovers is _keepwarm_schedule_covers(ping_ts, pause_start, resume_ts, cadence).
func rpKWCovers(pings []float64, start, resume, cadence float64) bool {
	if len(pings) == 0 {
		return false
	}
	pts := append([]float64(nil), pings...)
	sort.Float64s(pts)
	if pts[0]-start > cadence {
		return false
	}
	for i := 1; i < len(pts); i++ {
		if pts[i]-pts[i-1] > cadence {
			return false
		}
	}
	return resume-pts[len(pts)-1] <= cadence
}

// rpKWFiles is `[fp for fp, _m, _p in _find_all_jsonl_files(days)]`, [] where it raises.
func rpKWFiles(e *store.ColEnv, days int64) (files []string) {
	if days > 1e14 || days < -1e14 {
		pyx.PtQFail("--days beyond the replay's range")
	}
	now := float64(e.Now.UnixNano()) / 1e9
	if _, failed := platform.CatchAs[store.ColHandoff](func() {
		for _, f := range colFindJSONLSince(e, now-float64(days*86400)) {
			files = append(files, f.Path)
		}
	}); failed {
		return nil
	}
	return files
}

// rpKWTurns is parse_session_turns(path) as dicts.
func rpKWTurns(e *store.ColEnv, path string) []pyx.JsonObj {
	raw, ok := keepwarm.ColTurns(e, path)
	if !ok {
		pyx.PtQFail("turns the native compute cannot answer")
	}
	if !pyx.PtQTruthy(raw) {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		pyx.PtQFail("turns that are not a list")
	}
	turns := make([]pyx.JsonObj, len(list))
	for i, t := range list {
		d, ok := t.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("turn that is not a dict")
		}
		turns[i] = d
	}
	return turns
}

// rpKWBackfill is cache_policy.keepwarm_backfill(days, now).
func rpKWBackfill(c *dbcore.DbCtx, e *store.ColEnv, days int64, now float64) pyx.JsonObj {
	p := rpKWDerivePricing(c)
	type recon struct {
		events []rpKWPause
		tail   *rpKWPause
	}
	var sessions []recon
	var gaps [][]float64
	for _, fp := range rpKWFiles(e, days) {
		turns := rpKWTurns(e, fp)
		var times []float64
		for _, t := range turns {
			if ts := quality.KeepwarmEpoch(e.Env, pyx.PtQGet(t, "timestamp", nil)); ts != nil {
				times = append(times, *ts)
			}
		}
		gaps = append(gaps, times)
		if len(turns) == 0 {
			continue
		}
		evs, tail := rpKWReconstruct(e, turns, now)
		if len(evs) == 0 && tail == nil {
			continue
		}
		sessions = append(sessions, recon{evs, tail})
	}
	h := rpKWNewGapHistory(gaps)

	var pings, avoided, tokens int64
	var cost, tailCost, saving float64
	for _, s := range sessions {
		for i := range s.events {
			ev := &s.events[i]
			if ev.prefix < rpKWPrefixFloor {
				continue
			}
			n, c1, sv := rpKWReplayPause(p, h, ev, now, false)
			pings += n
			cost += c1
			saving += sv
			if sv > 0 {
				avoided++
				tokens += ev.prefix
			}
		}
		if s.tail != nil && s.tail.prefix >= rpKWPrefixFloor {
			n, c1, _ := rpKWReplayPause(p, h, s.tail, now, true)
			pings += n
			cost += c1
			tailCost += c1
		}
	}
	r4 := func(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 4).F }
	modes := pyx.JsonObj{}
	for _, label := range []string{"probe-only", "predictor-sustain", "oracle-sustain"} {
		modes = append(modes, pyx.JsonKV{K: label, V: pyx.JsonObj{
			{K: "pings", V: pings}, {K: "ping_cost_usd", V: r4(cost)}, {K: "tail_cost_usd", V: r4(tailCost)},
			{K: "avoided_writes", V: avoided}, {K: "tokens_saved", V: tokens}, {K: "saving_usd", V: r4(saving)},
			{K: "net_usd", V: r4(saving - cost)},
		}})
	}
	return pyx.JsonObj{{K: "period_days", V: days}, {K: "scanned_sessions", V: int64(len(sessions))}, {K: "modes", V: modes}}
}

// rpKWModeNet is float(result["modes"][label]["net_usd"]).
func rpKWModeNet(result pyx.JsonObj, label string) float64 {
	return rpNum(rpIdx(rpIdx(rpIdx(result, "modes"), label), "net_usd")).Float()
}

// rpKWReconcile is keepwarm_backfill_reconcile(result).
func rpKWReconcile(result pyx.JsonObj) pyx.JsonObj {
	probe := rpKWModeNet(result, "probe-only")
	oracle := rpKWModeNet(result, "oracle-sustain")
	probeTarget, probeTol := 13.0, 15.0
	oracleTarget, oracleFrac := 119.0, 0.30
	probeIn := math.Abs(probe-probeTarget) <= probeTol
	oracleIn := math.Abs(oracle-oracleTarget) <= oracleTarget*oracleFrac
	notes := "probe OUTSIDE sim band (+$13 +-$15)"
	if probeIn {
		notes = "probe within sim band"
	}
	return pyx.JsonObj{
		{K: "probe_net", V: pyx.RoundN(pyx.Fl(probe), 4).F},
		{K: "oracle_net", V: pyx.RoundN(pyx.Fl(oracle), 4).F},
		{K: "probe_in_band", V: probeIn},
		{K: "oracle_in_band", V: oracleIn},
		{K: "notes", V: notes},
	}
}

// rpKWPromotionDecide is keepwarm_promotion_decide(result).
func rpKWPromotionDecide(result pyx.JsonObj) pyx.JsonObj {
	probe := rpKWModeNet(result, "probe-only")
	pred := rpKWModeNet(result, "predictor-sustain")
	oracle := rpKWModeNet(result, "oracle-sustain")
	basis := pyx.JsonObj{
		{K: "probe_net_usd", V: pyx.RoundN(pyx.Fl(probe), 4).F},
		{K: "predictor_net_usd", V: pyx.RoundN(pyx.Fl(pred), 4).F},
		{K: "oracle_net_usd", V: pyx.RoundN(pyx.Fl(oracle), 4).F},
		{K: "period_days", V: rpIdx(result, "period_days")},
		{K: "scanned_sessions", V: rpIdx(result, "scanned_sessions")},
	}
	switch {
	case probe <= 0:
		return pyx.JsonObj{{K: "sustain_allowed", V: false}, {K: "reason", V: "probe-only-not-positive"}, {K: "basis", V: basis}}
	case pred <= probe:
		return pyx.JsonObj{{K: "sustain_allowed", V: false}, {K: "reason", V: "predictor-not-better-than-probe"}, {K: "basis", V: basis}}
	}
	return pyx.JsonObj{{K: "sustain_allowed", V: true}, {K: "reason", V: "predictor-beats-probe"}, {K: "basis", V: basis}}
}

// rpKWWritePromotion is _keepwarm_write_promotion_sidecar(decision, now): mkstemp in
// SNAPSHOT_DIR + os.replace; every failure is swallowed.
func rpKWWritePromotion(snap string, decision pyx.JsonObj, now float64) {
	allowed := pyx.PtQTruthy(rpIdx(decision, "sustain_allowed"))
	record := pyx.JsonObj{{K: "sustain_allowed", V: allowed}, {K: "reason", V: rpIdx(decision, "reason")},
		{K: "basis", V: rpIdx(decision, "basis")}, {K: "_cached_ts", V: now}}
	if allowed {
		record = append(record, pyx.JsonKV{K: "promoted_at", V: now})
	}
	if os.MkdirAll(snap, 0o777) != nil {
		return
	}
	_ = platform.WriteStringAtomic(filepath.Join(snap, "keepwarm_promotion.json"), pyx.JsonDumps(record, true, false), 0o600)
}

// rpKWReplayEnv is the dashboard context and the collector environment the replay reads.
func rpKWReplayEnv() (*dbcore.DbCtx, *store.ColEnv) {
	c := rpDbCtx()
	e, ok := keepwarm.NewColEnvLive(time.Now())
	if !ok {
		c.Close()
		pyx.PtQFail("remote host or unresolvable claude dir")
	}
	return c, e
}

// ---- keepwarm-backfill ------------------------------------------------------------------

func runKeepwarmBackfill(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		asJSON := settings.ContainsStr(args, "--json")
		writeFence := !settings.ContainsStr(args, "--no-fence")
		days := rpDaysLoose(args, 30)
		c, e := rpKWReplayEnv()
		defer c.Close()
		now := dbcore.DbEpoch(time.Now())
		var result pyx.JsonObj
		func() {
			defer dbcore.DbGuard(dbcore.DbCacheGuard)
			result = rpKWBackfill(c, e, days, now)
		}()
		reconcile := rpKWReconcile(result)
		decision := rpKWPromotionDecide(result)
		run := pyx.JsonObj{{K: "result", V: result}, {K: "reconcile", V: reconcile}, {K: "decision", V: decision}, {K: "wrote_fence", V: writeFence}}
		if asJSON {
			o.P(pyx.JsonDumps(run, true, false))
		} else {
			modes := rpIdx(result, "modes")
			o.P("[Token Optimizer] keep-warm backfill (" + rpStr(days) + "d, " + rpStr(rpIdx(result, "scanned_sessions")) + " sessions):")
			for _, label := range []string{"probe-only", "predictor-sustain", "oracle-sustain"} {
				m := rpIdx(modes, label)
				o.P("  " + rpF(label, "<18") + " net " + rpF(mcRecsUSD(rpNum(rpIdx(m, "net_usd")).Float(), false), ">10") +
					"  (saving $" + rpF(rpIdx(m, "saving_usd"), ".2f") + " - ping $" + rpF(rpIdx(m, "ping_cost_usd"), ".2f") +
					"; " + rpStr(rpIdx(m, "pings")) + " pings, " + rpStr(rpIdx(m, "avoided_writes")) + " writes avoided)")
			}
			o.P("  reconcile: probe_net=" + mcRecsUSD(rpNum(rpIdx(reconcile, "probe_net")).Float(), false) +
				" (in-band=" + rpStr(rpIdx(reconcile, "probe_in_band")) + "), oracle_net=" +
				mcRecsUSD(rpNum(rpIdx(reconcile, "oracle_net")).Float(), false) +
				" (in-band=" + rpStr(rpIdx(reconcile, "oracle_in_band")) + ")")
			verdict := "probe-only (sustain OFF)"
			if pyx.PtQTruthy(rpIdx(decision, "sustain_allowed")) {
				verdict = "PROMOTED (sustain ON)"
			}
			line := "  fence: " + verdict + " -- " + rpStr(rpIdx(decision, "reason"))
			if writeFence {
				line += "  [sidecar written]"
			}
			o.P(line)
		}
		if writeFence {
			rpKWWritePromotion(c.SnapshotDir, decision, now)
		}
		return 0
	})
}

// ---- keepwarm-forecast ------------------------------------------------------------------

// rpKWHumanTokens is the CLI's _human_tokens(n).
func rpKWHumanTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return rpF(float64(n)/1_000_000, ".1f") + "M"
	case n >= 1_000:
		return rpF(float64(n)/1_000, ".0f") + "K"
	}
	return rpStr(n)
}

func runKeepwarmForecast(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		asJSON := settings.ContainsStr(args, "--json")
		days := rpDaysLoose(args, 30)
		c, e := rpKWReplayEnv()
		defer c.Close()
		now := dbcore.DbEpoch(time.Now())
		var result pyx.JsonObj
		func() {
			defer dbcore.DbGuard(dbcore.DbCacheGuard)
			result = rpKWBackfill(c, e, days, now)
		}()
		probe := rpIdx(rpIdx(result, "modes"), "probe-only")
		saving := rpNum(rpIdx(probe, "saving_usd")).Float()
		cost := rpNum(rpIdx(probe, "ping_cost_usd")).Float()
		net := rpNum(rpIdx(probe, "net_usd")).Float()
		r2 := func(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 2).F }
		fc := pyx.JsonObj{
			{K: "period_days", V: rpIdx(result, "period_days")},
			{K: "sessions", V: rpIdx(result, "scanned_sessions")},
			{K: "avoided_writes", V: rpIdx(probe, "avoided_writes")},
			{K: "tokens_saved", V: rpIdx(probe, "tokens_saved")},
			{K: "saving_usd", V: r2(saving)},
			{K: "ping_cost_usd", V: r2(cost)},
			{K: "net_usd", V: r2(net)},
			{K: "positive", V: net > 0},
			{K: "available", V: true},
		}
		if asJSON {
			o.P(pyx.JsonDumps(fc, true, false))
			return 0
		}
		netR := r2(net)
		o.P("[Token Optimizer] keep-warm -- what it would save YOU (last " + rpStr(rpIdx(fc, "period_days")) + "d, " +
			rpStr(rpIdx(fc, "sessions")) + " sessions):")
		o.P("  ~" + rpKWHumanTokens(colPyInt(rpIdx(fc, "tokens_saved"))) + " cache-write tokens spared  (" +
			rpStr(rpIdx(fc, "avoided_writes")) + " cold re-writes avoided)")
		o.P("  API-equivalent: $" + rpF(r2(saving), ".2f") + " saved  -  $" + rpF(r2(cost), ".2f") +
			" keep-warm cost  =  " + mcRecsUSD(netR, true) + "/month net")
		if net > 0 {
			o.P("  Verdict: WORTH IT -- nets you ~$" + rpF(netR, ".0f") + "/mo in avoided token cost.")
		} else {
			o.P("  Verdict: not worth it on your history (net " + mcRecsUSD(netR, false) + "/mo).")
		}
		o.P("  Note: on a subscription you pay keep-warm's cost in rate-limit quota, not cash; the $ is the API-equivalent size of the win.")
		return 0
	})
}

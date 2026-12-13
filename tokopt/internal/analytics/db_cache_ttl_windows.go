package analytics

// db_cache_ttl_windows.go: the cache-expiry waste report behind cache_health (unit "cache", see
// db_cache_windows.go).
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/cache_policy.py _get_cache_ttl_waste(days, collect_sessions): the session_detail
//	  branch only for cache-report --verbose (DbCacheTTLWasteDetail)
//	_measure/ttl_file_memo.py _summarize, summary, split_in_window, events_in_window, _stamp
//
// Transcripts are listed by col_files.go (_find_all_jsonl_files) and parsed by the native
// "turns" compute (parse_session_turns, through keepwarm.ColTurns); the explicit-TTL detector is
// db_pricing_ttl.go's. The runtime is always "claude", so every Claude model resolves to the
// claude_code profile and only "unknown" models land in the no-cache bucket.

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbCacheFacts is ttl_file_memo._summarize's dict for one transcript.
type dbCacheFacts struct {
	profKey   string
	profile   pyx.Dict
	kind      string
	cacheRead int64
	fullInput int64
	split     []dbCacheSplit
	events    []dbCacheStamped
}

// dbCacheSplit is one (epoch, 1h writes, 5m writes) entry of facts["split"].
type dbCacheSplit struct {
	ts     float64
	hasTS  bool
	h1, m5 int64
}

// dbCacheStamped is one (epoch, event) entry of facts["events"].
type dbCacheStamped struct {
	ts    float64
	hasTS bool
	ev    pyx.Dict
}

// dbCacheState is the per-build part of ttl_file_memo's process memo: transcripts are
// summarized once per (path, mtime_ns, size); nil is a transcript without turns.
type dbCacheState struct {
	facts map[string]*dbCacheFacts
}

func dbCacheStateOf(c *dbcore.Ctx) *dbCacheState {
	return c.Memo("db_cache.state", func() any {
		return &dbCacheState{facts: map[string]*dbCacheFacts{}}
	}).(*dbCacheState)
}

// dbCacheFindFiles is `[fp for fp, _m, _p in _find_all_jsonl_files(days)]`, [] where it raises.
func dbCacheFindFiles(e *store.ColEnv, days int64) (files []string) {
	if _, raised := platform.CatchAs[store.ColHandoff](func() {
		for _, f := range collect.FindAllJSONLDays(e, int(days)) {
			files = append(files, f.Path)
		}
	}); raised {
		return nil
	}
	return files
}

// dbCachePrefetchTurns computes the turns of the next files ahead of the
// summary loop (ledger/col_prefetch.go); they land in the compute cache,
// where dbCacheSummarize's ColTurns reads them. A file whose summary this
// build already holds (an earlier call) is skipped: the loop does not compute
// it. nil: no prefetch.
func dbCachePrefetchTurns(c *dbcore.Ctx, e *store.ColEnv, files []string) *ledger.ColPrefetch {
	if !ledger.ColPrefetchOK(e) {
		return nil
	}
	// The loop adds to the memo while the warm-ups run: they read a copy.
	var known map[string]bool
	if facts := dbCacheStateOf(c).facts; len(facts) > 0 {
		known = make(map[string]bool, len(facts))
		for k := range facts {
			known[k] = true
		}
	}
	return ledger.StartColPrefetch(len(files), ledger.ColPrefetchWorkers(),
		func(i int, step ledger.ColPrefetchStep) {
			key, size, ok := dbCacheFactsKey(files[i])
			if !ok || known[key] || !step(size) {
				return
			}
			keepwarm.ColPrefetchTurns(e, files[i])
		})
}

// dbCacheFactsKey is the memo key of path's summary: its path, mtime and size
// (ok=false when it cannot be stat'ed).
func dbCacheFactsKey(path string) (key string, size int64, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", 0, false
	}
	return path + "\x00" + strconv.FormatInt(fi.ModTime().UnixNano(), 10) + "\x00" + strconv.FormatInt(fi.Size(), 10), fi.Size(), true
}

// dbCacheFileSummary mirrors ttl_file_memo.summary for the claude runtime (candidate floor 300).
func dbCacheFileSummary(c *dbcore.Ctx, e *store.ColEnv, path string) *dbCacheFacts {
	st := dbCacheStateOf(c)
	key, _, ok := dbCacheFactsKey(path)
	if ok {
		if f, hit := st.facts[key]; hit {
			return f
		}
	}
	f := dbCacheSummarize(c, e, path)
	if key != "" {
		st.facts[key] = f
	}
	return f
}

// dbCacheSummarize mirrors ttl_file_memo._summarize(f, filepath, parse_session_turns, "claude",
// tier_data, 300). A transcript the native compute cannot parse is handed off (Python parses it
// itself, and its result is not known here).
func dbCacheSummarize(c *dbcore.Ctx, e *store.ColEnv, path string) *dbCacheFacts {
	raw, ok := keepwarm.ColTurns(e, path)
	if !ok {
		pyx.Fail("db_cache_turns_unavailable")
	}
	if !pyx.PtQTruthy(raw) {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		pyx.Fail("db_cache_turns_not_list")
	}
	turns := make([]pyx.Dict, len(list))
	for i, t := range list {
		d, ok := t.(pyx.Dict)
		if !ok {
			pyx.Fail("db_cache_turn_not_dict")
		}
		turns[i] = d
	}
	model := dbcore.PricingDominantTurnModel(turns)
	profKey, profile := dbcore.PricingResolveCacheProfile(model, "claude")
	kind, _ := pyx.DictGetOr(profile, "cache_kind", nil).(string)
	f := &dbCacheFacts{profKey: profKey, profile: profile, kind: kind}
	for _, t := range turns {
		cr := dbcore.PricingPyInt(pyx.DictGetOr(t, "cache_read", int64(0)))
		cc := dbcore.PricingPyInt(pyx.DictGetOr(t, "cache_creation", int64(0)))
		in := dbcore.PricingPyInt(pyx.DictGetOr(t, "input_tokens", int64(0)))
		f.cacheRead = pyx.AddN(pyx.I(f.cacheRead), pyx.I(cr)).I
		f.fullInput = pyx.AddN(pyx.I(f.fullInput), pyx.AddN(pyx.AddN(pyx.I(cr), pyx.I(cc)), pyx.I(in))).I
	}
	if kind != "explicit_ttl" {
		return f
	}
	for _, t := range turns {
		h1 := dbcore.PricingPyInt(pyx.DictGetOr(t, "cache_creation_1h", int64(0)))
		m5 := dbcore.PricingPyInt(pyx.DictGetOr(t, "cache_creation_5m", int64(0)))
		if h1 != 0 || m5 != 0 {
			ts, has := dbcore.PricingTurnEpoch(pyx.DictGetOr(t, "timestamp", nil))
			f.split = append(f.split, dbCacheSplit{ts, has, h1, m5})
		}
	}
	// boundary=min(candidate_floor, profile.get('effective_ttl_seconds') or candidate_floor)
	var boundary any = int64(300)
	if eff := pyx.DictGetOr(profile, "effective_ttl_seconds", nil); pyx.PtQTruthy(eff) && pyx.LT(pyx.MustNum(eff), pyx.I(300)) {
		boundary = eff
	}
	var dominant *string
	if model != "" {
		dominant = &model
	}
	var events []pyx.Dict
	dbcore.PricingDetectExplicitTTL(c, turns, "", profile, dominant, nil, boundary, nil, &events)
	for _, ev := range events {
		ts, has := dbcore.PricingTurnEpoch(pyx.DictGetOr(ev, "timestamp", nil))
		f.events = append(f.events, dbCacheStamped{ts, has, ev})
	}
	return f
}

// dbCacheEv is one rebuild event of _get_cache_ttl_waste (a detector event plus "session" and
// "recoverable_kind").
type dbCacheEv struct {
	rid, ts, gap                  any
	prevCached, resume, tokens    int64
	share                         any // None or a float
	writeRate, write1h, write5m   float64
	readRate, cost, repeat, first float64 // first: first_premium_usd
	session, recKind              string
}

func dbCacheEvOf(e pyx.Dict, session, recKind string) *dbCacheEv {
	fl := func(k string) float64 {
		f, ok := pyx.DictGetOr(e, k, nil).(float64)
		if !ok {
			pyx.Fail("db_cache_event_field_" + k)
		}
		return f
	}
	in := func(k string) int64 {
		n, ok := pyx.DictGetOr(e, k, nil).(int64)
		if !ok {
			pyx.Fail("db_cache_event_field_" + k)
		}
		return n
	}
	return &dbCacheEv{
		rid: pyx.DictGetOr(e, "request_id", nil), ts: pyx.DictGetOr(e, "timestamp", nil), gap: pyx.DictGetOr(e, "gap_seconds", nil),
		prevCached: in("prev_cached"), resume: in("resume_write"), tokens: in("tokens"),
		share: pyx.DictGetOr(e, "share_1h", nil), writeRate: fl("write_rate"), write1h: fl("write_1h"),
		write5m: fl("write_5m"), readRate: fl("read_rate"), cost: fl("cost_usd"), repeat: fl("repeat_write_usd"),
		first: fl("first_premium_usd"), session: session, recKind: recKind,
	}
}

// dbCacheProv is one provider accumulator of _get_cache_ttl_waste.
type dbCacheProv struct {
	key, label, cacheKind, confidence, remedyKey, recKind string
	sessions, affected, wastedTokens                      int64
	wastedCost, recoverable                               float64
	ttl                                                   any // p.get("ttl_seconds"): None until set
}

// dbCacheTTLWaste mirrors cache_policy._get_cache_ttl_waste(days) for the claude runtime.
func dbCacheTTLWaste(c *dbcore.Ctx, days int64) pyx.Dict {
	return DbCacheTTLWasteDetail(c, days, false)
}

// DbCacheTTLWasteDetail is _get_cache_ttl_waste(days, collect_sessions): with collect the
// result gains "session_detail" (cache-report --verbose; the dashboard never asks for it).
func DbCacheTTLWasteDetail(c *dbcore.Ctx, days int64, collect bool) pyx.Dict {
	const runtime = "claude"
	base := pyx.Dict{
		{K: "available", V: false}, {K: "tier", V: "opportunity"}, {K: "period_days", V: days},
		{K: "wasted_tokens", V: int64(0)}, {K: "wasted_cost_usd", V: 0.0}, {K: "would_be_savings_1h_usd", V: 0.0},
		{K: "avoidable_behavioral_usd", V: 0.0}, {K: "affected_sessions", V: int64(0)}, {K: "scanned_sessions", V: int64(0)},
		{K: "no_cache_economics_sessions", V: int64(0)}, {K: "overall_cache_hit_rate", V: 0.0}, {K: "platform", V: runtime},
		{K: "by_provider", V: []any{}}, {K: "coverage_gaps", V: dbcore.PricingCacheCoverageGaps(runtime)},
	}
	e := dbDetectColEnv(c)
	files := dbCacheFindFiles(e, days)
	if len(files) == 0 {
		return append(base, pyx.DictItem{K: "recommendation", V: dbcore.PricingCacheRemedyText("none")})
	}
	cutoff := float64(dbcore.Epoch(c.Now()) - float64(days*86400))

	var provOrder []string
	provs := map[string]*dbCacheProv{}
	prov := func(key string, profile pyx.Dict) *dbCacheProv {
		if p, ok := provs[key]; ok {
			return p
		}
		str := func(k, def string, required bool) string {
			v, has := pyx.DictGet(profile, k)
			if !has {
				if required {
					pyx.Fail("db_cache_profile_" + k) // KeyError
				}
				return def
			}
			s, ok := v.(string)
			if !ok {
				pyx.Fail("db_cache_profile_" + k + "_not_str")
			}
			return s
		}
		p := &dbCacheProv{key: key, label: str("label", "", true), cacheKind: str("cache_kind", "", true),
			confidence: str("confidence", "estimated", false), remedyKey: str("remedy_key", "", true),
			recKind: str("recoverable_kind", "avoidable_behavioral", false)}
		provs[key] = p
		provOrder = append(provOrder, key)
		return p
	}

	var scanned, noCache, totalRead, totalFull int64
	ttlSplit := map[string]*[2]int64{}
	rebuildTTL := map[string]any{}
	rebuildEvents := map[string][]*dbCacheEv{}
	var rebuildOrder []string
	pre := dbCachePrefetchTurns(c, e, files)
	defer pre.Stop()
	for i, fp := range files {
		pre.Reached(i)
		facts := dbCacheFileSummary(c, e, fp)
		if facts == nil {
			continue
		}
		scanned++
		p := prov(facts.profKey, facts.profile)
		p.sessions++
		totalRead = pyx.AddN(pyx.I(totalRead), pyx.I(facts.cacheRead)).I
		totalFull = pyx.AddN(pyx.I(totalFull), pyx.I(facts.fullInput)).I
		if facts.kind == "none" {
			noCache++
			continue
		}
		if facts.kind != "explicit_ttl" {
			continue
		}
		sp, ok := ttlSplit[facts.profKey]
		if !ok {
			sp = &[2]int64{}
			ttlSplit[facts.profKey] = sp
		}
		for _, s := range facts.split { // split_in_window
			if !s.hasTS || s.ts < cutoff {
				continue
			}
			sp[0] = pyx.AddN(pyx.I(sp[0]), pyx.I(s.h1)).I
			sp[1] = pyx.AddN(pyx.I(sp[1]), pyx.I(s.m5)).I
		}
		if _, ok := rebuildTTL[facts.profKey]; !ok {
			eff := pyx.DictGetOr(facts.profile, "effective_ttl_seconds", nil)
			if !pyx.PtQTruthy(eff) {
				eff = int64(3600)
			}
			rebuildTTL[facts.profKey] = eff
		}
		kind, _ := pyx.DictGetOr(facts.profile, "recoverable_kind", "avoidable_behavioral").(string)
		if _, ok := rebuildEvents[facts.profKey]; !ok {
			rebuildOrder = append(rebuildOrder, facts.profKey)
			rebuildEvents[facts.profKey] = nil
		}
		for _, s := range facts.events { // events_in_window
			if !s.hasTS || s.ts < cutoff {
				continue
			}
			rebuildEvents[facts.profKey] = append(rebuildEvents[facts.profKey], dbCacheEvOf(s.ev, fp, kind))
		}
	}

	// Cache rebuilds past each provider's observed TTL, a request copied into two transcript
	// directories counted once.
	seenReq, seenShape := map[string]bool{}, map[string]bool{}
	var rbEvents, rbTokens, rb1h, rb5m int64
	var rbCost, rbWrite, rbRead float64
	var rbTTL any
	rbSessions := map[string]bool{}
	type detailRow struct {
		row pyx.Dict
		est float64
	}
	var detail []detailRow
	topCost := -1.0
	for _, key := range rebuildOrder {
		p := provs[key]
		var h1, m5 int64
		if sp, ok := ttlSplit[key]; ok {
			h1, m5 = sp[0], sp[1]
		}
		var boundary pyx.Num
		switch {
		case pyx.AddN(pyx.I(h1), pyx.I(m5)).I > 0 && h1 >= m5:
			boundary = pyx.I(3600)
		case pyx.AddN(pyx.I(h1), pyx.I(m5)).I > 0:
			boundary = pyx.I(300)
		default:
			v, ok := rebuildTTL[key]
			if !ok {
				v = int64(3600)
			}
			boundary = pyx.MustNum(v)
		}
		p.ttl = boundary.Value()
		evs := append([]*dbCacheEv{}, rebuildEvents[key]...)
		sort.SliceStable(evs, func(i, j int) bool { return pyx.PtQTruthy(evs[i].rid) && !pyx.PtQTruthy(evs[j].rid) })
		var sessOrder []string
		bySess := map[string][]*dbCacheEv{}
		for _, ev := range evs {
			if ev.gap == nil || pyx.LE(pyx.MustNum(ev.gap), boundary) {
				continue
			}
			hasRID := pyx.PtQTruthy(ev.rid)
			ridKey := ""
			if hasRID {
				ridKey = keepwarm.DbCacheHashKey(ev.rid)
				if seenReq[ridKey] {
					continue
				}
			}
			shape := keepwarm.DbCacheTupleKey(ev.ts, ev.resume, ev.prevCached)
			if !hasRID && seenShape[shape] {
				continue
			}
			if hasRID {
				seenReq[ridKey] = true
			}
			seenShape[shape] = true
			if ev.share == nil {
				// No TTL split on the turn: the write rate follows the boundary.
				if pyx.GE(boundary, pyx.I(3600)) {
					ev.share, ev.writeRate = 1.0, ev.write1h
				} else {
					ev.share, ev.writeRate = 0.0, ev.write5m
				}
				ev.cost = pyx.MaxN(pyx.Fl(0), pyx.DivN(pyx.MulN(pyx.I(ev.tokens), pyx.Fl(float64(ev.writeRate-ev.readRate))), pyx.Fl(1e6))).F
			}
			if _, ok := bySess[ev.session]; !ok {
				sessOrder = append(sessOrder, ev.session)
			}
			bySess[ev.session] = append(bySess[ev.session], ev)
		}
		provCost := 0.0
		for _, s := range sessOrder {
			kept := bySess[s]
			toks := make([]pyx.Num, len(kept))
			costs := make([]pyx.Num, len(kept))
			repeats := make([]pyx.Num, len(kept))
			for i, ev := range kept {
				toks[i], costs[i], repeats[i] = pyx.I(ev.tokens), pyx.Fl(ev.cost), pyx.Fl(ev.repeat)
			}
			sTokens := pyx.SumN(toks...).I
			sCost := pyx.SumN(costs...).Float()
			sRec := sCost
			if kept[0].recKind == "recoverable_1h" {
				sRec = pyx.MaxN(pyx.Fl(0), pyx.Fl(float64(pyx.SumN(repeats...).Float()-kept[0].first))).F
			}
			p.affected++
			p.wastedTokens = pyx.AddN(pyx.I(p.wastedTokens), pyx.I(sTokens)).I
			p.wastedCost = float64(p.wastedCost + sCost)
			p.recoverable = float64(p.recoverable + sRec)
			provCost = float64(provCost + sCost)
			rbSessions[s] = true
			for _, ev := range kept {
				rbEvents++
				rbTokens = pyx.AddN(pyx.I(rbTokens), pyx.I(ev.tokens)).I
				rbCost = float64(rbCost + ev.cost)
				rbWrite = float64(rbWrite + pyx.DivN(pyx.MulN(pyx.I(ev.tokens), pyx.Fl(ev.writeRate)), pyx.Fl(1e6)).F)
				rbRead = float64(rbRead + pyx.DivN(pyx.MulN(pyx.I(ev.tokens), pyx.Fl(ev.readRate)), pyx.Fl(1e6)).F)
				t1h := pyx.Round0(pyx.MulN(pyx.I(ev.tokens), pyx.MustNum(ev.share)))
				rb1h = pyx.AddN(pyx.I(rb1h), pyx.I(t1h)).I
				rb5m = pyx.AddN(pyx.I(rb5m), pyx.SubN(pyx.I(ev.tokens), pyx.I(t1h))).I
			}
			if collect {
				gap := pyx.MustNum(kept[0].gap)
				for _, ev := range kept[1:] {
					gap = pyx.MaxN(gap, pyx.MustNum(ev.gap))
				}
				gapInt := gap.I
				if gap.IsF {
					gapInt = pyx.TruncInt(gap.F)
				}
				est := dbCacheRound4(sCost)
				detail = append(detail, detailRow{pyx.Dict{{K: "session", V: filepath.Base(s)}, {K: "gap_seconds", V: gapInt},
					{K: "rewritten_tokens", V: sTokens}, {K: "est_cost_usd", V: est}}, est})
			}
		}
		if provCost > topCost {
			topCost = provCost
			rbTTL = boundary.Value()
		}
	}
	rebuild := pyx.Dict{
		{K: "events", V: rbEvents}, {K: "tokens", V: rbTokens},
		{K: "cost_usd", V: dbCacheRound4(rbCost)}, {K: "write_usd", V: dbCacheRound4(rbWrite)},
		{K: "read_instead_usd", V: dbCacheRound4(rbRead)}, {K: "sessions", V: int64(len(rbSessions))},
		{K: "ttl_seconds", V: rbTTL},
		{K: "tokens_by_class", V: pyx.Dict{{K: "cache_write_1h", V: rb1h}, {K: "cache_write_5m", V: rb5m}}},
	}

	hitRate := 0.0
	if totalFull > 0 {
		hitRate = pyx.DivN(pyx.I(totalRead), pyx.I(totalFull)).F
	}
	sorted := append([]string{}, provOrder...)
	sort.SliceStable(sorted, func(i, j int) bool { return -provs[sorted[i]].wastedCost < -provs[sorted[j]].wastedCost })
	byProvider := []any{}
	var wasteTokens, affected int64
	var wasteCost, recoverable, avoidable float64
	for _, key := range sorted {
		p := provs[key]
		wasteTokens = pyx.AddN(pyx.I(wasteTokens), pyx.I(p.wastedTokens)).I
		wasteCost = float64(wasteCost + p.wastedCost)
		if p.recKind == "avoidable_behavioral" {
			avoidable = float64(avoidable + p.recoverable)
		} else {
			recoverable = float64(recoverable + p.recoverable)
		}
		affected = pyx.AddN(pyx.I(affected), pyx.I(p.affected)).I
		byProvider = append(byProvider, pyx.Dict{
			{K: "provider", V: key}, {K: "label", V: p.label}, {K: "cache_kind", V: p.cacheKind}, {K: "confidence", V: p.confidence},
			{K: "recoverable_kind", V: p.recKind}, {K: "sessions", V: p.sessions}, {K: "affected_sessions", V: p.affected},
			{K: "wasted_tokens", V: p.wastedTokens}, {K: "wasted_cost_usd", V: dbCacheRound4(p.wastedCost)},
			{K: "recoverable_usd", V: dbCacheRound4(p.recoverable)}, {K: "ttl_seconds", V: p.ttl},
			{K: "remedy", V: dbcore.PricingCacheRemedyText(p.remedyKey)},
		})
	}
	set := func(k string, v any) { dbcore.PricingSetKey(&base, k, v) }
	set("available", scanned > 0)
	set("wasted_tokens", wasteTokens)
	set("wasted_cost_usd", dbCacheRound4(wasteCost))
	set("would_be_savings_1h_usd", dbCacheRound4(recoverable))
	set("avoidable_behavioral_usd", dbCacheRound4(avoidable))
	set("affected_sessions", affected)
	set("scanned_sessions", scanned)
	set("no_cache_economics_sessions", noCache)
	set("overall_cache_hit_rate", dbCacheRound4(hitRate))
	set("by_provider", byProvider)
	set("rebuild", rebuild)
	set("engine", int64(2))
	if collect {
		sort.SliceStable(detail, func(i, j int) bool { return -detail[i].est < -detail[j].est })
		rows := []any{}
		for _, d := range detail {
			rows = append(rows, d.row)
		}
		set("session_detail", rows)
	}
	remedy := dbcore.PricingCacheRemedyText("claude_code")
	if len(byProvider) > 0 {
		top := byProvider[0].(pyx.Dict)
		if pyx.DictGetOr(top, "wasted_cost_usd", 0.0).(float64) > 0 {
			remedy = pyx.DictGetOr(top, "remedy", "").(string)
		}
	}
	set("recommendation", remedy)
	return base
}

func dbCacheRound4(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 4).F }

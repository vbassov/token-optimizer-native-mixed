package main

// db_cache_ttl_windows.go: the cache-expiry waste report behind cache_health (unit "cache", see
// db_cache_windows.go).
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/cache_policy.py _get_cache_ttl_waste(days, collect_sessions): the session_detail
//	  branch only for cache-report --verbose (dbCacheTTLWasteDetail)
//	_measure/ttl_file_memo.py _summarize, summary, split_in_window, events_in_window, _stamp
//
// Transcripts are listed by col_files.go (_find_all_jsonl_files) and parsed by the native
// "turns" compute (parse_session_turns, through colTurns); the explicit-TTL detector is
// db_pricing_ttl.go's. The runtime is always "claude", so every Claude model resolves to the
// claude_code profile and only "unknown" models land in the no-cache bucket.

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
)

// dbCacheFacts is ttl_file_memo._summarize's dict for one transcript.
type dbCacheFacts struct {
	profKey   string
	profile   jsonObj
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
	ev    jsonObj
}

// dbCacheState is the per-build part of ttl_file_memo's process memo: transcripts are
// summarized once per (path, mtime_ns, size); nil is a transcript without turns.
type dbCacheState struct {
	facts map[string]*dbCacheFacts
}

func dbCacheStateOf(c *dbCtx) *dbCacheState {
	return c.Memo("db_cache.state", func() any {
		return &dbCacheState{facts: map[string]*dbCacheFacts{}}
	}).(*dbCacheState)
}

// dbCacheFindFiles is `[fp for fp, _m, _p in _find_all_jsonl_files(days)]`, [] where it raises.
func dbCacheFindFiles(e *colEnv, days int64) (files []string) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(colHandoff); ok {
				files = nil
				return
			}
			panic(r)
		}
	}()
	for _, f := range colFindAllJSONLDays(e, int(days)) {
		files = append(files, f.Path)
	}
	return files
}

// dbCacheFileSummary mirrors ttl_file_memo.summary for the claude runtime (candidate floor 300).
func dbCacheFileSummary(c *dbCtx, e *colEnv, path string) *dbCacheFacts {
	st := dbCacheStateOf(c)
	key := ""
	if fi, err := os.Stat(path); err == nil {
		key = path + "\x00" + strconv.FormatInt(fi.ModTime().UnixNano(), 10) + "\x00" + strconv.FormatInt(fi.Size(), 10)
		if f, ok := st.facts[key]; ok {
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
func dbCacheSummarize(c *dbCtx, e *colEnv, path string) *dbCacheFacts {
	raw, ok := colTurns(e, path)
	if !ok {
		ptQFail("db_cache_turns_unavailable")
	}
	if !ptQTruthy(raw) {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		ptQFail("db_cache_turns_not_list")
	}
	turns := make([]jsonObj, len(list))
	for i, t := range list {
		d, ok := t.(jsonObj)
		if !ok {
			ptQFail("db_cache_turn_not_dict")
		}
		turns[i] = d
	}
	model := dbPricingDominantTurnModel(turns)
	profKey, profile := dbPricingResolveCacheProfile(model, "claude")
	kind, _ := ptQGet(profile, "cache_kind", nil).(string)
	f := &dbCacheFacts{profKey: profKey, profile: profile, kind: kind}
	for _, t := range turns {
		cr := dbPricingPyInt(ptQGet(t, "cache_read", int64(0)))
		cc := dbPricingPyInt(ptQGet(t, "cache_creation", int64(0)))
		in := dbPricingPyInt(ptQGet(t, "input_tokens", int64(0)))
		f.cacheRead = pyAddN(pyI(f.cacheRead), pyI(cr)).i
		f.fullInput = pyAddN(pyI(f.fullInput), pyAddN(pyAddN(pyI(cr), pyI(cc)), pyI(in))).i
	}
	if kind != "explicit_ttl" {
		return f
	}
	for _, t := range turns {
		h1 := dbPricingPyInt(ptQGet(t, "cache_creation_1h", int64(0)))
		m5 := dbPricingPyInt(ptQGet(t, "cache_creation_5m", int64(0)))
		if h1 != 0 || m5 != 0 {
			ts, has := dbPricingTurnEpoch(ptQGet(t, "timestamp", nil))
			f.split = append(f.split, dbCacheSplit{ts, has, h1, m5})
		}
	}
	// boundary=min(candidate_floor, profile.get('effective_ttl_seconds') or candidate_floor)
	var boundary any = int64(300)
	if eff := ptQGet(profile, "effective_ttl_seconds", nil); ptQTruthy(eff) && pyLT(ptQMustNum(eff), pyI(300)) {
		boundary = eff
	}
	var dominant *string
	if model != "" {
		dominant = &model
	}
	var events []jsonObj
	dbPricingDetectExplicitTTL(c, turns, "", profile, dominant, nil, boundary, nil, &events)
	for _, ev := range events {
		ts, has := dbPricingTurnEpoch(ptQGet(ev, "timestamp", nil))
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

func dbCacheEvOf(e jsonObj, session, recKind string) *dbCacheEv {
	fl := func(k string) float64 {
		f, ok := ptQGet(e, k, nil).(float64)
		if !ok {
			ptQFail("db_cache_event_field_" + k)
		}
		return f
	}
	in := func(k string) int64 {
		n, ok := ptQGet(e, k, nil).(int64)
		if !ok {
			ptQFail("db_cache_event_field_" + k)
		}
		return n
	}
	return &dbCacheEv{
		rid: ptQGet(e, "request_id", nil), ts: ptQGet(e, "timestamp", nil), gap: ptQGet(e, "gap_seconds", nil),
		prevCached: in("prev_cached"), resume: in("resume_write"), tokens: in("tokens"),
		share: ptQGet(e, "share_1h", nil), writeRate: fl("write_rate"), write1h: fl("write_1h"),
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
func dbCacheTTLWaste(c *dbCtx, days int64) jsonObj { return dbCacheTTLWasteDetail(c, days, false) }

// dbCacheTTLWasteDetail is _get_cache_ttl_waste(days, collect_sessions): with collect the
// result gains "session_detail" (cache-report --verbose; the dashboard never asks for it).
func dbCacheTTLWasteDetail(c *dbCtx, days int64, collect bool) jsonObj {
	const runtime = "claude"
	base := jsonObj{
		{"available", false}, {"tier", "opportunity"}, {"period_days", days},
		{"wasted_tokens", int64(0)}, {"wasted_cost_usd", 0.0}, {"would_be_savings_1h_usd", 0.0},
		{"avoidable_behavioral_usd", 0.0}, {"affected_sessions", int64(0)}, {"scanned_sessions", int64(0)},
		{"no_cache_economics_sessions", int64(0)}, {"overall_cache_hit_rate", 0.0}, {"platform", runtime},
		{"by_provider", []any{}}, {"coverage_gaps", dbPricingCacheCoverageGaps(runtime)},
	}
	e := dbDetectColEnv(c)
	files := dbCacheFindFiles(e, days)
	if len(files) == 0 {
		return append(base, jsonKV{"recommendation", dbPricingCacheRemedyText("none")})
	}
	cutoff := float64(dbEpoch(c.Now()) - float64(days*86400))

	var provOrder []string
	provs := map[string]*dbCacheProv{}
	prov := func(key string, profile jsonObj) *dbCacheProv {
		if p, ok := provs[key]; ok {
			return p
		}
		str := func(k, def string, required bool) string {
			v, has := jsonObjGet(profile, k)
			if !has {
				if required {
					ptQFail("db_cache_profile_" + k) // KeyError
				}
				return def
			}
			s, ok := v.(string)
			if !ok {
				ptQFail("db_cache_profile_" + k + "_not_str")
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
	for _, fp := range files {
		facts := dbCacheFileSummary(c, e, fp)
		if facts == nil {
			continue
		}
		scanned++
		p := prov(facts.profKey, facts.profile)
		p.sessions++
		totalRead = pyAddN(pyI(totalRead), pyI(facts.cacheRead)).i
		totalFull = pyAddN(pyI(totalFull), pyI(facts.fullInput)).i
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
			sp[0] = pyAddN(pyI(sp[0]), pyI(s.h1)).i
			sp[1] = pyAddN(pyI(sp[1]), pyI(s.m5)).i
		}
		if _, ok := rebuildTTL[facts.profKey]; !ok {
			eff := ptQGet(facts.profile, "effective_ttl_seconds", nil)
			if !ptQTruthy(eff) {
				eff = int64(3600)
			}
			rebuildTTL[facts.profKey] = eff
		}
		kind, _ := ptQGet(facts.profile, "recoverable_kind", "avoidable_behavioral").(string)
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
		row jsonObj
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
		var boundary pyNum
		switch {
		case pyAddN(pyI(h1), pyI(m5)).i > 0 && h1 >= m5:
			boundary = pyI(3600)
		case pyAddN(pyI(h1), pyI(m5)).i > 0:
			boundary = pyI(300)
		default:
			v, ok := rebuildTTL[key]
			if !ok {
				v = int64(3600)
			}
			boundary = ptQMustNum(v)
		}
		p.ttl = boundary.value()
		evs := append([]*dbCacheEv{}, rebuildEvents[key]...)
		sort.SliceStable(evs, func(i, j int) bool { return ptQTruthy(evs[i].rid) && !ptQTruthy(evs[j].rid) })
		var sessOrder []string
		bySess := map[string][]*dbCacheEv{}
		for _, ev := range evs {
			if ev.gap == nil || pyLE(ptQMustNum(ev.gap), boundary) {
				continue
			}
			hasRID := ptQTruthy(ev.rid)
			ridKey := ""
			if hasRID {
				ridKey = dbCacheHashKey(ev.rid)
				if seenReq[ridKey] {
					continue
				}
			}
			shape := dbCacheTupleKey(ev.ts, ev.resume, ev.prevCached)
			if !hasRID && seenShape[shape] {
				continue
			}
			if hasRID {
				seenReq[ridKey] = true
			}
			seenShape[shape] = true
			if ev.share == nil {
				// No TTL split on the turn: the write rate follows the boundary.
				if pyGE(boundary, pyI(3600)) {
					ev.share, ev.writeRate = 1.0, ev.write1h
				} else {
					ev.share, ev.writeRate = 0.0, ev.write5m
				}
				ev.cost = pyMaxN(pyFl(0), pyDivN(pyMulN(pyI(ev.tokens), pyFl(float64(ev.writeRate-ev.readRate))), pyFl(1e6))).f
			}
			if _, ok := bySess[ev.session]; !ok {
				sessOrder = append(sessOrder, ev.session)
			}
			bySess[ev.session] = append(bySess[ev.session], ev)
		}
		provCost := 0.0
		for _, s := range sessOrder {
			kept := bySess[s]
			toks := make([]pyNum, len(kept))
			costs := make([]pyNum, len(kept))
			repeats := make([]pyNum, len(kept))
			for i, ev := range kept {
				toks[i], costs[i], repeats[i] = pyI(ev.tokens), pyFl(ev.cost), pyFl(ev.repeat)
			}
			sTokens := pySumN(toks...).i
			sCost := pySumN(costs...).float()
			sRec := sCost
			if kept[0].recKind == "recoverable_1h" {
				sRec = pyMaxN(pyFl(0), pyFl(float64(pySumN(repeats...).float()-kept[0].first))).f
			}
			p.affected++
			p.wastedTokens = pyAddN(pyI(p.wastedTokens), pyI(sTokens)).i
			p.wastedCost = float64(p.wastedCost + sCost)
			p.recoverable = float64(p.recoverable + sRec)
			provCost = float64(provCost + sCost)
			rbSessions[s] = true
			for _, ev := range kept {
				rbEvents++
				rbTokens = pyAddN(pyI(rbTokens), pyI(ev.tokens)).i
				rbCost = float64(rbCost + ev.cost)
				rbWrite = float64(rbWrite + pyDivN(pyMulN(pyI(ev.tokens), pyFl(ev.writeRate)), pyFl(1e6)).f)
				rbRead = float64(rbRead + pyDivN(pyMulN(pyI(ev.tokens), pyFl(ev.readRate)), pyFl(1e6)).f)
				t1h := pyRound0(pyMulN(pyI(ev.tokens), ptQMustNum(ev.share)))
				rb1h = pyAddN(pyI(rb1h), pyI(t1h)).i
				rb5m = pyAddN(pyI(rb5m), pySubN(pyI(ev.tokens), pyI(t1h))).i
			}
			if collect {
				gap := ptQMustNum(kept[0].gap)
				for _, ev := range kept[1:] {
					gap = pyMaxN(gap, ptQMustNum(ev.gap))
				}
				gapInt := gap.i
				if gap.isF {
					gapInt = pyTruncInt(gap.f)
				}
				est := dbCacheRound4(sCost)
				detail = append(detail, detailRow{jsonObj{{"session", filepath.Base(s)}, {"gap_seconds", gapInt},
					{"rewritten_tokens", sTokens}, {"est_cost_usd", est}}, est})
			}
		}
		if provCost > topCost {
			topCost = provCost
			rbTTL = boundary.value()
		}
	}
	rebuild := jsonObj{
		{"events", rbEvents}, {"tokens", rbTokens},
		{"cost_usd", dbCacheRound4(rbCost)}, {"write_usd", dbCacheRound4(rbWrite)},
		{"read_instead_usd", dbCacheRound4(rbRead)}, {"sessions", int64(len(rbSessions))},
		{"ttl_seconds", rbTTL},
		{"tokens_by_class", jsonObj{{"cache_write_1h", rb1h}, {"cache_write_5m", rb5m}}},
	}

	hitRate := 0.0
	if totalFull > 0 {
		hitRate = pyDivN(pyI(totalRead), pyI(totalFull)).f
	}
	sorted := append([]string{}, provOrder...)
	sort.SliceStable(sorted, func(i, j int) bool { return -provs[sorted[i]].wastedCost < -provs[sorted[j]].wastedCost })
	byProvider := []any{}
	var wasteTokens, affected int64
	var wasteCost, recoverable, avoidable float64
	for _, key := range sorted {
		p := provs[key]
		wasteTokens = pyAddN(pyI(wasteTokens), pyI(p.wastedTokens)).i
		wasteCost = float64(wasteCost + p.wastedCost)
		if p.recKind == "avoidable_behavioral" {
			avoidable = float64(avoidable + p.recoverable)
		} else {
			recoverable = float64(recoverable + p.recoverable)
		}
		affected = pyAddN(pyI(affected), pyI(p.affected)).i
		byProvider = append(byProvider, jsonObj{
			{"provider", key}, {"label", p.label}, {"cache_kind", p.cacheKind}, {"confidence", p.confidence},
			{"recoverable_kind", p.recKind}, {"sessions", p.sessions}, {"affected_sessions", p.affected},
			{"wasted_tokens", p.wastedTokens}, {"wasted_cost_usd", dbCacheRound4(p.wastedCost)},
			{"recoverable_usd", dbCacheRound4(p.recoverable)}, {"ttl_seconds", p.ttl},
			{"remedy", dbPricingCacheRemedyText(p.remedyKey)},
		})
	}
	set := func(k string, v any) { dbPricingSetKey(&base, k, v) }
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
	remedy := dbPricingCacheRemedyText("claude_code")
	if len(byProvider) > 0 {
		top := byProvider[0].(jsonObj)
		if ptQGet(top, "wasted_cost_usd", 0.0).(float64) > 0 {
			remedy = ptQGet(top, "remedy", "").(string)
		}
	}
	set("recommendation", remedy)
	return base
}

func dbCacheRound4(f float64) float64 { return pyRoundN(pyFl(f), 4).f }

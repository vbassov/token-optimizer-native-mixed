//go:build windows

package main

// mc_kwtick_book_windows.go: the realized booking of `tokopt keepwarm-tick`:
// cache_policy.keepwarm_detect_realized with _keepwarm_booked_pause_keys,
// _keepwarm_first_usage_after (parse_session_turns: the native "turns"
// compute, dmTurns), keepwarm_resume_is_warm, _keepwarm_log_realized_savings,
// _keepwarm_model_norm, _keepwarm_ping_cost_est, keepwarm_economics.
// transcript_changed, keepwarm_safety.compacted_since and savings_story.
// keepwarm_pause_net / keepwarm_reload_value (keepwarm_auto.avoided_reload).
//
// A pause this port cannot judge books nothing this tick (no ledger marker,
// no savings row): under-counting is the safe direction. Everything that can
// hand off is settled before the ledger marker is written: the realized row,
// the session UUID, the model key, trends.db readiness (_init_trends_db, run
// natively first) and the local clock (TZ set: not reproduced).

import (
	"io"
	"math/big"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	mcKwtWarmRead   = 0.50 // _KEEPWARM_WARM_READ_FRACTION
	mcKwtWarmWrite  = 0.50 // _KEEPWARM_WARM_WRITE_FRACTION
	mcKwtCompactMax = 5 * 1024 * 1024
)

// detectRealized is keepwarm_detect_realized(now=now): the number of
// realized rows it inserted (out['realized']). A Python exception outside
// its try blocks passes (the tick ends, as in Python); a value this port
// cannot judge there books nothing more this tick.
func (k *mcKwt) detectRealized(now float64) (realized int64) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dkModExc); ok {
				panic(r)
			}
		}
	}()
	records := k.loadRecords(k.dk.sidecarPath(), false)
	var booked map[string]bool
	var proved map[string][]any
	if mcKwtCatch(func() {
		rows := k.dk.loadLedgerRows()
		booked = map[string]bool{}
		for _, r := range rows {
			if st := ptQGet(r, "status", nil); dkModStrIs(st, "realized") || dkModStrIs(st, "loss") {
				if key := ptQGet(r, "pause_key", nil); ptQTruthy(key) {
					booked[ptQPyStr(key)] = true
				}
			}
		}
		proved = map[string][]any{}
		for _, r := range rows {
			if dkModStrIs(ptQGet(r, "source", nil), "keepwarm-headless") && dkModStrIs(ptQGet(r, "status", nil), "ok") &&
				ptQGet(r, "proof", nil) == true {
				key := dkKwKey(ptQGet(r, "pause_key", nil))
				proved[key] = append(proved[key], dkKwGet(r, "ts"))
			}
		}
	}, func(c string) bool { return dkKwCaught(c) }) {
		return 0
	}
	byPause := mcKwtByPause(records)
	for _, key := range byPause.keys {
		rec := byPause.vals[key]
		exc, _ := mcKwtRun(func() {
			if k.detectOne(rec, now, booked, proved) {
				realized++
			}
		})
		if exc != "" {
			func() {
				defer func() { _ = recover() }()
				k.logAppend(jsonObj{{"ts", now}, {"event", "detect_realized_error"},
					{"session_id", dkModHead(ptQPyStr(ptQGet(rec, "session_id", nil)), 64)}, {"error", exc}})
			}()
		}
		// unsure: this pause books nothing this tick
	}
	return realized
}

// detectOne is one pass of keepwarm_detect_realized's record loop: true
// when it inserted a realized savings row.
func (k *mcKwt) detectOne(rec jsonObj, now float64, booked map[string]bool, proved map[string][]any) bool {
	sid, armTS := ptQGet(rec, "session_id", nil), ptQGet(rec, "ts", nil)
	sidStr, isStr := sid.(string)
	if !isStr {
		ptQFail("a pause whose session_id is not a str")
	}
	pauseKey := dkModPauseKey(sidStr, armTS)
	pings := dkModOr(ptQGet(rec, "pings_fired", nil), []any{})
	if p := proved[dkKwKey(pauseKey)]; len(p) > mcKwtLen(pings) {
		pings = p
		rec = dkModSet(dkModSet(append(jsonObj(nil), rec...), "auto_warm", true), "pings_fired", p)
	}
	nPings := mcKwtLen(pings)
	if nPings == 0 || ptQTruthy(ptQGet(rec, "ping_failed", nil)) {
		return false
	}
	if booked[pauseKey] {
		return false
	}
	verdict := "gone"
	if exc, unsure := mcKwtRun(func() { verdict = k.classify(rec, now) }); unsure {
		ptQFail("a pause this port cannot classify")
	} else if exc != "" {
		verdict = "gone"
	}
	if verdict != "resumed" && !(verdict == "gone" && k.transcriptChanged(rec)) {
		return false
	}
	tp := ptQGet(rec, "transcript_path", nil)
	if k.compactedSince(rec) {
		return false
	}
	var turn jsonObj
	if ptQTruthy(tp) {
		turn = k.firstUsageAfter(tp, armTS)
	}
	if turn == nil {
		return false
	}
	resume := keepwarmEpoch(k.x.e.ptQEnv, ptQGet(turn, "timestamp", nil))
	ttl := int64(300)
	if dkModStrIs(ptQGet(rec, "ttl_kind", nil), "1h") {
		ttl = 3600
	}
	if resume == nil {
		return false
	}
	last := dkModOr(ptQGet(rec, "last_turn_ts", nil), armTS)
	if float64(*resume-dkModFloat(last)) <= float64(ttl) {
		return false
	}
	if ptQTruthy(ptQGet(rec, "auto_warm", nil)) && !mcKwtAnyCovers(pings, *resume, ttl) {
		return false
	}
	prefix := ptQGet(rec, "prefix_proxy", nil)
	warm, known := k.resumeIsWarm(turn, prefix)
	if !known {
		return false
	}
	model := ptQGet(rec, "model", nil)
	intOr0 := func(v any) int64 { return dkModIntOf(dkModOr(v, int64(0))) }
	if warm {
		net, ok := k.pauseNet(rec, now, k.dk.loadLedgerRows())
		if !ok {
			return false
		}
		prep := k.prepareInsert(sidStr, model)
		row := jsonObj{{"session_id", sidStr}, {"ts", now}, {"status", "realized"}, {"pause_key", pauseKey},
			{"model", k.modelNorm(model)}, {"prefix_proxy", intOr0(prefix)}, {"pings", int64(nPings)},
			{"realized_usd", pyRoundN(pyFl(k.reloadValue(rec)), 6).f},
			{"cache_read", intOr0(ptQGet(turn, "cache_read", int64(0)))},
			{"cache_creation", intOr0(ptQGet(turn, "cache_creation", int64(0)))}}
		// Marker first: a marker without its savings row only under-counts.
		k.ledgerAppend(row)
		inserted := k.insertRealized(prep, net, sidStr, pauseKey)
		booked[pauseKey] = true
		return inserted > 0
	}
	row := jsonObj{{"session_id", sidStr}, {"ts", now}, {"status", "loss"}, {"pause_key", pauseKey},
		{"model", k.modelNorm(model)}, {"prefix_proxy", intOr0(prefix)}, {"pings", int64(nPings)},
		{"cache_read", intOr0(ptQGet(turn, "cache_read", int64(0)))},
		{"cache_creation", intOr0(ptQGet(turn, "cache_creation", int64(0)))}}
	k.ledgerAppend(row)
	booked[pauseKey] = true
	return false
}

// mcKwtLen is len(v) (TypeError for a value without one).
func mcKwtLen(v any) int {
	switch x := v.(type) {
	case []any:
		return len(x)
	case jsonObj:
		return len(x)
	case string:
		return utf8.RuneCountInString(x)
	}
	dkModRaise("TypeError")
	return 0
}

// mcKwtAnyCovers is any(ping <= resume_ts <= ping + ttl for ping in pings).
func mcKwtAnyCovers(pings any, resume float64, ttl int64) bool {
	var items []any
	switch x := pings.(type) {
	case []any:
		items = x
	case jsonObj, string:
		if mcKwtLen(x) > 0 {
			dkModRaise("TypeError") // a str or a key compared with a float
		}
	default:
		dkModRaise("TypeError")
	}
	r := dkModN{f: resume, isF: true}
	for _, p := range items {
		n, ok := dkModNumOf(p)
		if !ok {
			dkModRaise("TypeError")
		}
		if c, ordered := dkModCmpN(n, r); !ordered || c > 0 {
			continue
		}
		var hi dkModN
		if n.isF {
			hi = dkModN{f: float64(n.f + float64(ttl)), isF: true}
		} else {
			hi = dkModN{r: new(big.Rat).Add(n.r, new(big.Rat).SetInt64(ttl))}
		}
		if c, ordered := dkModCmpN(r, hi); ordered && c <= 0 {
			return true
		}
	}
	return false
}

// transcriptChanged is keepwarm_economics.transcript_changed(record).
func (k *mcKwt) transcriptChanged(rec jsonObj) (changed bool) {
	if mcKwtCatch(func() {
		p := mcKwtPath(dkKwGet(rec, "transcript_path"))
		st, err := os.Stat(p)
		if err != nil {
			dkModRaise("OSError")
		}
		if want, has := jsonObjGet(rec, "terminal_turn"); has {
			turn := mcKwtTerminalTurn(p)
			changed = turn == nil || !dkModEq(turn, want)
			return
		}
		changed = st.Size() != dkModIntOf(dkKwGet(rec, "byte_size")) ||
			dkModMtime(st) != dkModFloat(dkKwGet(rec, "transcript_mtime"))
	}, func(c string) bool {
		return c == "KeyError" || c == "TypeError" || c == "ValueError" || dkKwOSFamily(c)
	}) {
		return false
	}
	return changed
}

// compactedSince is keepwarm_safety.compacted_since(record): fail closed.
func (k *mcKwt) compactedSince(rec jsonObj) (compacted bool) {
	if mcKwtCatch(func() {
		p := mcKwtPath(dkKwGet(rec, "transcript_path"))
		offset := dkModIntOf(dkKwGet(rec, "byte_size"))
		st, err := os.Stat(p)
		if offset < 0 {
			compacted = true
			return
		}
		if err != nil {
			dkModRaise("OSError")
		}
		if st.Size() < offset || st.Size()-offset > mcKwtCompactMax {
			compacted = true
			return
		}
		f, err := os.Open(p)
		if err != nil {
			dkModRaise("OSError")
		}
		defer f.Close()
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			dkModRaise("OSError")
		}
		tail, err := io.ReadAll(f)
		if err != nil {
			dkModRaise("OSError")
		}
		s := string(tail)
		compacted = strings.Contains(s, "compact_boundary") || strings.Contains(s, "isCompactSummary")
	}, func(c string) bool {
		return c == "KeyError" || c == "TypeError" || c == "ValueError" || dkKwOSFamily(c)
	}) {
		return true
	}
	return compacted
}

// firstUsageAfter is _keepwarm_first_usage_after(transcript_path, arm_ts):
// the earliest usage-bearing turn strictly after the arm, nil for None.
func (k *mcKwt) firstUsageAfter(tp, armTS any) jsonObj {
	path, isStr := tp.(string)
	if !isStr {
		ptQFail("a transcript path that is not a str")
	}
	v, ok := dmTurns(k.x.e, path)
	if !ok {
		ptQFail("parse_session_turns this port cannot run here")
	}
	turns, isList := v.([]any)
	if !isList || len(turns) == 0 {
		return nil
	}
	boundary := 0.0
	if f, st := pyFloatAny(dkModOr(armTS, int64(0))); st == pyFloatOK {
		boundary = f
	}
	var best jsonObj
	var bestTS float64
	for _, t := range turns {
		d, isD := t.(jsonObj)
		if !isD {
			ptQFail("a parsed turn that is not a dict")
		}
		ep := keepwarmEpoch(k.x.e.ptQEnv, ptQGet(d, "timestamp", nil))
		if ep == nil || *ep <= float64(boundary+0.001) {
			continue
		}
		pos := func(key string) bool { return dkModIntOf(dkModOr(ptQGet(d, key, int64(0)), int64(0))) > 0 }
		if !pos("cache_read") && !pos("cache_creation") && !pos("input_tokens") {
			continue
		}
		if best == nil || *ep < bestTS {
			best, bestTS = d, *ep
		}
	}
	return best
}

// resumeIsWarm is keepwarm_resume_is_warm(turn, prefix_proxy): known=false
// for its None.
func (k *mcKwt) resumeIsWarm(turn jsonObj, prefixV any) (warm, known bool) {
	var prefix int64
	if mcKwtCatch(func() { prefix = dkModIntOf(dkModOr(prefixV, int64(0))) }, func(c string) bool {
		return c == "TypeError" || c == "ValueError"
	}) {
		prefix = 0
	}
	if prefix <= 0 {
		return false, false
	}
	get := func(key, fallback string) int64 {
		v, has := jsonObjGet(turn, key)
		if !has {
			v = ptQGet(turn, fallback, int64(0))
		}
		return dkModIntOf(dkModOr(v, int64(0)))
	}
	cr := get("resume_cache_read", "cache_read")
	cc := get("resume_cache_creation", "cache_creation")
	return float64(cr) >= float64(mcKwtWarmRead*float64(prefix)) && float64(cc) < float64(mcKwtWarmWrite*float64(prefix)), true
}

// ---- prices -----------------------------------------------------------------------

// cards is PRICING_TIERS["anthropic"]["claude_models"] (the _KEEPWARM_*
// per-token tables are derived from it).
func (k *mcKwt) cards() map[string]colCard { return k.dk.allPrices()["anthropic"].models }

// modelNorm is _keepwarm_model_norm(model).
func (k *mcKwt) modelNorm(model any) string {
	if !ptQTruthy(model) {
		return "sonnet"
	}
	s, ok := model.(string)
	if !ok {
		ptQFail("a model id that is not a str")
	}
	if n, ok := colNormalizeModelName(s); ok {
		if _, priced := k.cards()[n]; priced {
			return n
		}
	}
	return "sonnet"
}

// pingCostEst is _keepwarm_ping_cost_est(prefix_tokens, model).
func (k *mcKwt) pingCostEst(prefixV, model any) float64 {
	card := k.cards()[k.modelNorm(model)]
	readRate := float64(card["cache_read"] / 1_000_000)
	var prefix int64
	if mcKwtCatch(func() { prefix = dkModIntOf(prefixV) }, func(c string) bool {
		return c == "TypeError" || c == "ValueError"
	}) {
		prefix = 0
	}
	prefix = max(0, prefix)
	inputRate := float64(card["input"] / 1_000_000)
	return float64(float64(float64(prefix)*readRate)*1.05) + float64(1000*inputRate)
}

// reloadValue is savings_story.keepwarm_reload_value(facade, record).
func (k *mcKwt) reloadValue(rec jsonObj) float64 {
	prefix := max(0, dkModIntOf(dkModOr(ptQGet(rec, "prefix_proxy", nil), int64(0))))
	model := ptQGet(rec, "model", nil)
	if ptQTruthy(ptQGet(rec, "auto_warm", nil)) && dkModStrIs(ptQGet(rec, "ttl_kind", nil), "1h") {
		read := k.dk.cost(model, 0, 0, prefix, 0, 0, 0)
		write := k.dk.cost(model, 0, 0, 0, prefix, prefix, 0)
		if v := float64(write - read); v > 0.0 {
			return v
		}
		return 0.0
	}
	key := k.modelNorm(model)
	cards := k.cards()
	sonnet := cards["sonnet"]
	premium := float64(sonnet["cache_write"] / sonnet["input"]) // "5m" and "unknown"
	switch t := dkModOr(ptQGet(rec, "ttl_kind", nil), "unknown").(type) {
	case string:
		if t == "1h" {
			premium = float64(sonnet["cache_write_1h"] / sonnet["input"])
		}
	case []any, jsonObj:
		dkModRaise("TypeError") // unhashable dict key
	}
	write := float64(float64(cards[key]["input"]/1_000_000) * premium)
	diff := float64(write - float64(cards[key]["cache_read"]/1_000_000))
	if !(diff > 0.0) {
		diff = 0.0
	}
	return float64(float64(prefix) * diff)
}

// pauseNet is savings_story.keepwarm_pause_net(facade, record, now, rows):
// ok=false for its None.
func (k *mcKwt) pauseNet(rec jsonObj, now float64, rows []jsonObj) (float64, bool) {
	sid := ptQPyStr(dkModOr(ptQGet(rec, "session_id", nil), ""))
	start := dkModFloat(dkModOr(ptQGet(rec, "ts", nil), int64(0)))
	var pauseKey any
	hasKey := false
	if ptQTruthy(ptQGet(rec, "auto_warm", nil)) {
		hasKey = true
		pauseKey = dkModOr(ptQGet(rec, "pause_key", nil), dkModPauseKey(sid, start))
	}
	var outcomes []jsonObj
	for _, row := range rows {
		if ptQPyStr(dkModOr(ptQGet(row, "session_id", nil), "")) != sid {
			continue
		}
		if st := ptQGet(row, "status", nil); !dkModStrIs(st, "ok") && !dkModStrIs(st, "error") && !dkModStrIs(st, "timeout") {
			continue
		}
		if hasKey && !dkModEq(ptQGet(row, "pause_key", nil), pauseKey) {
			continue
		}
		if ts := dkModFloat(dkModOr(ptQGet(row, "ts", nil), int64(0))); !(start <= ts && ts <= now) {
			continue
		}
		outcomes = append(outcomes, row)
	}
	if len(outcomes) < mcKwtLen(dkModOr(ptQGet(rec, "pings_fired", nil), []any{})) {
		return 0, false
	}
	estimate := k.pingCostEst(ptQGet(rec, "prefix_proxy", nil), ptQGet(rec, "model", nil))
	costs := make([]float64, 0, len(outcomes))
	for _, row := range outcomes {
		c := dkModFloat(dkModOr(ptQGet(row, "cost_usd", nil), int64(0)))
		if c == 0 {
			c = estimate
		}
		costs = append(costs, c)
	}
	return float64(k.reloadValue(rec) - pySum(costs)), true
}

// ---- savings_events ---------------------------------------------------------------

// mcKwtInsert is what _keepwarm_log_realized_savings computes before its INSERT.
type mcKwtInsert struct {
	uuid   any
	unjoin int64
	model  string
	raised bool // _init_trends_db raises: nothing is inserted (0)
}

// prepareInsert settles every hand-off of _keepwarm_log_realized_savings
// before the ledger marker is written.
func (k *mcKwt) prepareInsert(sid string, model any) mcKwtInsert {
	if tz, set := os.LookupEnv("TZ"); set {
		mtWall(time.Now().Unix(), tz, set) // an unreadable TZ is refused here
	}
	p := mcKwtInsert{model: k.modelNorm(model)}
	// _init_trends_db raising ends in the function's `except Exception: return 0`.
	p.raised = !trendsReadyOr(k.x.e.ptQEnv, "trends.db that _init_trends_db cannot ready natively", trendsAnyErr)
	if u := ptExtractSessionUUID(sid); u != "" {
		p.uuid = u
	} else {
		switch sid {
		case "", "unknown", "test-123", "perf_test", "regtest", "demo":
		default:
			if utf8.RuneCountInString(sid) <= 20 && !strings.Contains(sid, "-") {
				p.unjoin = 1
			}
		}
	}
	return p
}

// insertRealized is the INSERT OR IGNORE of _keepwarm_log_realized_savings:
// the rows inserted (0 on a duplicate pause_key or any error).
func (k *mcKwt) insertRealized(p mcKwtInsert, net float64, sid, pauseKey string) int64 {
	if p.raised {
		return 0
	}
	db, err := colConnectTrendsErr(k.x.e.TrendsPath)
	if err != nil {
		return 0
	}
	defer db.close()
	stamp := k.stamp
	if stamp == "" {
		tz, set := os.LookupEnv("TZ")
		stamp = ptPyNowISO(mtLocalNaive(time.Now(), tz, set))
	}
	n, err := db.exec("INSERT OR IGNORE INTO savings_events "+
		"(timestamp, event_type, tokens_saved, cost_saved_usd, "+
		"session_id, session_uuid, detail, model, unjoinable, pause_key) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		stamp, "keepwarm_estimated", int64(0), net, sid, p.uuid,
		"estimated avoided reload less ping spend", p.model, p.unjoin, pauseKey)
	if err != nil || db.commit() != nil {
		return 0
	}
	return max(0, n)
}

//go:build windows

package keepwarm

// mc_kwtick_book_windows.go: the realized booking of `tokopt keepwarm-tick`:
// cache_policy.keepwarm_detect_realized with _keepwarm_booked_pause_keys,
// _keepwarm_first_usage_after (parse_session_turns: the native "turns"
// compute, DmTurns), keepwarm_resume_is_warm, _keepwarm_log_realized_savings,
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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
func (k *McKwt) detectRealized(now float64) (realized int64) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dbcore.DkModExc); ok {
				panic(r)
			}
		}
	}()
	records := k.LoadRecords(k.Dk.SidecarPath(), false)
	var booked map[string]bool
	var proved map[string][]any
	if McKwtCatch(func() {
		rows := k.Dk.LoadLedgerRows()
		booked = map[string]bool{}
		for _, r := range rows {
			if st := pyx.DictGetOr(r, "status", nil); DkModStrIs(st, "realized") || DkModStrIs(st, "loss") {
				if key := pyx.DictGetOr(r, "pause_key", nil); pyx.PtQTruthy(key) {
					booked[quality.PtQPyStr(key)] = true
				}
			}
		}
		proved = map[string][]any{}
		for _, r := range rows {
			if DkModStrIs(pyx.DictGetOr(r, "source", nil), "keepwarm-headless") && DkModStrIs(pyx.DictGetOr(r, "status", nil), "ok") &&
				pyx.DictGetOr(r, "proof", nil) == true {
				key := DkKwKey(pyx.DictGetOr(r, "pause_key", nil))
				proved[key] = append(proved[key], DkKwGet(r, "ts"))
			}
		}
	}, func(c string) bool { return DkKwCaught(c) }) {
		return 0
	}
	byPause := McKwtByPause(records)
	for _, key := range byPause.Keys {
		rec := byPause.Vals[key]
		exc, _ := mcKwtRun(func() {
			if k.DetectOne(rec, now, booked, proved) {
				realized++
			}
		})
		if exc != "" {
			func() {
				defer func() { _ = recover() }()
				k.LogAppend(pyx.Dict{{K: "ts", V: now}, {K: "event", V: "detect_realized_error"},
					{K: "session_id", V: DkModHead(quality.PtQPyStr(pyx.DictGetOr(rec, "session_id", nil)), 64)}, {K: "error", V: exc}})
			}()
		}
		// unsure: this pause books nothing this tick
	}
	return realized
}

// detectOne is one pass of keepwarm_detect_realized's record loop: true
// when it inserted a realized savings row.
func (k *McKwt) DetectOne(rec pyx.Dict, now float64, booked map[string]bool, proved map[string][]any) bool {
	sid, armTS := pyx.DictGetOr(rec, "session_id", nil), pyx.DictGetOr(rec, "ts", nil)
	sidStr, isStr := sid.(string)
	if !isStr {
		pyx.Fail("a pause whose session_id is not a str")
	}
	pauseKey := DkModPauseKey(sidStr, armTS)
	pings := DkModOr(pyx.DictGetOr(rec, "pings_fired", nil), []any{})
	if p := proved[DkKwKey(pauseKey)]; len(p) > mcKwtLen(pings) {
		pings = p
		rec = DkModSet(DkModSet(append(pyx.Dict(nil), rec...), "auto_warm", true), "pings_fired", p)
	}
	nPings := mcKwtLen(pings)
	if nPings == 0 || pyx.PtQTruthy(pyx.DictGetOr(rec, "ping_failed", nil)) {
		return false
	}
	if booked[pauseKey] {
		return false
	}
	verdict := "gone"
	if exc, unsure := mcKwtRun(func() { verdict = k.classify(rec, now) }); unsure {
		pyx.Fail("a pause this port cannot classify")
	} else if exc != "" {
		verdict = "gone"
	}
	if verdict != "resumed" && !(verdict == "gone" && k.transcriptChanged(rec)) {
		return false
	}
	tp := pyx.DictGetOr(rec, "transcript_path", nil)
	if k.compactedSince(rec) {
		return false
	}
	var turn pyx.Dict
	if pyx.PtQTruthy(tp) {
		turn = k.firstUsageAfter(tp, armTS)
	}
	if turn == nil {
		return false
	}
	resume := quality.KeepwarmEpoch(k.X.E.Env, pyx.DictGetOr(turn, "timestamp", nil))
	ttl := int64(300)
	if DkModStrIs(pyx.DictGetOr(rec, "ttl_kind", nil), "1h") {
		ttl = 3600
	}
	if resume == nil {
		return false
	}
	last := DkModOr(pyx.DictGetOr(rec, "last_turn_ts", nil), armTS)
	if float64(*resume-DkModFloat(last)) <= float64(ttl) {
		return false
	}
	if pyx.PtQTruthy(pyx.DictGetOr(rec, "auto_warm", nil)) && !mcKwtAnyCovers(pings, *resume, ttl) {
		return false
	}
	prefix := pyx.DictGetOr(rec, "prefix_proxy", nil)
	warm, known := k.resumeIsWarm(turn, prefix)
	if !known {
		return false
	}
	model := pyx.DictGetOr(rec, "model", nil)
	intOr0 := func(v any) int64 { return DkModIntOf(DkModOr(v, int64(0))) }
	if warm {
		net, ok := k.pauseNet(rec, now, k.Dk.LoadLedgerRows())
		if !ok {
			return false
		}
		prep := k.prepareInsert(sidStr, model)
		row := pyx.Dict{{K: "session_id", V: sidStr}, {K: "ts", V: now}, {K: "status", V: "realized"}, {K: "pause_key", V: pauseKey},
			{K: "model", V: k.modelNorm(model)}, {K: "prefix_proxy", V: intOr0(prefix)}, {K: "pings", V: int64(nPings)},
			{K: "realized_usd", V: pyx.RoundN(pyx.Fl(k.reloadValue(rec)), 6).F},
			{K: "cache_read", V: intOr0(pyx.DictGetOr(turn, "cache_read", int64(0)))},
			{K: "cache_creation", V: intOr0(pyx.DictGetOr(turn, "cache_creation", int64(0)))}}
		// Marker first: a marker without its savings row only under-counts.
		k.ledgerAppend(row)
		inserted := k.insertRealized(prep, net, sidStr, pauseKey)
		booked[pauseKey] = true
		return inserted > 0
	}
	row := pyx.Dict{{K: "session_id", V: sidStr}, {K: "ts", V: now}, {K: "status", V: "loss"}, {K: "pause_key", V: pauseKey},
		{K: "model", V: k.modelNorm(model)}, {K: "prefix_proxy", V: intOr0(prefix)}, {K: "pings", V: int64(nPings)},
		{K: "cache_read", V: intOr0(pyx.DictGetOr(turn, "cache_read", int64(0)))},
		{K: "cache_creation", V: intOr0(pyx.DictGetOr(turn, "cache_creation", int64(0)))}}
	k.ledgerAppend(row)
	booked[pauseKey] = true
	return false
}

// mcKwtLen is len(v) (TypeError for a value without one).
func mcKwtLen(v any) int {
	switch x := v.(type) {
	case []any:
		return len(x)
	case pyx.Dict:
		return len(x)
	case string:
		return utf8.RuneCountInString(x)
	}
	DkModRaise("TypeError")
	return 0
}

// mcKwtAnyCovers is any(ping <= resume_ts <= ping + ttl for ping in pings).
func mcKwtAnyCovers(pings any, resume float64, ttl int64) bool {
	var items []any
	switch x := pings.(type) {
	case []any:
		items = x
	case pyx.Dict, string:
		if mcKwtLen(x) > 0 {
			DkModRaise("TypeError") // a str or a key compared with a float
		}
	default:
		DkModRaise("TypeError")
	}
	r := DkModN{F: resume, IsF: true}
	for _, p := range items {
		n, ok := DkModNumOf(p)
		if !ok {
			DkModRaise("TypeError")
		}
		if c, ordered := DkModCmpN(n, r); !ordered || c > 0 {
			continue
		}
		var hi DkModN
		if n.IsF {
			hi = DkModN{F: float64(n.F + float64(ttl)), IsF: true}
		} else {
			hi = DkModN{R: new(big.Rat).Add(n.R, new(big.Rat).SetInt64(ttl))}
		}
		if c, ordered := DkModCmpN(r, hi); ordered && c <= 0 {
			return true
		}
	}
	return false
}

// transcriptChanged is keepwarm_economics.transcript_changed(record).
func (k *McKwt) transcriptChanged(rec pyx.Dict) (changed bool) {
	if McKwtCatch(func() {
		p := mcKwtPath(DkKwGet(rec, "transcript_path"))
		st, err := os.Stat(p)
		if err != nil {
			DkModRaise("OSError")
		}
		if want, has := pyx.DictGet(rec, "terminal_turn"); has {
			turn := mcKwtTerminalTurn(p)
			changed = turn == nil || !DkModEq(turn, want)
			return
		}
		changed = st.Size() != DkModIntOf(DkKwGet(rec, "byte_size")) ||
			dkModMtime(st) != DkModFloat(DkKwGet(rec, "transcript_mtime"))
	}, func(c string) bool {
		return c == "KeyError" || c == "TypeError" || c == "ValueError" || dkKwOSFamily(c)
	}) {
		return false
	}
	return changed
}

// compactedSince is keepwarm_safety.compacted_since(record): fail closed.
func (k *McKwt) compactedSince(rec pyx.Dict) (compacted bool) {
	if McKwtCatch(func() {
		p := mcKwtPath(DkKwGet(rec, "transcript_path"))
		offset := DkModIntOf(DkKwGet(rec, "byte_size"))
		st, err := os.Stat(p)
		if offset < 0 {
			compacted = true
			return
		}
		if err != nil {
			DkModRaise("OSError")
		}
		if st.Size() < offset || st.Size()-offset > mcKwtCompactMax {
			compacted = true
			return
		}
		f, err := os.Open(p)
		if err != nil {
			DkModRaise("OSError")
		}
		defer f.Close()
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			DkModRaise("OSError")
		}
		tail, err := io.ReadAll(f)
		if err != nil {
			DkModRaise("OSError")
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
func (k *McKwt) firstUsageAfter(tp, armTS any) pyx.Dict {
	path, isStr := tp.(string)
	if !isStr {
		pyx.Fail("a transcript path that is not a str")
	}
	v, ok := DmTurns(k.X.E, path)
	if !ok {
		pyx.Fail("parse_session_turns this port cannot run here")
	}
	turns, isList := v.([]any)
	if !isList || len(turns) == 0 {
		return nil
	}
	boundary := 0.0
	if f, st := pyx.FloatAny(DkModOr(armTS, int64(0))); st == pyx.FloatOK {
		boundary = f
	}
	var best pyx.Dict
	var bestTS float64
	for _, t := range turns {
		d, isD := t.(pyx.Dict)
		if !isD {
			pyx.Fail("a parsed turn that is not a dict")
		}
		ep := quality.KeepwarmEpoch(k.X.E.Env, pyx.DictGetOr(d, "timestamp", nil))
		if ep == nil || *ep <= float64(boundary+0.001) {
			continue
		}
		pos := func(key string) bool { return DkModIntOf(DkModOr(pyx.DictGetOr(d, key, int64(0)), int64(0))) > 0 }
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
func (k *McKwt) resumeIsWarm(turn pyx.Dict, prefixV any) (warm, known bool) {
	var prefix int64
	if McKwtCatch(func() { prefix = DkModIntOf(DkModOr(prefixV, int64(0))) }, func(c string) bool {
		return c == "TypeError" || c == "ValueError"
	}) {
		prefix = 0
	}
	if prefix <= 0 {
		return false, false
	}
	get := func(key, fallback string) int64 {
		v, has := pyx.DictGet(turn, key)
		if !has {
			v = pyx.DictGetOr(turn, fallback, int64(0))
		}
		return DkModIntOf(DkModOr(v, int64(0)))
	}
	cr := get("resume_cache_read", "cache_read")
	cc := get("resume_cache_creation", "cache_creation")
	return float64(cr) >= float64(mcKwtWarmRead*float64(prefix)) && float64(cc) < float64(mcKwtWarmWrite*float64(prefix)), true
}

// ---- prices -----------------------------------------------------------------------

// cards is PRICING_TIERS["anthropic"]["claude_models"] (the _KEEPWARM_*
// per-token tables are derived from it).
func (k *McKwt) cards() map[string]prices.ColCard { return k.Dk.AllPrices()["anthropic"].Models }

// modelNorm is _keepwarm_model_norm(model).
func (k *McKwt) modelNorm(model any) string {
	if !pyx.PtQTruthy(model) {
		return "sonnet"
	}
	s, ok := model.(string)
	if !ok {
		pyx.Fail("a model id that is not a str")
	}
	if n, ok := prices.ColNormalizeModelName(s); ok {
		if _, priced := k.cards()[n]; priced {
			return n
		}
	}
	return "sonnet"
}

// pingCostEst is _keepwarm_ping_cost_est(prefix_tokens, model).
func (k *McKwt) pingCostEst(prefixV, model any) float64 {
	card := k.cards()[k.modelNorm(model)]
	readRate := float64(card["cache_read"] / 1_000_000)
	var prefix int64
	if McKwtCatch(func() { prefix = DkModIntOf(prefixV) }, func(c string) bool {
		return c == "TypeError" || c == "ValueError"
	}) {
		prefix = 0
	}
	prefix = max(0, prefix)
	inputRate := float64(card["input"] / 1_000_000)
	return float64(float64(float64(prefix)*readRate)*1.05) + float64(1000*inputRate)
}

// reloadValue is savings_story.keepwarm_reload_value(facade, record).
func (k *McKwt) reloadValue(rec pyx.Dict) float64 {
	prefix := max(0, DkModIntOf(DkModOr(pyx.DictGetOr(rec, "prefix_proxy", nil), int64(0))))
	model := pyx.DictGetOr(rec, "model", nil)
	if pyx.PtQTruthy(pyx.DictGetOr(rec, "auto_warm", nil)) && DkModStrIs(pyx.DictGetOr(rec, "ttl_kind", nil), "1h") {
		read := k.Dk.Cost(model, 0, 0, prefix, 0, 0, 0)
		write := k.Dk.Cost(model, 0, 0, 0, prefix, prefix, 0)
		if v := float64(write - read); v > 0.0 {
			return v
		}
		return 0.0
	}
	key := k.modelNorm(model)
	cards := k.cards()
	sonnet := cards["sonnet"]
	premium := float64(sonnet["cache_write"] / sonnet["input"]) // "5m" and "unknown"
	switch t := DkModOr(pyx.DictGetOr(rec, "ttl_kind", nil), "unknown").(type) {
	case string:
		if t == "1h" {
			premium = float64(sonnet["cache_write_1h"] / sonnet["input"])
		}
	case []any, pyx.Dict:
		DkModRaise("TypeError") // unhashable dict key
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
func (k *McKwt) pauseNet(rec pyx.Dict, now float64, rows []pyx.Dict) (float64, bool) {
	sid := quality.PtQPyStr(DkModOr(pyx.DictGetOr(rec, "session_id", nil), ""))
	start := DkModFloat(DkModOr(pyx.DictGetOr(rec, "ts", nil), int64(0)))
	var pauseKey any
	hasKey := false
	if pyx.PtQTruthy(pyx.DictGetOr(rec, "auto_warm", nil)) {
		hasKey = true
		pauseKey = DkModOr(pyx.DictGetOr(rec, "pause_key", nil), DkModPauseKey(sid, start))
	}
	var outcomes []pyx.Dict
	for _, row := range rows {
		if quality.PtQPyStr(DkModOr(pyx.DictGetOr(row, "session_id", nil), "")) != sid {
			continue
		}
		if st := pyx.DictGetOr(row, "status", nil); !DkModStrIs(st, "ok") && !DkModStrIs(st, "error") && !DkModStrIs(st, "timeout") {
			continue
		}
		if hasKey && !DkModEq(pyx.DictGetOr(row, "pause_key", nil), pauseKey) {
			continue
		}
		if ts := DkModFloat(DkModOr(pyx.DictGetOr(row, "ts", nil), int64(0))); !(start <= ts && ts <= now) {
			continue
		}
		outcomes = append(outcomes, row)
	}
	if len(outcomes) < mcKwtLen(DkModOr(pyx.DictGetOr(rec, "pings_fired", nil), []any{})) {
		return 0, false
	}
	estimate := k.pingCostEst(pyx.DictGetOr(rec, "prefix_proxy", nil), pyx.DictGetOr(rec, "model", nil))
	costs := make([]float64, 0, len(outcomes))
	for _, row := range outcomes {
		c := DkModFloat(DkModOr(pyx.DictGetOr(row, "cost_usd", nil), int64(0)))
		if c == 0 {
			c = estimate
		}
		costs = append(costs, c)
	}
	return float64(k.reloadValue(rec) - pyx.Sum(costs)), true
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
func (k *McKwt) prepareInsert(sid string, model any) mcKwtInsert {
	if tz, set := os.LookupEnv("TZ"); set {
		platform.MtWall(time.Now().Unix(), tz, set) // an unreadable TZ is refused here
	}
	p := mcKwtInsert{model: k.modelNorm(model)}
	// _init_trends_db raising ends in the function's `except Exception: return 0`.
	p.raised = !store.TrendsReadyOr(k.X.E.Env, "trends.db that _init_trends_db cannot ready natively", store.TrendsAnyErr)
	if u := pyx.ExtractSessionUUID(sid); u != "" {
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
func (k *McKwt) insertRealized(p mcKwtInsert, net float64, sid, pauseKey string) int64 {
	if p.raised {
		return 0
	}
	db, err := store.ColConnectTrendsErr(k.X.E.TrendsPath)
	if err != nil {
		return 0
	}
	defer db.Close()
	stamp := k.Stamp
	if stamp == "" {
		tz, set := os.LookupEnv("TZ")
		stamp = pyx.PyNowISO(platform.MtLocalNaive(time.Now(), tz, set))
	}
	n, err := db.Exec("INSERT OR IGNORE INTO savings_events "+
		"(timestamp, event_type, tokens_saved, cost_saved_usd, "+
		"session_id, session_uuid, detail, model, unjoinable, pause_key) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		stamp, "keepwarm_estimated", int64(0), net, sid, p.uuid,
		"estimated avoided reload less ping spend", p.model, p.unjoin, pauseKey)
	if err != nil || db.Commit() != nil {
		return 0
	}
	return max(0, n)
}

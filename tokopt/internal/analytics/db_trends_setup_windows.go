package analytics

// db_trends_setup_windows.go: trends["first_call_context"]["setup_steps"].
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	setup_step.collect / measure_all / measure_step / summarize / prefix_of / _se / observe_step
//	                                             dbTrendsSetupSteps and helpers
//	setup_observation_cache.Cache / _valid / _version     dbTrendsObsCache
//	structural_archives.discover / _listing_text          dbTrendsDiscover / dbTrendsListingText
//	structural_value.card_resolver (rate_fn)              dbTrendsCacheReadRate
//
// The observation cache (SNAPSHOT_DIR/setup-observations-v1.json) is read and written as Python
// does; its version hashes the two Python sources, so it is only usable while they ship.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbTrendsWindow      = 20
	dbTrendsMinZ        = 3.0
	dbTrendsMinRelative = 0.01
	dbTrendsMADScale    = 1.4826
	dbTrendsObsFile     = "setup-observations-v1.json"
)

// dbTrendsSetupSteps is setup_step.collect(TRENDS_DB, SNAPSHOT_DIR, CLAUDE_DIR, card_resolver()).
func dbTrendsSetupSteps(c *dbcore.DbCtx) pyx.JsonObj {
	out, _ := dbTrendsSetupStepsCarried(c)
	return out
}

// dbTrendsCarry is one (ts_epoch, calls, rate) of a measured step's "carried" list (rate None:
// priced false).
type dbTrendsCarry struct {
	ts     float64
	n      int64
	rate   float64
	priced bool
}

// dbTrendsSetupStepsCarried is collect(..., keep_carried=True) as summary plus, per entry of its
// "steps" list, that step's "carried" list (the summary itself never holds it).
func dbTrendsSetupStepsCarried(c *dbcore.DbCtx) (pyx.JsonObj, [][]dbTrendsCarry) {
	if c.TrendsDB == "" || !settings.SsStructIsFile(c.TrendsDB) {
		return pyx.JsonObj{{K: "available", V: false}, {K: "why", V: "no ledger"}}, nil
	}
	var out pyx.JsonObj
	var carried [][]dbTrendsCarry
	if cls := dbTrendsTry(func() { out, carried = dbTrendsSetupCollect(c) }); cls != "" {
		if dbTrendsIsA(cls, "sqlite3.Error", "OSError", "ValueError", "TypeError", "KeyError") {
			return pyx.JsonObj{{K: "available", V: false}, {K: "why", V: "ledger unreadable"}}, nil
		}
		dbTrendsThrow(cls)
	}
	return out, carried
}

// dbTrendsSession is one session of setup_step.collect's series.
type dbTrendsSession struct {
	tsEpoch   float64
	total     int64
	firstUser any // components.get("first_user"): nil when absent
	apiCalls  any
	model     any
}

func dbTrendsSetupCollect(c *dbcore.DbCtx) (pyx.JsonObj, [][]dbTrendsCarry) {
	var trims []dbTrendsTrim
	for _, t := range dbTrendsLoadTrims(settings.SsStructReadJSONL(filepath.Join(c.SnapshotDir, "structural_trims.jsonl"))) {
		if t.tokens > 0 {
			trims = append(trims, t)
		}
	}
	if c.ClaudeDir != "" {
		for _, t := range dbTrendsDiscover(c.ClaudeDir, trims) {
			if t.tokens > 0 {
				trims = append(trims, t)
			}
		}
	}
	if len(trims) == 0 {
		return pyx.JsonObj{{K: "available", V: true}, {K: "steps", V: []any{}}, {K: "measured_usd", V: 0.0}, {K: "measured_tokens", V: int64(0)},
			{K: "measured_trims", V: int64(0)}, {K: "why", V: "no dated trims"}}, nil
	}
	db, err := c.DB()
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	rows := dbTrendsQ(db, "SELECT DISTINCT jsonl_path, api_calls FROM session_log "+
		"WHERE jsonl_path IS NOT NULL AND COALESCE(is_sidechain,0)=0")
	cache := dbTrendsNewObsCache(c)
	var sessions []dbTrendsSession
	for _, r := range rows {
		obs := cache.observe(r[0])
		if obs == nil {
			continue
		}
		epoch, has, _ := settings.SsStructuralToEpoch(settings.SsStructObjVal(obs, "ts"))
		if !has {
			continue
		}
		comps := settings.SsStructItem(obs, "components")
		cd, ok := comps.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_trends_observation_components") // validated or built: never
		}
		fu, _ := pyx.JsonObjGet(cd, "first_user")
		sessions = append(sessions, dbTrendsSession{tsEpoch: epoch, total: settings.SsStructInt(settings.SsStructItem(obs, "total")),
			firstUser: fu, apiCalls: dbTrendsRaw(r[1]), model: settings.SsStructObjVal(obs, "model")})
	}
	cache.save()
	steps, carried := dbTrendsMeasureAll(c, sessions, trims)
	return dbTrendsSetupSummarize(steps), carried
}

// dbTrendsCacheReadRate is setup_step's rate_fn over card_resolver(): the model's exact card
// cache-read rate per token, ok=false for None (unpriced, or any exception).
func dbTrendsCacheReadRate(c *dbcore.DbCtx, model any) (float64, bool) {
	s, ok := model.(string)
	if !ok {
		return 0, false // _counted_exact_card(None): None
	}
	zero := int64(0)
	card := dbcore.DbPricingExactCard(c, s, DbSmallPricingTier(c), &zero)
	if len(card) == 0 {
		return 0, false
	}
	v, ok := card["cache_read"]
	if !ok {
		return 0, false // KeyError, caught by measure_step
	}
	return float64(v / 1e6), true
}

// ---- measure_all / measure_step / summarize ------------------------------------------------------

// dbTrendsPrefix is setup_step.prefix_of(obs): ok=false for None.
func dbTrendsPrefix(s dbTrendsSession) (int64, bool) {
	if s.firstUser == nil {
		return 0, false
	}
	return pyx.MaxN(pyx.I(0), pyx.SubN(pyx.I(s.total), pyx.I(settings.SsStructInt(s.firstUser)))).I, true
}

// dbTrendsMedianN is statistics.median(values) for Python numbers.
func dbTrendsMedianN(values []pyx.Num) pyx.Num {
	v := append([]pyx.Num(nil), values...)
	sort.SliceStable(v, func(i, j int) bool { return pyx.LT(v[i], v[j]) })
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return pyx.DivN(pyx.AddN(v[n/2-1], v[n/2]), pyx.I(2))
}

// dbTrendsSE is setup_step._se(values).
func dbTrendsSE(values []pyx.Num) float64 {
	if len(values) < 2 {
		return 0.0
	}
	med := dbTrendsMedianN(values)
	devs := make([]pyx.Num, len(values))
	for i, v := range values {
		devs[i] = pyx.AbsN(pyx.SubN(v, med))
	}
	return float64(float64(dbTrendsMADScale*dbTrendsMedianN(devs).Float()) / math.Sqrt(float64(len(values))))
}

type dbTrendsPrefixed struct {
	s dbTrendsSession
	p int64
}

// dbTrendsMeasureStep is setup_step.measure_step(sessions, trim_epoch, closed_epoch,
// other_trim_epochs, rate_fn, 20, cap_tokens), its "carried" list returned apart (summarize
// drops it from the dict).
func dbTrendsMeasureStep(c *dbcore.DbCtx, sessions []dbTrendsSession, trimEpoch float64, closedEpoch *float64,
	others []float64, capTokens int64) (pyx.JsonObj, []dbTrendsCarry) {
	base := pyx.JsonObj{{K: "status", V: "cannot_measure"}, {K: "tier", V: "estimated"}, {K: "reason", V: ""}, {K: "window", V: int64(dbTrendsWindow)},
		{K: "before_median", V: nil}, {K: "after_median", V: nil}, {K: "drop_tokens", V: int64(0)},
		{K: "n_before", V: int64(0)}, {K: "n_after", V: int64(0)}, {K: "calls_since", V: int64(0)}, {K: "tokens_saved", V: int64(0)}, {K: "usd", V: 0.0},
		{K: "unpriced_calls", V: int64(0)}}
	with := func(kvs ...pyx.JsonKV) pyx.JsonObj {
		out := append(pyx.JsonObj{}, base...)
		for _, kv := range kvs {
			out = quality.JsonObjSet(out, kv.K, kv.V)
		}
		return out
	}
	rows := append([]dbTrendsSession(nil), sessions...)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].tsEpoch < rows[j].tsEpoch })
	var beforeAll, afterAll []dbTrendsSession
	for _, s := range rows {
		if s.tsEpoch < trimEpoch {
			beforeAll = append(beforeAll, s)
		}
	}
	for _, s := range rows {
		if s.tsEpoch >= trimEpoch {
			afterAll = append(afterAll, s)
		}
	}
	var before, after []dbTrendsPrefixed
	for _, s := range beforeAll {
		if p, ok := dbTrendsPrefix(s); ok {
			before = append(before, dbTrendsPrefixed{s, p})
		}
	}
	for _, s := range afterAll {
		if p, ok := dbTrendsPrefix(s); ok {
			after = append(after, dbTrendsPrefixed{s, p})
		}
	}
	if len(before) > dbTrendsWindow {
		before = before[len(before)-dbTrendsWindow:]
	}
	if len(after) > dbTrendsWindow {
		after = after[:dbTrendsWindow]
	}
	base = quality.JsonObjSet(base, "n_before", int64(len(before)))
	base = quality.JsonObjSet(base, "n_after", int64(len(after)))
	if len(before) < dbTrendsWindow {
		return with(pyx.JsonKV{K: "reason", V: "fewer than 20 earlier sessions with a sizable first message"}), nil
	}
	if len(after) < dbTrendsWindow {
		return with(pyx.JsonKV{K: "status", V: "pending"}, pyx.JsonKV{K: "reason", V: "fewer than 20 sessions since the trim"}), nil
	}
	lo, hi := before[0].s.tsEpoch, after[len(after)-1].s.tsEpoch
	for _, t := range others {
		if lo <= t && t <= hi && t != trimEpoch {
			return with(pyx.JsonKV{K: "status", V: "overlap"}, pyx.JsonKV{K: "reason", V: "another dated trim falls inside the comparison span"}), nil
		}
	}
	bVals := make([]pyx.Num, len(before))
	for i, b := range before {
		bVals[i] = pyx.I(b.p)
	}
	aVals := make([]pyx.Num, len(after))
	for i, a := range after {
		aVals[i] = pyx.I(a.p)
	}
	bMed, aMed := dbTrendsMedianN(bVals), dbTrendsMedianN(aVals)
	drop := pyx.SubN(bMed, aMed)
	seB, seA := dbTrendsSE(bVals), dbTrendsSE(aVals)
	se := math.Sqrt(float64(float64(seB*seB) + float64(seA*seA)))
	base = quality.JsonObjSet(base, "before_median", pyx.Round0(bMed))
	base = quality.JsonObjSet(base, "after_median", pyx.Round0(aMed))
	visible := pyx.GT(drop, pyx.I(0)) && pyx.GE(drop, pyx.MulN(pyx.Fl(dbTrendsMinRelative), bMed)) &&
		(se <= 0 || pyx.GE(drop, pyx.Fl(float64(dbTrendsMinZ*se))))
	if !visible {
		return with(pyx.JsonKV{K: "status", V: "no_step"}, pyx.JsonKV{K: "reason", V: "no step visible in the first-call prefix"}), nil
	}
	observed := pyx.Round0(drop)
	dropTokens := observed
	if capTokens != 0 {
		dropTokens = min(observed, capTokens)
	}
	var calls, unpriced int64
	usd := 0.0
	var carried []dbTrendsCarry
	for _, s := range afterAll {
		if closedEpoch != nil && s.tsEpoch >= *closedEpoch {
			continue
		}
		n, ok := dbcore.DbPricingIntOrSkip(s.apiCalls)
		if !ok {
			dbTrendsThrow("ValueError")
		}
		if n <= 0 {
			continue
		}
		rate, priced := dbTrendsCacheReadRate(c, s.model)
		calls = pyx.AddN(pyx.I(calls), pyx.I(n)).I
		carried = append(carried, dbTrendsCarry{s.tsEpoch, n, rate, priced})
		if !priced {
			unpriced += n
		} else {
			usd = float64(usd + float64(float64(pyx.MulN(pyx.I(dropTokens), pyx.I(n)).I)*rate))
		}
	}
	return with(pyx.JsonKV{K: "status", V: "measured"}, pyx.JsonKV{K: "tier", V: "measured"}, pyx.JsonKV{K: "reason", V: ""}, pyx.JsonKV{K: "drop_tokens", V: dropTokens},
		pyx.JsonKV{K: "calls_since", V: calls}, pyx.JsonKV{K: "tokens_saved", V: pyx.MulN(pyx.I(dropTokens), pyx.I(calls)).I},
		pyx.JsonKV{K: "usd", V: pyx.RoundN(pyx.Fl(usd), 4).Value()}, pyx.JsonKV{K: "unpriced_calls", V: unpriced},
		pyx.JsonKV{K: "observed_drop_tokens", V: observed}), carried
}

// dbTrendsMeasureAll is setup_step.measure_all(sessions, trims, rate_fn): one step per dated
// trim instant, with each step's carried calls.
func dbTrendsMeasureAll(c *dbcore.DbCtx, sessions []dbTrendsSession, trims []dbTrendsTrim) ([]pyx.JsonObj, [][]dbTrendsCarry) {
	seen := map[float64]bool{}
	var epochs []float64
	for _, t := range trims {
		if !seen[t.tsEpoch] {
			seen[t.tsEpoch] = true
			epochs = append(epochs, t.tsEpoch)
		}
	}
	sort.Float64s(epochs)
	var out []pyx.JsonObj
	var carries [][]dbTrendsCarry
	for _, epoch := range epochs {
		var group []dbTrendsTrim
		for _, t := range trims {
			if t.tsEpoch == epoch {
				group = append(group, t)
			}
		}
		var closes []float64
		for _, t := range group {
			if t.closed {
				closes = append(closes, t.closedEpoch)
			}
		}
		var closed *float64
		if len(closes) == len(group) {
			m := closes[0]
			for _, e := range closes[1:] {
				if e < m {
					m = e
				}
			}
			closed = &m
		}
		size := pyx.I(0)
		for _, t := range group {
			size = pyx.AddN(size, pyx.I(t.tokens))
		}
		var others []float64
		for _, e := range epochs {
			if e != epoch {
				others = append(others, e)
			}
		}
		res, carried := dbTrendsMeasureStep(c, sessions, epoch, closed, others, size.I)
		res = quality.JsonObjSet(res, "trim_epoch", epoch)
		res = quality.JsonObjSet(res, "trims", int64(len(group)))
		res = quality.JsonObjSet(res, "estimated_tokens", size.I)
		out = append(out, res)
		carries = append(carries, carried)
	}
	return out, carries
}

// dbTrendsSetupSummarize is setup_step.summarize(steps).
func dbTrendsSetupSummarize(steps []pyx.JsonObj) pyx.JsonObj {
	list := make([]any, len(steps))
	var usd []pyx.Num
	var tokens, measured int64
	for i, s := range steps {
		list[i] = s
		if settings.SsStructObjVal(s, "status") == "measured" {
			n, _ := pyx.PtQNumOf(settings.SsStructObjVal(s, "usd"))
			usd = append(usd, n)
			tokens = pyx.AddN(pyx.I(tokens), pyx.I(settings.SsStructObjVal(s, "tokens_saved").(int64))).I
			measured++
		}
	}
	return pyx.JsonObj{{K: "available", V: true}, {K: "steps", V: list}, {K: "measured_usd", V: pyx.RoundN(pyx.SumN(usd...), 4).Value()},
		{K: "measured_tokens", V: tokens}, {K: "measured_trims", V: measured}}
}

// ---- observe_step ----------------------------------------------------------------------------

// dbTrendsObserveStep is setup_step.observe_step(transcript(path), estimate): the first-call
// observation with the timestamp and model of the call, or nil (None).
func dbTrendsObserveStep(commands func() map[string]bool, path string) pyx.JsonObj {
	var seen []pyx.JsonObj
	for row := range dbTrendsTranscript(path) {
		seen = append(seen, row)
		if settings.SsStructObjVal(row, "type") == "assistant" && !pyx.PtQTruthy(settings.SsStructObjVal(row, "isSidechain")) {
			usage, _ := pyx.JsonObjGet(dbTrendsGetDictOr(row, "message"), "usage")
			if u, ok := usage.(pyx.JsonObj); ok && len(u) > 0 {
				break
			}
		}
	}
	obs := dbTrendsObserve(commands, func(yield func(pyx.JsonObj) bool) {
		for _, r := range seen {
			if !yield(r) {
				return
			}
		}
	})
	if obs == nil {
		return nil
	}
	last := seen[len(seen)-1]
	message := dbTrendsGetDictOr(last, "message")
	var model any
	if m, ok := settings.SsStructObjVal(message, "model").(string); ok {
		model = m
	}
	out := obs.obj()
	out = quality.JsonObjSet(out, "ts", settings.SsStructObjVal(last, "timestamp"))
	return quality.JsonObjSet(out, "model", model)
}

// ---- setup_observation_cache.Cache -----------------------------------------------------------

type dbTrendsObsCache struct {
	c        *dbcore.DbCtx
	path     string
	entries  pyx.JsonObj
	dirty    bool
	pending  int
	version  pyx.JsonObj // nil: None
	commands func() map[string]bool
}

// dbTrendsObsCodeStamps are the modules _version() hashes, with the SHA-256
// of the version this port mirrors (used once the file is gone).
var dbTrendsObsCodeStamps = []struct{ name, sha256 string }{
	{"first_call_context.py", "f829935b0fece4d57e58cd24d5f39419caad7b062fdaace56181e5183dde4adc"},
	{"setup_step.py", "aa8d31989b865443954c76d9df2cd49f33818673d42a3d15d500014f3157a9a4"},
}

// dbTrendsObsVersion is setup_observation_cache._version(); nil when a source is unreadable.
func dbTrendsObsVersion(c *dbcore.DbCtx, commands func() map[string]bool) pyx.JsonObj {
	if c.PluginRoot == "" {
		pyx.PtQFail("db_trends_no_plugin_root")
	}
	dir := filepath.Join(c.PluginRoot, "skills", "token-optimizer", "scripts", "_measure")
	var stamps []any
	for _, f := range dbTrendsObsCodeStamps {
		p := filepath.Join(dir, f.name)
		b, err := os.ReadFile(p)
		if err != nil {
			if quality.RpGone(p) {
				// Deleted at cut-over: the stamp of the copy this port mirrors,
				// so the cache Python wrote stays valid.
				stamps = append(stamps, f.sha256)
				continue
			}
			return nil // OSError
		}
		sum := sha256.Sum256(b)
		stamps = append(stamps, hex.EncodeToString(sum[:]))
	}
	var cmds []string
	for k := range commands() {
		cmds = append(cmds, k)
	}
	sort.Strings(cmds)
	list := make([]any, len(cmds))
	for i, s := range cmds {
		list[i] = s
	}
	return pyx.JsonObj{{K: "schema", V: json.Number("1")}, {K: "estimator", V: "round(len/4)"},
		{K: "commands", V: PtSHA256Hex(pyx.JsonDumps(list, true, false))}, {K: "code", V: stamps}}
}

func dbTrendsNewObsCache(c *dbcore.DbCtx) *dbTrendsObsCache {
	commands := dbTrendsLazyCommands(c)
	oc := &dbTrendsObsCache{c: c, path: filepath.Join(c.SnapshotDir, dbTrendsObsFile), entries: pyx.JsonObj{}, commands: commands}
	oc.version = dbTrendsObsVersion(c, commands)
	if f := platform.PtQReadJSON(oc.path, false); f.State == platform.JsonFileOK {
		if data, ok := f.V.(pyx.JsonObj); ok && oc.version != nil {
			v, _ := pyx.JsonObjGet(data, "version")
			if settings.SsPyEqual(v, oc.version) {
				if e, ok := settings.SsStructObjVal(data, "entries").(pyx.JsonObj); ok {
					oc.entries = e
				}
			}
		}
	}
	names, _ := settings.SsStructListDir(c.SnapshotDir)
	nowS := float64(c.Now().UnixNano()) / 1e9
	for _, n := range names {
		low := strings.ToLower(n)
		prefix := "." + dbTrendsObsFile + "."
		if !strings.HasPrefix(low, prefix) || !strings.HasSuffix(low, ".tmp") || len(low) < len(prefix)+len(".tmp") {
			continue
		}
		p := filepath.Join(c.SnapshotDir, n)
		st, err := os.Stat(p)
		if err != nil {
			break // OSError ends the sweep
		}
		if nowS-float64(st.ModTime().UnixNano())/1e9 > 86400 {
			if os.Remove(p) != nil {
				break
			}
		}
	}
	return oc
}

// dbTrendsObsValid is setup_observation_cache._valid(observation).
func dbTrendsObsValid(v any) bool {
	if v == nil {
		return true
	}
	o, ok := v.(pyx.JsonObj)
	if !ok {
		return false
	}
	isInt := func(x any) bool {
		switch n := x.(type) {
		case bool:
			return true
		case json.Number:
			return pyx.NumberIsInt(n)
		}
		return false
	}
	if _, ok := settings.SsStructObjVal(o, "month").(string); !ok || !isInt(settings.SsStructObjVal(o, "total")) {
		return false
	}
	comps, ok := settings.SsStructObjVal(o, "components").(pyx.JsonObj)
	if !ok {
		return false
	}
	for _, kv := range comps {
		if !isInt(kv.V) {
			return false
		}
	}
	if _, ok := settings.SsStructObjVal(o, "ts").(string); !ok {
		return false
	}
	m := settings.SsStructObjVal(o, "model")
	_, isStr := m.(string)
	return m == nil || isStr
}

// observe is Cache.observe(path).
func (oc *dbTrendsObsCache) observe(name any) pyx.JsonObj {
	s, ok := name.(string)
	if !ok {
		if _, blob := name.([]byte); blob {
			pyx.PtQFail("db_trends_jsonl_path_blob")
		}
		dbTrendsThrow("TypeError") // Path(number), outside Cache.observe's try
	}
	p := dbTrendsPathStr(s)
	sum := sha256.Sum256([]byte(p))
	key := hex.EncodeToString(sum[:])
	var result pyx.JsonObj
	cls := dbTrendsTry(func() {
		if strings.ContainsRune(p, 0) {
			dbTrendsThrow("ValueError")
		}
		st, err := os.Stat(p)
		if err != nil {
			dbTrendsThrow("OSError")
		}
		sig := []any{json.Number(strconv.FormatInt(st.Size(), 10)), json.Number(strconv.FormatInt(st.ModTime().UnixNano(), 10))}
		if entry, ok := settings.SsStructObjVal(oc.entries, key).(pyx.JsonObj); ok {
			obs, has := pyx.JsonObjGet(entry, "observation")
			if sv, _ := pyx.JsonObjGet(entry, "signature"); has && sv != nil && settings.SsPyEqual(sv, sig) && dbTrendsObsValid(obs) {
				result, _ = obs.(pyx.JsonObj)
				return
			}
		}
		observation := dbTrendsObserveStep(oc.commands, p)
		after, err := os.Stat(p)
		if err != nil {
			dbTrendsThrow("OSError")
		}
		if after.Size() == st.Size() && after.ModTime().UnixNano() == st.ModTime().UnixNano() &&
			oc.c.Now().UnixNano()-after.ModTime().UnixNano() >= 2_000_000_000 {
			var ov any
			if observation != nil {
				ov = dbTrendsJSONValue(observation)
			}
			oc.entries = quality.JsonObjSet(oc.entries, key, pyx.JsonObj{{K: "signature", V: sig}, {K: "observation", V: ov}})
			oc.dirty = true
			oc.pending++
			if oc.pending >= 200 {
				oc.save()
			}
		}
		result = observation
	})
	if cls != "" {
		if !dbTrendsIsA(cls, "OSError", "ValueError", "TypeError") {
			dbTrendsThrow(cls)
		}
		if _, has := pyx.JsonObjGet(oc.entries, key); has {
			oc.entries = dbTrendsObjDel(oc.entries, key)
			oc.dirty = true
		}
		return nil
	}
	return result
}

// dbTrendsJSONValue makes an observation's ints json.Number, as a reloaded cache entry holds them
// (so later comparisons and the cache file see the same values).
func dbTrendsJSONValue(v any) any {
	switch x := v.(type) {
	case int64:
		return json.Number(strconv.FormatInt(x, 10))
	case pyx.JsonObj:
		out := make(pyx.JsonObj, len(x))
		for i, kv := range x {
			out[i] = pyx.JsonKV{K: kv.K, V: dbTrendsJSONValue(kv.V)}
		}
		return out
	}
	return v
}

func dbTrendsObjDel(o pyx.JsonObj, key string) pyx.JsonObj {
	out := make(pyx.JsonObj, 0, len(o))
	for _, kv := range o {
		if kv.K != key {
			out = append(out, kv)
		}
	}
	return out
}

// save is Cache.save(): an atomic replace of the cache file (OSError swallowed).
func (oc *dbTrendsObsCache) save() {
	if !oc.dirty || oc.version == nil {
		return
	}
	body := pyx.JsonDumps(pyx.JsonObj{{K: "version", V: oc.version}, {K: "entries", V: oc.entries}}, true, false)
	if platform.WriteStringAtomic(oc.path, body, 0o666) != nil {
		return // OSError (the last PermissionError re-raised): swallowed
	}
	oc.dirty = false
	oc.pending = 0
}

// ---- structural_archives.discover ------------------------------------------------------------

var (
	dbTrendsArchiveSuffix = pyx.LazyPy(`\d{4}-?\d{2}-?\d{2}`, 0)
	dbTrendsListingField  = pyx.LazyPy(`^(name|description):\s*(.*)$`, 0)
)

// dbTrendsListingText is structural_archives._listing_text(path): the name and description of a
// frontmatter block.
func dbTrendsListingText(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	text, _ := settings.SsStructDecode(b)
	lines := pyx.SplitLines(strings.TrimLeft(text, string(rune(0xFEFF))))
	if len(lines) == 0 || pyx.StripSpace(lines[0]) != "---" {
		return ""
	}
	var fields pyx.JsonObj
	current := ""
	for _, line := range lines[1:] {
		if pyx.StripSpace(line) == "---" {
			break
		}
		if m := pyx.ReMatch(dbTrendsListingField(), line); m != nil {
			current = m.GroupByNumber(1).String()
			fields = quality.JsonObjSet(fields, current, strings.Trim(m.GroupByNumber(2).String(), ` "'`))
			continue
		}
		first := ""
		if r := []rune(line); len(r) > 0 {
			first = string(r[0])
		}
		if first != "" && pyx.StripSpace(first) == "" && current != "" {
			cur, _ := pyx.JsonObjGet(fields, current)
			fields = quality.JsonObjSet(fields, current, cur.(string)+" "+pyx.StripSpace(line))
		} else {
			current = ""
		}
	}
	name, _ := pyx.JsonObjGet(fields, "name")
	desc, _ := pyx.JsonObjGet(fields, "description")
	ns, _ := name.(string)
	ds, _ := desc.(string)
	return pyx.StripSpace(ns + " " + ds)
}

// dbTrendsTrimKey is the (component, item, scope) key of a trim record.
func dbTrendsTrimKey(row pyx.JsonObj) string {
	return settings.SsStructKey(settings.SsStructObjVal(row, "component")) + "\x00" + settings.SsStructKey(settings.SsStructObjVal(row, "item")) +
		"\x00" + settings.SsStructKey(settings.SsStructObjVal(row, "scope"))
}

// dbTrendsDiscover is structural_archives.discover(claude_dir, existing, estimate_tokens).
func dbTrendsDiscover(claude string, existing []dbTrendsTrim) []dbTrendsTrim {
	previous := map[string][]dbTrendsTrim{}
	for _, t := range existing {
		k := dbTrendsTrimKey(t.row)
		previous[k] = append(previous[k], t)
	}
	type folder struct {
		date      time.Time
		component string
		path      string
	}
	var folders []folder
	for _, pat := range [][3]string{{"archive", "agents-", "agents"}, {"_backups", "skills-archived-", "skills"}} {
		parent := filepath.Join(claude, pat[0])
		names, ok := settings.SsStructListDir(parent)
		if !ok {
			continue
		}
		for _, name := range names {
			suffix := ""
			if strings.HasPrefix(name, pat[1]) {
				suffix = name[len(pat[1]):]
			}
			p := filepath.Join(parent, name)
			if !settings.SsStructIsDir(p) || pyx.ReFullmatch(dbTrendsArchiveSuffix(), suffix) == nil {
				continue
			}
			digits := strings.ReplaceAll(suffix, "-", "")
			for _, r := range digits {
				if r < '0' || r > '9' {
					pyx.PtQFail("db_trends_archive_non_ascii_digits")
				}
			}
			d, err := time.Parse("20060102", digits)
			if err != nil || d.Format("20060102") != digits || d.Year() < 1 {
				continue // strptime ValueError
			}
			folders = append(folders, folder{d, pat[2], p})
		}
	}
	sort.SliceStable(folders, func(i, j int) bool {
		a, b := folders[i], folders[j]
		if !a.date.Equal(b.date) {
			return a.date.Before(b.date)
		}
		if a.component != b.component {
			return a.component < b.component
		}
		return strings.ToLower(a.path) < strings.ToLower(b.path)
	})
	var records []any
	seen := map[string]bool{}
	for _, f := range folders {
		var candidates []string
		entries, _ := settings.SsStructListDir(f.path)
		for _, n := range entries {
			if f.component == "agents" {
				if strings.HasSuffix(strings.ToLower(n), ".md") {
					candidates = append(candidates, filepath.Join(f.path, n))
				}
			} else if sub := filepath.Join(f.path, n); settings.SsStructIsDir(sub) && settings.SsStructExists(filepath.Join(sub, "SKILL.md")) {
				candidates = append(candidates, filepath.Join(sub, "SKILL.md"))
			}
		}
		sort.SliceStable(candidates, func(i, j int) bool { return strings.ToLower(candidates[i]) < strings.ToLower(candidates[j]) })
		for _, path := range candidates {
			name := platform.PathStem(path)
			live := filepath.Join(claude, f.component, name+".md")
			if f.component != "agents" {
				name = filepath.Base(filepath.Dir(path))
				live = filepath.Join(claude, f.component, name, "SKILL.md")
			}
			key := settings.SsStructKey(f.component) + "\x00" + settings.SsStructKey(name) + "\x00" + settings.SsStructKey("global")
			if seen[key] || settings.SsStructExists(live) {
				continue
			}
			seen[key] = true
			text := dbTrendsListingText(path)
			if text == "" {
				continue
			}
			tokens := pyx.PtEstimateTokens(text)
			if tokens <= 0 {
				continue
			}
			ts := f.date.Format("2006-01-02T15:04:05") + "+00:00"
			epoch, _, _ := settings.SsStructuralToEpoch(ts)
			later := previous[key]
			skip := false
			for _, t := range later {
				if t.tsEpoch <= epoch {
					skip = true
					break
				}
			}
			if skip {
				continue
			}
			id := settings.SsStructTrimID("dated_archive", "global", f.component, name, ts)
			records = append(records, pyx.JsonObj{
				{K: "kind", V: "trim"}, {K: "schema", V: int64(1)}, {K: "component", V: f.component}, {K: "item", V: name},
				{K: "scope", V: "global"}, {K: "tokens_before", V: tokens}, {K: "tokens_after", V: int64(0)},
				{K: "ts", V: ts}, {K: "source", V: "dated_archive"}, {K: "tier", V: "estimated"}, {K: "evidence", V: path},
				{K: "origin", V: "dated_archive"}, {K: "batch", V: ""}, {K: "note", V: ""}, {K: "id", V: id},
			})
			if len(later) > 0 {
				earliest := later[0]
				for _, t := range later[1:] {
					if t.tsEpoch < earliest.tsEpoch {
						earliest = t
					}
				}
				records = append(records, pyx.JsonObj{{K: "kind", V: "close"}, {K: "trim_id", V: id},
					{K: "ts", V: settings.SsStructObjVal(earliest.row, "ts")}, {K: "reason", V: "later recorded trim"}})
			}
		}
	}
	return dbTrendsLoadTrims(records)
}

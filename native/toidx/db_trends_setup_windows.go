package main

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
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	dbTrendsWindow      = 20
	dbTrendsMinZ        = 3.0
	dbTrendsMinRelative = 0.01
	dbTrendsMADScale    = 1.4826
	dbTrendsObsFile     = "setup-observations-v1.json"
)

// dbTrendsSetupSteps is setup_step.collect(TRENDS_DB, SNAPSHOT_DIR, CLAUDE_DIR, card_resolver()).
func dbTrendsSetupSteps(c *dbCtx) pyObj {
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
func dbTrendsSetupStepsCarried(c *dbCtx) (pyObj, [][]dbTrendsCarry) {
	if c.TrendsDB == "" || !ssStructIsFile(c.TrendsDB) {
		return pyObj{{"available", false}, {"why", "no ledger"}}, nil
	}
	var out pyObj
	var carried [][]dbTrendsCarry
	if cls := dbTrendsTry(func() { out, carried = dbTrendsSetupCollect(c) }); cls != "" {
		if dbTrendsIsA(cls, "sqlite3.Error", "OSError", "ValueError", "TypeError", "KeyError") {
			return pyObj{{"available", false}, {"why", "ledger unreadable"}}, nil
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

func dbTrendsSetupCollect(c *dbCtx) (pyObj, [][]dbTrendsCarry) {
	var trims []dbTrendsTrim
	for _, t := range dbTrendsLoadTrims(ssStructReadJSONL(filepath.Join(c.SnapshotDir, "structural_trims.jsonl"))) {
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
		return pyObj{{"available", true}, {"steps", []any{}}, {"measured_usd", 0.0}, {"measured_tokens", int64(0)},
			{"measured_trims", int64(0)}, {"why", "no dated trims"}}, nil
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
		epoch, has, _ := ssStructuralToEpoch(ssStructObjVal(obs, "ts"))
		if !has {
			continue
		}
		comps := ssStructItem(obs, "components")
		cd, ok := comps.(pyObj)
		if !ok {
			ptQFail("db_trends_observation_components") // validated or built: never
		}
		fu, _ := pyObjGet(cd, "first_user")
		sessions = append(sessions, dbTrendsSession{tsEpoch: epoch, total: ssStructInt(ssStructItem(obs, "total")),
			firstUser: fu, apiCalls: dbTrendsRaw(r[1]), model: ssStructObjVal(obs, "model")})
	}
	cache.save()
	steps, carried := dbTrendsMeasureAll(c, sessions, trims)
	return dbTrendsSetupSummarize(steps), carried
}

// dbTrendsCacheReadRate is setup_step's rate_fn over card_resolver(): the model's exact card
// cache-read rate per token, ok=false for None (unpriced, or any exception).
func dbTrendsCacheReadRate(c *dbCtx, model any) (float64, bool) {
	s, ok := model.(string)
	if !ok {
		return 0, false // _counted_exact_card(None): None
	}
	zero := int64(0)
	card := dbPricingExactCard(c, s, dbSmallPricingTier(c), &zero)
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
	return pyMaxN(pyI(0), pySubN(pyI(s.total), pyI(ssStructInt(s.firstUser)))).i, true
}

// dbTrendsMedianN is statistics.median(values) for Python numbers.
func dbTrendsMedianN(values []pyNum) pyNum {
	v := append([]pyNum(nil), values...)
	sort.SliceStable(v, func(i, j int) bool { return pyLT(v[i], v[j]) })
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return pyDivN(pyAddN(v[n/2-1], v[n/2]), pyI(2))
}

// dbTrendsSE is setup_step._se(values).
func dbTrendsSE(values []pyNum) float64 {
	if len(values) < 2 {
		return 0.0
	}
	med := dbTrendsMedianN(values)
	devs := make([]pyNum, len(values))
	for i, v := range values {
		devs[i] = pyAbsN(pySubN(v, med))
	}
	return float64(float64(dbTrendsMADScale*dbTrendsMedianN(devs).float()) / math.Sqrt(float64(len(values))))
}

type dbTrendsPrefixed struct {
	s dbTrendsSession
	p int64
}

// dbTrendsMeasureStep is setup_step.measure_step(sessions, trim_epoch, closed_epoch,
// other_trim_epochs, rate_fn, 20, cap_tokens), its "carried" list returned apart (summarize
// drops it from the dict).
func dbTrendsMeasureStep(c *dbCtx, sessions []dbTrendsSession, trimEpoch float64, closedEpoch *float64,
	others []float64, capTokens int64) (pyObj, []dbTrendsCarry) {
	base := pyObj{{"status", "cannot_measure"}, {"tier", "estimated"}, {"reason", ""}, {"window", int64(dbTrendsWindow)},
		{"before_median", nil}, {"after_median", nil}, {"drop_tokens", int64(0)},
		{"n_before", int64(0)}, {"n_after", int64(0)}, {"calls_since", int64(0)}, {"tokens_saved", int64(0)}, {"usd", 0.0},
		{"unpriced_calls", int64(0)}}
	with := func(kvs ...pyKV) pyObj {
		out := append(pyObj{}, base...)
		for _, kv := range kvs {
			out = pyObjSet(out, kv.k, kv.v)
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
	base = pyObjSet(base, "n_before", int64(len(before)))
	base = pyObjSet(base, "n_after", int64(len(after)))
	if len(before) < dbTrendsWindow {
		return with(pyKV{"reason", "fewer than 20 earlier sessions with a sizable first message"}), nil
	}
	if len(after) < dbTrendsWindow {
		return with(pyKV{"status", "pending"}, pyKV{"reason", "fewer than 20 sessions since the trim"}), nil
	}
	lo, hi := before[0].s.tsEpoch, after[len(after)-1].s.tsEpoch
	for _, t := range others {
		if lo <= t && t <= hi && t != trimEpoch {
			return with(pyKV{"status", "overlap"}, pyKV{"reason", "another dated trim falls inside the comparison span"}), nil
		}
	}
	bVals := make([]pyNum, len(before))
	for i, b := range before {
		bVals[i] = pyI(b.p)
	}
	aVals := make([]pyNum, len(after))
	for i, a := range after {
		aVals[i] = pyI(a.p)
	}
	bMed, aMed := dbTrendsMedianN(bVals), dbTrendsMedianN(aVals)
	drop := pySubN(bMed, aMed)
	seB, seA := dbTrendsSE(bVals), dbTrendsSE(aVals)
	se := math.Sqrt(float64(float64(seB*seB) + float64(seA*seA)))
	base = pyObjSet(base, "before_median", pyRound0(bMed))
	base = pyObjSet(base, "after_median", pyRound0(aMed))
	visible := pyGT(drop, pyI(0)) && pyGE(drop, pyMulN(pyFl(dbTrendsMinRelative), bMed)) &&
		(se <= 0 || pyGE(drop, pyFl(float64(dbTrendsMinZ*se))))
	if !visible {
		return with(pyKV{"status", "no_step"}, pyKV{"reason", "no step visible in the first-call prefix"}), nil
	}
	observed := pyRound0(drop)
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
		n, ok := dbPricingIntOrSkip(s.apiCalls)
		if !ok {
			dbTrendsThrow("ValueError")
		}
		if n <= 0 {
			continue
		}
		rate, priced := dbTrendsCacheReadRate(c, s.model)
		calls = pyAddN(pyI(calls), pyI(n)).i
		carried = append(carried, dbTrendsCarry{s.tsEpoch, n, rate, priced})
		if !priced {
			unpriced += n
		} else {
			usd = float64(usd + float64(float64(pyMulN(pyI(dropTokens), pyI(n)).i)*rate))
		}
	}
	return with(pyKV{"status", "measured"}, pyKV{"tier", "measured"}, pyKV{"reason", ""}, pyKV{"drop_tokens", dropTokens},
		pyKV{"calls_since", calls}, pyKV{"tokens_saved", pyMulN(pyI(dropTokens), pyI(calls)).i},
		pyKV{"usd", pyRoundN(pyFl(usd), 4).value()}, pyKV{"unpriced_calls", unpriced},
		pyKV{"observed_drop_tokens", observed}), carried
}

// dbTrendsMeasureAll is setup_step.measure_all(sessions, trims, rate_fn): one step per dated
// trim instant, with each step's carried calls.
func dbTrendsMeasureAll(c *dbCtx, sessions []dbTrendsSession, trims []dbTrendsTrim) ([]pyObj, [][]dbTrendsCarry) {
	seen := map[float64]bool{}
	var epochs []float64
	for _, t := range trims {
		if !seen[t.tsEpoch] {
			seen[t.tsEpoch] = true
			epochs = append(epochs, t.tsEpoch)
		}
	}
	sort.Float64s(epochs)
	var out []pyObj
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
		size := pyI(0)
		for _, t := range group {
			size = pyAddN(size, pyI(t.tokens))
		}
		var others []float64
		for _, e := range epochs {
			if e != epoch {
				others = append(others, e)
			}
		}
		res, carried := dbTrendsMeasureStep(c, sessions, epoch, closed, others, size.i)
		res = pyObjSet(res, "trim_epoch", epoch)
		res = pyObjSet(res, "trims", int64(len(group)))
		res = pyObjSet(res, "estimated_tokens", size.i)
		out = append(out, res)
		carries = append(carries, carried)
	}
	return out, carries
}

// dbTrendsSetupSummarize is setup_step.summarize(steps).
func dbTrendsSetupSummarize(steps []pyObj) pyObj {
	list := make([]any, len(steps))
	var usd []pyNum
	var tokens, measured int64
	for i, s := range steps {
		list[i] = s
		if ssStructObjVal(s, "status") == "measured" {
			n, _ := ptQNumOf(ssStructObjVal(s, "usd"))
			usd = append(usd, n)
			tokens = pyAddN(pyI(tokens), pyI(ssStructObjVal(s, "tokens_saved").(int64))).i
			measured++
		}
	}
	return pyObj{{"available", true}, {"steps", list}, {"measured_usd", pyRoundN(pySumN(usd...), 4).value()},
		{"measured_tokens", tokens}, {"measured_trims", measured}}
}

// ---- observe_step ----------------------------------------------------------------------------

// dbTrendsObserveStep is setup_step.observe_step(transcript(path), estimate): the first-call
// observation with the timestamp and model of the call, or nil (None).
func dbTrendsObserveStep(commands func() map[string]bool, path string) pyObj {
	var seen []pyObj
	for row := range dbTrendsTranscript(path) {
		seen = append(seen, row)
		if ssStructObjVal(row, "type") == "assistant" && !ptQTruthy(ssStructObjVal(row, "isSidechain")) {
			usage, _ := pyObjGet(dbTrendsGetDictOr(row, "message"), "usage")
			if u, ok := usage.(pyObj); ok && len(u) > 0 {
				break
			}
		}
	}
	obs := dbTrendsObserve(commands, func(yield func(pyObj) bool) {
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
	if m, ok := ssStructObjVal(message, "model").(string); ok {
		model = m
	}
	out := obs.obj()
	out = pyObjSet(out, "ts", ssStructObjVal(last, "timestamp"))
	return pyObjSet(out, "model", model)
}

// ---- setup_observation_cache.Cache -----------------------------------------------------------

type dbTrendsObsCache struct {
	c        *dbCtx
	path     string
	entries  pyObj
	dirty    bool
	pending  int
	version  pyObj // nil: None
	commands func() map[string]bool
}

// dbTrendsObsCodeStamps are the modules _version() hashes, with the SHA-256
// of the version this port mirrors (used once the file is gone).
var dbTrendsObsCodeStamps = []struct{ name, sha256 string }{
	{"first_call_context.py", "f829935b0fece4d57e58cd24d5f39419caad7b062fdaace56181e5183dde4adc"},
	{"setup_step.py", "aa8d31989b865443954c76d9df2cd49f33818673d42a3d15d500014f3157a9a4"},
}

// dbTrendsObsVersion is setup_observation_cache._version(); nil when a source is unreadable.
func dbTrendsObsVersion(c *dbCtx, commands func() map[string]bool) pyObj {
	if c.PluginRoot == "" {
		ptQFail("db_trends_no_plugin_root")
	}
	dir := filepath.Join(c.PluginRoot, "skills", "token-optimizer", "scripts", "_measure")
	var stamps []any
	for _, f := range dbTrendsObsCodeStamps {
		p := filepath.Join(dir, f.name)
		b, err := os.ReadFile(p)
		if err != nil {
			if rpGone(p) {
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
	return pyObj{{"schema", json.Number("1")}, {"estimator", "round(len/4)"},
		{"commands", ptSHA256Hex(pyDumps(list, true, false))}, {"code", stamps}}
}

func dbTrendsNewObsCache(c *dbCtx) *dbTrendsObsCache {
	commands := dbTrendsLazyCommands(c)
	oc := &dbTrendsObsCache{c: c, path: filepath.Join(c.SnapshotDir, dbTrendsObsFile), entries: pyObj{}, commands: commands}
	oc.version = dbTrendsObsVersion(c, commands)
	if f := ptQReadJSON(oc.path, false); f.state == ptQFileOK {
		if data, ok := f.v.(pyObj); ok && oc.version != nil {
			v, _ := pyObjGet(data, "version")
			if ssPyEqual(v, oc.version) {
				if e, ok := ssStructObjVal(data, "entries").(pyObj); ok {
					oc.entries = e
				}
			}
		}
	}
	names, _ := ssStructListDir(c.SnapshotDir)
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
	o, ok := v.(pyObj)
	if !ok {
		return false
	}
	isInt := func(x any) bool {
		switch n := x.(type) {
		case bool:
			return true
		case json.Number:
			return pyNumberIsInt(n)
		}
		return false
	}
	if _, ok := ssStructObjVal(o, "month").(string); !ok || !isInt(ssStructObjVal(o, "total")) {
		return false
	}
	comps, ok := ssStructObjVal(o, "components").(pyObj)
	if !ok {
		return false
	}
	for _, kv := range comps {
		if !isInt(kv.v) {
			return false
		}
	}
	if _, ok := ssStructObjVal(o, "ts").(string); !ok {
		return false
	}
	m := ssStructObjVal(o, "model")
	_, isStr := m.(string)
	return m == nil || isStr
}

// observe is Cache.observe(path).
func (oc *dbTrendsObsCache) observe(name any) pyObj {
	s, ok := name.(string)
	if !ok {
		if _, blob := name.([]byte); blob {
			ptQFail("db_trends_jsonl_path_blob")
		}
		dbTrendsThrow("TypeError") // Path(number), outside Cache.observe's try
	}
	p := dbTrendsPathStr(s)
	sum := sha256.Sum256([]byte(p))
	key := hex.EncodeToString(sum[:])
	var result pyObj
	cls := dbTrendsTry(func() {
		if strings.ContainsRune(p, 0) {
			dbTrendsThrow("ValueError")
		}
		st, err := os.Stat(p)
		if err != nil {
			dbTrendsThrow("OSError")
		}
		sig := []any{json.Number(strconv.FormatInt(st.Size(), 10)), json.Number(strconv.FormatInt(st.ModTime().UnixNano(), 10))}
		if entry, ok := ssStructObjVal(oc.entries, key).(pyObj); ok {
			obs, has := pyObjGet(entry, "observation")
			if sv, _ := pyObjGet(entry, "signature"); has && sv != nil && ssPyEqual(sv, sig) && dbTrendsObsValid(obs) {
				result, _ = obs.(pyObj)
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
			oc.entries = pyObjSet(oc.entries, key, pyObj{{"signature", sig}, {"observation", ov}})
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
		if _, has := pyObjGet(oc.entries, key); has {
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
	case pyObj:
		out := make(pyObj, len(x))
		for i, kv := range x {
			out[i] = pyKV{kv.k, dbTrendsJSONValue(kv.v)}
		}
		return out
	}
	return v
}

func dbTrendsObjDel(o pyObj, key string) pyObj {
	out := make(pyObj, 0, len(o))
	for _, kv := range o {
		if kv.k != key {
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
	var rnd [16]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(oc.path), "."+filepath.Base(oc.path)+"."+hex.EncodeToString(rnd[:])+".tmp")
	defer func() { _ = os.Remove(tmp) }()
	body := pyDumps(pyObj{{"version", oc.version}, {"entries", oc.entries}}, true, false)
	if err := os.WriteFile(tmp, []byte(body), 0o666); err != nil {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		err := os.Rename(tmp, oc.path)
		if err == nil {
			break
		}
		if !dbTrendsIsPermission(err) || attempt == 2 {
			return // OSError (the last PermissionError re-raised): swallowed
		}
		time.Sleep(time.Duration(20*(attempt+1)) * time.Millisecond)
	}
	oc.dirty = false
	oc.pending = 0
}

// dbTrendsIsPermission is isinstance(err, PermissionError) for a Windows error: CPython maps
// access denied, sharing and lock violations to EACCES.
func dbTrendsIsPermission(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) && (errno == 5 || errno == 32 || errno == 33) {
		return true
	}
	return os.IsPermission(err)
}

// ---- structural_archives.discover ------------------------------------------------------------

var (
	dbTrendsArchiveSuffix = lazyPy(`\d{4}-?\d{2}-?\d{2}`, 0)
	dbTrendsListingField  = lazyPy(`^(name|description):\s*(.*)$`, 0)
)

// dbTrendsListingText is structural_archives._listing_text(path): the name and description of a
// frontmatter block.
func dbTrendsListingText(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	text, _ := ssStructDecode(b)
	lines := pySplitlines(strings.TrimLeft(text, string(rune(0xFEFF))))
	if len(lines) == 0 || pyStrip(lines[0]) != "---" {
		return ""
	}
	var fields pyObj
	current := ""
	for _, line := range lines[1:] {
		if pyStrip(line) == "---" {
			break
		}
		if m := pyMatch(dbTrendsListingField(), line); m != nil {
			current = m.GroupByNumber(1).String()
			fields = pyObjSet(fields, current, strings.Trim(m.GroupByNumber(2).String(), ` "'`))
			continue
		}
		first := ""
		if r := []rune(line); len(r) > 0 {
			first = string(r[0])
		}
		if first != "" && pyStrip(first) == "" && current != "" {
			cur, _ := pyObjGet(fields, current)
			fields = pyObjSet(fields, current, cur.(string)+" "+pyStrip(line))
		} else {
			current = ""
		}
	}
	name, _ := pyObjGet(fields, "name")
	desc, _ := pyObjGet(fields, "description")
	ns, _ := name.(string)
	ds, _ := desc.(string)
	return pyStrip(ns + " " + ds)
}

// dbTrendsTrimKey is the (component, item, scope) key of a trim record.
func dbTrendsTrimKey(row pyObj) string {
	return ssStructKey(ssStructObjVal(row, "component")) + "\x00" + ssStructKey(ssStructObjVal(row, "item")) +
		"\x00" + ssStructKey(ssStructObjVal(row, "scope"))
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
		names, ok := ssStructListDir(parent)
		if !ok {
			continue
		}
		for _, name := range names {
			suffix := ""
			if strings.HasPrefix(name, pat[1]) {
				suffix = name[len(pat[1]):]
			}
			p := filepath.Join(parent, name)
			if !ssStructIsDir(p) || pyFullmatch(dbTrendsArchiveSuffix(), suffix) == nil {
				continue
			}
			digits := strings.ReplaceAll(suffix, "-", "")
			for _, r := range digits {
				if r < '0' || r > '9' {
					ptQFail("db_trends_archive_non_ascii_digits")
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
		entries, _ := ssStructListDir(f.path)
		for _, n := range entries {
			if f.component == "agents" {
				if strings.HasSuffix(strings.ToLower(n), ".md") {
					candidates = append(candidates, filepath.Join(f.path, n))
				}
			} else if sub := filepath.Join(f.path, n); ssStructIsDir(sub) && ssStructExists(filepath.Join(sub, "SKILL.md")) {
				candidates = append(candidates, filepath.Join(sub, "SKILL.md"))
			}
		}
		sort.SliceStable(candidates, func(i, j int) bool { return strings.ToLower(candidates[i]) < strings.ToLower(candidates[j]) })
		for _, path := range candidates {
			name := pyStem(path)
			live := filepath.Join(claude, f.component, name+".md")
			if f.component != "agents" {
				name = filepath.Base(filepath.Dir(path))
				live = filepath.Join(claude, f.component, name, "SKILL.md")
			}
			key := ssStructKey(f.component) + "\x00" + ssStructKey(name) + "\x00" + ssStructKey("global")
			if seen[key] || ssStructExists(live) {
				continue
			}
			seen[key] = true
			text := dbTrendsListingText(path)
			if text == "" {
				continue
			}
			tokens := ptEstimateTokens(text)
			if tokens <= 0 {
				continue
			}
			ts := f.date.Format("2006-01-02T15:04:05") + "+00:00"
			epoch, _, _ := ssStructuralToEpoch(ts)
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
			id := ssStructTrimID("dated_archive", "global", f.component, name, ts)
			records = append(records, pyObj{
				{"kind", "trim"}, {"schema", int64(1)}, {"component", f.component}, {"item", name},
				{"scope", "global"}, {"tokens_before", tokens}, {"tokens_after", int64(0)},
				{"ts", ts}, {"source", "dated_archive"}, {"tier", "estimated"}, {"evidence", path},
				{"origin", "dated_archive"}, {"batch", ""}, {"note", ""}, {"id", id},
			})
			if len(later) > 0 {
				earliest := later[0]
				for _, t := range later[1:] {
					if t.tsEpoch < earliest.tsEpoch {
						earliest = t
					}
				}
				records = append(records, pyObj{{"kind", "close"}, {"trim_id", id},
					{"ts", ssStructObjVal(earliest.row, "ts")}, {"reason", "later recorded trim"}})
			}
		}
	}
	return dbTrendsLoadTrims(records)
}

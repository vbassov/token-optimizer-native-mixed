package main

// db_pricing_core.go: the dashboard's shared pricing layer (native/dashboard-contract.md,
// unit "pricing"). It delivers no model key and registers no unit: it is the set of
// db_pricing* functions the trends, cache, savings-* and coach-* units call, so every
// dollar figure of the dashboard goes through one price table.
//
// The price table is the collect port's (col_ctx_price.go: PRICING_TIERS as measure.py
// leaves it after import: the literal cards, the retired Sonnet date gate, the
// long-context cards, pricing/prices.json and its TOKEN_OPTIMIZER_PRICES_FILE /
// TOKEN_OPTIMIZER_BUNDLED_PRICES / TOKEN_OPTIMIZER_PRICING_AS_OF switches), loaded once
// per build. The cost formula is compute.go's modelCost; the exact-card lookup is
// ups_resume_book.go's upsExactCard.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/pricing.py: _get_model_cost, _is_priced_model, _resolve_cache_profile,
//	  _resolve_session_model, _simulate_model_switch, _cost_from_model_breakdown,
//	  generate_model_routing_block, _cache_remedy_text, _cache_coverage_gaps,
//	  _default_model_for_runtime, _friendly_model, _mix_label, _model_rate_per_mtok,
//	  _model_output_rate_per_mtok, _routing_card_exact, _routing_model_status,
//	  _routing_class_rates, _newest_generation_model, _routing_target_model,
//	  _routing_reference_model, _stored_model_is_unpriced
//	_measure/cache_policy.py: _claude_rates_for_model
//	_measure/savings.py: _counted_exact_card (through upsExactCard)
//	measure.py: PROVIDER_CACHE_PROFILES, _CACHE_COVERAGE_GAP_REASONS, _GENERATION_KEY_RE
//	routing_advisor.py: platform_row / baseline (through ssRoutingBody)
//
// Conventions: a model or tier argument "" is Python's None (tier None =
// _load_pricing_tier()). Hand-offs of the reused collect/compute code (colFail,
// colDBFail, fb) become ptQFail("db_pricing_...").

import (
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// dbPricingGuard turns a hand-off of the reused collect / compute pricing code into
// ptQFail. Every exported entry point defers it.
func dbPricingGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_pricing_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_pricing_db_error")
	case fallbackErr:
		ptQFail("db_pricing_" + colReasonSlug(r.reason))
	default:
		panic(r)
	}
}

// dbPricingTables is measure.PRICING_TIERS after import (literals, Sonnet card,
// prices.json), built once per build from the environment the build sees. prices.json is
// read from the build's plugin root (Python: next to measure.py); without one the
// collect loader hands off.
func dbPricingTables(c *dbCtx) colPrices {
	return c.Memo("db_pricing.tables", func() any {
		env := *c.Env
		env.lookup = func(k string) (string, bool) {
			v := c.Getenv(k)
			return v, v != ""
		}
		if c.PluginRoot != "" {
			saved := ptPluginRoot
			ptPluginRoot = c.PluginRoot
			defer func() { ptPluginRoot = saved }()
		}
		return colLoadPrices(&colEnv{ptQEnv: &env})
	}).(colPrices)
}

// dbPricingTier mirrors pricing._load_pricing_tier() -> str (outside a status-bar
// refresh, like db_small.go).
func dbPricingTier(c *dbCtx) string { return c.Env.pricingTier() }

// dbPricingTierOr is `tier if tier is not None else _load_pricing_tier()`.
func dbPricingTierOr(c *dbCtx, tier string) string {
	if tier == "" {
		return dbPricingTier(c)
	}
	return tier
}

// dbPricingTierData mirrors PRICING_TIERS.get(tier, PRICING_TIERS["anthropic"]) (tier "" = the
// configured tier): its claude_models and claude_models_lc tables. Read only.
func dbPricingTierData(c *dbCtx, tier string) *colTier {
	defer dbPricingGuard()
	return dbPricingTables(c).tier(dbPricingTierOr(c, tier))
}

// ---- _get_model_cost ---------------------------------------------------------------------

// dbPricingModelCost mirrors pricing._get_model_cost(model, input_tokens, output_tokens,
// cache_read, cache_create, tier, cache_create_1h, cache_create_5m, per_request) for int
// token counts -> float USD (0.0 for a model with no card). cc1h / cc5m nil are None (the
// TTL split applies only when both are given).
func dbPricingModelCost(c *dbCtx, model string, inp, out, cr, cc int64, tier string, cc1h, cc5m *int64, perRequest bool) float64 {
	defer dbPricingGuard()
	card := dbPricingTables(c).card(model, dbPricingTierOr(c, tier))
	split := cc1h != nil && cc5m != nil
	b := buckets{inp: inp, out: out, cr: cr, cc: cc}
	if split {
		b.cc1h, b.cc5m = *cc1h, *cc5m
	}
	return modelCost(card, b, perRequest, split)
}

// dbPricingModelCostN is dbPricingModelCost for Python numbers (an int or float token
// count, as callers that scale tokens pass them). All-int calls take the int path.
func dbPricingModelCostN(c *dbCtx, model string, inp, out, cr, cc pyNum, tier string, cc1h, cc5m *pyNum, perRequest bool) float64 {
	defer dbPricingGuard()
	split := cc1h != nil && cc5m != nil
	if !inp.isF && !out.isF && !cr.isF && !cc.isF && (!split || (!cc1h.isF && !cc5m.isF)) {
		var h, m *int64
		if split {
			h, m = &cc1h.i, &cc5m.i
		}
		return dbPricingModelCost(c, model, inp.i, out.i, cr.i, cc.i, tier, h, m, perRequest)
	}
	card := dbPricingTables(c).card(model, dbPricingTierOr(c, tier))
	if card.Kind != "claude" {
		return modelCost(card, buckets{}, perRequest, false) // "none": 0.0
	}
	full := pyAddN(pyAddN(pyI(dbPricingIntN(inp)), pyI(dbPricingIntN(cr))), pyI(dbPricingIntN(cc)))
	rates := card.Rates
	if perRequest && card.LC != nil && pyGT(full, pyFl(card.LCThreshold)) {
		rates = card.LC
	}
	term := func(n pyNum, k string) pyNum {
		return pyDivN(pyMulN(n, pyFl(rate(rates, k))), pyFl(1e6))
	}
	var ccw pyNum
	if split {
		s1h, s5m := pyI(dbPricingIntN(*cc1h)), pyI(dbPricingIntN(*cc5m))
		unsplit := pyMaxN(pyI(0), pySubN(pySubN(pyI(dbPricingIntN(cc)), s1h), s5m))
		w1h, ok := rates["cache_write_1h"]
		if !ok {
			w1h = rate(rates, "cache_write")
		}
		ccw = pyAddN(pyDivN(pyMulN(s1h, pyFl(w1h)), pyFl(1e6)), term(pyAddN(s5m, unsplit), "cache_write"))
	} else {
		ccw = term(pyI(dbPricingIntN(cc)), "cache_write")
	}
	cost := pyAddN(pyAddN(pyAddN(term(inp, "input"), term(out, "output")), term(cr, "cache_read")), ccw)
	return cost.float()
}

// dbPricingIntN is int(n or 0) for a number (inf / NaN raise in Python: handed off).
func dbPricingIntN(n pyNum) int64 {
	if !n.isF {
		return n.i
	}
	if n.f != n.f || n.f-n.f != 0 {
		ptQFail("db_pricing_int_of_non_finite")
	}
	return pyTruncInt(n.f)
}

// dbPricingIsPriced mirrors pricing._is_priced_model(model, tier=None) -> bool: the
// tier has an exact rate card for the model id.
func dbPricingIsPriced(c *dbCtx, model, tier string) bool {
	defer dbPricingGuard()
	return dbPricingTables(c).card(model, dbPricingTierOr(c, tier)).Priced
}

// dbPricingClaudeRates mirrors cache_policy._claude_rates_for_model(model, tier_data) ->
// dict | None: the card _claude_price_key resolves in the tier, nil when unknown. Read only.
func dbPricingClaudeRates(c *dbCtx, model, tier string) map[string]float64 {
	defer dbPricingGuard()
	if model == "" {
		return nil
	}
	td := dbPricingTables(c).tier(dbPricingTierOr(c, tier))
	if key, ok := colClaudePriceKey(model, td.models); ok && key != "" {
		return td.models[key]
	}
	return nil
}

// dbPricingExactCard mirrors savings._counted_exact_card(model, tier_data, prompt_tokens) ->
// dict | None (prompt nil = None: a card with a long-context twin is then unresolved).
func dbPricingExactCard(c *dbCtx, model, tier string, prompt *int64) map[string]float64 {
	defer dbPricingGuard()
	td := dbPricingTables(c).tier(dbPricingTierOr(c, tier))
	return upsExactCard(model, upsPriceTables{models: td.models, lc: td.lc}, prompt)
}

// dbPricingModelRatePerMtok mirrors pricing._model_rate_per_mtok(model) -> float: the
// input rate in $/MTok (0.0 unpriced).
func dbPricingModelRatePerMtok(c *dbCtx, model string) float64 {
	return dbPricingModelCost(c, model, 1_000_000, 0, 0, 0, "", nil, nil, false)
}

// dbPricingModelOutputRatePerMtok mirrors pricing._model_output_rate_per_mtok(model) ->
// float: the output rate in $/MTok (0.0 unpriced).
func dbPricingModelOutputRatePerMtok(c *dbCtx, model string) float64 {
	return dbPricingModelCost(c, model, 0, 1_000_000, 0, 0, "", nil, nil, false)
}

// ---- routing cards -------------------------------------------------------------------------

// dbPricingRoutingCardExact mirrors pricing._routing_card_exact(model) -> bool: the id names
// a generation (or a bare family label) whose own card exists in the anthropic tier merged
// with the configured tier.
func dbPricingRoutingCardExact(c *dbCtx, model string) bool {
	defer dbPricingGuard()
	if model == "" {
		return false
	}
	p := dbPricingTables(c)
	cards := map[string]colCard{}
	for k, v := range p["anthropic"].models {
		cards[k] = v
	}
	if t, ok := p[dbPricingTier(c)]; ok {
		for k, v := range t.models {
			cards[k] = v
		}
	}
	has := func(k string) bool { _, ok := cards[k]; return ok }
	low := colPyLower(model)
	if m := pySearch(colLegacyIDRe(), low); m != nil {
		major, _ := ptQGroup(m, 1)
		minor, hasMinor := ptQGroup(m, 2)
		family, _ := ptQGroup(m, 3)
		if major == "3" && family == "sonnet" && (!hasMinor || minor == "5" || minor == "7") {
			return has("sonnet_legacy")
		}
		key := family + "_" + major
		if hasMinor && minor != "" {
			key += "_" + minor
		}
		return has(key)
	}
	if m := pySearch(colGenerationRe(), low); m != nil {
		family, _ := ptQGroup(m, 1)
		major, _ := ptQGroup(m, 2)
		minor, hasMinor := ptQGroup(m, 3)
		if family == "mythos" {
			family = "fable"
		}
		key := family + "_" + major
		if hasMinor && minor != "" {
			key += "_" + minor
		}
		return has(key)
	}
	key, ok := colClaudePriceKey(model, cards)
	return ok && key != "" && has(key)
}

// dbPricingModelStatus mirrors pricing._routing_model_status(model) -> "priced" | "free" | "unpriced".
func dbPricingModelStatus(c *dbCtx, model string) string {
	if dbPricingRoutingCardExact(c, model) {
		return "priced"
	}
	if strings.HasSuffix(strings.ToLower(model), ":free") {
		return "free"
	}
	return "unpriced"
}

// dbPricingClassRateKeys is the key order of a dbPricingClassRates result.
var dbPricingClassRateKeys = []string{"fresh_input", "output", "cache_read", "cache_create_5m", "cache_create_1h", "unsplit"}

// dbPricingClassRates mirrors pricing._routing_class_rates(model) -> dict | None: $/MTok per
// token class (keys dbPricingClassRateKeys, "unsplit" = fresh_input) from the id's own
// generation card; nil when the id has no exact card or every rate is 0.
func dbPricingClassRates(c *dbCtx, model string) map[string]float64 {
	cached := c.Memo("db_pricing.class_rates:"+model, func() any { return dbPricingClassRatesUncached(c, model) }).(map[string]float64)
	if cached == nil {
		return nil
	}
	out := make(map[string]float64, len(cached))
	for k, v := range cached {
		out[k] = v
	}
	return out
}

func dbPricingClassRatesUncached(c *dbCtx, model string) map[string]float64 {
	probe := model
	if model == "sonnet_legacy" {
		probe = "claude-sonnet-4-6"
	}
	if !dbPricingRoutingCardExact(c, probe) {
		return nil
	}
	one, zero := int64(1), int64(0)
	rates := map[string]float64{
		"fresh_input":     dbPricingModelCost(c, probe, 1, 0, 0, 0, "", nil, nil, false),
		"output":          dbPricingModelCost(c, probe, 0, 1, 0, 0, "", nil, nil, false),
		"cache_read":      dbPricingModelCost(c, probe, 0, 0, 1, 0, "", nil, nil, false),
		"cache_create_5m": dbPricingModelCost(c, probe, 0, 0, 0, 1, "", &zero, &one, false),
		"cache_create_1h": dbPricingModelCost(c, probe, 0, 0, 0, 1, "", &one, &zero, false),
	}
	anyPos := false
	for k, v := range rates {
		rates[k] = float64(v * 1_000_000)
		if rates[k] > 0 {
			anyPos = true
		}
	}
	if !anyPos {
		return nil
	}
	rates["unsplit"] = rates["fresh_input"]
	return rates
}

// dbPricingStoredModelIsUnpriced mirrors pricing._stored_model_is_unpriced(model) -> bool for a
// savings row's model column (nil, a non-str or a blank str is not unpriced).
func dbPricingStoredModelIsUnpriced(c *dbCtx, model any) bool {
	s, ok := model.(string)
	if !ok || pyStrip(s) == "" {
		return false
	}
	if dbPricingRoutingCardExact(c, s) {
		return false
	}
	_, known := dbPricingTierData(c, "").models[s]
	return !known
}

var dbPricingGenerationKeyRe = lazyPy(`^(opus|sonnet|haiku|fable)_(\d+)(?:_(\d+))?$`, 0)

// dbPricingNewestGenerationModel mirrors pricing._newest_generation_model(family) -> str | None
// ("" = None): the model id of the family's newest generation card in the configured tier.
func dbPricingNewestGenerationModel(c *dbCtx, family string) string {
	cards := dbPricingTierData(c, "").models
	keys := make([]string, 0, len(cards))
	for k := range cards {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	type gen struct{ major, minor int64 }
	var best *gen
	bestKey, tie := "", false
	for _, key := range keys {
		m := pyMatch(dbPricingGenerationKeyRe(), key)
		if m == nil {
			continue
		}
		if f, _ := ptQGroup(m, 1); f != family {
			continue
		}
		ma, _ := ptQGroup(m, 2)
		mi, hasMinor := ptQGroup(m, 3)
		g := gen{dbPricingAtoi(ma), 0}
		if hasMinor {
			g.minor = dbPricingAtoi(mi)
		}
		switch {
		case best == nil || g.major > best.major || (g.major == best.major && g.minor > best.minor):
			best, bestKey, tie = &g, key, false
		case g == *best:
			tie = true // dict order decides in Python: not reproduced
		}
	}
	if best == nil {
		return ""
	}
	if tie {
		ptQFail("db_pricing_generation_tie")
	}
	if strings.Count(bestKey, "_") == 2 {
		return "claude-" + family + "-" + strconv.FormatInt(best.major, 10) + "-" + strconv.FormatInt(best.minor, 10)
	}
	return "claude-" + family + "-" + strconv.FormatInt(best.major, 10)
}

func dbPricingAtoi(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		ptQFail("db_pricing_generation_number")
	}
	return n
}

// dbPricingRoutingTargetModel mirrors pricing._routing_target_model() -> str.
func dbPricingRoutingTargetModel(c *dbCtx) string {
	if m := dbPricingNewestGenerationModel(c, "sonnet"); m != "" {
		return m
	}
	return "sonnet"
}

// dbPricingRoutingReferenceModel mirrors pricing._routing_reference_model(family) -> str.
func dbPricingRoutingReferenceModel(c *dbCtx, family string) string {
	if family == "sonnet_legacy" {
		family = "sonnet"
	}
	if m := dbPricingNewestGenerationModel(c, family); m != "" {
		return m
	}
	return family
}

// ---- labels ----------------------------------------------------------------------------------

// dbPricingDefaultModel mirrors pricing._default_model_for_runtime() -> str.
func dbPricingDefaultModel() string { return "sonnet" }

// dbPricingFriendlyModel mirrors pricing._friendly_model(model) -> str ("" for None).
func dbPricingFriendlyModel(model string) string {
	m := ptStripProviderPrefixes(model)
	if m == "" {
		m = model
	}
	switch m {
	case "opus", "sonnet", "haiku":
		return strings.ToUpper(m[:1]) + m[1:]
	}
	return m
}

// dbPricingMixLabel mirrors pricing._mix_label(shares) -> str for a {model: share} dict
// (nil = None): "95% Opus", or "mixed".
func dbPricingMixLabel(shares pyObj) string {
	var top string
	var best pyNum
	found := false
	for _, kv := range shares {
		if !ptQTruthy(kv.v) {
			continue
		}
		s := ptQMustNum(kv.v)
		if !pyGT(s, pyI(0)) {
			continue
		}
		if !found || pyGT(s, best) {
			top, best, found = kv.k, s, true
		}
	}
	if !found {
		return "mixed"
	}
	return strconv.FormatInt(pyRound0(pyMulN(best, pyI(100))), 10) + "% " + dbPricingFriendlyModel(top)
}

// ---- cache profiles ----------------------------------------------------------------------------

// dbPricingCacheProfile mirrors measure.PROVIDER_CACHE_PROFILES[key] (a fresh copy).
func dbPricingCacheProfile(key string) pyObj {
	switch key {
	case "anthropic_api":
		return pyObj{{"label", "Anthropic (API / SDK / agent harness)"}, {"cache_kind", "explicit_ttl"},
			{"effective_ttl_seconds", int64(300)}, {"write_premium", 1.25}, {"extended_ttl_seconds", int64(3600)},
			{"extended_write_premium", 2.0}, {"cached_discount", 0.1}, {"min_cacheable_tokens", int64(1024)},
			{"remedy_key", "anthropic_api"}, {"recoverable_kind", "recoverable_1h"}, {"confidence", "verified"}}
	case "claude_code":
		return pyObj{{"label", "Claude Code"}, {"cache_kind", "explicit_ttl"}, {"effective_ttl_seconds", int64(3600)},
			{"write_premium", 2.0}, {"cached_discount", 0.1}, {"min_cacheable_tokens", int64(1024)},
			{"remedy_key", "claude_code"}, {"recoverable_kind", "avoidable_behavioral"}, {"confidence", "verified"}}
	}
	return pyObj{{"label", "Unknown / no documented cache"}, {"cache_kind", "none"}, {"effective_ttl_seconds", nil},
		{"write_premium", 1.0}, {"cached_discount", nil}, {"min_cacheable_tokens", nil}, {"remedy_key", "none"},
		{"recoverable_kind", "none"}, {"confidence", "verified"}}
}

// dbPricingResolveCacheProfile mirrors pricing._resolve_cache_profile(model, runtime) ->
// (profile_key, profile_dict).
func dbPricingResolveCacheProfile(model, runtime string) (string, pyObj) {
	defer dbPricingGuard()
	if n, ok := colNormalizeModelName(model); ok {
		switch n {
		case "fable", "opus", "sonnet", "haiku":
			if runtime == "claude" {
				return "claude_code", dbPricingCacheProfile("claude_code")
			}
			return "anthropic_api", dbPricingCacheProfile("anthropic_api")
		}
	}
	return "unknown", dbPricingCacheProfile("unknown")
}

// dbPricingCacheRemedyText mirrors pricing._cache_remedy_text(remedy_key) -> str.
func dbPricingCacheRemedyText(key string) string {
	switch key {
	case "anthropic_api":
		return `Anthropic API/SDK/agent harness: set cache_control {"type":"ephemeral","ttl":"1h"} on stable prefixes. ` +
			"1h write costs 2x input once, then reads at 0.1x — cheaper than re-writing every 5min."
	case "claude_code":
		return "Claude Code already holds a 1-hour cache. Waste comes from pauses longer than an hour: " +
			"resuming within the hour keeps the prefix warm. No setting can extend this further today."
	}
	return "This model has no prompt cache; prefix churn does not affect its cost. There is no cache-TTL waste to remedy here."
}

// dbPricingCacheCoverageGaps mirrors pricing._cache_coverage_gaps(runtime) -> list
// (_CACHE_COVERAGE_GAP_REASONS is empty: always []).
func dbPricingCacheCoverageGaps(runtime string) []any { return []any{} }

// ---- _resolve_session_model ----------------------------------------------------------------------

// dbPricingResolveSessionModel mirrors pricing._resolve_session_model(session_id=None) -> str
// ("opus" | "sonnet" | "haiku"; sessionID "" = None): the session transcript's dominant
// model, then CLAUDE_MODEL / ANTHROPIC_MODEL, then the newest session_activity row of
// trends.db, else "sonnet". Memoized per build like _RESOLVED_MODEL_CACHE.
func dbPricingResolveSessionModel(c *dbCtx, sessionID string) string {
	key := sessionID
	if key == "" {
		key = "__env_or_recent__"
	}
	return c.Memo("db_pricing.session_model:"+key, func() any { return dbPricingResolveSessionModelUncached(c, sessionID) }).(string)
}

func dbPricingResolveSessionModelUncached(c *dbCtx, sessionID string) string {
	defer dbPricingGuard()
	result := ""
	if sessionID != "" {
		sid := ptSanitizeSessionID(sessionID)
		matches := dbPricingTranscripts(c.ClaudeDir, sid)
		// find_projects_dir() only names a directory under projects/, which the glob
		// already covered: the fallback finds nothing new.
		if len(matches) > 0 {
			result = ptQDominantModel(matches[0])
		}
	}
	if result == "" {
		env := c.Getenv("CLAUDE_MODEL")
		if env == "" {
			env = c.Getenv("ANTHROPIC_MODEL")
		}
		if env != "" {
			if n, _ := colNormalizeModelName(env); n == "opus" || n == "sonnet" || n == "haiku" {
				result = n
			}
		}
	}
	if result == "" {
		result = dbPricingRecentModel(c)
	}
	switch result {
	case "opus", "sonnet", "haiku":
		return result
	}
	return "sonnet"
}

// dbPricingTranscripts is sorted((CLAUDE_DIR / "projects").glob(f"*/{sid}.jsonl")) (WindowsPath
// order compares case-folded parts).
func dbPricingTranscripts(claudeDir, sid string) []string {
	matches, _ := filepath.Glob(filepath.Join(claudeDir, "projects", "*", sid+".jsonl"))
	sort.Slice(matches, func(i, j int) bool {
		a, b := strings.ToLower(matches[i]), strings.ToLower(matches[j])
		if a != b {
			return a < b
		}
		return matches[i] < matches[j]
	})
	return matches
}

// dbPricingRecentModel is tier 3 of _resolve_session_model: the dominant normalized model
// of the newest session_activity row ("" when none or on a caught error).
func dbPricingRecentModel(c *dbCtx) string {
	db, err := c.DB()
	if err != nil {
		return ""
	}
	if colEnsureActivityView(db) != nil {
		return ""
	}
	row, err := db.queryRow("SELECT model_usage_json FROM session_activity " +
		"WHERE model_usage_json IS NOT NULL AND model_usage_json != '' ORDER BY date DESC LIMIT 1")
	if err != nil || row == nil || !dbPricingSQLTruthy(row[0]) {
		return ""
	}
	raw, ok := row[0].(string)
	if !ok {
		ptQFail("db_pricing_model_usage_not_text") // json.loads of a non-str raises outside the except
	}
	v, err := pyJSONLoads(raw)
	if err == errPyJSONUnsure {
		ptQFail("db_pricing_model_usage_json_unsure")
	}
	mu, isDict := v.(pyObj)
	if err != nil || !isDict || len(mu) == 0 {
		return ""
	}
	var order []string
	counts := map[string]int64{}
	for _, kv := range mu {
		nk, _ := colNormalizeModelName(kv.k)
		if nk == "" {
			nk = kv.k
		}
		n, ok := dbPricingIntStrict(kv.v)
		if !ok {
			continue
		}
		if _, seen := counts[nk]; !seen {
			order = append(order, nk)
		}
		counts[nk] = pyAddN(pyI(counts[nk]), pyI(n)).i
	}
	best := ""
	for _, k := range order {
		if best == "" || counts[k] > counts[best] {
			best = k
		}
	}
	return best
}

// ---- _simulate_model_switch ----------------------------------------------------------------------

// dbPricingSimulateSwitch mirrors pricing._simulate_model_switch(session_data, target_model) ->
// {current_cost, target_cost, savings_usd, savings_pct} for a session dict (target "" = None).
func dbPricingSimulateSwitch(c *dbCtx, session pyObj, target string) pyObj {
	usage := ptQGet(session, "model_usage", pyObj{})
	totalIn := ptQMustNum(ptQGet(session, "total_input_tokens", int64(0)))
	totalOut := ptQMustNum(ptQGet(session, "total_output_tokens", int64(0)))
	hit := ptQMustNum(ptQGet(session, "cache_hit_rate", int64(0)))
	cacheRead := pyI(ptQSafeInt(pyMulN(totalIn, hit).value()))
	uncached := pyMaxN(pyI(0), pySubN(totalIn, cacheRead))
	dom := "unknown"
	if ptQTruthy(usage) {
		mu, ok := usage.(pyObj)
		if !ok {
			ptQFail("db_pricing_model_usage_not_dict")
		}
		var best pyNum
		for i, kv := range mu {
			n := ptQMustNum(kv.v)
			if i == 0 || pyGT(n, best) {
				dom, best = kv.k, n
			}
		}
	}
	current := dbPricingModelCostN(c, dom, uncached, totalOut, cacheRead, pyI(0), "", nil, nil, false)
	targetCost := dbPricingModelCostN(c, target, uncached, totalOut, cacheRead, pyI(0), "", nil, nil, false)
	savings := float64(current - targetCost)
	var pct any = int64(0)
	if current > 0 {
		pct = pyRoundN(pyMulN(pyDivN(pyFl(savings), pyFl(current)), pyI(100)), 1).value()
	}
	return pyObj{
		{"current_cost", pyRoundN(pyFl(current), 4).value()},
		{"target_cost", pyRoundN(pyFl(targetCost), 4).value()},
		{"savings_usd", pyRoundN(pyMaxN(pyI(0), pyFl(savings)), 4).value()},
		{"savings_pct", pct},
	}
}

// ---- _cost_from_model_breakdown ------------------------------------------------------------------

var dbPricingBreakdownKeys = []string{"fresh_input", "cache_read", "output", "cache_create", "cache_create_1h", "cache_create_5m"}

// dbPricingCostFromBreakdown mirrors pricing._cost_from_model_breakdown(model_usage_breakdown,
// tier=None, cache_create_1h=None, cache_create_5m=None) -> float for a decoded
// {model: {fresh_input, ..., requests?}} dict (cc1h / cc5m: raw values, nil = None).
func dbPricingCostFromBreakdown(c *dbCtx, breakdown any, tier string, cc1h, cc5m any) float64 {
	defer dbPricingGuard()
	return dbPricingBreakdown(c, breakdown, tier, cc1h, cc5m)
}

func dbPricingBreakdown(c *dbCtx, breakdown any, tier string, cc1h, cc5m any) float64 {
	bd, ok := breakdown.(pyObj)
	if !ok {
		if _, isMap := breakdown.(map[string]any); isMap {
			ptQFail("db_pricing_breakdown_unordered_map")
		}
		return 0.0
	}
	total := 0.0
	for _, kv := range bd {
		parts, ok := kv.v.(pyObj)
		if !ok {
			continue
		}
		if reqs, ok := ptQGet(parts, "requests", nil).([]any); ok && len(reqs) > 0 {
			var subs []pyNum
			for _, r := range reqs {
				if rd, ok := r.(pyObj); ok {
					subs = append(subs, pyFl(dbPricingBreakdown(c, pyObj{{kv.k, rd}}, tier, nil, nil)))
				}
			}
			total = float64(total + pySumN(subs...).float())
			rem := pyObj{}
			anyRem := false
			for _, key := range dbPricingBreakdownKeys {
				sum := pyI(0)
				for _, r := range reqs {
					if rd, ok := r.(pyObj); ok {
						sum = pyAddN(sum, pyI(dbPricingPyInt(ptQGet(rd, key, nil))))
					}
				}
				v := pyMaxN(pyI(0), pySubN(pyI(dbPricingPyInt(ptQGet(parts, key, nil))), sum))
				rem = append(rem, pyKV{key, v.i})
				anyRem = anyRem || v.i != 0
			}
			if anyRem {
				total = float64(total + dbPricingBreakdown(c, pyObj{{kv.k, rem}}, tier, nil, nil))
			}
			continue
		}
		p1h, p5m := ptQGet(parts, "cache_create_1h", nil), ptQGet(parts, "cache_create_5m", nil)
		if p1h == nil && p5m == nil && len(bd) == 1 {
			p1h, p5m = cc1h, cc5m
		}
		var h, m *int64
		if p1h != nil && p5m != nil {
			hv, mv := dbPricingPyInt(p1h), dbPricingPyInt(p5m)
			h, m = &hv, &mv
		}
		total = float64(total + dbPricingModelCost(c, kv.k,
			dbPricingPyInt(ptQGet(parts, "fresh_input", nil)), dbPricingPyInt(ptQGet(parts, "output", nil)),
			dbPricingPyInt(ptQGet(parts, "cache_read", nil)), dbPricingPyInt(ptQGet(parts, "cache_create", nil)),
			tier, h, m, false))
	}
	return total
}

// ---- generate_model_routing_block ----------------------------------------------------------------

// dbPricingRoutingBlock mirrors pricing.generate_model_routing_block(trends) -> str for the
// only runtime ("claude"). Python collects 30 days of trends itself when given None; callers
// pass that collected result (dbCoachRecollectTrends, the trends unit), so nil here is a
// collection that found nothing: no "last 30 days" line, as in Python.
func dbPricingRoutingBlock(trends any) string {
	if line, ok := dbPricingRoutingMixLine(trends); ok {
		return ssRoutingText(ptPluginRoot) + "\n" + line
	}
	return ssRoutingText(ptPluginRoot)
}

// dbPricingRoutingMixLine is the "Your last 30 days" line; ok=false where Python adds none
// (no mix, or an exception its blanket except swallows).
func dbPricingRoutingMixLine(trends any) (string, bool) {
	if !ptQTruthy(trends) {
		return "", false
	}
	t, ok := trends.(pyObj)
	if !ok {
		return "", false // .get on a non-dict: AttributeError, swallowed
	}
	mix, ok := ptQGet(t, "model_mix", pyObj{}).(pyObj)
	if !ok {
		return "", false
	}
	type item struct {
		k string
		v pyNum
	}
	items := make([]item, 0, len(mix))
	var vals []pyNum
	for _, kv := range mix {
		n, isNum := ptQNumOf(kv.v)
		if !isNum {
			return "", false // sum() TypeError, swallowed
		}
		if n.isF && n.f != n.f {
			ptQFail("db_pricing_routing_mix_nan")
		}
		items = append(items, item{kv.k, n})
		vals = append(vals, n)
	}
	total := pySumN(vals...)
	if !total.truthy() {
		return "", false
	}
	sort.SliceStable(items, func(i, j int) bool { return pyGT(items[i].v, items[j].v) })
	if len(items) > 3 {
		items = items[:3]
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		pct := pyMulN(pyDivN(it.v, total), pyI(100))
		if pct.f != pct.f || pct.f-pct.f != 0 {
			return "", false // round() of inf / NaN raises, swallowed
		}
		parts = append(parts, strconv.FormatInt(pyRound0(pct), 10)+"% "+it.k)
	}
	return "- Your last 30 days: " + strings.Join(parts, ", ") + ".", true
}

// ---- value helpers -------------------------------------------------------------------------------

// dbPricingPyInt is int(v or 0) for a decoded JSON or SQL value; whatever raises in
// Python (TypeError, ValueError, OverflowError) is handed off.
func dbPricingPyInt(v any) int64 {
	n, ok := dbPricingIntOrSkip(v)
	if !ok {
		ptQFail("db_pricing_int_raises")
	}
	return n
}

// dbPricingIntOrSkip is int(v or 0) with ok=false where Python raises TypeError or
// ValueError (an OverflowError, which callers never catch, is handed off).
func dbPricingIntOrSkip(v any) (int64, bool) {
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_pricing_int_of_blob")
	}
	if !ptQTruthy(v) {
		return 0, true
	}
	return dbPricingIntStrict(v)
}

// dbPricingIntStrict is int(v), with ok=false where Python raises TypeError or ValueError
// (None, a str that is no int, a list or dict, NaN); OverflowError is handed off.
func dbPricingIntStrict(v any) (int64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case pyNum:
		if !x.isF {
			return x.i, true
		}
		return dbPricingTruncOrSkip(x.f)
	case float64:
		return dbPricingTruncOrSkip(x)
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure {
			ptQFail("db_pricing_int_of_unusual_str")
		}
		return n, valid
	case []byte:
		ptQFail("db_pricing_int_of_blob")
	}
	if n, isNum := ptQNumOf(v); isNum { // json.Number
		if !n.isF {
			return n.i, true
		}
		return dbPricingTruncOrSkip(n.f)
	}
	return 0, false // a list or dict: TypeError
}

func dbPricingTruncOrSkip(f float64) (int64, bool) {
	if f != f {
		return 0, false // ValueError
	}
	if f-f != 0 {
		ptQFail("db_pricing_int_of_inf") // OverflowError
	}
	return pyTruncInt(f), true
}

// dbPricingSQLTruthy is bool(v) for a value sqlite3 returned.
func dbPricingSQLTruthy(v any) bool {
	if b, ok := v.([]byte); ok {
		return len(b) > 0
	}
	return ptQTruthy(v)
}

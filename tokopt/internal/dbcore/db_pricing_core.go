package dbcore

// db_pricing_core.go: the dashboard's shared pricing layer (dashboard-contract.md,
// unit "pricing"). It delivers no model key and registers no unit: it is the set of
// db_pricing* functions the trends, cache, savings-* and coach-* units call, so every
// dollar figure of the dashboard goes through one price table.
//
// The price table is the collect port's (col_ctx_price.go: PRICING_TIERS as measure.py
// leaves it after import: the literal cards, the retired Sonnet date gate, the
// long-context cards, pricing/prices.json and its TOKEN_OPTIMIZER_PRICES_FILE /
// TOKEN_OPTIMIZER_BUNDLED_PRICES / TOKEN_OPTIMIZER_PRICING_AS_OF switches), loaded once
// per build. The cost formula is compute.go's transcript.ModelCost; the exact-card lookup is
// ups_resume_book.go's UpsExactCard.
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
//	_measure/savings.py: _counted_exact_card (through UpsExactCard)
//	measure.py: PROVIDER_CACHE_PROFILES, _CACHE_COVERAGE_GAP_REASONS, _GENERATION_KEY_RE
//	routing_advisor.py: platform_row / baseline (through ssRoutingBody)
//
// Conventions: a model or tier argument "" is Python's None (tier None =
// _load_pricing_tier()). Hand-offs of the reused collect/compute code (store.ColFail,
// store.ColDBFail, fb) become pyx.PtQFail("db_pricing_...").

import (
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// DbPricingTables is measure.PRICING_TIERS after import (literals, Sonnet card,
// prices.json), built once per build from the environment the build sees. prices.json is
// read from the build's plugin root (Python: next to measure.py); without one the
// collect loader hands off.
func DbPricingTables(c *DbCtx) prices.ColPrices {
	return c.Memo("db_pricing.tables", func() any {
		env := *c.Env
		env.Lookup = func(k string) (string, bool) {
			v := c.Getenv(k)
			return v, v != ""
		}
		if c.PluginRoot != "" {
			saved := platform.PtPluginRoot
			platform.PtPluginRoot = c.PluginRoot
			defer func() { platform.PtPluginRoot = saved }()
		}
		return prices.ColLoadPrices(&store.ColEnv{Env: &env})
	}).(prices.ColPrices)
}

// DbPricingTier mirrors pricing._load_pricing_tier() -> str (outside a status-bar
// refresh, like db_small.go).
func DbPricingTier(c *DbCtx) string { return quality.PricingTier(c.Env) }

// dbPricingTierOr is `tier if tier is not None else _load_pricing_tier()`.
func dbPricingTierOr(c *DbCtx, tier string) string {
	if tier == "" {
		return DbPricingTier(c)
	}
	return tier
}

// DbPricingTierData mirrors PRICING_TIERS.get(tier, PRICING_TIERS["anthropic"]) (tier "" = the
// configured tier): its claude_models and claude_models_lc tables. Read only.
func DbPricingTierData(c *DbCtx, tier string) *prices.ColTier {
	defer DbGuard(dbPricingGuard)
	return DbPricingTables(c).Tier(dbPricingTierOr(c, tier))
}

// ---- _get_model_cost ---------------------------------------------------------------------

// DbPricingModelCost mirrors pricing._get_model_cost(model, input_tokens, output_tokens,
// cache_read, cache_create, tier, cache_create_1h, cache_create_5m, per_request) for int
// token counts -> float USD (0.0 for a model with no card). cc1h / cc5m nil are None (the
// TTL split applies only when both are given).
func DbPricingModelCost(c *DbCtx, model string, inp, out, cr, cc int64, tier string, cc1h, cc5m *int64, perRequest bool) float64 {
	defer DbGuard(dbPricingGuard)
	card := DbPricingTables(c).Card(model, dbPricingTierOr(c, tier))
	split := cc1h != nil && cc5m != nil
	b := transcript.Buckets{Inp: inp, Out: out, Cr: cr, Cc: cc}
	if split {
		b.Cc1h, b.Cc5m = *cc1h, *cc5m
	}
	return transcript.ModelCost(card, b, perRequest, split)
}

// DbPricingModelCostN is DbPricingModelCost for Python numbers (an int or float token
// count, as callers that scale tokens pass them). All-int calls take the int path.
func DbPricingModelCostN(c *DbCtx, model string, inp, out, cr, cc pyx.Num, tier string, cc1h, cc5m *pyx.Num, perRequest bool) float64 {
	defer DbGuard(dbPricingGuard)
	split := cc1h != nil && cc5m != nil
	if !inp.IsF && !out.IsF && !cr.IsF && !cc.IsF && (!split || (!cc1h.IsF && !cc5m.IsF)) {
		var h, m *int64
		if split {
			h, m = &cc1h.I, &cc5m.I
		}
		return DbPricingModelCost(c, model, inp.I, out.I, cr.I, cc.I, tier, h, m, perRequest)
	}
	card := DbPricingTables(c).Card(model, dbPricingTierOr(c, tier))
	if card.Kind != "claude" {
		return transcript.ModelCost(card, transcript.Buckets{}, perRequest, false) // "none": 0.0
	}
	full := pyx.AddN(pyx.AddN(pyx.I(DbPricingIntN(inp)), pyx.I(DbPricingIntN(cr))), pyx.I(DbPricingIntN(cc)))
	rates := card.Rates
	if perRequest && card.LC != nil && pyx.GT(full, pyx.Fl(card.LCThreshold)) {
		rates = card.LC
	}
	term := func(n pyx.Num, k string) pyx.Num {
		return pyx.DivN(pyx.MulN(n, pyx.Fl(transcript.Rate(rates, k))), pyx.Fl(1e6))
	}
	var ccw pyx.Num
	if split {
		s1h, s5m := pyx.I(DbPricingIntN(*cc1h)), pyx.I(DbPricingIntN(*cc5m))
		unsplit := pyx.MaxN(pyx.I(0), pyx.SubN(pyx.SubN(pyx.I(DbPricingIntN(cc)), s1h), s5m))
		w1h, ok := rates["cache_write_1h"]
		if !ok {
			w1h = transcript.Rate(rates, "cache_write")
		}
		ccw = pyx.AddN(pyx.DivN(pyx.MulN(s1h, pyx.Fl(w1h)), pyx.Fl(1e6)), term(pyx.AddN(s5m, unsplit), "cache_write"))
	} else {
		ccw = term(pyx.I(DbPricingIntN(cc)), "cache_write")
	}
	cost := pyx.AddN(pyx.AddN(pyx.AddN(term(inp, "input"), term(out, "output")), term(cr, "cache_read")), ccw)
	return cost.Float()
}

// DbPricingIntN is int(n or 0) for a number (inf / NaN raise in Python: handed off).
func DbPricingIntN(n pyx.Num) int64 {
	if !n.IsF {
		return n.I
	}
	if n.F != n.F || n.F-n.F != 0 {
		pyx.PtQFail("db_pricing_int_of_non_finite")
	}
	return pyx.TruncInt(n.F)
}

// DbPricingIsPriced mirrors pricing._is_priced_model(model, tier=None) -> bool: the
// tier has an exact rate card for the model id.
func DbPricingIsPriced(c *DbCtx, model, tier string) bool {
	defer DbGuard(dbPricingGuard)
	return DbPricingTables(c).Card(model, dbPricingTierOr(c, tier)).Priced
}

// dbPricingClaudeRates mirrors cache_policy._claude_rates_for_model(model, tier_data) ->
// dict | None: the card _claude_price_key resolves in the tier, nil when unknown. Read only.
func dbPricingClaudeRates(c *DbCtx, model, tier string) map[string]float64 {
	defer DbGuard(dbPricingGuard)
	if model == "" {
		return nil
	}
	td := DbPricingTables(c).Tier(dbPricingTierOr(c, tier))
	if key, ok := prices.ColClaudePriceKey(model, td.Models); ok && key != "" {
		return td.Models[key]
	}
	return nil
}

// DbPricingExactCard mirrors savings._counted_exact_card(model, tier_data, prompt_tokens) ->
// dict | None (prompt nil = None: a card with a long-context twin is then unresolved).
func DbPricingExactCard(c *DbCtx, model, tier string, prompt *int64) map[string]float64 {
	defer DbGuard(dbPricingGuard)
	td := DbPricingTables(c).Tier(dbPricingTierOr(c, tier))
	return UpsExactCard(model, UpsPriceTables{Models: td.Models, Lc: td.Lc}, prompt)
}

// DbPricingModelOutputRatePerMtok mirrors pricing._model_output_rate_per_mtok(model) ->
// float: the output rate in $/MTok (0.0 unpriced).
func DbPricingModelOutputRatePerMtok(c *DbCtx, model string) float64 {
	return DbPricingModelCost(c, model, 0, 1_000_000, 0, 0, "", nil, nil, false)
}

// ---- routing cards -------------------------------------------------------------------------

// dbPricingRoutingCardExact mirrors pricing._routing_card_exact(model) -> bool: the id names
// a generation (or a bare family label) whose own card exists in the anthropic tier merged
// with the configured tier.
func dbPricingRoutingCardExact(c *DbCtx, model string) bool {
	defer DbGuard(dbPricingGuard)
	if model == "" {
		return false
	}
	p := DbPricingTables(c)
	cards := map[string]prices.ColCard{}
	for k, v := range p["anthropic"].Models {
		cards[k] = v
	}
	if t, ok := p[DbPricingTier(c)]; ok {
		for k, v := range t.Models {
			cards[k] = v
		}
	}
	has := func(k string) bool { _, ok := cards[k]; return ok }
	low := prices.ColPyLower(model)
	if m := pyx.ReSearch(prices.ColLegacyIDRe(), low); m != nil {
		major, _ := pyx.PtQGroup(m, 1)
		minor, hasMinor := pyx.PtQGroup(m, 2)
		family, _ := pyx.PtQGroup(m, 3)
		if major == "3" && family == "sonnet" && (!hasMinor || minor == "5" || minor == "7") {
			return has("sonnet_legacy")
		}
		key := family + "_" + major
		if hasMinor && minor != "" {
			key += "_" + minor
		}
		return has(key)
	}
	if m := pyx.ReSearch(prices.ColGenerationRe(), low); m != nil {
		family, _ := pyx.PtQGroup(m, 1)
		major, _ := pyx.PtQGroup(m, 2)
		minor, hasMinor := pyx.PtQGroup(m, 3)
		if family == "mythos" {
			family = "fable"
		}
		key := family + "_" + major
		if hasMinor && minor != "" {
			key += "_" + minor
		}
		return has(key)
	}
	key, ok := prices.ColClaudePriceKey(model, cards)
	return ok && key != "" && has(key)
}

// DbPricingModelStatus mirrors pricing._routing_model_status(model) -> "priced" | "free" | "unpriced".
func DbPricingModelStatus(c *DbCtx, model string) string {
	if dbPricingRoutingCardExact(c, model) {
		return "priced"
	}
	if strings.HasSuffix(strings.ToLower(model), ":free") {
		return "free"
	}
	return "unpriced"
}

// DbPricingClassRates mirrors pricing._routing_class_rates(model) -> dict | None: $/MTok per
// token class (keys fresh_input, output, cache_read, cache_create_5m, cache_create_1h and
// unsplit = fresh_input) from the id's own
// generation card; nil when the id has no exact card or every rate is 0.
func DbPricingClassRates(c *DbCtx, model string) map[string]float64 {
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

func dbPricingClassRatesUncached(c *DbCtx, model string) map[string]float64 {
	probe := model
	if model == "sonnet_legacy" {
		probe = "claude-sonnet-4-6"
	}
	if !dbPricingRoutingCardExact(c, probe) {
		return nil
	}
	one, zero := int64(1), int64(0)
	rates := map[string]float64{
		"fresh_input":     DbPricingModelCost(c, probe, 1, 0, 0, 0, "", nil, nil, false),
		"output":          DbPricingModelCost(c, probe, 0, 1, 0, 0, "", nil, nil, false),
		"cache_read":      DbPricingModelCost(c, probe, 0, 0, 1, 0, "", nil, nil, false),
		"cache_create_5m": DbPricingModelCost(c, probe, 0, 0, 0, 1, "", &zero, &one, false),
		"cache_create_1h": DbPricingModelCost(c, probe, 0, 0, 0, 1, "", &one, &zero, false),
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
func dbPricingStoredModelIsUnpriced(c *DbCtx, model any) bool {
	s, ok := model.(string)
	if !ok || pyx.StripSpace(s) == "" {
		return false
	}
	if dbPricingRoutingCardExact(c, s) {
		return false
	}
	_, known := DbPricingTierData(c, "").Models[s]
	return !known
}

var dbPricingGenerationKeyRe = pyx.LazyPy(`^(opus|sonnet|haiku|fable)_(\d+)(?:_(\d+))?$`, 0)

// dbPricingNewestGenerationModel mirrors pricing._newest_generation_model(family) -> str | None
// ("" = None): the model id of the family's newest generation card in the configured tier.
func dbPricingNewestGenerationModel(c *DbCtx, family string) string {
	cards := DbPricingTierData(c, "").Models
	keys := make([]string, 0, len(cards))
	for k := range cards {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	type gen struct{ major, minor int64 }
	var best *gen
	bestKey, tie := "", false
	for _, key := range keys {
		m := pyx.ReMatch(dbPricingGenerationKeyRe(), key)
		if m == nil {
			continue
		}
		if f, _ := pyx.PtQGroup(m, 1); f != family {
			continue
		}
		ma, _ := pyx.PtQGroup(m, 2)
		mi, hasMinor := pyx.PtQGroup(m, 3)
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
		pyx.PtQFail("db_pricing_generation_tie")
	}
	if strings.Count(bestKey, "_") == 2 {
		return "claude-" + family + "-" + strconv.FormatInt(best.major, 10) + "-" + strconv.FormatInt(best.minor, 10)
	}
	return "claude-" + family + "-" + strconv.FormatInt(best.major, 10)
}

func dbPricingAtoi(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		pyx.PtQFail("db_pricing_generation_number")
	}
	return n
}

// DbPricingRoutingTargetModel mirrors pricing._routing_target_model() -> str.
func DbPricingRoutingTargetModel(c *DbCtx) string {
	if m := dbPricingNewestGenerationModel(c, "sonnet"); m != "" {
		return m
	}
	return "sonnet"
}

// DbPricingRoutingReferenceModel mirrors pricing._routing_reference_model(family) -> str.
func DbPricingRoutingReferenceModel(c *DbCtx, family string) string {
	if family == "sonnet_legacy" {
		family = "sonnet"
	}
	if m := dbPricingNewestGenerationModel(c, family); m != "" {
		return m
	}
	return family
}

// ---- labels ----------------------------------------------------------------------------------

// DbPricingDefaultModel mirrors pricing._default_model_for_runtime() -> str.
func DbPricingDefaultModel() string { return "sonnet" }

// DbPricingFriendlyModel mirrors pricing._friendly_model(model) -> str ("" for None).
func DbPricingFriendlyModel(model string) string {
	m := pyx.PtStripProviderPrefixes(model)
	if m == "" {
		m = model
	}
	switch m {
	case "opus", "sonnet", "haiku":
		return strings.ToUpper(m[:1]) + m[1:]
	}
	return m
}

// DbPricingMixLabel mirrors pricing._mix_label(shares) -> str for a {model: share} dict
// (nil = None): "95% Opus", or "mixed".
func DbPricingMixLabel(shares pyx.JsonObj) string {
	var top string
	var best pyx.Num
	found := false
	for _, kv := range shares {
		if !pyx.PtQTruthy(kv.V) {
			continue
		}
		s := pyx.PtQMustNum(kv.V)
		if !pyx.GT(s, pyx.I(0)) {
			continue
		}
		if !found || pyx.GT(s, best) {
			top, best, found = kv.K, s, true
		}
	}
	if !found {
		return "mixed"
	}
	return strconv.FormatInt(pyx.Round0(pyx.MulN(best, pyx.I(100))), 10) + "% " + DbPricingFriendlyModel(top)
}

// ---- cache profiles ----------------------------------------------------------------------------

// dbPricingCacheProfile mirrors measure.PROVIDER_CACHE_PROFILES[key] (a fresh copy).
func dbPricingCacheProfile(key string) pyx.JsonObj {
	switch key {
	case "anthropic_api":
		return pyx.JsonObj{{K: "label", V: "Anthropic (API / SDK / agent harness)"}, {K: "cache_kind", V: "explicit_ttl"},
			{K: "effective_ttl_seconds", V: int64(300)}, {K: "write_premium", V: 1.25}, {K: "extended_ttl_seconds", V: int64(3600)},
			{K: "extended_write_premium", V: 2.0}, {K: "cached_discount", V: 0.1}, {K: "min_cacheable_tokens", V: int64(1024)},
			{K: "remedy_key", V: "anthropic_api"}, {K: "recoverable_kind", V: "recoverable_1h"}, {K: "confidence", V: "verified"}}
	case "claude_code":
		return pyx.JsonObj{{K: "label", V: "Claude Code"}, {K: "cache_kind", V: "explicit_ttl"}, {K: "effective_ttl_seconds", V: int64(3600)},
			{K: "write_premium", V: 2.0}, {K: "cached_discount", V: 0.1}, {K: "min_cacheable_tokens", V: int64(1024)},
			{K: "remedy_key", V: "claude_code"}, {K: "recoverable_kind", V: "avoidable_behavioral"}, {K: "confidence", V: "verified"}}
	}
	return pyx.JsonObj{{K: "label", V: "Unknown / no documented cache"}, {K: "cache_kind", V: "none"}, {K: "effective_ttl_seconds", V: nil},
		{K: "write_premium", V: 1.0}, {K: "cached_discount", V: nil}, {K: "min_cacheable_tokens", V: nil}, {K: "remedy_key", V: "none"},
		{K: "recoverable_kind", V: "none"}, {K: "confidence", V: "verified"}}
}

// DbPricingResolveCacheProfile mirrors pricing._resolve_cache_profile(model, runtime) ->
// (profile_key, profile_dict).
func DbPricingResolveCacheProfile(model, runtime string) (string, pyx.JsonObj) {
	defer DbGuard(dbPricingGuard)
	if n, ok := prices.ColNormalizeModelName(model); ok {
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

// DbPricingCacheRemedyText mirrors pricing._cache_remedy_text(remedy_key) -> str.
func DbPricingCacheRemedyText(key string) string {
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

// DbPricingCacheCoverageGaps mirrors pricing._cache_coverage_gaps(runtime) -> list
// (_CACHE_COVERAGE_GAP_REASONS is empty: always []).
func DbPricingCacheCoverageGaps(runtime string) []any { return []any{} }

// ---- _resolve_session_model ----------------------------------------------------------------------

// DbPricingResolveSessionModel mirrors pricing._resolve_session_model(session_id=None) -> str
// ("opus" | "sonnet" | "haiku"; platform.SessionID "" = None): the session transcript's dominant
// model, then CLAUDE_MODEL / ANTHROPIC_MODEL, then the newest session_activity row of
// trends.db, else "sonnet". Memoized per build like _RESOLVED_MODEL_CACHE.
func DbPricingResolveSessionModel(c *DbCtx, sessionID string) string {
	key := sessionID
	if key == "" {
		key = "__env_or_recent__"
	}
	return c.Memo("db_pricing.session_model:"+key, func() any { return dbPricingResolveSessionModelUncached(c, sessionID) }).(string)
}

func dbPricingResolveSessionModelUncached(c *DbCtx, sessionID string) string {
	defer DbGuard(dbPricingGuard)
	result := ""
	if sessionID != "" {
		sid := pyx.PtSanitizeSessionID(sessionID)
		matches := dbPricingTranscripts(c.ClaudeDir, sid)
		// find_projects_dir() only names a directory under projects/, which the glob
		// already covered: the fallback finds nothing new.
		if len(matches) > 0 {
			result = quality.PtQDominantModel(matches[0])
		}
	}
	if result == "" {
		env := c.Getenv("CLAUDE_MODEL")
		if env == "" {
			env = c.Getenv("ANTHROPIC_MODEL")
		}
		if env != "" {
			if n, _ := prices.ColNormalizeModelName(env); n == "opus" || n == "sonnet" || n == "haiku" {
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
func dbPricingRecentModel(c *DbCtx) string {
	db, err := c.DB()
	if err != nil {
		return ""
	}
	if store.ColEnsureActivityView(db) != nil {
		return ""
	}
	row, err := db.QueryRow("SELECT model_usage_json FROM session_activity " +
		"WHERE model_usage_json IS NOT NULL AND model_usage_json != '' ORDER BY date DESC LIMIT 1")
	if err != nil || row == nil || !DbPricingSQLTruthy(row[0]) {
		return ""
	}
	raw, ok := row[0].(string)
	if !ok {
		pyx.PtQFail("db_pricing_model_usage_not_text") // json.loads of a non-str raises outside the except
	}
	v, err := pyx.JsonLoads(raw)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("db_pricing_model_usage_json_unsure")
	}
	mu, isDict := v.(pyx.JsonObj)
	if err != nil || !isDict || len(mu) == 0 {
		return ""
	}
	var order []string
	counts := map[string]int64{}
	for _, kv := range mu {
		nk, _ := prices.ColNormalizeModelName(kv.K)
		if nk == "" {
			nk = kv.K
		}
		n, ok := DbPricingIntStrict(kv.V)
		if !ok {
			continue
		}
		if _, seen := counts[nk]; !seen {
			order = append(order, nk)
		}
		counts[nk] = pyx.AddN(pyx.I(counts[nk]), pyx.I(n)).I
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

// DbPricingSimulateSwitch mirrors pricing._simulate_model_switch(session_data, target_model) ->
// {current_cost, target_cost, savings_usd, savings_pct} for a session dict (target "" = None).
func DbPricingSimulateSwitch(c *DbCtx, session pyx.JsonObj, target string) pyx.JsonObj {
	usage := pyx.PtQGet(session, "model_usage", pyx.JsonObj{})
	totalIn := pyx.PtQMustNum(pyx.PtQGet(session, "total_input_tokens", int64(0)))
	totalOut := pyx.PtQMustNum(pyx.PtQGet(session, "total_output_tokens", int64(0)))
	hit := pyx.PtQMustNum(pyx.PtQGet(session, "cache_hit_rate", int64(0)))
	cacheRead := pyx.I(pyx.PtQSafeInt(pyx.MulN(totalIn, hit).Value()))
	uncached := pyx.MaxN(pyx.I(0), pyx.SubN(totalIn, cacheRead))
	dom := "unknown"
	if pyx.PtQTruthy(usage) {
		mu, ok := usage.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_pricing_model_usage_not_dict")
		}
		var best pyx.Num
		for i, kv := range mu {
			n := pyx.PtQMustNum(kv.V)
			if i == 0 || pyx.GT(n, best) {
				dom, best = kv.K, n
			}
		}
	}
	current := DbPricingModelCostN(c, dom, uncached, totalOut, cacheRead, pyx.I(0), "", nil, nil, false)
	targetCost := DbPricingModelCostN(c, target, uncached, totalOut, cacheRead, pyx.I(0), "", nil, nil, false)
	savings := float64(current - targetCost)
	var pct any = int64(0)
	if current > 0 {
		pct = pyx.RoundN(pyx.MulN(pyx.DivN(pyx.Fl(savings), pyx.Fl(current)), pyx.I(100)), 1).Value()
	}
	return pyx.JsonObj{
		{K: "current_cost", V: pyx.RoundN(pyx.Fl(current), 4).Value()},
		{K: "target_cost", V: pyx.RoundN(pyx.Fl(targetCost), 4).Value()},
		{K: "savings_usd", V: pyx.RoundN(pyx.MaxN(pyx.I(0), pyx.Fl(savings)), 4).Value()},
		{K: "savings_pct", V: pct},
	}
}

// ---- _cost_from_model_breakdown ------------------------------------------------------------------

var dbPricingBreakdownKeys = []string{"fresh_input", "cache_read", "output", "cache_create", "cache_create_1h", "cache_create_5m"}

// DbPricingCostFromBreakdown mirrors pricing._cost_from_model_breakdown(model_usage_breakdown,
// tier=None, cache_create_1h=None, cache_create_5m=None) -> float for a decoded
// {model: {fresh_input, ..., requests?}} dict (cc1h / cc5m: raw values, nil = None).
func DbPricingCostFromBreakdown(c *DbCtx, breakdown any, tier string, cc1h, cc5m any) float64 {
	defer DbGuard(dbPricingGuard)
	return dbPricingBreakdown(c, breakdown, tier, cc1h, cc5m)
}

func dbPricingBreakdown(c *DbCtx, breakdown any, tier string, cc1h, cc5m any) float64 {
	bd, ok := breakdown.(pyx.JsonObj)
	if !ok {
		if _, isMap := breakdown.(map[string]any); isMap {
			pyx.PtQFail("db_pricing_breakdown_unordered_map")
		}
		return 0.0
	}
	total := 0.0
	for _, kv := range bd {
		parts, ok := kv.V.(pyx.JsonObj)
		if !ok {
			continue
		}
		if reqs, ok := pyx.PtQGet(parts, "requests", nil).([]any); ok && len(reqs) > 0 {
			var subs []pyx.Num
			for _, r := range reqs {
				if rd, ok := r.(pyx.JsonObj); ok {
					subs = append(subs, pyx.Fl(dbPricingBreakdown(c, pyx.JsonObj{{K: kv.K, V: rd}}, tier, nil, nil)))
				}
			}
			total = float64(total + pyx.SumN(subs...).Float())
			rem := pyx.JsonObj{}
			anyRem := false
			for _, key := range dbPricingBreakdownKeys {
				sum := pyx.I(0)
				for _, r := range reqs {
					if rd, ok := r.(pyx.JsonObj); ok {
						sum = pyx.AddN(sum, pyx.I(DbPricingPyInt(pyx.PtQGet(rd, key, nil))))
					}
				}
				v := pyx.MaxN(pyx.I(0), pyx.SubN(pyx.I(DbPricingPyInt(pyx.PtQGet(parts, key, nil))), sum))
				rem = append(rem, pyx.JsonKV{K: key, V: v.I})
				anyRem = anyRem || v.I != 0
			}
			if anyRem {
				total = float64(total + dbPricingBreakdown(c, pyx.JsonObj{{K: kv.K, V: rem}}, tier, nil, nil))
			}
			continue
		}
		p1h, p5m := pyx.PtQGet(parts, "cache_create_1h", nil), pyx.PtQGet(parts, "cache_create_5m", nil)
		if p1h == nil && p5m == nil && len(bd) == 1 {
			p1h, p5m = cc1h, cc5m
		}
		var h, m *int64
		if p1h != nil && p5m != nil {
			hv, mv := DbPricingPyInt(p1h), DbPricingPyInt(p5m)
			h, m = &hv, &mv
		}
		total = float64(total + DbPricingModelCost(c, kv.K,
			DbPricingPyInt(pyx.PtQGet(parts, "fresh_input", nil)), DbPricingPyInt(pyx.PtQGet(parts, "output", nil)),
			DbPricingPyInt(pyx.PtQGet(parts, "cache_read", nil)), DbPricingPyInt(pyx.PtQGet(parts, "cache_create", nil)),
			tier, h, m, false))
	}
	return total
}

// ---- generate_model_routing_block ----------------------------------------------------------------

// DbPricingRoutingBlock mirrors pricing.generate_model_routing_block(trends) -> str for the
// only runtime ("claude"). Python collects 30 days of trends itself when given None; callers
// pass that collected result (dbCoachRecollectTrends, the trends unit), so nil here is a
// collection that found nothing: no "last 30 days" line, as in Python.
func DbPricingRoutingBlock(trends any) string {
	if line, ok := dbPricingRoutingMixLine(trends); ok {
		return SsRoutingText(platform.PtPluginRoot) + "\n" + line
	}
	return SsRoutingText(platform.PtPluginRoot)
}

// dbPricingRoutingMixLine is the "Your last 30 days" line; ok=false where Python adds none
// (no mix, or an exception its blanket except swallows).
func dbPricingRoutingMixLine(trends any) (string, bool) {
	if !pyx.PtQTruthy(trends) {
		return "", false
	}
	t, ok := trends.(pyx.JsonObj)
	if !ok {
		return "", false // .get on a non-dict: AttributeError, swallowed
	}
	mix, ok := pyx.PtQGet(t, "model_mix", pyx.JsonObj{}).(pyx.JsonObj)
	if !ok {
		return "", false
	}
	type item struct {
		k string
		v pyx.Num
	}
	items := make([]item, 0, len(mix))
	var vals []pyx.Num
	for _, kv := range mix {
		n, isNum := pyx.PtQNumOf(kv.V)
		if !isNum {
			return "", false // sum() TypeError, swallowed
		}
		if n.IsF && n.F != n.F {
			pyx.PtQFail("db_pricing_routing_mix_nan")
		}
		items = append(items, item{kv.K, n})
		vals = append(vals, n)
	}
	total := pyx.SumN(vals...)
	if !total.Truthy() {
		return "", false
	}
	sort.SliceStable(items, func(i, j int) bool { return pyx.GT(items[i].v, items[j].v) })
	if len(items) > 3 {
		items = items[:3]
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		pct := pyx.MulN(pyx.DivN(it.v, total), pyx.I(100))
		if pct.F != pct.F || pct.F-pct.F != 0 {
			return "", false // round() of inf / NaN raises, swallowed
		}
		parts = append(parts, strconv.FormatInt(pyx.Round0(pct), 10)+"% "+it.k)
	}
	return "- Your last 30 days: " + strings.Join(parts, ", ") + ".", true
}

// ---- value helpers -------------------------------------------------------------------------------

// DbPricingPyInt is int(v or 0) for a decoded JSON or SQL value; whatever raises in
// Python (TypeError, ValueError, OverflowError) is handed off.
func DbPricingPyInt(v any) int64 {
	n, ok := DbPricingIntOrSkip(v)
	if !ok {
		pyx.PtQFail("db_pricing_int_raises")
	}
	return n
}

// DbPricingIntOrSkip is int(v or 0) with ok=false where Python raises TypeError or
// ValueError (an OverflowError, which callers never catch, is handed off).
func DbPricingIntOrSkip(v any) (int64, bool) {
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_pricing_int_of_blob")
	}
	if !pyx.PtQTruthy(v) {
		return 0, true
	}
	return DbPricingIntStrict(v)
}

// DbPricingIntStrict is int(v), with ok=false where Python raises TypeError or ValueError
// (None, a str that is no int, a list or dict, NaN); OverflowError is handed off.
func DbPricingIntStrict(v any) (int64, bool) {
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
	case pyx.Num:
		if !x.IsF {
			return x.I, true
		}
		return dbPricingTruncOrSkip(x.F)
	case float64:
		return dbPricingTruncOrSkip(x)
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.PtQFail("db_pricing_int_of_unusual_str")
		}
		return n, valid
	case []byte:
		pyx.PtQFail("db_pricing_int_of_blob")
	}
	if n, isNum := pyx.PtQNumOf(v); isNum { // json.Number
		if !n.IsF {
			return n.I, true
		}
		return dbPricingTruncOrSkip(n.F)
	}
	return 0, false // a list or dict: TypeError
}

func dbPricingTruncOrSkip(f float64) (int64, bool) {
	if f != f {
		return 0, false // ValueError
	}
	if f-f != 0 {
		pyx.PtQFail("db_pricing_int_of_inf") // OverflowError
	}
	return pyx.TruncInt(f), true
}

// DbPricingSQLTruthy is bool(v) for a value sqlite3 returned.
func DbPricingSQLTruthy(v any) bool {
	if b, ok := v.([]byte); ok {
		return len(b) > 0
	}
	return pyx.PtQTruthy(v)
}

// UpsPriceTables is PRICING_TIERS[tier]["claude_models"] and ["claude_models_lc"].
type UpsPriceTables struct {
	Models, Lc map[string]map[string]float64
}

var (
	upsExactSuffixA = pyx.LazyRe(`(?:-v[0-9]+:[0-9]+|@[0-9]{8})$`)
	upsExactSuffixB = pyx.LazyRe(`-(?:[0-9]{8}|[0-9]{4}-[0-9]{2}-[0-9]{2})$`)
	upsExactLegacy  = pyx.LazyRe(`^([0-9]+)(?:[-.]([0-9]+))?-(opus|sonnet|haiku)$`)
)

// UpsExactCard is savings._counted_exact_card(model, tier_data, prompt_tokens):
// without a prompt length (nil) a card that also has a long-context table is
// not resolved.
func UpsExactCard(model string, t UpsPriceTables, prompt *int64) map[string]float64 {
	if model == "" {
		return nil
	}
	value := pyx.PtStripProviderPrefixes(model)
	value = upsExactSuffixA().ReplaceAllString(value, "")
	value = upsExactSuffixB().ReplaceAllString(value, "")
	value = strings.TrimPrefix(value, "claude-")
	if value == "mythos" {
		value = "fable"
	}
	key := strings.ReplaceAll(strings.ReplaceAll(value, "-", "_"), ".", "_")
	if strings.HasPrefix(key, "mythos_") {
		key = "fable_" + key[len("mythos_"):]
	}
	pick := func(k string) (map[string]float64, bool) {
		card, has := t.Models[k]
		if !has {
			return nil, false
		}
		if lcCard, long := t.Lc[k]; long {
			if prompt == nil {
				return nil, true // prompt_tokens is None: not resolved
			}
			if *prompt > 100_000 { // ANTHROPIC_LONG_CONTEXT_INPUT_THRESHOLD
				return lcCard, true
			}
		}
		return card, true
	}
	if card, has := pick(key); has {
		return card
	}
	if m := upsExactLegacy().FindStringSubmatch(value); m != nil {
		major, minor, family := m[1], m[2], m[3]
		k := family + "_" + major
		if minor != "" {
			k += "_" + minor
		}
		if card, has := pick(k); has {
			return card
		}
		if major == "3" && family == "sonnet" && (minor == "" || minor == "5" || minor == "7") {
			return t.Models["sonnet_legacy"]
		}
	}
	return nil
}

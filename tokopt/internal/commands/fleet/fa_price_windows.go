//go:build windows

package fleet

// fa_price_windows.go: the rate cards and model names of the fleet auditor,
// ported from skills/fleet-auditor/scripts/fleet.py (DEFAULT_PRICING, the
// import-time _apply_sonnet_intro_pricing() swap, _load_pricing,
// _bundled_prices, _bundled_long_context_prices, _claude_generation_key,
// _override_key, _pricing_key, calculate_cost, model_is_priced,
// unpriced_summary) and shared.py (normalize_model_name,
// _strip_provider_prefixes). These are the fleet's own cards: hyphenated
// generation keys ("opus-5-5") and a pricing.json override next to fleet.db,
// not measure.py's PRICING_TIERS (col_ctx_price.go).
//
// What this port does not reproduce hands off (pyx.PtQFail) before any write: a
// pricing.json that is not UTF-8 (UnicodeDecodeError escapes the except), a
// user rate that is not a finite number (Python's arithmetic on it raises or
// is not reproduced), model ids whose lowercase this port does not judge.

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// faLongContextThreshold is ANTHROPIC_LONG_CONTEXT_INPUT_THRESHOLD.
const faLongContextThreshold = 100_000

// faCard is one rate card: per-token USD by field ("input", "output",
// "cache_read", "cache_write", "cache_write_1h"). A field may be missing.
type faCard map[string]float64

var faRateFields = []string{"input", "output", "cache_read", "cache_write", "cache_write_1h"}

// faPerM is `x/1e6` evaluated on the float64 value of the literal, as Python
// divides two doubles (not the exact decimal Go would fold for a constant).
func faPerM(x float64) float64 { return float64(x / 1e6) }

func faRates(in, out, cr, cw, cw1h float64) faCard {
	return faCard{"input": faPerM(in), "output": faPerM(out), "cache_read": faPerM(cr),
		"cache_write": faPerM(cw), "cache_write_1h": faPerM(cw1h)}
}

// faDefaultPricing is DEFAULT_PRICING after _apply_sonnet_intro_pricing()
// (the date gate is retired: the sonnet card is always the $2/$10 rate).
func faDefaultPricing() map[string]faCard {
	return map[string]faCard{
		"fable":     faRates(10.0, 50.0, 1.0, 12.5, 20.0),
		"opus":      faRates(5.0, 25.0, 0.5, 6.25, 10.0),
		"fable-5-1": faRates(10.0, 50.0, 0.25, 12.5, 20.0),
		"opus-5-5":  faRates(4.0, 20.0, 0.2, 5.0, 8.0),
		"sonnet":    faRates(2.0, 10.0, 0.2, 2.5, 4.0),
		"haiku":     faRates(1.0, 5.0, 0.1, 1.25, 2.0),
	}
}

// faPricing is _load_pricing()'s result and _pricing_override_keys.
type faPricing struct {
	cards     map[string]faCard
	overrides map[string]bool
	lcPath    string
	lcLoaded  bool
	lc        map[string]faCard
}

// pricing is _load_pricing(), built once per run.
func (e *faEnv) loadPricing() *faPricing {
	if e.prices != nil {
		return e.prices
	}
	path := e.bundledPricesPath()
	p := &faPricing{cards: faDefaultPricing(), overrides: map[string]bool{}, lcPath: path}
	for k, c := range faBundledCards(path, "anthropic") {
		p.cards[k] = c
	}
	override := filepath.Join(e.dbDir, "pricing.json")
	if settings.SsStructExists(override) {
		f := platform.PtQReadJSON(override, false)
		switch f.State {
		case platform.JsonFileBadUTF8:
			pyx.PtQFail("pricing.json that is not UTF-8 (UnicodeDecodeError is not caught)")
		case platform.JsonFileOK:
			if obj, ok := f.V.(pyx.JsonObj); ok {
				for _, kv := range obj {
					rates, ok := kv.V.(pyx.JsonObj)
					if !ok {
						continue
					}
					p.applyOverride(kv.K, rates)
				}
			}
		}
		// Missing (a race), not a regular file, unreadable or not JSON: the
		// except clause swallows it and the bundled cards stay.
	}
	e.prices = p
	return p
}

// bundledPricesPath is _BUNDLED_PRICES_PATH (the token-optimizer skill's
// pricing/prices.json next to the fleet-auditor skill).
func (e *faEnv) bundledPricesPath() string {
	if platform.PtPluginRoot == "" {
		pyx.PtQFail("no plugin root to find pricing/prices.json")
	}
	return filepath.Join(platform.PtPluginRoot, "skills", "token-optimizer", "pricing", "prices.json")
}

// faUserRate is a user rate as calculate_cost multiplies it: a finite number
// (an int within 2**53 keeps its value as a float). Anything else hands off.
func faUserRate(v any) float64 {
	switch v.(type) {
	case json.Number, float64:
	default:
		pyx.PtQFail("pricing.json rate that is not a number")
	}
	n, _ := pyx.PtQNumOf(v)
	f := n.Float()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		pyx.PtQFail("pricing.json rate that is not finite")
	}
	return f
}

// applyOverride is one `for model, rates in user_pricing.items()` step.
func (p *faPricing) applyOverride(rawKey string, rates pyx.JsonObj) {
	user := faCard{}
	for _, f := range faRateFields {
		if v, ok := pyx.JsonObjGet(rates, f); ok {
			user[f] = faUserRate(v)
		}
	}
	model := faOverrideKey(rawKey)
	merged := faCard{}
	for k, v := range p.cards[model] {
		merged[k] = v
	}
	for k, v := range user {
		merged[k] = v
	}
	_, has1h := user["cache_write_1h"]
	_, hasIn := user["input"]
	_, hasCW := user["cache_write"]
	if !has1h && (hasIn || hasCW) {
		if in := merged["input"]; in != 0 {
			merged["cache_write_1h"] = float64(in * 2)
		} else if cw := merged["cache_write"]; cw != 0 {
			merged["cache_write_1h"] = float64(cw * 1.6)
		}
	}
	p.cards[model] = merged
	p.overrides[model] = true
}

// faBundledCards is _bundled_prices() (section "anthropic") and
// _bundled_long_context_prices() (section "anthropic_long_context").
func faBundledCards(path, section string) map[string]faCard {
	out := map[string]faCard{}
	st, err := os.Stat(path)
	if err != nil || st.Size() > 2*1024*1024 {
		return out
	}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return out // OSError, or a UnicodeDecodeError (a ValueError): {}
	}
	doc, err := pyx.JsonLoads(analytics.SsDmnUniversalNewlines(string(raw)))
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("prices.json this port cannot judge")
	}
	root, ok := doc.(pyx.JsonObj)
	if err != nil || !ok || !prices.ColEqualsOne(pyx.PtQGet(root, "schema", nil)) {
		return out
	}
	cards, ok := pyx.PtQGet(root, section, nil).(pyx.JsonObj)
	if !ok {
		return out
	}
	for _, kv := range cards {
		card, ok := kv.V.(pyx.JsonObj)
		if !ok || pyx.ReMatch(prices.ColPriceKeyRe(), kv.K) == nil {
			continue
		}
		rates := faCard{}
		for _, f := range faRateFields {
			v := pyx.PtQGet(card, f, nil)
			if v == nil {
				continue
			}
			bad := true
			var x float64
			switch v.(type) {
			case json.Number, float64:
				x, _ = pyx.FloatAny(v) // an int too large for a float raises in math.isfinite: hands off
				bad = math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || x > 1000
			}
			if bad {
				rates = faCard{}
				break
			}
			rates[f] = float64(x / 1e6)
		}
		in, hasIn := rates["input"]
		if _, hasOut := rates["output"]; !hasIn || !hasOut {
			continue
		}
		if _, has := rates["cache_read"]; !has {
			rates["cache_read"] = float64(in * 0.1)
		}
		if _, has := rates["cache_write"]; !has {
			rates["cache_write"] = float64(in * 1.25)
		}
		if _, has := rates["cache_write_1h"]; !has {
			rates["cache_write_1h"] = float64(in * 2)
		}
		out[strings.ReplaceAll(kv.K, "_", "-")] = rates
	}
	return out
}

// longContext is _bundled_long_context_prices() (re-read per call in Python;
// the file does not change within a run).
func (p *faPricing) longContext() map[string]faCard {
	if !p.lcLoaded {
		p.lc = faBundledCards(p.lcPath, "anthropic_long_context")
		p.lcLoaded = true
	}
	return p.lc
}

// faTokens is TokenBreakdown.
type faTokens struct{ in, out, cr, cw int64 }

func (t faTokens) total() int64 { return t.in + t.out + t.cr + t.cw }

// calculateCost is calculate_cost(tokens, model, cache_write_1h,
// cache_write_5m, per_request).
func (p *faPricing) calculateCost(t faTokens, model string, cw1h, cw5m int64, perRequest bool) float64 {
	rates := p.cards[model]
	if len(rates) == 0 {
		return 0.0
	}
	if perRequest && !p.overrides[model] && t.in+t.cr+t.cw > faLongContextThreshold {
		if lc, ok := p.longContext()[model]; ok {
			rates = lc
		}
	}
	cost := 0.0
	cost += float64(float64(t.in) * rates["input"])
	cost += float64(float64(t.out) * rates["output"])
	cost += float64(float64(t.cr) * rates["cache_read"])
	if cw1h != 0 || cw5m != 0 {
		unsplit := max(0, t.cw-cw1h-cw5m)
		r1h, ok := rates["cache_write_1h"]
		if !ok {
			r1h = rates["cache_write"]
		}
		cost += float64(float64(cw1h) * r1h)
		cost += float64(float64(cw5m+unsplit) * rates["cache_write"])
	} else {
		cost += float64(float64(t.cw) * rates["cache_write"])
	}
	return cost
}

// isPriced is model_is_priced(model).
func (p *faPricing) isPriced(model string) bool {
	_, ok := p.cards[model]
	return ok
}

// ---- model names ---------------------------------------------------------------

var faKnownProviderPrefixes = map[string]bool{
	"anthropic": true, "google": true, "vertex": true, "bedrock": true,
	"openrouter": true, "gateway": true, "litellm": true, "azure": true, "aws": true,
}

// faLower is str.lower() for model ids (maint.MtLower refuses what it cannot judge).
func faLower(s string) string {
	if !utf8.ValidString(s) {
		pyx.PtQFail("model id that is not valid UTF-8")
	}
	return maint.MtLower(s)
}

// faStripProviderPrefixes is shared._strip_provider_prefixes.
func faStripProviderPrefixes(id string) string {
	value := faLower(pyx.StripSpace(id))
	for {
		slash := strings.Index(value, "/")
		colon := strings.Index(value, ":")
		if slash == -1 && colon == -1 {
			return value
		}
		idx, delim := colon, ":"
		if slash != -1 && (colon == -1 || slash < colon) {
			idx, delim = slash, "/"
		}
		prefix, rest := value[:idx], value[idx+1:]
		hasLetter := false
		for i := 0; i < len(rest); i++ {
			if rest[i] >= 'a' && rest[i] <= 'z' {
				hasLetter = true
				break
			}
		}
		if rest == "" || !hasLetter {
			return value
		}
		if delim == "/" || faKnownProviderPrefixes[prefix] {
			value = rest
			continue
		}
		return value
	}
}

// faNormalizeModelName is shared.normalize_model_name: ok=false is None. The
// name can be "" (falsy): callers spell `normalize_model_name(x) or x` with
// faNormOr.
func faNormalizeModelName(id string) (string, bool) {
	if id == "" || strings.HasPrefix(id, "<") {
		return "", false
	}
	s := faStripProviderPrefixes(id)
	var b strings.Builder
	run := false
	for _, r := range s {
		if pyx.IsPySpace(r) || r == '_' {
			if !run {
				b.WriteByte('-')
			}
			run = true
			continue
		}
		run = false
		b.WriteRune(r)
	}
	m := b.String()
	switch {
	case strings.Contains(m, "fable"):
		return "fable", true
	case strings.Contains(m, "opus"):
		return "opus", true
	case strings.Contains(m, "sonnet"):
		return "sonnet", true
	case strings.Contains(m, "haiku"):
		return "haiku", true
	}
	return m, true
}

// faNormOr is `normalize_model_name(id) or id`.
func faNormOr(id string) string {
	if m, ok := faNormalizeModelName(id); ok && m != "" {
		return m
	}
	return id
}

// faGenGroups runs the legacy and generation patterns over the lowered id:
// legacy (major, minor, family) first, then (family, major, minor).
func faGenGroups(m string) (legacy bool, family, major, minor string, found bool) {
	if pyx.UnicodeRisky(m) {
		pyx.PtQFail("model id with characters newer than the Unicode tables")
	}
	if g := pyx.ReSearch(prices.ColLegacyIDRe(), m); g != nil {
		major, _ = pyx.PtQGroup(g, 1)
		minor, _ = pyx.PtQGroup(g, 2)
		family, _ = pyx.PtQGroup(g, 3)
		return true, family, major, minor, true
	}
	if g := pyx.ReSearch(prices.ColGenerationRe(), m); g != nil {
		family, _ = pyx.PtQGroup(g, 1)
		major, _ = pyx.PtQGroup(g, 2)
		minor, _ = pyx.PtQGroup(g, 3)
		return false, family, major, minor, true
	}
	return false, "", "", "", false
}

func faGenKey(family, major, minor string) []string {
	if minor != "" {
		return []string{family + "-" + major + "-" + minor, family + "-" + major}
	}
	return []string{family + "-" + major}
}

// faClaudeGenerationKey is _claude_generation_key(id): "" is None.
func faClaudeGenerationKey(id string) string {
	_, family, major, minor, found := faGenGroups(faLower(id))
	if !found {
		return ""
	}
	return faGenKey(family, major, minor)[0]
}

// faOverrideKey is _override_key(id).
func faOverrideKey(id string) string {
	if k := faClaudeGenerationKey(id); k != "" {
		return k
	}
	if m, ok := faNormalizeModelName(id); ok && m != "" {
		return m
	}
	return faLower(id)
}

// pricingKey is _pricing_key(id).
func (p *faPricing) pricingKey(id string) string {
	legacy, family, major, minor, found := faGenGroups(faLower(id))
	if found && legacy {
		keys := faGenKey(family, major, minor)
		if family == "sonnet" {
			keys = append(keys, "sonnet-legacy")
		}
		for _, k := range keys {
			if _, ok := p.cards[k]; ok {
				return k
			}
		}
		return faNormOr(id)
	}
	if found {
		fams := []string{family}
		if family == "mythos" {
			fams = []string{family, "fable"}
		}
		for _, fam := range fams {
			for _, k := range faGenKey(fam, major, minor) {
				if _, ok := p.cards[k]; ok {
					return k
				}
			}
		}
		if family == "mythos" {
			return "fable"
		}
	}
	return faNormOr(id)
}

// faUnpriced is unpriced_summary(runs): model -> session count, in the order
// the models first appear.
func (e *faEnv) unpricedSummary(runs []*faRun) pyx.JsonObj {
	out := pyx.JsonObj{}
	for _, r := range runs {
		if r.model == "" {
			continue
		}
		if r.cost.Float() == 0 && r.tokens.total() > 0 && !e.loadPricing().isPriced(r.model) {
			out = maint.MtInc(out, r.model, 1)
		}
	}
	return out
}

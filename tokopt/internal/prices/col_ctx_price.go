package prices

// col_ctx_price.go (P2): the rate cards `tokopt compute` prices with, built
// without Python. Ports of measure.py: _FALLBACK_CLAUDE_MODELS /
// _FALLBACK_CLAUDE_MODELS_LC (434-484), PRICING_TIERS (490-512),
// ANTHROPIC_LONG_CONTEXT_INPUT_THRESHOLD (518), _SONNET_INTRO_RATES (531),
// the import-time _apply_sonnet_intro_pricing() / _apply_bundled_prices()
// calls (543, 570-571), _SONNET_LEGACY_RE / _CLAUDE_GENERATION_RE /
// _CLAUDE_LEGACY_ID_RE (1352-1364); pricing.py: _claude_cards (80-83),
// _bundled_prices_path (72-77), _apply_sonnet_intro_pricing (100-121),
// _clean_price_cards (124-148), _apply_bundled_prices (151-188),
// _get_model_cost (6-69), _is_priced_model (261-269); sessions.py:
// _normalize_model_name (1150-1175), _claude_price_key (1178-1214); and
// native_compute._card (76-108) minus its Python-vs-card self-check (the
// card IS the formula here; col_ctx_test.go checks it against hand-computed
// rates instead).

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const colLongContextThreshold = 100_000 // ANTHROPIC_LONG_CONTEXT_INPUT_THRESHOLD

type ColCard = map[string]float64

func colRates(in, out, cr, cw, cw1h float64) ColCard {
	return ColCard{"input": in, "output": out, "cache_read": cr, "cache_write": cw, "cache_write_1h": cw1h}
}

// measure._FALLBACK_CLAUDE_MODELS
var colFallbackClaudeModels = map[string]ColCard{
	"fable":         colRates(10.0, 50.0, 1.0, 12.5, 20.0),
	"fable_5":       colRates(10.0, 50.0, 1.0, 12.5, 20.0),
	"fable_5_1":     colRates(10.0, 50.0, 0.25, 12.5, 20.0),
	"fable_5_2":     colRates(8.0, 40.0, 0.2, 10.0, 16.0),
	"mythos_5":      colRates(10.0, 50.0, 1.0, 12.5, 20.0),
	"mythos_5_1":    colRates(10.0, 50.0, 0.25, 12.5, 20.0),
	"opus_5_5":      colRates(4.0, 20.0, 0.2, 5.0, 8.0),
	"opus":          colRates(5.0, 25.0, 0.5, 6.25, 10.0),
	"opus_3":        colRates(15.0, 75.0, 1.5, 18.75, 30.0),
	"opus_4":        colRates(15.0, 75.0, 1.5, 18.75, 30.0),
	"opus_4_1":      colRates(15.0, 75.0, 1.5, 18.75, 30.0),
	"opus_4_5":      colRates(5.0, 25.0, 0.5, 6.25, 10.0),
	"opus_4_6":      colRates(5.0, 25.0, 0.5, 6.25, 10.0),
	"opus_4_7":      colRates(5.0, 25.0, 0.5, 6.25, 10.0),
	"opus_4_8":      colRates(5.0, 25.0, 0.5, 6.25, 10.0),
	"opus_5":        colRates(5.0, 25.0, 0.5, 6.25, 10.0),
	"sonnet":        colRates(2.0, 10.0, 0.2, 2.5, 4.0),
	"sonnet_4":      colRates(3.0, 15.0, 0.3, 3.75, 6.0),
	"sonnet_4_5":    colRates(3.0, 15.0, 0.3, 3.75, 6.0),
	"sonnet_4_6":    colRates(3.0, 15.0, 0.3, 3.75, 6.0),
	"sonnet_5":      colRates(2.0, 10.0, 0.2, 2.5, 4.0),
	"sonnet_5_5":    colRates(2.0, 10.0, 0.1, 2.5, 4.0),
	"sonnet_legacy": colRates(3.0, 15.0, 0.3, 3.75, 6.0),
	"haiku":         colRates(1.0, 5.0, 0.1, 1.25, 2.0),
	"haiku_3":       colRates(0.25, 1.25, 0.03, 0.3, 0.5),
	"haiku_3_5":     colRates(0.8, 4.0, 0.08, 1.0, 1.6),
	"haiku_4_5":     colRates(1.0, 5.0, 0.1, 1.25, 2.0),
	"haiku_5_5":     colRates(0.1, 0.5, 0.01, 0.125, 0.2),
}

// measure._FALLBACK_CLAUDE_MODELS_LC
var colFallbackClaudeModelsLC = map[string]ColCard{
	"haiku_5_5": colRates(0.5, 2.5, 0.05, 0.625, 1.0),
}

// measure._SONNET_INTRO_RATES
var colSonnetIntroRates = colRates(2.0, 10.0, 0.2, 2.5, 4.0)

var colPricingTierNames = []string{"anthropic", "vertex-global", "vertex-regional", "bedrock"}

// ColTier is one PRICING_TIERS entry (claude_models, claude_models_lc).
type ColTier struct {
	Models, Lc map[string]ColCard `json:"-"`
}

// ColPrices is PRICING_TIERS as measure.py leaves it after import.
type ColPrices map[string]*ColTier

func colTierMult(tier string) float64 {
	if tier == "vertex-regional" {
		return 1.1
	}
	return 1.0
}

// colRound6 is round(v * mult, 6).
func colRound6(v float64) float64 { return pyx.RoundN(pyx.Fl(v), 6).Float() }

// colClaudeCards is pricing._claude_cards(table, mult).
func colClaudeCards(table map[string]ColCard, mult float64) map[string]ColCard {
	out := make(map[string]ColCard, len(table))
	for k, card := range table {
		c := make(ColCard, len(card))
		for f, v := range card {
			c[f] = colRound6(float64(v * mult))
		}
		out[k] = c
	}
	return out
}

// ColLoadPrices builds PRICING_TIERS: the literals, the Sonnet card swap,
// then pricing/prices.json unless TOKEN_OPTIMIZER_PRICING_AS_OF is set.
func ColLoadPrices(e *store.ColEnv) ColPrices {
	p := ColPrices{}
	for _, t := range colPricingTierNames {
		m := colTierMult(t)
		p[t] = &ColTier{Models: colClaudeCards(colFallbackClaudeModels, m), Lc: colClaudeCards(colFallbackClaudeModelsLC, m)}
	}
	intro := make(ColCard, len(colSonnetIntroRates))
	for f, v := range colSonnetIntroRates {
		intro[f] = v
	}
	p["anthropic"].Models["sonnet"] = intro
	if v, _ := e.LookupEnv("TOKEN_OPTIMIZER_PRICING_AS_OF"); v == "" {
		colApplyBundledPrices(e, p)
	}
	return p
}

const colPricesFileMax = 2 * 1024 * 1024

var ColPriceKeyRe = pyx.LazyPy(`^[a-z0-9][a-z0-9._-]{0,63}$`, 0)

// colApplyBundledPrices is _apply_bundled_prices() over p.
func colApplyBundledPrices(e *store.ColEnv, p ColPrices) {
	var path string
	if ov, _ := e.LookupEnv("TOKEN_OPTIMIZER_PRICES_FILE"); pyx.StripSpace(ov) != "" {
		path = pyx.StripSpace(ov)
		if strings.HasPrefix(path, "~") {
			p, ok := platform.ExpandUserEnv(path, e.LookupEnv)
			if !ok {
				store.ColFail("prices_file_override_expanduser") // RuntimeError, uncaught in Python
			}
			path = p
		}
	} else {
		if platform.PluginRoot == "" {
			store.ColFail("prices_no_plugin_root") // Path(measure.__file__) is not known here
		}
		path = filepath.Join(platform.PluginRoot, "skills", "token-optimizer", "pricing", "prices.json")
	}
	if v, _ := e.LookupEnv("TOKEN_OPTIMIZER_BUNDLED_PRICES"); pyx.StripSpace(v) == "0" {
		return
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() > colPricesFileMax {
		return // OSError / ValueError: the literals stay
	}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return // OSError / UnicodeDecodeError (a ValueError)
	}
	// read_text turns "\r\n" and "\r" into "\n": only JSON whitespace or
	// invalid control characters inside strings either way.
	doc, err := pyx.Loads(string(raw))
	if err == pyx.ErrPyJSONUnsure {
		store.ColFail("prices_json_unsure")
	}
	root, ok := doc.(pyx.Dict)
	if err != nil || !ok || !ColEqualsOne(pyx.DictGetOr(root, "schema", nil)) {
		return
	}
	defaults := func(cards map[string]ColCard) {
		for _, c := range cards {
			if _, has := c["cache_read"]; !has {
				c["cache_read"] = colRound6(float64(c["input"] * 0.1))
			}
			if _, has := c["cache_write"]; !has {
				c["cache_write"] = colRound6(float64(c["input"] * 1.25))
			}
			if _, has := c["cache_write_1h"]; !has {
				c["cache_write_1h"] = colRound6(float64(c["input"] * 2))
			}
		}
	}
	claude := colCleanPriceCards(pyx.DictGetOr(root, "anthropic", nil))
	defaults(claude)
	claudeLC := colCleanPriceCards(pyx.DictGetOr(root, "anthropic_long_context", nil))
	defaults(claudeLC)
	for _, t := range colPricingTierNames {
		tier, m := p[t], colTierMult(t)
		for k, c := range colClaudeCards(claude, m) {
			tier.Models[k] = c
		}
		for k, c := range colClaudeCards(claudeLC, m) {
			tier.Lc[k] = c
		}
	}
}

// ColEqualsOne is `v == 1` for a decoded JSON value (True and 1.0 included).
func ColEqualsOne(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case json.Number, float64:
		f, st := pyx.FloatAny(x)
		return st == pyx.FloatOK && f == 1
	}
	return false
}

// colCleanPriceCards is _clean_price_cards(section).
func colCleanPriceCards(section any) map[string]ColCard {
	out := map[string]ColCard{}
	sec, ok := section.(pyx.Dict)
	if !ok {
		return out
	}
	for _, kv := range sec {
		card, ok := kv.V.(pyx.Dict)
		if !ok || pyx.ReMatch(ColPriceKeyRe(), kv.K) == nil {
			continue
		}
		clean := ColCard{}
		bad := false
		for _, f := range []string{"input", "output", "cache_read", "cache_write", "cache_write_1h"} {
			v := pyx.DictGetOr(card, f, nil)
			if v == nil {
				continue
			}
			var x float64
			switch n := v.(type) {
			case json.Number, float64:
				x, _ = pyx.FloatAny(n) // a huge int raises OverflowError at import: hands off
			default: // bool, str, containers
				bad = true
			}
			if bad || math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || x > 1000 {
				bad = true
				break
			}
			clean[f] = x
		}
		if bad || len(clean) == 0 {
			continue
		}
		_, in := clean["input"]
		_, outp := clean["output"]
		if in && outp {
			out[kv.K] = clean
		}
	}
	return out
}

// ---- model keys ------------------------------------------------------------------

// ColPyLower is str.lower() for the substring and regex tests of the model
// helpers and the lean-receiver keys: pyx.Lower (pyre.go), the full mapping
// (U+0130 to "i" + U+0307, U+212A to ASCII "k", final sigma). Text that is
// not valid UTF-8 keeps its bytes: only ASCII letters change there, and the
// two characters that lower to ASCII still hand off.
func ColPyLower(s string) string {
	if utf8.ValidString(s) {
		return pyx.Lower(s)
	}
	if strings.ContainsRune(s, 0x130) || strings.ContainsRune(s, 0x212A) {
		store.ColFail("model_id_special_lowercase")
	}
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

var (
	colSonnetLegacyRe = pyx.LazyPy(`(?:^|[^0-9])(?:4[-._]?6|4[-._]?5|4[-._]?0|4|3[-._]?7|3[-._]?5|3)(?:[^0-9]|$)`, 0)
	ColGenerationRe   = pyx.LazyPy(`(fable|mythos|opus|sonnet|haiku)[-._]?(\d+)(?:[-._](\d{1,2}))?(?![0-9])`, 0)
	ColLegacyIDRe     = pyx.LazyPy(`claude-(\d)(?:[-.](\d))?-(opus|sonnet|haiku)(?![a-z])`, 0)
)

// ColNormalizeModelName is _normalize_model_name(id); ok=false is None.
func ColNormalizeModelName(id string) (string, bool) {
	if id == "" || strings.HasPrefix(id, "<") {
		return "", false
	}
	m := ColPyLower(id)
	switch {
	case strings.Contains(m, "fable"):
		return "fable", true
	case strings.Contains(m, "opus"):
		return "opus", true
	case strings.Contains(m, "sonnet"):
		if pyx.ReSearch(colSonnetLegacyRe(), m) != nil {
			return "sonnet_legacy", true
		}
		return "sonnet", true
	case strings.Contains(m, "haiku"):
		return "haiku", true
	}
	return id, true
}

// GenerationKey picks the card of a model generation: its own card, else the
// newest known earlier release of the same major version, else the bare major
// card. A point release usually keeps the price of the one before it (Opus 5.6
// costs what 5.5 does, not what 5 does), so this is the best estimate until the
// price table names the new model. A Mythos model without a card uses the Fable
// one of its release. sep joins the key parts ("_", or "-" for the fleet cards).
func GenerationKey(has func(string) bool, family, major, minor, sep string) (string, bool) {
	bases := []string{family + sep + major}
	if family == "mythos" {
		bases = append(bases, "fable"+sep+major)
	}
	n, _ := strconv.Atoi(minor) // the id patterns allow two digits at most
	for ; n > 0; n-- {
		for _, base := range bases {
			if k := base + sep + strconv.Itoa(n); has(k) {
				return k, true
			}
		}
	}
	for _, base := range bases {
		if has(base) {
			return base, true
		}
	}
	return "", false
}

// ColClaudePriceKey is _claude_price_key(model, claude_models), with
// GenerationKey for a release the cards do not name yet; ok=false is None.
func ColClaudePriceKey(model string, cards map[string]ColCard) (string, bool) {
	if model == "" {
		return "", false
	}
	has := func(k string) bool { _, ok := cards[k]; return ok }
	lower := ColPyLower(model)
	if m := pyx.ReSearch(ColLegacyIDRe(), lower); m != nil {
		major, _ := pyx.ModelGroup(m, 1)
		minor, _ := pyx.ModelGroup(m, 2)
		family, _ := pyx.ModelGroup(m, 3)
		if k, ok := GenerationKey(has, family, major, minor, "_"); ok {
			return k, true
		}
		return ColNormalizeModelName(model)
	}
	if m := pyx.ReSearch(ColGenerationRe(), lower); m != nil {
		family, _ := pyx.ModelGroup(m, 1)
		major, _ := pyx.ModelGroup(m, 2)
		minor, _ := pyx.ModelGroup(m, 3)
		if k, ok := GenerationKey(has, family, major, minor, "_"); ok {
			return k, true
		}
		if family == "mythos" && has("fable") {
			return "fable", true
		}
	} else if strings.Contains(lower, "mythos") && has("fable") {
		return "fable", true
	}
	return ColNormalizeModelName(model)
}

// ---- cards -------------------------------------------------------------------------

func colCopyCard(c ColCard) ColCard {
	out := make(ColCard, len(c))
	for k, v := range c {
		out[k] = v
	}
	return out
}

// tier is PRICING_TIERS.get(tier, PRICING_TIERS["anthropic"]).
func (p ColPrices) Tier(name string) *ColTier {
	if t, ok := p[name]; ok {
		return t
	}
	return p["anthropic"]
}

// colPriceCard is native_compute._card(f, model, tier): the card
// _get_model_cost uses for `model`, plus _is_priced_model.
func (p ColPrices) Card(model, tier string) *transcript.PriceCard {
	td, anth := p.Tier(tier), p["anthropic"]
	norm, ok := "", false
	if model != "" {
		norm, ok = ColClaudePriceKey(model, td.Models)
	}
	var rates ColCard
	var lcModels map[string]ColCard
	if r, in := td.Models[norm]; ok && norm != "" && in {
		rates, lcModels = r, td.Lc
	} else {
		rates, lcModels = anth.Models[norm], anth.Lc // .get(normalized or "", None)
	}
	_, priced := td.Models[norm]
	priced = priced && ok && norm != ""
	if rates == nil {
		return &transcript.PriceCard{Kind: "none", Priced: priced}
	}
	c := &transcript.PriceCard{Kind: "claude", Priced: priced, Rates: colCopyCard(rates), LCThreshold: colLongContextThreshold}
	if lc, in := lcModels[norm]; ok && in {
		c.LC = colCopyCard(lc)
	}
	return c
}

package main

// col_ctx_price.go (P2): the rate cards `toidx compute` prices with, built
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
	"strings"
	"unicode/utf8"
)

const colLongContextThreshold = 100_000 // ANTHROPIC_LONG_CONTEXT_INPUT_THRESHOLD

type colCard = map[string]float64

func colRates(in, out, cr, cw, cw1h float64) colCard {
	return colCard{"input": in, "output": out, "cache_read": cr, "cache_write": cw, "cache_write_1h": cw1h}
}

// measure._FALLBACK_CLAUDE_MODELS
var colFallbackClaudeModels = map[string]colCard{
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
var colFallbackClaudeModelsLC = map[string]colCard{
	"haiku_5_5": colRates(0.5, 2.5, 0.05, 0.625, 1.0),
}

// measure._SONNET_INTRO_RATES
var colSonnetIntroRates = colRates(2.0, 10.0, 0.2, 2.5, 4.0)

var colPricingTierNames = []string{"anthropic", "vertex-global", "vertex-regional", "bedrock"}

// colTier is one PRICING_TIERS entry (claude_models, claude_models_lc).
type colTier struct{ models, lc map[string]colCard }

// colPrices is PRICING_TIERS as measure.py leaves it after import.
type colPrices map[string]*colTier

func colTierMult(tier string) float64 {
	if tier == "vertex-regional" {
		return 1.1
	}
	return 1.0
}

// colRound6 is round(v * mult, 6).
func colRound6(v float64) float64 { return pyRoundN(pyFl(v), 6).float() }

// colClaudeCards is pricing._claude_cards(table, mult).
func colClaudeCards(table map[string]colCard, mult float64) map[string]colCard {
	out := make(map[string]colCard, len(table))
	for k, card := range table {
		c := make(colCard, len(card))
		for f, v := range card {
			c[f] = colRound6(float64(v * mult))
		}
		out[k] = c
	}
	return out
}

// colLoadPrices builds PRICING_TIERS: the literals, the Sonnet card swap,
// then pricing/prices.json unless TOKEN_OPTIMIZER_PRICING_AS_OF is set.
func colLoadPrices(e *colEnv) colPrices {
	p := colPrices{}
	for _, t := range colPricingTierNames {
		m := colTierMult(t)
		p[t] = &colTier{models: colClaudeCards(colFallbackClaudeModels, m), lc: colClaudeCards(colFallbackClaudeModelsLC, m)}
	}
	intro := make(colCard, len(colSonnetIntroRates))
	for f, v := range colSonnetIntroRates {
		intro[f] = v
	}
	p["anthropic"].models["sonnet"] = intro
	if v, _ := e.getenv("TOKEN_OPTIMIZER_PRICING_AS_OF"); v == "" {
		colApplyBundledPrices(e, p)
	}
	return p
}

const colPricesFileMax = 2 * 1024 * 1024

var colPriceKeyRe = lazyPy(`^[a-z0-9][a-z0-9._-]{0,63}$`, 0)

// colApplyBundledPrices is _apply_bundled_prices() over p.
func colApplyBundledPrices(e *colEnv, p colPrices) {
	var path string
	if ov, _ := e.getenv("TOKEN_OPTIMIZER_PRICES_FILE"); pyStrip(ov) != "" {
		path = pyStrip(ov)
		if strings.HasPrefix(path, "~") {
			p, ok := colPathExpandUser(e, path)
			if !ok {
				colFail("prices_file_override_expanduser") // RuntimeError, uncaught in Python
			}
			path = p
		}
	} else {
		if ptPluginRoot == "" {
			colFail("prices_no_plugin_root") // Path(measure.__file__) is not known here
		}
		path = filepath.Join(ptPluginRoot, "skills", "token-optimizer", "pricing", "prices.json")
	}
	if v, _ := e.getenv("TOKEN_OPTIMIZER_BUNDLED_PRICES"); pyStrip(v) == "0" {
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
	doc, err := pyJSONLoads(string(raw))
	if err == errPyJSONUnsure {
		colFail("prices_json_unsure")
	}
	root, ok := doc.(pyObj)
	if err != nil || !ok || !colEqualsOne(ptQGet(root, "schema", nil)) {
		return
	}
	defaults := func(cards map[string]colCard) {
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
	claude := colCleanPriceCards(ptQGet(root, "anthropic", nil))
	defaults(claude)
	claudeLC := colCleanPriceCards(ptQGet(root, "anthropic_long_context", nil))
	defaults(claudeLC)
	for _, t := range colPricingTierNames {
		tier, m := p[t], colTierMult(t)
		for k, c := range colClaudeCards(claude, m) {
			tier.models[k] = c
		}
		for k, c := range colClaudeCards(claudeLC, m) {
			tier.lc[k] = c
		}
	}
}

// colPathExpandUser is Path(p).expanduser() on Windows for p starting with
// "~": ntpath.expanduser (Python 3.8+) of the first part, the rest kept.
// ok=false where pathlib raises RuntimeError (no home directory can be
// determined: no USERPROFILE or HOMEPATH, an unguessable "~user", a result
// still starting with "~"), and for the rare home values whose ntpath.join or
// split this does not follow (UNC homes, a HOMEDRIVE that is not "X:").
func colPathExpandUser(e *colEnv, p string) (string, bool) {
	isSep := func(c byte) bool { return c == '\\' || c == '/' }
	i := 1
	for i < len(p) && !isSep(p[i]) {
		i++
	}
	home, ok := e.getenv("USERPROFILE")
	if !ok {
		hp, ok := e.getenv("HOMEPATH")
		if !ok {
			return "", false
		}
		drive, _ := e.getenv("HOMEDRIVE")
		switch {
		case len(hp) >= 2 && hp[1] == ':' || drive == "":
			home = hp // ntpath.join keeps the second path's own drive
		case len(drive) == 2 && drive[1] == ':' && !isSep(drive[0]):
			home = drive + hp
		default:
			return "", false
		}
	}
	if i != 1 { // ~user
		target := p[1:i]
		if cur, ok := e.getenv("USERNAME"); !ok || target != cur {
			// Guess the profile directory next to the current user's.
			if !ok || strings.ContainsRune(target, ':') || len(home) >= 2 && isSep(home[0]) && isSep(home[1]) {
				return "", false
			}
			pre := ""
			if len(home) >= 2 && home[1] == ':' {
				pre = home[:2]
			}
			if len(pre) < len(home) && isSep(home[len(pre)]) {
				pre = home[:len(pre)+1]
			}
			rest := home[len(pre):]
			k := len(rest)
			for k > 0 && !isSep(rest[k-1]) {
				k--
			}
			if cur != rest[k:] {
				return "", false
			}
			head := strings.TrimRight(rest[:k], `\/`)
			if head == "" {
				head = rest[:k]
			}
			if head != "" && !isSep(head[len(head)-1]) {
				head += `\`
			}
			home = pre + head + target
		}
	}
	if strings.HasPrefix(home, "~") {
		return "", false
	}
	return home + p[i:], true
}

// colEqualsOne is `v == 1` for a decoded JSON value (True and 1.0 included).
func colEqualsOne(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case json.Number, float64:
		f, st := pyFloatAny(x)
		return st == pyFloatOK && f == 1
	}
	return false
}

// colCleanPriceCards is _clean_price_cards(section).
func colCleanPriceCards(section any) map[string]colCard {
	out := map[string]colCard{}
	sec, ok := section.(pyObj)
	if !ok {
		return out
	}
	for _, kv := range sec {
		card, ok := kv.v.(pyObj)
		if !ok || pyMatch(colPriceKeyRe(), kv.k) == nil {
			continue
		}
		clean := colCard{}
		bad := false
		for _, f := range []string{"input", "output", "cache_read", "cache_write", "cache_write_1h"} {
			v := ptQGet(card, f, nil)
			if v == nil {
				continue
			}
			var x float64
			switch n := v.(type) {
			case json.Number, float64:
				x, _ = pyFloatAny(n) // a huge int raises OverflowError at import: hands off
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
			out[kv.k] = clean
		}
	}
	return out
}

// ---- model keys ------------------------------------------------------------------

// colPyLower is str.lower() for the substring and regex tests of the model
// helpers and the lean-receiver keys: pyLower (pyre.go), the full mapping
// (U+0130 to "i" + U+0307, U+212A to ASCII "k", final sigma). Text that is
// not valid UTF-8 keeps its bytes: only ASCII letters change there, and the
// two characters that lower to ASCII still hand off.
func colPyLower(s string) string {
	if utf8.ValidString(s) {
		return pyLower(s)
	}
	if strings.ContainsRune(s, 0x130) || strings.ContainsRune(s, 0x212A) {
		colFail("model_id_special_lowercase")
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
	colSonnetLegacyRe = lazyPy(`(?:^|[^0-9])(?:4[-._]?6|4[-._]?5|4[-._]?0|4|3[-._]?7|3[-._]?5|3)(?:[^0-9]|$)`, 0)
	colGenerationRe   = lazyPy(`(fable|mythos|opus|sonnet|haiku)[-._]?(\d+)(?:[-._](\d{1,2}))?(?![0-9])`, 0)
	colLegacyIDRe     = lazyPy(`claude-(\d)(?:[-.](\d))?-(opus|sonnet|haiku)(?![a-z])`, 0)
)

// colNormalizeModelName is _normalize_model_name(id); ok=false is None.
func colNormalizeModelName(id string) (string, bool) {
	if id == "" || strings.HasPrefix(id, "<") {
		return "", false
	}
	m := colPyLower(id)
	switch {
	case strings.Contains(m, "fable"):
		return "fable", true
	case strings.Contains(m, "opus"):
		return "opus", true
	case strings.Contains(m, "sonnet"):
		if pySearch(colSonnetLegacyRe(), m) != nil {
			return "sonnet_legacy", true
		}
		return "sonnet", true
	case strings.Contains(m, "haiku"):
		return "haiku", true
	}
	return id, true
}

// colClaudePriceKey is _claude_price_key(model, claude_models); ok=false is None.
func colClaudePriceKey(model string, cards map[string]colCard) (string, bool) {
	if model == "" {
		return "", false
	}
	has := func(k string) bool { _, ok := cards[k]; return ok }
	lower := colPyLower(model)
	if m := pySearch(colLegacyIDRe(), lower); m != nil {
		major, _ := ptQGroup(m, 1)
		minor, hasMinor := ptQGroup(m, 2)
		family, _ := ptQGroup(m, 3)
		keys := []string{family + "_" + major}
		if hasMinor && minor != "" {
			keys = []string{family + "_" + major + "_" + minor, family + "_" + major}
		}
		for _, k := range keys {
			if has(k) {
				return k, true
			}
		}
		return colNormalizeModelName(model)
	}
	if m := pySearch(colGenerationRe(), lower); m != nil {
		family, _ := ptQGroup(m, 1)
		major, _ := ptQGroup(m, 2)
		minor, hasMinor := ptQGroup(m, 3)
		families := []string{family}
		if family == "mythos" {
			families = []string{"mythos", "fable"}
		}
		for _, fam := range families {
			keys := []string{fam + "_" + major}
			if hasMinor && minor != "" {
				keys = []string{fam + "_" + major + "_" + minor, fam + "_" + major}
			}
			for _, k := range keys {
				if has(k) {
					return k, true
				}
			}
		}
		if family == "mythos" && has("fable") {
			return "fable", true
		}
	} else if strings.Contains(lower, "mythos") && has("fable") {
		return "fable", true
	}
	return colNormalizeModelName(model)
}

// ---- cards -------------------------------------------------------------------------

func colCopyCard(c colCard) colCard {
	out := make(colCard, len(c))
	for k, v := range c {
		out[k] = v
	}
	return out
}

// tier is PRICING_TIERS.get(tier, PRICING_TIERS["anthropic"]).
func (p colPrices) tier(name string) *colTier {
	if t, ok := p[name]; ok {
		return t
	}
	return p["anthropic"]
}

// colPriceCard is native_compute._card(f, model, tier): the card
// _get_model_cost uses for `model`, plus _is_priced_model.
func (p colPrices) card(model, tier string) *priceCard {
	td, anth := p.tier(tier), p["anthropic"]
	norm, ok := "", false
	if model != "" {
		norm, ok = colClaudePriceKey(model, td.models)
	}
	var rates colCard
	var lcModels map[string]colCard
	if r, in := td.models[norm]; ok && norm != "" && in {
		rates, lcModels = r, td.lc
	} else {
		rates, lcModels = anth.models[norm], anth.lc // .get(normalized or "", None)
	}
	_, priced := td.models[norm]
	priced = priced && ok && norm != ""
	if rates == nil {
		return &priceCard{Kind: "none", Priced: priced}
	}
	c := &priceCard{Kind: "claude", Priced: priced, Rates: colCopyCard(rates), LCThreshold: colLongContextThreshold}
	if lc, in := lcModels[norm]; ok && in {
		c.LC = colCopyCard(lc)
	}
	return c
}

// colGetModelCost is _get_model_cost(model, inp, out, cr, cc, tier,
// cache_create_1h, cache_create_5m, per_request) on the cards of the current
// collect (nil split pointers are Python's None).
func colGetModelCost(e *colEnv, model string, inp, out, cr, cc int64, cc1h, cc5m *int64, perRequest bool) (cost float64) {
	st := colCtxFor(e)
	card := st.prices().card(model, st.tier)
	split := cc1h != nil && cc5m != nil
	b := buckets{inp: inp, out: out, cr: cr, cc: cc}
	if split {
		b.cc1h, b.cc5m = *cc1h, *cc5m
	}
	defer colRecoverFB()
	return modelCost(card, b, perRequest, split)
}

// colIsPricedModel is _is_priced_model(model, tier=current tier).
func colIsPricedModel(e *colEnv, model string) bool {
	st := colCtxFor(e)
	return st.prices().card(model, st.tier).Priced
}

// colRecoverFB turns a parser fallback panic (fb) outside computeOne into a hand-off.
func colRecoverFB() {
	if r := recover(); r != nil {
		if fe, ok := r.(fallbackErr); ok {
			colFail("pricing_" + colReasonSlug(fe.reason))
		}
		panic(r)
	}
}

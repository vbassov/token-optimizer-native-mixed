package dbcore

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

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

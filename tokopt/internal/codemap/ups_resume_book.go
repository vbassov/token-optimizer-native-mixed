package codemap

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// dbcore.UpsPriceTables is the cards of a tier as measure.py leaves them after
// import: the built-in literals, then pricing/prices.json (or its override).
func PtQEnvUpsPriceTables(e *platform.Env, tier string) dbcore.UpsPriceTables {
	prices := prices.ColLoadPrices(&store.ColEnv{Env: e})
	t := prices[tier]
	if t == nil {
		t = prices["anthropic"]
	}
	return dbcore.UpsPriceTables{Models: t.Models, Lc: t.Lc}
}

var (
	upsLegacyIDRe   = pyx.LazyPy(`claude-(\d)(?:[-.](\d))?-(opus|sonnet|haiku)(?![a-z])`, 0)
	upsGenerationRe = pyx.LazyPy(`(fable|mythos|opus|sonnet|haiku)[-._]?(\d+)(?:[-._](\d{1,2}))?(?![0-9])`, 0)
)

// UpsClaudePriceKey is sessions._claude_price_key(model_id, claude_models) ("" for None).
func UpsClaudePriceKey(model string, models map[string]map[string]float64) string {
	if model == "" {
		return ""
	}
	has := func(k string) bool { _, ok := models[k]; return ok }
	lower := pyx.PtQLower(model)
	if m := pyx.ReSearch(upsLegacyIDRe(), lower); m != nil {
		major, _ := pyx.ModelGroup(m, 1)
		minor, _ := pyx.ModelGroup(m, 2)
		family, _ := pyx.ModelGroup(m, 3)
		if k, ok := prices.GenerationKey(has, family, major, minor, "_"); ok {
			return k
		}
		return quality.PtQNormalizeModelName(model)
	}
	if m := pyx.ReSearch(upsGenerationRe(), lower); m != nil {
		family, _ := pyx.ModelGroup(m, 1)
		major, _ := pyx.ModelGroup(m, 2)
		minor, _ := pyx.ModelGroup(m, 3)
		if k, ok := prices.GenerationKey(has, family, major, minor, "_"); ok {
			return k
		}
		if family == "mythos" && has("fable") {
			return "fable"
		}
	} else if strings.Contains(lower, "mythos") && has("fable") {
		return "fable"
	}
	return quality.PtQNormalizeModelName(model)
}

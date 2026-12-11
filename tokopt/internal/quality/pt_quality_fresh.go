package quality

// pt_quality_fresh.go: _maybe_fresh_session_nudge's message (quality_archive.py
// 4580-4727): the tokens a fresh session reclaims and the per-turn dollar
// estimate with its break-even. The rate card is the collector's price table
// (prices.ColLoadPrices: measure.py's literals with pricing/prices.json over them).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ptQFreshLeanBlockTokens  = 1000    // measure._FRESH_NUDGE_LEAN_BLOCK_TOKENS
	PtQCheckpointRecoveryCap = 200_000 // measure._CHECKPOINT_RECOVERY_TOKEN_CAP
)

// ptQRate is the three rates the economics read (USD per million tokens).
type ptQRate struct{ In, cacheRead, cacheWrite float64 }

// PricingTier is _load_pricing_tier(): config.json's pricing_tier when it
// names a known tier, else "anthropic".
//
// The dashboard asks once per priced session and turn, so the answer is kept
// per config file while its path, size and modification time are unchanged. A
// file modified in the last two seconds is always read again (a same-size
// rewrite within one timestamp tick would look unchanged), as is any file that
// cannot be statted for another reason than its absence. A missing file (the
// usual case) is cached too, under its own signature. So a change made while
// a long-running process lives, creating the file included, is seen at once.
func PricingTier(e *platform.Env) string {
	path := ConfigPath(e)
	st, err := os.Stat(path)
	var sig ptTierSig
	cacheable := false
	switch {
	case err == nil:
		cacheable = st.Mode().IsRegular() && time.Since(st.ModTime()) > 2*time.Second
		sig = ptTierSig{path: path, size: st.Size(), mtime: st.ModTime().UnixNano()}
	case errors.Is(err, fs.ErrNotExist):
		cacheable = true
		sig = ptTierSig{path: path, absent: true}
	}
	if cacheable {
		ptTierCache.Lock()
		hit := ptTierCache.have && ptTierCache.sig == sig
		tier := ptTierCache.tier
		ptTierCache.Unlock()
		if hit {
			return tier
		}
	}
	tier := pricingTierFromConfig(e)
	if cacheable {
		ptTierCache.Lock()
		ptTierCache.sig, ptTierCache.tier, ptTierCache.have = sig, tier, true
		ptTierCache.Unlock()
	}
	return tier
}

type ptTierSig struct {
	path        string
	size, mtime int64
	absent      bool
}

var ptTierCache struct {
	sync.Mutex
	sig  ptTierSig
	tier string
	have bool
}

func pricingTierFromConfig(e *platform.Env) string {
	if v, ok := pyx.PtQGet(readConfig(e), "pricing_tier", nil).(string); ok {
		switch v {
		case "anthropic", "vertex-global", "vertex-regional", "bedrock":
			return v
		}
	}
	return "anthropic"
}

// transcript.PriceCard is PRICING_TIERS[tier]["claude_models"].get(model, ...get("sonnet", {}))
// reduced to in / cache_read / cache_write.
func PtQEnvPriceCard(e *platform.Env, model, tier string) (rate ptQRate) {
	defer store.ColAsSkip("price table: ")
	prices := prices.ColLoadPrices(&store.ColEnv{Env: e}) // literals, prices.json and the TOKEN_OPTIMIZER_* overrides
	t := prices[tier]
	if t == nil {
		t = prices["anthropic"]
	}
	card, ok := t.Models[model]
	if !ok {
		card = t.Models["sonnet"]
	}
	in := card["input"]
	cr, cw := in, in
	if v := card["cache_read"]; v != 0 {
		cr = v
	}
	if v := card["cache_write"]; v != 0 {
		cw = v
	}
	return ptQRate{In: in, cacheRead: cr, cacheWrite: cw}
}

// freshSavingsEstimate is _fresh_session_savings_estimate(fill_pct, window).
func freshSavingsEstimate(e *platform.Env, fill, window any) int64 {
	var w int64
	switch x := window.(type) {
	case nil:
	case bool:
		if x {
			w = 1
		}
	case int64:
		w = x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			pyx.PtQFail("model_context_window not finite")
		}
		w = int64(x)
	default:
		pyx.PtQFail("model_context_window of an unusual type")
	}
	if w <= 0 {
		w, _ = DetectContextWindow(e)
	}
	pct := 0.0
	if pyx.PtQTruthy(fill) {
		f, st := pyx.FloatAny(fill)
		if st != pyx.FloatOK {
			pyx.PtQFail("fill_pct is not a number")
		}
		pct = f
	}
	cur := int64(math.Max(0.0, math.Min(100.0, pct)) / 100.0 * float64(w))
	return max(0, cur-ptQFreshLeanBlockTokens)
}

// checkpointRestoreRecoveryTokens is continuity._checkpoint_restore_recovery_tokens.
// It reads the session store's repeatedly-read files; a store that does not
// exist yet or that cannot be read counts as no such files.
func checkpointRestoreRecoveryTokens(e *platform.Env, sid string, floor int64) int64 {
	floor = max(0, floor)
	if sid == "" || !store.PtSessionIDOK(sid) {
		return floor
	}
	trends, ok := e.TrendsDB() // TRENDS_DB lives in SNAPSHOT_DIR, where the session stores are
	if !ok {
		return floor
	}
	db, ok := platform.SqlConnectRO(filepath.Join(filepath.Dir(trends), "session-store", sid+".db"), time.Second)
	if !ok {
		return floor
	}
	defer db.Close()
	rows, err := db.Query("SELECT COALESCE(tokens_est, 0) FROM file_reads WHERE read_count >= 2 ORDER BY last_access DESC LIMIT 25")
	if err != nil {
		return floor
	}
	var active int64
	for _, r := range rows {
		if v, isInt := r[0].(int64); isInt {
			active += v
		}
	}
	return min(PtQCheckpointRecoveryCap, max(floor, active))
}

// freshTurnEconomics is _fresh_session_turn_economics: dollars saved per turn
// and the turns that repay the one-time cost (0 = None).
func freshTurnEconomics(e *platform.Env, saved int64, sid string) (perTurn float64, breakeven int64) {
	rate := PtQEnvPriceCard(e, ResolveSessionModel(e, sid), PricingTier(e))
	rebuild := checkpointRestoreRecoveryTokens(e, sid, ptQFreshLeanBlockTokens)
	perTurn = math.Max(0.0, float64(max(0, saved)-rebuild)*rate.cacheRead/1_000_000)
	oneTime := (float64(ptQFreshLeanBlockTokens)*rate.cacheWrite + float64(rebuild)*rate.In) / 1_000_000
	if perTurn > 0 {
		breakeven = max(1, int64(math.Ceil(oneTime/perTurn)))
	}
	return perTurn, breakeven
}

// freshNudgeMessage is the systemMessage text of _maybe_fresh_session_nudge.
func freshNudgeMessage(e *platform.Env, result pyx.JsonObj, score any, saved int64, sid string) string {
	savedStr := "~" + strconv.FormatInt(saved, 10)
	if saved >= 1000 {
		savedStr = "~" + strconv.FormatInt(saved/1000, 10) + "K"
	}
	perTurn, breakeven := freshTurnEconomics(e, saved, sid)
	cost := ""
	if perTurn >= 0.001 {
		per := "<$0.01"
		if perTurn >= 0.01 {
			per = fmt.Sprintf("$%.2f", perTurn)
		}
		be := ""
		if breakeven != 0 {
			plural := "s"
			if breakeven == 1 {
				plural = ""
			}
			be = ", pays back after ~" + strconv.FormatInt(breakeven, 10) + " turn" + plural
		}
		cost = " (saves ~" + per + " per turn" + be + ", est.)"
	}
	// _model_window_fill: the share of the model window when a reduced compact
	// window is in play, else fill_pct; fill_pct itself when that is no number.
	shown := pyx.PtQGet(result, "fill_pct", nil)
	if mf := pyx.PtQGet(result, "model_fill_pct", nil); pyx.PtQTruthy(pyx.PtQGet(result, "compact_window_reduced", nil)) && ptQIsNumber(mf) {
		shown = mf
	}
	if !ptQIsNumber(shown) {
		shown = pyx.PtQGet(result, "fill_pct", int64(0))
		if !ptQIsNumber(shown) {
			pyx.PtQFail("fill_pct is not a number")
		}
	}
	f, st := pyx.FloatAny(shown)
	if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
		pyx.PtQFail("fill share not finite")
	}
	whole := int64(f)
	if n, isInt := shown.(int64); isInt {
		whole = n
	}
	return "[Token Optimizer] " + strconv.FormatInt(whole, 10) + "% full, quality " + pyx.PtQStr(score) + ". " +
		"Fresh session reclaims " + savedStr + cost + ". " +
		"Say \"continue this\"."
}

// ptQIsNumber is isinstance(v, (int, float)) for a JSON-decoded value, bool
// excluded (a bool here is an oddity this port hands off on, not judges).
func ptQIsNumber(v any) bool {
	switch v.(type) {
	case int64, int, float64, json.Number:
		return true
	case bool:
		pyx.PtQFail("a bool where a number is expected")
	}
	return false
}

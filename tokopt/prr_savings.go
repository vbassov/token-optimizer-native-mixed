package main

// prr_savings.go: read_cache._log_savings_event, the savings_events row of the
// Read hook's measured removals (structure map, redundant block, .contextignore
// block). It prices the tokens at the session's model: measure's
// _resolve_session_model (the session transcript, then CLAUDE_MODEL /
// ANTHROPIC_MODEL; a model only the trends view could name goes to Python) and
// _estimate_compression_cost_per_mtok (the input rate of that model's card in
// pricing/prices.json under the default "anthropic" tier; a custom tier, prices
// file or pricing date goes to Python).

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// prrTry runs f and reports false when it gave up through pyx.PtQFail.
func prrTry[T any](f func() T) (T, bool) {
	v, err := platform.SkipValue(f)
	return v, err == nil
}

// prrSessionModel is pricing._resolve_session_model(session_id) for its first
// two tiers.
func prrSessionModel(sessionID string) (string, bool) {
	home, ok := platform.ClaudeHome()
	if !ok {
		return "", false
	}
	if sessionID != "" {
		sid := pyx.PtSanitizeSessionID(sessionID)
		matches, _ := filepath.Glob(filepath.Join(home, "projects", "*", sid+".jsonl"))
		sort.Slice(matches, func(i, j int) bool {
			a, b := strings.ToLower(matches[i]), strings.ToLower(matches[j])
			if a != b {
				return a < b
			}
			return matches[i] < matches[j]
		})
		if len(matches) > 0 {
			model, ok := prrTry(func() string { return quality.PtQDominantModel(matches[0]) })
			if !ok {
				return "", false
			}
			if model != "" {
				return model, true
			}
		} else if _, err := os.Stat(filepath.Join(home, "projects", sid+".jsonl")); err == nil {
			return "", false // a transcript find_projects_dir may name
		}
	}
	env := os.Getenv("CLAUDE_MODEL")
	if env == "" {
		env = os.Getenv("ANTHROPIC_MODEL")
	}
	if env != "" {
		n, ok := prrTry(func() string { return quality.PtQNormalizeModelName(env) })
		if !ok {
			return "", false
		}
		switch n {
		case "opus", "sonnet", "haiku":
			return n, true
		}
	}
	return prrTrendsModel()
}

// prrTrendsModel is tier 3 of _resolve_session_model and its fallback: the
// dominant model of the most recent session_activity row of trends.db
// (_init_trends_db, then the connection-local view), else "sonnet".
func prrTrendsModel() (string, bool) {
	return prrTry(func() string {
		e, live := quality.PtQualityEnvLive(time.Now())
		if !live {
			pyx.PtQFail("trends model: no quality environment")
		}
		path, ok := e.TrendsDB()
		if !ok {
			pyx.PtQFail("trends model: snapshot dir")
		}
		// _init_trends_db also creates a missing database, before the row is written.
		// except (sqlite3.Error, json.JSONDecodeError, OSError): pass
		if !store.TrendsReadyOr(e, "trends model: _init_trends_db", store.TrendsSQLite|store.TrendsOSError) {
			return "sonnet"
		}
		db, ok := platform.SqlConnectRO(path, 5*time.Second)
		if !ok {
			pyx.PtQFail("trends model: trends.db unreadable")
		}
		defer db.Close()
		if store.ColEnsureActivityView(db) != nil {
			return "sonnet" // sqlite3.Error: caught
		}
		row, err := db.QueryRow("SELECT model_usage_json FROM session_activity " +
			"WHERE model_usage_json IS NOT NULL AND model_usage_json != '' ORDER BY date DESC LIMIT 1")
		if err != nil || row == nil || !pyx.PtQTruthy(row[0]) {
			return "sonnet"
		}
		text, isStr := row[0].(string)
		if !isStr {
			pyx.PtQFail("trends model: model_usage_json that is not text")
		}
		v, err := pyx.JsonLoads(text)
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("trends model: JSON this port cannot judge")
		}
		mu, isObj := v.(pyx.JsonObj)
		if err != nil || !isObj {
			return "sonnet"
		}
		var keys []string
		counts := map[string]int64{}
		for _, kv := range mu {
			nk := quality.PtQNormalizeModelName(kv.K)
			if nk == "" {
				nk = kv.K
			}
			var n int64
			switch x := kv.V.(type) {
			case bool:
				if x {
					n = 1
				}
			case json.Number:
				if pyx.NumberIsInt(x) {
					iv, ok := platform.PyParseIntStr(string(x))
					if !ok {
						pyx.PtQFail("trends model: count outside int64")
					}
					n = iv
				} else {
					f := pyx.FloatOf(x)
					if math.IsNaN(f) || math.IsInf(f, 0) {
						continue // int() raises ValueError / OverflowError
					}
					if math.Abs(f) >= 1<<62 {
						pyx.PtQFail("trends model: count outside int64")
					}
					n = int64(f)
				}
			case string:
				iv, valid, sure := pyx.IntStr(x)
				if !sure {
					pyx.PtQFail("trends model: int() of an unusual str")
				}
				if !valid {
					continue
				}
				n = iv
			default:
				continue // TypeError
			}
			if _, seen := counts[nk]; !seen {
				keys = append(keys, nk)
			}
			counts[nk] += n
		}
		best := ""
		for i, k := range keys {
			if i == 0 || counts[k] > counts[best] {
				best = k
			}
		}
		switch best {
		case "opus", "sonnet", "haiku":
			return best
		}
		return "sonnet"
	})
}

var prrPriceKeyRe = pyx.LazyRe(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// prrCostPerMtok is savings._estimate_compression_cost_per_mtok(model) for a
// family name, under the anthropic tier priced from the bundled prices file.
func prrCostPerMtok(model string) (float64, bool) {
	key := model
	switch model {
	case "fable", "opus", "sonnet", "haiku":
	case "sonnet_legacy":
		key = "sonnet" // _claude_price_key falls back to _normalize_model_name("sonnet_legacy")
	default:
		return 0, false
	}
	if pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_PRICES_FILE")) != "" || os.Getenv("TOKEN_OPTIMIZER_PRICING_AS_OF") != "" ||
		pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_BUNDLED_PRICES")) == "0" {
		return 0, false
	}
	// A configured pricing tier (config.json of the user or the plugin data).
	home, ok := platform.ClaudeHome()
	if !ok {
		return 0, false
	}
	paths := []string{filepath.Join(home, "token-optimizer", "config.json")}
	pd, ok := platform.PtPluginDataDir()
	if !ok {
		return 0, false
	}
	if pd != "" {
		paths = append(paths, filepath.Join(pd, "config", "config.json"))
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return 0, false
		}
		if strings.Contains(string(data), "pricing_tier") {
			return 0, false
		}
	}
	if platform.PtPluginRoot == "" {
		return 0, false
	}
	pricesPath := filepath.Join(platform.PtPluginRoot, "skills", "token-optimizer", "pricing", "prices.json")
	st, err := os.Stat(pricesPath)
	if err != nil || st.Size() > 2*1024*1024 {
		return 0, false
	}
	doc, ok := platform.LoadJSONObject(pricesPath, 2*1024*1024)
	if !ok {
		return 0, false
	}
	if sc, isNum := doc["schema"].(json.Number); !isNum || sc != "1" {
		return 0, false
	}
	section, ok := doc["anthropic"].(map[string]any)
	if !ok || !prrPriceKeyRe().MatchString(key) {
		return 0, false
	}
	card, ok := section[key].(map[string]any)
	if !ok {
		return 0, false
	}
	// _clean_price_cards: finite, non-negative, at most 1000, input and output present.
	vals := map[string]float64{}
	for _, field := range []string{"input", "output", "cache_read", "cache_write", "cache_write_1h"} {
		raw, present := card[field]
		if !present || raw == nil {
			continue
		}
		n, isNum := raw.(json.Number)
		if !isNum {
			return 0, false // a dropped card: Python falls back to its built-in table
		}
		f := pyx.FloatOf(n)
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1000 {
			return 0, false
		}
		vals[field] = f
	}
	in, hasIn := vals["input"]
	if _, hasOut := vals["output"]; !hasIn || !hasOut {
		return 0, false
	}
	rate := pyx.RoundN(pyx.Fl(in*1.0), 6).Value()
	f, isF := rate.(float64)
	if !isF {
		return 0, false
	}
	return f, true
}

// prrSavings is one planned savings_events row.
type prrSavings struct {
	eventType, sessionID, detail, model string
	tokens                              int64
	cost                                float64
	uuid                                any
	unjoinable                          int64
}

// prrPlanSavings plans _log_savings_event; (nil, true) when nothing is written
// (tokens <= 0), ok=false when a step is not reproduced.
func prrPlanSavings(eventType string, tokens int64, sessionID, detail string) (*prrSavings, bool) {
	if tokens <= 0 {
		return nil, true
	}
	model, ok := prrSessionModel(sessionID)
	if !ok {
		prrHandOff("savings_model")
		return nil, false
	}
	rate, ok := prrCostPerMtok(model)
	if !ok {
		// A configured pricing tier (or a card the quick path does not read):
		// the tier's card through the shared rate tables.
		rate, ok = prrTry(func() float64 {
			e, live := quality.PtQualityEnvLive(time.Now())
			if !live {
				pyx.PtQFail("price: no quality environment")
			}
			tier := quality.PricingTier(e)
			key := upsClaudePriceKey(model, ptQEnvUpsPriceTables(e, tier).Models)
			return quality.PtQEnvPriceCard(e, key, tier).In
		})
	}
	if !ok {
		prrHandOff("savings_price")
		return nil, false
	}
	s := &prrSavings{eventType: eventType, sessionID: sessionID, detail: detail, model: model, tokens: tokens,
		cost: float64(tokens) * rate / 1_000_000}
	// _extract_session_uuid_rc
	switch {
	case sessionID == "" || sessionID == "unknown" || sessionID == "test-123" || sessionID == "perf_test" || sessionID == "regtest" || sessionID == "demo":
	case ptIsUUID(sessionID):
		s.uuid = sessionID
	case pyx.RuneLen(sessionID) <= 20 && !strings.Contains(sessionID, "-"):
		s.unjoinable = 1
	}
	return s, true
}

// prrSavingsBusy is the busy wait of the savings write. It was 5 s; a row
// that finds trends.db locked longer is queued (trends_spool.go), so the Read
// hook no longer waits out a collect.
const prrSavingsBusy = store.TrendsHookBusy

// write is the body of _log_savings_event after the planning; true when the
// row was read back, or queued for collect when trends.db was locked.
func write(s *prrSavings, snap string) bool {
	if s == nil {
		return false
	}
	if err := store.MkdirLeafMode(snap, 0o777); err != nil {
		return false
	}
	row := ptSavingsRow(s.eventType, s.tokens, s.cost, s.sessionID, s.uuid, s.detail, s.model, s.unjoinable,
		platform.PtRunOrigin())
	db, err := platform.SqlConnect(filepath.Join(snap, "trends.db"), prrSavingsBusy, false)
	if err != nil {
		return store.TrendsSpoolOnBusy(snap, err, row)
	}
	defer db.Close()
	if err := store.TrendsWriteRows(db, row); err != nil {
		return store.TrendsSpoolOnBusy(snap, err, row)
	}
	got, err := db.QueryRow("SELECT 1 FROM savings_events WHERE rowid = last_insert_rowid()")
	return err == nil && got != nil
}

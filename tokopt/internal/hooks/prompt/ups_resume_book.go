package prompt

// ups_resume_book.go: the savings row of a lean resume
// (continuity._log_resume_lean_savings -> trends._log_savings_event): the
// rate card of the avoided reload (the family card of the target's model, then
// the exact card of the model its session_log row recorded) and the INSERT.
//
// The rate cards are collect's (col_ctx_price.go): literals, then the bundled
// pricing/prices.json.

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// upsExactRate is counted_pricing_v5.resume_lean_log_rate for an open
// session_log: the rate on the exact card of the model the session recorded,
// 0 for None.
func upsExactRate(e *platform.Env, sidSafe, family, rateKey string, t dbcore.UpsPriceTables) float64 {
	path, ok := e.TrendsDB()
	if !ok {
		return 0
	}
	db, ok := platform.SqlConnectRO(path, time.Second)
	if !ok {
		return 0 // _open_trends_db_readonly raised: the family card stays
	}
	defer db.Close()
	row, err := db.QueryRow("SELECT model_usage_breakdown_json FROM session_log WHERE session_uuid = ? ORDER BY id DESC LIMIT 1", sidSafe)
	if err != nil || row == nil || !pyx.PtQTruthy(row[0]) {
		return 0
	}
	text, isStr := row[0].(string)
	if !isStr {
		pyx.PtQFail("model_usage_breakdown_json that is not text")
	}
	v, err := pyx.JsonLoads(text)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("model_usage_breakdown_json this port cannot judge")
	}
	breakdown, isObj := v.(pyx.JsonObj)
	if err != nil || !isObj {
		return 0
	}
	type sized struct {
		total int64
		model string
	}
	var all []sized
	for _, kv := range breakdown {
		if kv.K == "" || strings.HasPrefix(kv.K, "<") {
			continue
		}
		var total int64
		if parts, isParts := kv.V.(pyx.JsonObj); isParts {
			for _, p := range parts {
				n, isNum := p.V.(json.Number)
				if !isNum || !pyx.NumberIsInt(n) {
					continue
				}
				x, err := strconv.ParseInt(string(n), 10, 64)
				if err != nil {
					pyx.PtQFail("breakdown token count outside int64")
				}
				if x > 0 {
					total += x
				}
			}
		}
		if total > 0 {
			all = append(all, sized{total, kv.K})
		}
	}
	if family != "" {
		fam := pyx.PtQLower(family)
		var same []sized
		for _, it := range all {
			if strings.Contains(pyx.PtQLower(it.model), fam) {
				same = append(same, it)
			}
		}
		switch {
		case len(same) > 0:
			all = same
		case fam == "opus" || fam == "sonnet" || fam == "haiku" || fam == "fable" || fam == "mythos":
			return 0
		}
	}
	if len(all) == 0 {
		return 0
	}
	best := all[0]
	for _, it := range all[1:] {
		if it.total > best.total || (it.total == best.total && it.model > best.model) {
			best = it
		}
	}
	card := dbcore.UpsExactCard(best.model, t, nil)
	rate, has := card[rateKey]
	if rateKey == "cache_write_1h" && (!has || math.IsNaN(rate) || math.IsInf(rate, 0)) {
		rate, has = card["cache_write"]
	}
	if !has || math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
		return 0
	}
	return rate
}

// upsResumeBook is one planned resume_lean savings row.
type upsResumeBook struct {
	sid, detail, model string
	tokens             int64
	cost               float64
	uuid               any
	unjoinable         int64
	// storeSid: the working-set fallback opened SessionStore(storeSid) first
	// (it creates or migrates the store); noRow: nothing is booked after it.
	storeSid string
	noRow    bool
}

// upsPlanResumeBook plans _log_resume_lean_savings once the decisions that
// write nothing are past (ups_resume_credit.go).
func upsPlanResumeBook(e *platform.Env, sidSafe, receiver string, saved int64, model, rateKey, basis string) *upsResumeBook {
	if !store.TrendsReady(e) {
		pyx.PtQFail("trends.db that _init_trends_db would still migrate or create")
	}
	if model == "" {
		model = quality.ResolveSessionModel(e, sidSafe)
	}
	tier := quality.PricingTier(e)
	tables := codemap.PtQEnvUpsPriceTables(e, tier)
	card, has := tables.Models[model]
	if !has {
		card = tables.Models["sonnet"]
	}
	perMtok := card[rateKey]
	if perMtok == 0 {
		in, hasIn := card["input"]
		if !hasIn {
			in = 3.0
		}
		perMtok = in
	}
	if r := upsExactRate(e, sidSafe, model, rateKey, tables); r != 0 {
		perMtok = r
	}
	detail := "lean resume vs --resume reload of last-turn context (" + basis + ", $" + pyx.FloatStr(perMtok) + "/MTok)"
	if receiver != "" {
		detail += " receiver=" + pyx.PtSanitizeSessionID(receiver)
	}
	stored := codemap.UpsClaudePriceKey(model, tables.Models)
	if stored == "" {
		stored = "sonnet"
	}
	b := &upsResumeBook{sid: sidSafe, detail: detail, model: stored, tokens: saved, cost: float64(saved) * perMtok / 1e6}
	if u := pyx.PtExtractSessionUUID(sidSafe); u != "" {
		b.uuid = u
	} else {
		switch sidSafe {
		case "", "unknown", "test-123", "perf_test", "regtest", "demo":
		default:
			if pyx.RuneLen(sidSafe) <= 20 && !strings.Contains(sidSafe, "-") {
				b.unjoinable = 1
			}
		}
	}
	return b
}

// run is the INSERT of _log_savings_event (errors are swallowed, as in Python).
func (b *upsResumeBook) run(e *platform.Env) {
	if b == nil {
		return
	}
	if b.storeSid != "" {
		if trends, ok := e.TrendsDB(); ok {
			s := store.NewPtStore(filepath.Dir(trends), b.storeSid)
			_, _ = s.Connect() // an error is the floor in Python, nothing else
			s.Close()
		}
	}
	if b.noRow {
		return
	}
	path, ok := e.TrendsDB()
	if !ok {
		return
	}
	// One resume_lean row per session (the guard is checked when the row is
	// written, by collect for a row queued because trends.db stayed locked).
	row := checkpoint.PtSavingsRow("resume_lean", b.tokens, b.cost, b.sid, b.uuid, b.detail, b.model, b.unjoinable, "local")
	row.Guard = "resume_lean_once"
	store.TrendsWriteOrSpool(path, row)
}

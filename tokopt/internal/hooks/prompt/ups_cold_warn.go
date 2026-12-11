package prompt

// ups_cold_warn.go: the "warn" decision of cold_guard.evaluate (Windows, mode
// "warn"): the text with its price-card dollar amount, the marker that stops
// the next prompt of the same idle gap from being told again
// (_publish, under the markers lease), and the "cold_guard" compression event.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// upsColdMarkerPath is _marker_path(directory, session_id).
func upsColdMarkerPath(dir, sid string) string {
	sum := sha256.Sum256([]byte(sid))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
}

// upsColdBlocks is _blocks(marker): the earlier holds with a numeric
// told_at, then the marker itself when it is a hold.
func upsColdBlocks(o pyx.JsonObj) []pyx.JsonObj {
	var out []pyx.JsonObj
	if prior, isList := pyx.PtQGet(o, "previous_blocks", []any{}).([]any); isList {
		for _, b := range prior {
			if bo, isObj := b.(pyx.JsonObj); isObj {
				if _, isNum := pyx.PtQGet(bo, "told_at", nil).(json.Number); isNum {
					out = append(out, bo)
				}
			}
		}
	}
	if pyx.PtQGet(o, "kind", nil) == "block" {
		if _, isNum := pyx.PtQGet(o, "told_at", nil).(json.Number); isNum {
			out = append(out, o)
		}
	}
	return out
}

// upsColdHistory is _publish's history: every block still inside the
// retention window, without its "previous_blocks" key.
func upsColdHistory(o pyx.JsonObj, now float64) []any {
	var out []any
	for _, b := range upsColdBlocks(o) {
		if now-pyx.FloatOf(pyx.PtQGet(b, "told_at", nil).(json.Number)) >= upsColdRetention {
			continue
		}
		kept := pyx.JsonObj{}
		for _, kv := range b {
			if kv.K != "previous_blocks" {
				kept = append(kept, kv)
			}
		}
		out = append(out, kept)
	}
	return out
}

// upsColdWarn is one planned warning: everything evaluate decides before it
// publishes the marker.
type upsColdWarn struct {
	e                 *platform.Env
	dir, marker       string
	gapKey, stateJSON string
	told              float64
	text              string
	event             *quality.PtQPlannedEvent
}

// upsKeepwarmTTL is cache_policy._keepwarm_ttl_kind(usage) == "1h".
func upsKeepwarmTTL(usage pyx.JsonObj) string {
	cc, _ := pyx.PtQGet(usage, "cache_creation", nil).(pyx.JsonObj)
	count := func(name string) int64 {
		v := analytics.UpsPyOr(pyx.PtQGet(cc, name, int64(0)), pyx.PtQGet(usage, name, int64(0)), int64(0))
		switch x := v.(type) {
		case bool:
			if x {
				return 1
			}
			return 0
		case json.Number:
			if pyx.NumberIsInt(x) {
				n, err := strconv.ParseInt(string(x), 10, 64)
				if err != nil {
					pyx.PtQFail("cache creation count outside int64")
				}
				return n
			}
			f := pyx.FloatOf(x)
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Abs(f) >= 1<<62 {
				pyx.PtQFail("cache creation count that int() may refuse")
			}
			return int64(f)
		case int64:
			return x
		}
		pyx.PtQFail("cache creation count of an unusual type")
		return 0
	}
	h, m := count("ephemeral_1h_input_tokens"), count("ephemeral_5m_input_tokens")
	if h > m {
		return "1h"
	}
	return "5m" // "5m" and "unknown" both price at the 5m write
}

// UpsCommas is format(v, ",.<n>f") of an already-fixed decimal string.
func UpsCommas(fixed string) string {
	intPart, frac, hasFrac := strings.Cut(fixed, ".")
	neg := strings.HasPrefix(intPart, "-")
	intPart = strings.TrimPrefix(intPart, "-")
	var b strings.Builder
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	out := b.String()
	if neg {
		out = "-" + out
	}
	if hasFrac {
		out += "." + frac
	}
	return out
}

// upsColdTexts is texts(...)["warn"].
func upsColdTexts(e *platform.Env, context int64, model any, idle float64, ttl string) string {
	minutes := int64((idle - math.Mod(idle, 60)) / 60)
	hours, mins := minutes/60, minutes%60
	size := UpsCommas(strconv.FormatFloat(float64(context)/1000, 'f', 0, 64)) + "K tokens at write price"
	if m, isStr := model.(string); isStr {
		tables := codemap.PtQEnvUpsPriceTables(e, quality.PricingTier(e))
		ctx := context
		card := dbcore.UpsExactCard(m, tables, &ctx)
		key := "cache_write"
		if ttl == "1h" {
			key = "cache_write_1h"
		}
		if rate, has := card[key]; has && !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate >= 0 {
			size += ", about $" + UpsCommas(strconv.FormatFloat(float64(context)*rate/1_000_000, 'f', 2, 64)) + " at API rates"
		}
	}
	cold := "cache went cold (idle " + strconv.FormatInt(hours, 10) + "h " + strconv.FormatInt(mins, 10) + "m)."
	return "Token Optimizer: " + cold + " This message re-reads " + size + ". To be asked first next time: " +
		keepwarm.McCmdText(platform.PtPluginRoot, "measure.py cold-guard set ask")
}

// upsPlanColdWarn plans the warn decision (read-only).
func upsPlanColdWarn(e *platform.Env, dir, marker, sid, projectDir, gapKey string, modelRaw any, usage pyx.JsonObj, context int64, idle float64, now time.Time) *upsColdWarn {
	var model any // _model_id(model)
	if s, isStr := modelRaw.(string); isStr && analytics.UpsColdModelRe().MatchString(s) {
		model = s
	}
	ttl := upsKeepwarmTTL(usage)
	w := &upsColdWarn{e: e, dir: dir, marker: marker, gapKey: gapKey, told: float64(now.UnixNano()) / 1e9}
	w.text = upsColdTexts(e, context, model, idle, ttl)
	sum := sha256.Sum256([]byte(projectDir))
	w.stateJSON = `{"gap_key":` + pyx.JsonDumps(gapKey, true, false) + `,"told_at":` + pyx.FloatStr(w.told) +
		`,"kind":"warn","context":` + strconv.FormatInt(context, 10) + `,"model":` + pyx.JsonDumps(model, true, false) +
		`,"ttl":"` + ttl + `","session_id":` + pyx.JsonDumps(sid, true, false) + `,"project_id":"` + hex.EncodeToString(sum[:]) + `"}`
	// The event's texts go through credential_patterns: where redaction cannot
	// run, the warning is still told and no event row is written.
	if quality.PtCompressionLogSure() {
		w.event = quality.PlanCompressionEvent(e, quality.PtQCompressionEvent{Feature: "cold_guard", SessionID: sid, Detail: "warn", Tier: "estimated"})
	}
	return w
}

// publish is _publish: the decision is rechecked while it is committed so
// racing hooks tell only once. false = pass.
func (w *upsColdWarn) publish() bool {
	lease := analytics.PtColdMarkersLease(w.dir)
	if !lease.Acquire() {
		return false
	}
	defer lease.Release()
	cur := platform.PtQReadJSON(w.marker, false)
	state := w.stateJSON
	switch cur.State {
	case platform.JsonFileMissing:
	case platform.JsonFileOK:
		o, isO := cur.V.(pyx.JsonObj)
		if !isO {
			return false
		}
		if gk, isS := pyx.PtQGet(o, "gap_key", nil).(string); isS && gk == w.gapKey {
			return false
		}
		if n, isNum := pyx.PtQGet(o, "told_at", nil).(json.Number); isNum && pyx.FloatOf(n) > w.told {
			return false
		}
		// The holds of the "ask" mode on record are kept (retention window),
		// without their own history. A recent hold would turn a "block" into a
		// "warn"; this decision is a "warn" already.
		if history := upsColdHistory(o, w.told); len(history) > 0 {
			state = strings.TrimSuffix(state, "}") + `,"previous_blocks":` + collect.ColTailDumpsCompact(history) + "}"
		}
	default:
		return false
	}
	return platform.WriteFileAtomicSyncLoose(w.marker, []byte(state), 0o600) == nil
}

// run publishes the marker, logs the compression event and returns the
// systemMessage line ("" when another hook told first).
func (w *upsColdWarn) run(r *quality.PtRun) string {
	if w == nil {
		return ""
	}
	if err := os.MkdirAll(w.dir, 0o700); err != nil {
		return ""
	}
	if !w.publish() {
		return ""
	}
	r.RedactStatus() // _log_compression_event's first redaction writes the status file
	if w.event != nil {
		quality.RunCompressionEvent(w.e, w.event)
	}
	return pyx.JsonDumps(pyx.JsonObj{{K: "systemMessage", V: w.text}}, true, false) + "\n"
}

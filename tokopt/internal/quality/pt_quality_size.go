package quality

// pt_quality_size.go: the size-based part of quality_cache's messages
// (quality_archive.py 4657-5033), reached from >= 300K live-context tokens:
// the fresh-session nudge (hand-off when it would fire: its dollar estimate
// needs the pricing tables), the /compact nudge _maybe_nudge, the
// context-size advisory with its hourly shadow record, and
// nudge_followthrough.record_emitted (nudge_events rows). The once-per-session
// markers (continuity._ran_once_this_session) are claimed at run time; the
// plan only reads whether they exist.

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ptQAdvisoryMinTokens     = 300_000
	ptQAdvisoryMaxTokens     = 400_000
	ptQAdvisoryDefaultTokens = 350_000
	ptQAdvisoryPostCompact   = 35_000
)

var ptQAdvisoryShadowTokens = []int64{300_000, 350_000, 400_000}

// PtQMarkerOp is a once-per-session marker write decided by the plan.
type PtQMarkerOp struct {
	path   string
	bucket int64 // >= 0: the shadow marker {"bucket": n}; < 0: an O_EXCL claim {"ts": ms}
}

// PtQNudgeRow is one nudge_followthrough.record(...) row.
type PtQNudgeRow struct {
	kind   string
	tokens any // nil: None
	model  string
	path   string
	diag   string // record's _init_trends_db raised this class: a _diagnostic line, no row
}

// NudgeRows is record_emitted's loop over the shown kinds: a row each, or,
// when record's _init_trends_db raises, a _diagnostic line each (its
// `except Exception as exc`). record returns before the database without a sid.
func NudgeRows(e *platform.Env, sid string, kinds []string, tokens any, model, path string) []PtQNudgeRow {
	if sid == "" || len(kinds) == 0 {
		return nil
	}
	diag := ""
	if ok, class := store.TrendsReadyClass(e, "nudge_followthrough.record would run _init_trends_db on an unmigrated trends.db",
		store.TrendsAnyErr); !ok {
		diag = class
	}
	rows := make([]PtQNudgeRow, 0, len(kinds))
	for _, kind := range kinds {
		rows = append(rows, PtQNudgeRow{kind: kind, tokens: tokens, model: model, path: path, diag: diag})
	}
	return rows
}

// nudgeDiag is nudge_followthrough._diagnostic(facade, exc): one
// {"operation", "error"} line in SNAPSHOT_DIR/nudge-resolve.log (text mode:
// "\r\n"), rotated at 64 KiB (pt_logrotate.go). Errors are swallowed.
func nudgeDiag(e *platform.Env, class string) {
	trends, ok := e.TrendsDB()
	if !ok {
		return
	}
	dir := filepath.Dir(trends)
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	PtNudgeResolveLog(filepath.Join(dir, "nudge-resolve.log"), class)
}

// PtNudgeResolveLog appends one nudge-resolve.log line, rotating the log at
// 64 KiB (it used to be truncated there, dropping every line before).
func PtNudgeResolveLog(path, class string) {
	_ = platform.PtAppendLog(path, []byte(`{"operation": "resolve", "error": "`+class+`"}`+"\r\n"), 0o600, 65536)
}

// RecordNudges is nudge_followthrough.record for each row (errors swallowed).
func RecordNudges(e *platform.Env, sid string, rows []PtQNudgeRow) {
	if len(rows) == 0 || sid == "" {
		return
	}
	if rows[0].diag != "" {
		for range rows {
			nudgeDiag(e, rows[0].diag)
		}
		return
	}
	path, ok := e.TrendsDB()
	if !ok {
		return
	}
	var trows []*store.TrendsRow
	for _, r := range rows {
		trows = append(trows, &store.TrendsRow{Table: "nudge_events", Unique: []string{"session_uuid", "kind", "ts"},
			Cols: []string{"session_uuid", "kind", "ts", "context_tokens", "model", "transcript_path"},
			Vals: []any{sid, r.kind, PtQUTCISO(time.Now()), r.tokens, r.model, r.path}})
	}
	// The busy wait was 5 s; rows that find trends.db locked longer are queued
	// for collect (trends_spool.go).
	store.TrendsWriteOrSpool(path, trows...)
}

// OnceMarker is continuity._once_per_session_marker(tag, sid) (ok=false: None).
func OnceMarker(e *platform.Env, tag, sid string) (string, bool) {
	if sid == "" {
		return "", false
	}
	safe := pyx.PtSanitizeSessionID(sid)
	if safe == "unknown" {
		return "", false
	}
	var b strings.Builder
	for _, r := range tag {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
		}
	}
	t := b.String()
	if t == "" {
		t = "run"
	}
	return filepath.Join(e.CacheDir, "once-"+t+"-"+safe+".json"), true
}

// RanOnce is continuity._ran_once_this_session(tag, sid): true when the marker
// exists; otherwise the claim is queued for the run phase and false returned.
func RanOnce(e *platform.Env, tag, sid string, ops *[]PtQMarkerOp) bool {
	p, ok := OnceMarker(e, tag, sid)
	if !ok {
		return false
	}
	if _, err := os.Lstat(p); err == nil {
		return true
	} else if !os.IsNotExist(err) {
		return false // another OSError: fail open
	}
	*ops = append(*ops, PtQMarkerOp{path: p, bucket: -1})
	return false
}

// run performs the marker write.
func (m PtQMarkerOp) Run() {
	if err := os.MkdirAll(filepath.Dir(m.path), 0o777); err != nil {
		return
	}
	if m.bucket >= 0 {
		_ = os.WriteFile(m.path, []byte(`{"bucket": `+strconv.FormatInt(m.bucket, 10)+`}`), 0o666)
		return
	}
	f, err := os.OpenFile(m.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(`{"ts": ` + strconv.FormatInt(time.Now().UnixMilli(), 10) + `}`)
	_ = f.Close()
}

// sessionHasCurrentCheckpoint is _session_has_current_checkpoint(sid, qd).
func sessionHasCurrentCheckpoint(e *platform.Env, sid string, qd *PtQualityData) bool {
	if sid == "" {
		return false
	}
	want := map[string]bool{sid: true, pyx.PtSanitizeSessionID(sid): true}
	now := PtQEpoch(e.Now)
	cutoff := now - 30*60
	if qd.Compactions != 0 {
		if len(qd.CompactionEvents) == 0 {
			return false
		}
		latest := qd.CompactionEvents[len(qd.CompactionEvents)-1]
		var boundary *float64
		if v := pyx.PtQGet(latest, "ts_epoch", nil); pyx.PtQTruthy(v) {
			f, st := pyx.FloatAny(v)
			if st != pyx.FloatOK {
				pyx.PtQFail("ts_epoch of an unusual type")
			}
			boundary = &f
		} else {
			boundary = KeepwarmEpoch(e, pyx.PtQGet(latest, "ts", nil))
		}
		if boundary == nil {
			return false
		}
		cutoff = max(cutoff, *boundary)
	}
	for _, cp := range ListCheckpoints(e) {
		if !want[PtQCheckpointSession(cp.Filename)] {
			continue
		}
		at := PtQEpoch(cp.Mtime)
		if cutoff <= at && at <= now && CheckpointRestorable(e, cp.Path) {
			return true
		}
	}
	return false
}

// advisoryBlockers is _advisory_blockers(result, qd, sid).
func advisoryBlockers(e *platform.Env, qd *PtQualityData, sid string) (noProgress, midTurn, noCheckpoint bool) {
	var userTurns int64
	for _, m := range qd.Messages {
		if m.Role == "user" && m.TextLen > 0 {
			userTurns++
		}
	}
	noProgress = !(qd.ToolCalls >= 5 || userTurns >= 2)
	midTurn = !qd.SafePause
	noCheckpoint = !sessionHasCurrentCheckpoint(e, sid, qd)
	return
}

// contextAdvisoryThreshold is _context_advisory_threshold().
func contextAdvisoryThreshold(e *platform.Env) int64 {
	raw := IntEnv(e, "TOKEN_OPTIMIZER_CONTEXT_ADVISORY_TOKENS", ptQAdvisoryDefaultTokens)
	if clamped := max(int64(ptQAdvisoryMinTokens), min(raw, int64(ptQAdvisoryMaxTokens))); clamped != raw {
		fmt.Fprintf(os.Stderr, "[Token Optimizer] Warning: TOKEN_OPTIMIZER_CONTEXT_ADVISORY_TOKENS=%d outside %d-%d, clamped to %d.\n",
			raw, ptQAdvisoryMinTokens, ptQAdvisoryMaxTokens, clamped)
		return clamped
	}
	return raw
}

// advisoryShadow is _log_context_advisory_shadow(sid, telemetry, result, qd).
func advisoryShadow(e *platform.Env, sid string, tel *PtQAbsTokens, qd *PtQualityData, fx *ptQTickEffects) {
	if tel.Tokens < ptQAdvisoryMinTokens || sid == "" {
		return
	}
	bucket := int64(e.Now.Unix()) / 3600
	path, ok := OnceMarker(e, "context-advisory-shadow", sid)
	if !ok {
		return
	}
	if f := platform.PtQReadJSON(path, false); f.State == platform.JsonFileOK {
		d, isDict := f.V.(pyx.JsonObj)
		if !isDict {
			return // .get on a non-dict: AttributeError, swallowed with the whole record
		}
		if n, isNum := pyx.PtQNumOf(pyx.PtQGet(d, "bucket", nil)); isNum && !pyx.LT(n, pyx.I(bucket)) && !pyx.LT(pyx.I(bucket), n) {
			return
		}
	}
	fx.markers = append(fx.markers, PtQMarkerOp{path: path, bucket: bucket})
	np, mt, nc := advisoryBlockers(e, qd, sid)
	blocked := np || mt || nc
	thresholds := pyx.JsonObj{}
	for _, t := range ptQAdvisoryShadowTokens {
		thresholds = append(thresholds, pyx.JsonKV{K: strconv.FormatInt(t, 10),
			V: pyx.JsonObj{{K: "eligible", V: tel.Tokens >= t && !blocked}, {K: "below", V: tel.Tokens < t}}})
	}
	blockers := pyx.JsonObj{}
	for _, b := range []struct {
		name string
		v    bool
	}{{"mid_turn", mt}, {"no_checkpoint", nc}, {"no_progress", np}} {
		if b.v {
			blockers = append(blockers, pyx.JsonKV{K: b.name, V: true})
		}
	}
	var window any
	if tel.window != nil {
		window = *tel.window
	}
	detail := pyx.JsonDumps(pyx.JsonObj{{K: "tokens", V: tel.Tokens}, {K: "window", V: window}, {K: "source", V: tel.source},
		{K: "thresholds", V: thresholds}, {K: "blockers", V: blockers}}, true, true)
	fx.events = append(fx.events, PlanCompressionEvent(e, PtQCompressionEvent{Feature: "context_advisory_shadow",
		Tier: "estimated", SessionID: sid, Detail: detail}))
}

// contextSizeAdvisory is _maybe_context_size_advisory(result, cache_path, qd,
// suppressed=remedy_fired) (the feature is enabled and result measured).
func contextSizeAdvisory(e *platform.Env, result *pyx.JsonObj, p *PtQCachePlan, tel *PtQAbsTokens, suppressed bool, fx *ptQTickEffects) string {
	if tel == nil {
		return ""
	}
	advisoryShadow(e, p.SessionID, tel, p.Qd, fx)
	if suppressed || pyx.PtQTruthy(pyx.PtQGet(*result, "_context_advisory_fired", nil)) {
		return ""
	}
	threshold := contextAdvisoryThreshold(e)
	tokens := tel.Tokens
	if tokens < threshold || tokens < ptQAdvisoryMinTokens {
		return ""
	}
	np, mt, nc := advisoryBlockers(e, p.Qd, p.SessionID)
	if benefit := tokens - ptQAdvisoryPostCompact - 10_000; benefit <= 0 || np || mt || nc {
		return ""
	}
	if RanOnce(e, "context-size-advisory", p.SessionID, &fx.markers) {
		*result = JsonObjSet(*result, "_context_advisory_fired", true)
		return ""
	}
	*result = JsonObjSet(*result, "_context_advisory_fired", true)
	window := "None"
	if tel.window != nil {
		window = strconv.FormatInt(*tel.window, 10)
	}
	fx.events = append(fx.events, PlanCompressionEvent(e, PtQCompressionEvent{Feature: "context_size_advisory", Tier: "estimated",
		SessionID: p.SessionID, Detail: "tokens=" + strconv.FormatInt(tokens, 10) + " threshold=" + strconv.FormatInt(threshold, 10) +
			" window=" + window + " source=" + tel.source}))
	return "[Token Optimizer] " + strconv.FormatInt(tokens/1000, 10) + "K tokens in use. Checkpoint saved recently; consider compacting at the end of this step."
}

// freshSessionNudge is _maybe_fresh_session_nudge (the feature is enabled and
// the result measured): the systemMessage, or "". The message needs the
// bundled rate card and the session store (pt_quality_fresh.go), which hand
// the tick off when they cannot be read the way Python reads them.
func freshSessionNudge(e *platform.Env, result *pyx.JsonObj, p *PtQCachePlan, tel *PtQAbsTokens, fx *ptQTickEffects) string {
	score := pyx.PtQGet(*result, "score", nil)
	if score == nil || pyx.PtQTruthy(pyx.PtQGet(*result, "_fresh_nudge_fired", nil)) || pyx.PtQGet(*result, "_nudge_previous_score", nil) == nil {
		return ""
	}
	quality := IntEnv(e, "TOKEN_OPTIMIZER_FRESH_NUDGE_QUALITY", 70)
	minFill := IntEnv(e, "TOKEN_OPTIMIZER_FRESH_NUDGE_MIN_FILL", 45)
	fill := pyx.PtQMustNum(pyx.PtQGet(*result, "fill_pct", int64(0)))
	if !(pyx.LT(pyx.PtQMustNum(score), pyx.I(quality)) && pyx.GE(fill, pyx.I(minFill))) {
		return ""
	}
	if tel == nil || tel.Tokens < PtQSizeNudgeMinTokens {
		return ""
	}
	if RanOnce(e, "fresh-nudge", p.SessionID, &fx.markers) {
		*result = JsonObjSet(*result, "_fresh_nudge_fired", true)
		return ""
	}
	window := pyx.PtQGet(*result, "fill_denominator", nil)
	if !pyx.PtQTruthy(window) {
		window = pyx.PtQGet(*result, "model_context_window", nil)
	}
	fillPct := pyx.PtQGet(*result, "fill_pct", int64(0))
	saved := freshSavingsEstimate(e, fillPct, window)
	*result = JsonObjSet(*result, "_fresh_nudge_fired", true)
	fx.events = append(fx.events, PlanCompressionEvent(e, PtQCompressionEvent{Feature: "fresh_session_nudge", SessionID: p.SessionID,
		Detail: "score=" + pyx.PtQStr(score) + " fill_pct=" + pyx.PtQStr(fillPct) + " est_saved=" + strconv.FormatInt(saved, 10)}))
	return freshNudgeMessage(e, *result, score, saved, p.SessionID)
}

// compactNudge is _maybe_nudge(result, cache_path, qd): the message or "".
func compactNudge(e *platform.Env, result *pyx.JsonObj, p *PtQCachePlan, tel *PtQAbsTokens, fx *ptQTickEffects) string {
	score, has := pyx.JsonObjGet(*result, "score")
	if !has || score == nil {
		return ""
	}
	set := func(k string, v any) { *result = JsonObjSet(*result, k, v) }
	prev := pyx.PtQGet(*result, "_nudge_previous_score", nil)
	if prev == nil {
		set("_nudge_previous_score", score)
		return ""
	}
	count := pyx.PtQMustNum(pyx.PtQGet(*result, "_nudge_count", int64(0)))
	if !pyx.LT(count, pyx.I(PtQNudgeSessionCap)) {
		set("_nudge_previous_score", score)
		return ""
	}
	last := pyx.PtQMustNum(pyx.PtQGet(*result, "_nudge_last_epoch", int64(0)))
	now := pyx.Fl(PtQEpoch(e.Now))
	if pyx.LT(pyx.SubN(now, last), pyx.I(PtQNudgeCooldownS)) {
		set("_nudge_previous_score", score)
		return ""
	}
	drop := pyx.SubN(pyx.PtQMustNum(prev), pyx.PtQMustNum(score))
	should := pyx.GT(drop, pyx.I(15)) || (pyx.LT(pyx.PtQMustNum(score), pyx.I(60)) && !pyx.LT(pyx.PtQMustNum(prev), pyx.I(60)))
	set("_nudge_previous_score", score)
	if !should {
		return ""
	}
	if tel == nil || tel.Tokens < PtQSizeNudgeMinTokens {
		return ""
	}
	set("_nudge_count", pyx.AddN(count, pyx.I(1)).Value())
	set("_nudge_last_epoch", now.Value())
	fill := pyx.PtQGet(*result, "fill_pct", int64(0))
	set("_nudge_fill_pct_at_fire", fill)
	set("_nudge_fire_epoch", now.Value())
	fx.events = append(fx.events, PlanCompressionEvent(e, PtQCompressionEvent{Feature: "quality_nudge", SessionID: p.SessionID,
		Detail: "score=" + pyx.PtQStr(score) + " prev=" + pyx.PtQStr(prev) + " drop=" + drop.Str() + " fill_pct=" + pyx.PtQStr(fill)}))
	return "[Token Optimizer] Quality " + pyx.PtQStr(score) + " (was " + pyx.PtQStr(prev) + "). /compact."
}

// ptQTickEffects collects what the plan decided to write besides the cache.
type ptQTickEffects struct {
	markers []PtQMarkerOp
	events  []*PtQPlannedEvent
}

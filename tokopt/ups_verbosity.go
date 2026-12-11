package main

// ups_verbosity.go: the `verbosity-steer` subcommand of the UserPromptSubmit
// runner (userpromptsubmit_runner._sub_verbosity_steer ->
// quality_archive.run_verbosity_steer(transcript_path, quiet=False,
// session_id)), on when TOKEN_OPTIMIZER_VERBOSITY_STEER=1:
//
//   - a concise outputStyle (subscription_audits.is_concise_output_style_active)
//     silences it;
//   - the quality cache of the hook's transcript (or, without one, of the
//     newest transcript, which must then match the session id) gives fill,
//     score and efficiency; the session identity guard compares the cache's
//     stem with the live session;
//   - _calibrate_prior_verbosity_nudges books the measured output change of
//     the last uncalibrated nudge ("verbosity_steer_measured");
//   - the window-contradiction, cooldown and 90% guards, the tiered nudge text,
//     the "verbosity_steer" row (0 tokens, the pre-nudge output stats) and the
//     cooldown fields written back into the cache.
//
// quiet=False: the skip notices go to stderr, which the runner routes to the
// diagnostics log. Everything is decided in the plan; run writes in Python's
// order and returns the stdout line.

import (
	"math"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

const (
	upsVerbosityMaxNudges  = 3   // _VERBOSITY_MAX_NUDGES
	upsVerbosityCooldownS  = 300 // _VERBOSITY_COOLDOWN_SEC
	upsVerbosityEfficiency = 75  // _VERBOSITY_NUDGE_EFFICIENCY_THRESHOLD
)

var (
	upsCalibratesRe = pyx.LazyPy(`calibrates_ts=(\S+)`, 0)
	upsPreTurnsRe   = pyx.LazyPy(`pre_turns=(\d+)`, 0)
	upsPreAvgRe     = pyx.LazyPy(`pre_avg_out=(\d+)`, 0)
)

// upsSavingsRow is one trends._log_savings_event row.
type upsSavingsRow struct {
	eventType, sid, detail, model string
	tokens                        int64
	cost                          float64
	uuid                          any
	unjoinable                    int64
}

// upsVerbosity is the planned steer.
type upsVerbosity struct {
	e         *platform.Env
	measured  *upsSavingsRow // the calibration row, written first
	steer     *upsSavingsRow // the nudge's own row
	payload   string         // the hookSpecificOutput line ("" = no nudge)
	cachePath string
	cacheJSON string // the cache with the cooldown fields ("" = not written)
	diag      string // stderr
}

// upsVerbosityMinFill is _VERBOSITY_NUDGE_MIN_FILL (computed when measure is
// imported; a clamped value prints a warning to the real stderr then).
func upsVerbosityMinFill(e *platform.Env) int64 {
	raw := quality.IntEnv(e, "TOKEN_OPTIMIZER_VERBOSITY_MIN_FILL", 25)
	if raw < 1 || raw > 74 {
		pyx.PtQFail("TOKEN_OPTIMIZER_VERBOSITY_MIN_FILL outside 1-74 (a warning at measure import)")
	}
	return raw
}

// upsConciseStyleActive is subscription_audits.is_concise_output_style_active.
func upsConciseStyleActive(e *platform.Env) bool {
	var raw any
	for _, p := range quality.SettingsEnvPaths(e) {
		loaded := quality.LoadSettingsFile(e, p)
		if loaded == nil {
			continue
		}
		if v, has := pyx.JsonObjGet(loaded, "outputStyle"); has {
			raw = v
			break
		}
	}
	s, isStr := raw.(string)
	if !isStr {
		return false
	}
	cleaned := ssStructLower(pyx.StripSpace(s))
	if cleaned == "" {
		return false
	}
	for _, tok := range []string{"concise", "terse", "brief", "minimal"} {
		if strings.Contains(cleaned, tok) {
			return true
		}
	}
	return false
}

// upsRequestKey is sessions._usage_request_key(entry, msg) ("" = None).
func upsRequestKey(entry, msg pyx.JsonObj) string {
	str := func(v any) string {
		s, ok := pyx.StrScalar(v)
		if !ok {
			pyx.PtQFail("str() of a container request id")
		}
		return s
	}
	if v := pyx.PtQGet(entry, "requestId", nil); pyx.PtQTruthy(v) {
		return str(v)
	}
	if v := pyx.PtQGet(msg, "id", nil); pyx.PtQTruthy(v) {
		return str(v)
	}
	return ""
}

const upsBOM = "\xef\xbb\xbf" // U+FEFF

// upsRequestOutputs is _transcript_request_outputs(filepath): (lines before,
// output) per API request; ok=false where Path.read_text raises (an OSError or
// a UnicodeDecodeError).
func upsRequestOutputs(path string) (before, outs []int64, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return nil, nil, false
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	slot := map[string]int{}
	var seen int64
	for _, line := range pyx.SplitLines(text) {
		line = pyx.StripSpace(line)
		if line == "" || strings.HasPrefix(line, upsBOM) {
			continue // read as utf-8, a BOM stays: json.loads raises on it
		}
		v, err := pyx.JsonLoads(line)
		if err != nil {
			if err == pyx.ErrPyJSONUnsure {
				pyx.PtQFail("transcript JSON this port cannot judge")
			}
			continue
		}
		entry, isObj := v.(pyx.JsonObj)
		if !isObj || pyx.PtQGet(entry, "type", nil) != "assistant" {
			continue
		}
		msg, isMsg := pyx.PtQGet(entry, "message", nil).(pyx.JsonObj)
		if !isMsg {
			continue
		}
		var out int64
		if usage, isU := pyx.PtQGet(msg, "usage", pyx.JsonObj{}).(pyx.JsonObj); isU {
			out = pyx.PtQSafeInt(pyx.PtQGet(usage, "output_tokens", int64(0)))
		}
		if out <= 0 {
			continue
		}
		key := upsRequestKey(entry, msg)
		if key == "" {
			key = "__noreq__" + strconv.Itoa(len(outs))
		}
		if i, has := slot[key]; has {
			outs[i] = max(outs[i], out)
		} else {
			slot[key] = len(outs)
			before = append(before, seen)
			outs = append(outs, out)
		}
		seen++
	}
	return before, outs, true
}

// upsSavingsRowFor is trends._log_savings_event's planning (model=None,
// cost_per_mtok=None) for an output-class event.
func upsSavingsRowFor(e *platform.Env, eventType string, tokens int64, sid, detail string) *upsSavingsRow {
	model, ok := quality.ResolveSessionModelTier12(e, sid)
	if !ok {
		m, ok := prrTrendsModel()
		if !ok {
			pyx.PtQFail("session model from the trends view")
		}
		model = m
	}
	switch model {
	case "opus", "sonnet", "haiku":
	default:
		model = "sonnet"
	}
	tables := ptQEnvUpsPriceTables(e, quality.PricingTier(e))
	card, has := tables.Models[model]
	if !has {
		card = tables.Models["sonnet"]
	}
	rate, has := card["output"]
	if !has {
		rate = 15.0
	}
	if !store.TrendsReadyOr(e, "trends.db that _init_trends_db would still migrate or create", store.TrendsAnyErr) {
		return nil // _log_savings_event's except Exception: no row
	}
	r := &upsSavingsRow{eventType: eventType, sid: sid, detail: detail, model: model, tokens: tokens,
		cost: float64(tokens) * rate / 1e6}
	if u := pyx.PtExtractSessionUUID(sid); u != "" {
		r.uuid = u
	} else {
		switch sid {
		case "", "unknown", "test-123", "perf_test", "regtest", "demo":
		default:
			if pyx.RuneLen(sid) <= 20 && !strings.Contains(sid, "-") {
				r.unjoinable = 1
			}
		}
	}
	return r
}

// write is the INSERT (errors are swallowed, as in Python). A trends.db that
// stays locked past a short wait queues the row for collect (trends_spool.go)
// instead of holding the prompt up to 5 s.
func (r *upsSavingsRow) write(e *platform.Env) {
	if r == nil {
		return
	}
	path, ok := e.TrendsDB()
	if !ok {
		return
	}
	store.TrendsWriteOrSpool(path, ptSavingsRow(r.eventType, r.tokens, r.cost, r.sid, r.uuid, r.detail, r.model,
		r.unjoinable, platform.PtRunOrigin()))
}

// ptSavingsRow is one savings_events row of _log_savings_event, stamped now.
func ptSavingsRow(eventType string, tokens int64, cost float64, sid string, uuid any, detail, model string,
	unjoinable int64, origin string) *store.TrendsRow {
	return &store.TrendsRow{Table: "savings_events",
		Cols: []string{"timestamp", "event_type", "tokens_saved", "cost_saved_usd", "session_id", "session_uuid",
			"detail", "model", "unjoinable", "origin"},
		Vals: []any{pyx.PtPyNowISO(time.Now()), eventType, tokens, cost, sid, uuid, detail, model, unjoinable, origin}}
}

// upsCalibrate plans _calibrate_prior_verbosity_nudges(session_id, filepath).
func upsCalibrate(e *platform.Env, rawSID, filepath string, outputs func() ([]int64, []int64, bool)) *upsSavingsRow {
	if !quality.PtQExists(filepath) {
		return nil
	}
	sid := pyx.StripSpace(rawSID)
	if sid == "" {
		return nil
	}
	var uuid any
	if u := pyx.PtExtractSessionUUID(sid); u != "" {
		uuid = u
	}
	if !store.TrendsReadyOr(e, "trends.db that _init_trends_db would still migrate or create", store.TrendsAnyErr) {
		return nil // except Exception: return 0
	}
	path, ok := e.TrendsDB()
	if !ok {
		pyx.PtQFail("snapshot dir this port cannot resolve")
	}
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
	if !ok {
		pyx.PtQFail("trends.db this port cannot open")
	}
	rows, err1 := db.Query("SELECT timestamp, detail FROM savings_events WHERE event_type='verbosity_steer' "+
		"AND (session_id = ? OR session_uuid = ?) AND detail LIKE '%pre_turns=%' ORDER BY timestamp DESC LIMIT 5", sid, uuid)
	done, err2 := db.Query("SELECT detail FROM savings_events WHERE event_type='verbosity_steer_measured' "+
		"AND (session_id = ? OR session_uuid = ?)", sid, uuid)
	db.Close()
	if err1 != nil || err2 != nil {
		return nil // sqlite3.Error: the calibration returns 0
	}
	textOf := func(v any) string {
		switch x := v.(type) {
		case nil:
			return ""
		case string:
			return x
		}
		pyx.PtQFail("savings_events text column of an unusual type")
		return ""
	}
	calibrated := map[string]bool{}
	for _, d := range done {
		if m := pyx.ReSearch(upsCalibratesRe(), textOf(d[0])); m != nil {
			g, _ := pyx.PtQGroup(m, 1)
			calibrated[g] = true
		}
	}
	var srcTS, srcDetail string
	found := false
	for _, r := range rows {
		ts, isStr := r[0].(string)
		if !isStr {
			pyx.PtQFail("savings_events timestamp that is not text")
		}
		if calibrated[ts] {
			continue
		}
		srcTS, srcDetail, found = ts, textOf(r[1]), true
		break
	}
	if !found {
		return nil
	}
	num := func(re *regexp2.Regexp) (int64, bool) {
		m := pyx.ReSearch(re, srcDetail)
		if m == nil {
			return 0, false
		}
		g, _ := pyx.PtQGroup(m, 1)
		if !pyx.PtQASCII(g) {
			pyx.PtQFail("int() of non-ASCII digits")
		}
		n, err := strconv.ParseInt(g, 10, 64)
		if err != nil {
			pyx.PtQFail("calibration count outside int64")
		}
		return n, true
	}
	preTurns, ok1 := num(upsPreTurnsRe())
	preAvg, ok2 := num(upsPreAvgRe())
	if !ok1 || !ok2 {
		return nil
	}
	before, outs, ok := outputs()
	if !ok {
		return nil // read_text raised: the calibration returns 0
	}
	var post []int64
	if strings.Contains(srcDetail, "unit=req") {
		if preTurns < int64(len(outs)) {
			post = outs[preTurns:]
		}
	} else {
		for i, b := range before {
			if b >= preTurns {
				post = append(post, outs[i])
			}
		}
	}
	if len(post) == 0 {
		return nil
	}
	var sum int64
	for _, o := range post {
		sum += o
	}
	var measured int64
	if delta := float64(preAvg) - float64(sum)/float64(len(post)); delta > 0 {
		measured = int64(delta * float64(len(post)))
	}
	n := int64(len(post))
	detail := "calibrates_ts=" + srcTS + " post_turns=" + strconv.FormatInt(n, 10) +
		" pre_avg_out=" + strconv.FormatInt(preAvg, 10) + " signed_delta=" + strconv.FormatInt(preAvg*n-sum, 10)
	return upsSavingsRowFor(e, "verbosity_steer_measured", measured, sid, detail)
}

// upsPlanVerbosity plans run_verbosity_steer for the hook payload (nil: it
// writes and prints nothing).
func upsPlanVerbosity(e *platform.Env, in map[string]any) *upsVerbosity {
	v := &upsVerbosity{e: e}
	if upsConciseStyleActive(e) {
		return nil
	}
	sessionID := ""
	switch s := in["session_id"].(type) {
	case string:
		sessionID = s
	case nil:
	default:
		if pyx.PtQTruthy(s) {
			pyx.PtQFail("session_id of an unusual type")
		}
	}
	filepath, guessed := "", false
	switch tp := in["transcript_path"].(type) {
	case string:
		if tp != "" && quality.PtQExists(tp) {
			filepath = tp
		}
	case nil:
	default:
		if pyx.PtQTruthy(tp) {
			return nil // Path(non-str) raises TypeError: caught, ""
		}
	}
	if filepath == "" {
		guessed = true
		p, ok := quality.PfCurrentTranscript(e, "") // _find_current_session_jsonl
		if !ok {
			return nil
		}
		filepath = p
	}
	v.cachePath = quality.CachePathFor(e, filepath)
	var cached pyx.JsonObj
	if quality.PtQExists(v.cachePath) {
		cached = quality.PtQReadQualityCache(v.cachePath)
	}
	if len(cached) == 0 {
		return nil
	}
	fill := quality.PtQOr(pyx.PtQGet(cached, "fill_pct", int64(0)), int64(0))
	score := quality.PtQOr(pyx.PtQGet(cached, "score", int64(100)), int64(100))
	eff := pyx.PtQGet(cached, "session_efficiency", int64(100))
	if eff == nil {
		eff = int64(100)
	}

	// Session identity guard.
	rawSID := pyx.StripSpace(sessionID)
	wantSID := ""
	if rawSID != "" {
		wantSID = pyx.PtSanitizeSessionID(rawSID)
	}
	if wantSID == "unknown" {
		wantSID = ""
	}
	if wantSID != "" {
		haveSID := pyx.PtSanitizeSessionID(strings.Replace(platform.PathStem(v.cachePath), "quality-cache-", "", 1))
		if haveSID == "" || haveSID == "unknown" || haveSID != wantSID {
			shown := haveSID
			if shown == "" {
				shown = "unknown"
			}
			v.diag = "[Token Optimizer] Skipping nudge: resolved session " + shown +
				" does not match the live session " + wantSID + ".\n"
			return v
		}
	} else if guessed {
		v.diag = "[Token Optimizer] Skipping nudge: no session id to verify the inferred transcript against.\n"
		return v
	}

	calSID := sessionID
	if calSID == "" {
		calSID = store.EnvOr(e, "CLAUDE_SESSION_ID")
	}
	var before, outs []int64
	read, readOK := false, false
	outputs := func() ([]int64, []int64, bool) {
		if !read {
			before, outs, readOK = upsRequestOutputs(filepath)
			read = true
		}
		return before, outs, readOK
	}
	v.measured = upsCalibrate(e, calSID, filepath, outputs)

	// From here a TypeError (a non-number in the cache) ends the call with "".
	stop := func() *upsVerbosity { return v }
	if pyx.PtQTruthy(pyx.PtQGet(cached, "context_window_contradicted", nil)) {
		v.diag += "[Token Optimizer] Context window looks misdetected" + quality.PtQFormatWindowNote(cached) +
			": observed tokens exceed it, so the fill percentage is suppressed. " +
			"Set TOKEN_OPTIMIZER_CONTEXT_SIZE to your real window.\n"
		return v
	}
	now := quality.PtQEpoch(e.Now)
	count, ok := pyx.PtQNumOf(quality.PtQOr(pyx.PtQGet(cached, "nudge_count", int64(0)), int64(0)))
	if !ok {
		return stop()
	}
	last, ok := pyx.PtQNumOf(quality.PtQOr(pyx.PtQGet(cached, "last_nudge_time", int64(0)), int64(0)))
	if !ok {
		return stop()
	}
	if pyx.GE(count, pyx.I(upsVerbosityMaxNudges)) {
		return v
	}
	if pyx.LT(pyx.SubN(pyx.Fl(now), last), pyx.I(upsVerbosityCooldownS)) {
		return v
	}
	fillN, ok := pyx.PtQNumOf(fill)
	if !ok {
		return stop()
	}
	if pyx.GE(fillN, pyx.I(90)) {
		v.diag += "[Token Optimizer] Context at " + quality.PtQFormatContextFill(fill, cached) +
			" — consider /compact or /clear. Verbosity nudge suppressed to avoid adding tokens.\n"
		return v
	}
	scoreN, ok := pyx.PtQNumOf(score)
	if !ok {
		return stop()
	}
	strong := pyx.GE(fillN, pyx.I(75))
	var nudge string
	switch {
	case strong:
		nudge = "[Token Optimizer] Context " + quality.PtQFormatContextFill(fill, cached) + ", resource health " + quality.PtQFmt0f(scoreN) + "/100. " +
			"Answer in a focused and spartan way, as if the user has ADHD. Cut everything " +
			"that is not the answer itself. Think as long as you need, and size code, " +
			"diffs and file contents to the task."
	case pyx.GE(fillN, pyx.I(upsVerbosityMinFill(e))):
		effN, ok := pyx.PtQNumOf(eff)
		if !ok {
			return stop()
		}
		if pyx.LT(effN, pyx.I(upsVerbosityEfficiency)) {
			nudge = "[Token Optimizer] Context " + quality.PtQFormatContextFill(fill, cached) + ", " +
				"session efficiency " + quality.PtQFmt0f(effN) + "/100. " +
				"Answer in a focused and spartan way, as if the user has ADHD. " +
				"Think as long as you need, and size code, diffs and file contents to the task."
		}
	}
	if nudge == "" {
		return v
	}
	v.payload = pyx.JsonDumps(pyx.JsonObj{{K: "continue", V: true}, {K: "hookSpecificOutput", V: pyx.JsonObj{
		{K: "hookEventName", V: "UserPromptSubmit"}, {K: "additionalContext", V: nudge}}}}, true, false)

	// The nudge's own row: 0 tokens, the pre-nudge output stats.
	var avg, turns int64
	if quality.PtQExists(filepath) {
		if _, o, ok := outputs(); ok && len(o) > 0 {
			var sum int64
			for _, x := range o {
				sum += x
			}
			avg = int64(math.RoundToEven(float64(sum) / float64(len(o))))
			turns = int64(len(o))
		}
	}
	tier := "gentle"
	if strong {
		tier = "strong"
	}
	detail := "fill=" + quality.PtQFmt0f(fillN) + "% score=" + quality.PtQFmt0f(scoreN) + " tier=" + tier +
		" pre_avg_out=" + strconv.FormatInt(avg, 10) + " pre_turns=" + strconv.FormatInt(turns, 10) + " unit=req"
	v.steer = upsSavingsRowFor(e, "verbosity_steer", 0, calSID, detail)

	// The cooldown fields, written back into the cache.
	out := quality.PtQDeepCopy(cached).(pyx.JsonObj)
	out = quality.JsonObjSet(out, "nudge_count", pyx.AddN(count, pyx.I(1)).Value())
	out = quality.JsonObjSet(out, "last_nudge_time", now)
	v.cacheJSON = pyx.JsonDumps(out, true, false)
	return v
}

// run writes in run_verbosity_steer's order and returns the stdout text.
func (v *upsVerbosity) run() string {
	v.measured.write(v.e)
	if v.payload == "" {
		return ""
	}
	ptBook(func() { v.steer.write(v.e) }) // booked once the nudge reached the host
	if v.cacheJSON != "" {
		_ = os.WriteFile(v.cachePath, []byte(v.cacheJSON), 0o666)
	}
	return v.payload + "\n"
}

package main

// col_loop.go: the per-file ingest of collect_sessions, i.e. colStepCore.
// Port of skills/token-optimizer/scripts/_measure/sessions.py:2230-2621 (the
// pre-loop migrations, the rebuild wipe, the dedupe and the file loop with its
// budgets) and _is_file_collected (1242), plus what the loop calls elsewhere:
// sessions.score_session_quality (1134) -> quality_continuity.session_quality,
// quality_archive._session_stale_waste_tokens (882), runtime_env.detect_runtime
// (423). store.ColStepAggregates (= _rebuild_aggregate_tables) is installed here too.

import (
	"os"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	colStepCore = colCore
	store.ColStepAggregates = func(e *store.ColEnv) { colRebuildAggregateTables(e.DB) }
}

// colLargeBytes is transcript_stream.LARGE_BYTES.
const colLargeBytes = 96 * 1024 * 1024

// colEpoch is datetime.fromisoformat(collected_at).timestamp(); margin > 0
// when the local-time conversion is only known within that many seconds.
type colEpoch struct {
	v      float64
	margin float64
}

// notAfter is `st_mtime <= collected`.
func (c colEpoch) notAfter(m float64) bool {
	if c.margin == 0 {
		return m <= c.v
	}
	if m <= c.v-c.margin {
		return true
	}
	if m > c.v+c.margin {
		return false
	}
	store.ColFail("collected_at_local_time_unsure")
	return false
}

// colParseCollected parses a stored collected_at; ok=false where Python
// raises ValueError/TypeError (_is_file_collected then returns False).
func colParseCollected(e *store.ColEnv, v any) (colEpoch, bool) {
	s, isStr := v.(string)
	if !isStr {
		if _, blob := v.([]byte); blob {
			store.ColFail("collected_at_blob")
		}
		return colEpoch{}, false // fromisoformat(None/int/float): TypeError
	}
	f, st := quality.IsoEpoch(e.Env, s, true)
	switch st {
	case quality.PtQISOOK:
		return colEpoch{v: f}, true
	case quality.PtQISOInvalid:
		return colEpoch{}, false
	}
	// A naive value outside the window quality.IsoEpoch converts exactly: Go's zone
	// is the same Windows rule set the C runtime applies, within an hour of
	// DST; TZ (honoured by the C runtime, not by Go) can shift it by a day.
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		t, err := time.ParseInLocation(layout, s, time.Local)
		if err != nil || len(s) > 26 {
			continue
		}
		// Near a DST change, or more than a year away (what quality.IsoEpoch leaves
		// out): datetime.timestamp() is CPython's local_to_seconds (fold=0)
		// over the C runtime's zone, ported as colCtdLocalToSeconds.
		if _, set := e.LookupEnv("TZ"); !set {
			if w, err := time.ParseInLocation(layout, s, time.UTC); err == nil && w.Nanosecond()%1000 == 0 {
				if sec, ok := colCtdLocalToSeconds(w.Unix(), false); ok {
					return colEpoch{v: float64(float64(sec) + float64(w.Nanosecond()/1000)/1e6)}, true
				}
			}
		}
		margin := 2 * 3600.0
		if _, set := e.LookupEnv("TZ"); set {
			margin = 27 * 3600.0
		}
		return colEpoch{v: float64(t.UnixNano()) / 1e9, margin: margin}, true
	}
	store.ColFail("collected_at_unusual_format")
	return colEpoch{}, false
}

// colIsFileCollected is _is_file_collected(conn, path, check_mtime=True).
func colIsFileCollected(e *store.ColEnv, db *platform.SqlDB, path string) bool {
	row, err := db.QueryRow("SELECT collected_at FROM session_log WHERE jsonl_path = ?", path)
	colMust(err)
	if row == nil {
		r2, err := db.QueryRow("SELECT collected_at FROM session_log_aliases WHERE jsonl_path = ?", path)
		if err != nil {
			if store.ColDBErr(err) == nil {
				panic(err)
			}
			r2 = nil
		}
		row = r2
	}
	if row == nil {
		return false
	}
	return colCollectedSince(e, db, path, row[0], nil)
}

// colCollectedRows is session_log's and session_log_aliases' collected_at per
// path (session_log first, as colIsFileCollected looks them up), read once
// before the file loop. A path's collected_at only moves forward and a row
// that leaves session_log becomes an alias with the same value, so a "yes"
// from this snapshot is what the live lookup would answer; anything else is
// asked live.
type colCollectedRows struct {
	at       map[string]any
	observed map[string]any // session_log.transcript_mtime
}

func colLoadCollectedRows(db *platform.SqlDB) *colCollectedRows {
	r := &colCollectedRows{at: map[string]any{}, observed: map[string]any{}}
	rows, err := db.Query("SELECT jsonl_path, collected_at FROM session_log_aliases")
	if err != nil {
		return nil
	}
	for _, row := range rows {
		if p, ok := row[0].(string); ok {
			r.at[p] = row[1]
		}
	}
	rows, err = db.Query("SELECT jsonl_path, collected_at, transcript_mtime FROM session_log")
	if err != nil {
		return nil
	}
	for _, row := range rows {
		if p, ok := row[0].(string); ok {
			r.at[p] = row[1] // session_log wins over an alias of the same path
			r.observed[p] = row[2]
		}
	}
	return r
}

// colIsFileCollectedFast answers from the snapshot when it says collected;
// otherwise it asks colIsFileCollected.
func colIsFileCollectedFast(e *store.ColEnv, db *platform.SqlDB, rows *colCollectedRows, path string) bool {
	if rows != nil {
		if at, ok := rows.at[path]; ok {
			obs, has := rows.observed[path]
			var observed *any
			if has {
				observed = &obs
			}
			if colCollectedSince(e, db, path, at, observed) {
				return true
			}
		}
	}
	return colIsFileCollected(e, db, path)
}

// colCollectedSince is the rest of _is_file_collected once the collected_at
// of path is known: no file (or subagent file) changed after it. observed is
// session_log.transcript_mtime when the caller has it (nil: queried).
func colCollectedSince(e *store.ColEnv, db *platform.SqlDB, path string, at any, observed *any) bool {
	collected, ok := colParseCollected(e, at)
	if !ok {
		return false
	}
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	if st.Size() > colLargeBytes {
		if observed == nil {
			obs, err := db.QueryRow("SELECT transcript_mtime FROM session_log WHERE jsonl_path=?", path)
			colMust(err)
			if obs != nil {
				observed = &obs[0]
			}
		}
		if observed != nil && !colSameMtime(*observed, colStatMtime(st)) {
			return false
		}
	}
	for _, p := range append([]string{path}, colFindSubagentJSONL(path)...) {
		ps, err := os.Stat(p)
		if err != nil {
			return false
		}
		if !collected.notAfter(colStatMtime(ps)) {
			return false
		}
		if ps.Size() > colLargeBytes && colTSNeedsResume(p) {
			return false // the index is behind: the file is parsed (through the index) again
		}
	}
	return true
}

// colSameMtime is `observed == st_mtime` for a stored transcript_mtime.
func colSameMtime(v any, m float64) bool {
	switch x := v.(type) {
	case float64:
		return x == m
	case int64:
		return float64(x) == m && x == int64(m)
	}
	return false
}

// colScoreSessionQuality is score_session_quality(parsed): (quality_score
// to store, quality_grade). Python stores sq["score"] only when measured.
func colScoreSessionQuality(e *store.ColEnv, parsed pyx.JsonObj) (any, any) {
	ct := colGet(parsed, "context_tokens")
	var tokens *pyx.Num
	switch ct.(type) {
	case bool, nil:
	default:
		if n, ok := colNum(ct); ok && pyx.GT(n, pyx.I(0)) {
			tokens = &n
		}
	}
	if tokens == nil {
		// session_quality(unmeasured): compute_quality_score of the empty data
		// grades "?" and the score is never stored.
		return nil, "?"
	}
	qd := &quality.PtQualityData{ContextTokens: tokens}
	if m := colGet(parsed, "model"); m != nil {
		s, ok := m.(string)
		if !ok {
			store.ColFail("quality_model_not_str")
		}
		qd.Model = &s
	}
	if w := colGet(parsed, "model_context_window"); w != nil {
		n, ok := colNum(w)
		if !ok || n.IsF {
			store.ColFail("quality_context_window_not_int")
		}
		qd.ModelContextWindow = &n.I
	}
	c, ok := colNum(colGetDef(parsed, "compactions", int64(0)))
	if !ok || c.IsF {
		store.ColFail("quality_compactions_not_int")
	}
	qd.Compactions = c.I
	res, ok := quality.ComputeQualityScore(e.Env, qd, "")
	if !ok {
		store.ColFail("quality_score_unsure")
	}
	grade := colGet(res, "grade")
	if m, _ := colGet(res, "measured").(bool); m {
		return colGet(res, "score"), grade
	}
	return nil, grade
}

// colSessionStaleWasteTokens is _session_stale_waste_tokens(path).
func colSessionStaleWasteTokens(e *store.ColEnv, path string) int64 {
	qd, reason, raised, ok := quality.ParseJSONLForQualityLenient(e.Env, path)
	if !ok {
		store.ColFail("stale_waste_quality_parse_unsure")
	}
	if raised || reason != "" || qd == nil {
		return 0 // ParseFailure, or an exception: caught, 0
	}
	_, _, waste := quality.PtDetectStaleReads(qd)
	return waste
}

var colRuntimeChecked bool

// colDetectRuntime is runtime_env.detect_runtime() (lru_cached: the warning
// for an unknown override is printed once per process).
func colDetectRuntime(e *store.ColEnv) string {
	if !colRuntimeChecked {
		colRuntimeChecked = true
		v, _ := e.LookupEnv("TOKEN_OPTIMIZER_RUNTIME")
		o := pyx.PtQLower(pyx.StripSpace(v))
		if o != "" && o != "claude" {
			e.Warning("[Token Optimizer] ignoring TOKEN_OPTIMIZER_RUNTIME=" + pyx.ReprStr(pyx.RuneHead(o, 40)) +
				": accepted values are claude; this build supports Claude Code only.\n")
		}
	}
	return "claude"
}

// colMustKey is parsed[key] (KeyError hands off).
func colMustKey(o pyx.JsonObj, k string) any {
	v, ok := pyx.JsonObjGet(o, k)
	if !ok {
		store.ColFail("parsed_key_error_" + k)
	}
	return v
}

// colAddCounts is `for k, n in add.items(): parsed[key][k] = parsed[key].get(k, 0) + n`.
func colAddCounts(parsed pyx.JsonObj, key string, add pyx.JsonObj) pyx.JsonObj {
	if len(add) == 0 {
		return parsed
	}
	d, ok := colMustKey(parsed, key).(pyx.JsonObj)
	if !ok {
		store.ColFail("parsed_counts_not_a_dict")
	}
	for _, kv := range add {
		d = quality.JsonObjSet(d, kv.K, colAddNum(colGetDef(d, kv.K, int64(0)), kv.V))
	}
	return quality.JsonObjSet(parsed, key, d)
}

const colSessionLogInsert = `INSERT INTO session_log
               (jsonl_path, date, project, duration_minutes, input_tokens,
                output_tokens, message_count, api_calls, cache_hit_rate,
                cache_create_1h_tokens, cache_create_5m_tokens, cache_ttl_scanned,
                avg_call_gap_seconds, max_call_gap_seconds, p95_call_gap_seconds,
                skills_json, subagents_json, tool_calls_json, model_usage_json,
                    all_model_usage_json, model_usage_breakdown_json, version, slug, topic, collected_at,
                    quality_score, quality_grade, stale_waste_tokens, is_sidechain,
                    sidechain_reason, reported_input_tokens, reported_output_tokens,
                    reported_model_usage_json, platform, session_uuid, daily_usage_json`

const colSessionLogValues = `)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`

const colSessionLogUpdate = `)
               ON CONFLICT(jsonl_path) DO UPDATE SET
               date=excluded.date,
               project=excluded.project,
               duration_minutes=excluded.duration_minutes,
               input_tokens=excluded.input_tokens,
               output_tokens=excluded.output_tokens,
               message_count=excluded.message_count,
               api_calls=excluded.api_calls,
               cache_hit_rate=excluded.cache_hit_rate,
               cache_create_1h_tokens=excluded.cache_create_1h_tokens,
               cache_create_5m_tokens=excluded.cache_create_5m_tokens,
               cache_ttl_scanned=excluded.cache_ttl_scanned,
               avg_call_gap_seconds=excluded.avg_call_gap_seconds,
               max_call_gap_seconds=excluded.max_call_gap_seconds,
               p95_call_gap_seconds=excluded.p95_call_gap_seconds,
               skills_json=excluded.skills_json,
               subagents_json=excluded.subagents_json,
               tool_calls_json=excluded.tool_calls_json,
               model_usage_json=excluded.model_usage_json,
               all_model_usage_json=excluded.all_model_usage_json,
               model_usage_breakdown_json=excluded.model_usage_breakdown_json,
               version=excluded.version,
               slug=excluded.slug,
               topic=excluded.topic,
               collected_at=excluded.collected_at,
               quality_score=excluded.quality_score,
               quality_grade=excluded.quality_grade,
               stale_waste_tokens=excluded.stale_waste_tokens,
               is_sidechain=excluded.is_sidechain,
               sidechain_reason=excluded.sidechain_reason,
               reported_input_tokens=excluded.reported_input_tokens,
               reported_output_tokens=excluded.reported_output_tokens,
               reported_model_usage_json=excluded.reported_model_usage_json,
               platform=excluded.platform,
               session_uuid=COALESCE(excluded.session_uuid, session_log.session_uuid),
               daily_usage_json=excluded.daily_usage_json`

const colSessionLogWhere = `
               WHERE session_log.collected_at IS NULL
                  OR excluded.collected_at >= session_log.collected_at`

// colAbort is the `conn.rollback(); parse_truncated = True; break` of a
// session_write that returned None.
func colAbort(db *platform.SqlDB, out *colLoopOut) {
	colMust(db.Rollback())
	out.ParseTruncated = true
}

// colRederivedTables are the tables besides session_log that a re-parse of
// the transcripts fills again. Hook-recorded savings (savings_events,
// compression_events, counted_reread) are not among them: no transcript can
// bring them back (upstream 98e1b125, R14).
var colRederivedTables = []string{"session_log_aliases", "usage_request_claims", "daily_stats", "model_daily",
	"skill_daily", "subagent_daily"}

// colRebuildWipe clears what `collect --rebuild` re-derives from transcripts.
func colRebuildWipe(db *platform.SqlDB) {
	// Mark the version first so a killed process does not trigger it again.
	_, err := db.Exec("PRAGMA user_version = 3")
	colMust(err)
	_, err = colSLExec(db, "DELETE FROM session_log", []any{}, nil)
	colMust(err)
	for _, t := range colRederivedTables {
		_, err := db.Exec("DELETE FROM " + t)
		colMust(err)
	}
	colMust(db.Commit())
}

// colCore is sessions.py:2232-2621: migrations, rebuild wipe, dedupe and the
// per-file loop. Leaves the transaction open for the steps that follow.
func colCore(e *store.ColEnv) colLoopOut {
	db := e.DB
	var out colLoopOut
	cols, err := store.ColTableColumns(db, "session_log")
	colMust(err)
	opt := colLogCols{cols["origin"], cols["usage_parser_version"], cols["messages_version"]}

	rebuild := e.Rebuild
	if colUserVersionBelow(db, 2) {
		colMigrateModelDaily(e, db) // prints the --rebuild hint when not quiet
	}
	if colUserVersionBelow(db, 3) {
		colMigrateStreamingDedup(e, db)
		rebuild, out.Rebuild = true, true
	}
	// A rebuild re-derives what the transcripts hold, so with no transcript it
	// changes nothing (upstream R14).
	files := colDepFindAllJSONL(e)
	if rebuild && len(files) > 0 {
		if !e.Quiet {
			colEnvPrint(e, "[Token Optimizer] Rebuilding trends DB (re-parsing all sessions)...")
		}
		colRebuildWipe(db)
	}
	if len(files) == 0 {
		colStampUnsharedMessages(e, db) // needs no transcript
		out.NoFiles = true
		return out
	}
	colDedupeSessionRows(db)

	live := colLiveUsageOwners(db)
	lv := &colLive{m: live, dv: colDataVersion(db)}
	colStampUnsharedMessages(e, db)
	stale := colStaleUsageRowPaths(db)
	budgets := budgets(e)
	hasDeadline := budgets.ParseSeconds != 0
	deadline := 0.0
	if hasDeadline {
		deadline = monotonic(e) + budgets.ParseSeconds
	}
	maxPerRun := quality.IntEnv(e.Env, "TOKEN_OPTIMIZER_COLLECT_MAX_PER_RUN", colCollectMaxPerRun)

	// Every transcript commits its own writes before the next one is parsed
	// (Python committed every 200), so the trends.db write lock is never held
	// across a parse and hook writers wait for one file's writes at most. A
	// killed collect keeps the files it committed; the next run goes on with
	// the rest (each file's writes are idempotent).
	colCommitFile(db)
	collected := colLoadCollectedRows(db) // two queries instead of two per transcript
	newCount := int64(0)
	for _, f := range files {
		path := f.Path
		if colIsFileCollectedFast(e, db, collected, path) && !stale[path] {
			continue
		}
		if budgets.CountCapped && maxPerRun != 0 && !rebuild && newCount >= maxPerRun {
			out.ParseTruncated = true
			break
		}
		if hasDeadline && !rebuild && monotonic(e) > deadline {
			out.ParseTruncated = true
			break
		}
		counted := colIngest(e, db, f, &out, lv, rebuild, opt)
		colCommitFile(db)
		if !counted {
			if out.ParseTruncated {
				break
			}
			continue
		}
		newCount++
	}
	out.NewCount = int(newCount)
	return out
}

// colOwnerHasClaims says whether owner holds claims (true when it cannot
// tell, so the DELETE still runs).
func colOwnerHasClaims(db *platform.SqlDB, ownerHash int64) bool {
	row, err := db.QueryRow("SELECT 1 FROM usage_request_claims WHERE owner_hash = ? LIMIT 1", ownerHash)
	return err != nil || row != nil
}

// colLive is the loop's live usage owners (colLiveUsageOwners) and the
// PRAGMA data_version they were read at.
type colLive struct {
	m  map[int64]bool
	dv int64
}

// colDataVersion is PRAGMA data_version: it changes when another connection
// commits (-1 when it cannot be read, which forces the next refresh).
func colDataVersion(db *platform.SqlDB) int64 {
	row, err := db.QueryRow("PRAGMA data_version")
	if err != nil || row == nil {
		return -1
	}
	n, ok := platform.SqlColInt(row[0])
	if !ok {
		return -1
	}
	return n
}

// refresh adds the owners another collect made live since lv was read (its
// session rows are committed). False when nothing was committed since.
func (lv *colLive) refresh(db *platform.SqlDB) bool {
	dv := colDataVersion(db)
	if dv == lv.dv && dv != -1 {
		return false
	}
	for h := range colLiveUsageOwners(db) {
		lv.m[h] = true
	}
	lv.dv = dv
	return true
}

// colBeginWrite opens the write transaction in which a transcript's claims
// are read and its rows written (BEGIN IMMEDIATE, so a concurrent collect
// waits until this one commits and then reads its claims). Lock contention
// is retried as a session_log write is; false when it outlasts that budget.
func colBeginWrite(db *platform.SqlDB) bool {
	colCommitFile(db)
	_, ok, err := store.ColSessionWriteErr(db, "BEGIN IMMEDIATE", nil, nil, store.ColSessionWriteBudget)
	if err != nil {
		store.ColDBFail(err)
	}
	return ok
}

// colCommitFile commits what collect wrote so far. A database error leaves the
// transaction to the next commit (the batch commit of the Python loop ignored
// it the same way).
func colCommitFile(db *platform.SqlDB) {
	if err := db.Commit(); err != nil && store.ColDBErr(err) == nil {
		panic(err)
	}
}

// colLogCols says which optional session_log columns this database has.
type colLogCols struct{ origin, usageVersion, messagesVersion bool }

// colIngest is one iteration of the loop after the budget checks; false when
// the file was not counted (continue), with out.ParseTruncated set for a break.
func colIngest(e *store.ColEnv, db *platform.SqlDB, f colFile, out *colLoopOut, lv *colLive, rebuild bool, opt colLogCols) bool {
	path := f.Path
	started := pyx.PtPyNowISO(time.Now())
	raw := colParse(e, path)
	if !store.ColTruthy(raw) {
		colStampUsageParserVersion(db, path)
		return false
	}
	// Rollups must not mutate the parser cache.
	parsed := colDeepCopy(raw).(pyx.JsonObj)
	owner := colUsageOwnerID(path)

	subs := colDepSessionSubagentFiles(e, path)
	metrics := colSessionDailyMetrics(e, parsed, subs)
	for _, s := range subs {
		sk, ag := colDepExtractSkillsAndAgents(e, s)
		parsed = colAddCounts(parsed, "skills_used", sk)
		parsed = colAddCounts(parsed, "subagents_used", ag)
	}

	mu, ok := colMustKey(parsed, "model_usage").(pyx.JsonObj)
	if !ok {
		store.ColFail("model_usage_not_a_dict")
	}
	allMU := colCopyObj(mu)
	for _, s := range subs {
		sp := colParse(e, s)
		if !store.ColTruthy(sp) {
			continue
		}
		if smu := colGet(sp, "model_usage"); store.ColTruthy(smu) {
			o, ok := smu.(pyx.JsonObj)
			if !ok {
				store.ColFail("model_usage_not_a_dict")
			}
			for _, kv := range o {
				if strings.HasPrefix(kv.K, "<") {
					continue
				}
				allMU = quality.JsonObjSet(allMU, kv.K, colAddNum(colGetDef(allMU, kv.K, int64(0)), kv.V))
			}
		}
		for _, k := range []string{"total_input_tokens", "total_output_tokens", "total_cache_create_1h", "total_cache_create_5m"} {
			parsed = quality.JsonObjSet(parsed, k, colAddNum(colOr(colGet(parsed, k), int64(0)), colOr(colGet(sp, k), int64(0))))
		}
	}

	merged := colSessionMergedRequests(e, path, parsed, subs)
	hasCopies := len(colDepSessionCopyFiles(e, path)) > 0
	var dailyUsage pyx.JsonObj
	if merged == nil {
		dailyUsage = colSessionDailyUsage(e, path, parsed, subs, true, nil, nil)
	}
	// What does not depend on the claims is read before the write lock is
	// taken (the stale-waste scan reads the transcript: seconds on a large
	// session). Netting changes none of the fields scoring reads.
	score, grade := colScoreSessionQuality(e, parsed)
	staleWaste := colSessionStaleWasteTokens(e, path)
	platform := colGet(parsed, "runtime")
	if !store.ColTruthy(platform) {
		platform = colDetectRuntime(e)
	}

	// From here to the caller's commit one write transaction: the claims are
	// read, netted and written with no other collect writing in between, so
	// two collects of a session and its fork cannot both find a shared
	// request unclaimed.
	if !colBeginWrite(db) {
		colAbort(db, out)
		return false
	}
	live := lv.m
	var counted, own map[string]*colShare
	var retained *colReqs
	if merged != nil {
		ownerHash := colStableHash63(owner)
		if live[ownerHash] {
			retained = colRetainedRequests(db, owner, merged.keys)
		} else if colOwnerHasClaims(db, ownerHash) {
			if _, err := db.Exec("DELETE FROM usage_request_claims WHERE owner_hash = ?", ownerHash); err != nil && store.ColDBErr(err) == nil {
				panic(err)
			}
		}
		var unknown bool
		counted, own, unknown = colClaimStateUnknown(db, owner, merged.keys, live)
		if unknown && lv.refresh(db) {
			// A claim of an owner another collect ingested after live was read.
			counted, own, _ = colClaimStateUnknown(db, owner, merged.keys, live)
		}
		if len(counted) > 0 || len(own) > 0 {
			raw := colReqsOf(colGet(parsed, "request_usage"))
			merged = colNetOfCounted(merged, counted, own)
			parsed = colParsedNetOfCounted(parsed, counted, own)
			// A reply this copy replays leaves the day's messages with its dollars.
			metrics = colNetReplayedMessages(metrics, raw, colReqsOf(colGet(parsed, "request_usage")))
		}
		if retained.len() > 0 {
			merged = colMergeReqs(merged, retained)
			parsed = colParsedWithRequests(parsed, colMergeReqs(colReqsOf(colGet(parsed, "request_usage")), retained))
		}
	}
	if merged != nil {
		dailyUsage = colClaimDailyUsage(merged)
	}
	if len(subs) > 0 || len(counted) > 0 || retained.len() > 0 || len(own) > 0 || hasCopies {
		if merged != nil {
			var in, outTok, c1h, c5m int64
			allMU = pyx.JsonObj{}
			for _, k := range merged.keys {
				u := merged.m[k]
				in += colIntOrZero(u, "inp") + colIntOrZero(u, "cr") + colIntOrZero(u, "cc")
				outTok += colIntOrZero(u, "out")
				c1h += colIntOrZero(u, "cc_1h")
				c5m += colIntOrZero(u, "cc_5m")
			}
			parsed = quality.JsonObjSet(parsed, "total_input_tokens", in)
			parsed = quality.JsonObjSet(parsed, "total_output_tokens", outTok)
			parsed = quality.JsonObjSet(parsed, "total_cache_create_1h", c1h)
			parsed = quality.JsonObjSet(parsed, "total_cache_create_5m", c5m)
			for _, k := range merged.keys {
				u := merged.m[k]
				if colNetRequestIsEmpty(u) {
					continue
				}
				model, ok := colOr(colGet(u, "model"), "unknown").(string)
				if !ok {
					store.ColFail("request_model_not_str")
				}
				if strings.HasPrefix(model, "<") {
					continue
				}
				prev := colGetDef(allMU, model, int64(0))
				allMU = quality.JsonObjSet(allMU, model, colAddNum(prev, colIntOrZero(u, "inp")+colIntOrZero(u, "cc")+colIntOrZero(u, "out")))
			}
		}
	}

	parentDaily := colOr(colGet(parsed, "daily_usage"), pyx.JsonObj{})
	bounds := colActivityBounds(dailyUsage, parentDaily, metrics)
	date := ""
	if len(bounds) > 0 {
		date = bounds[len(bounds)-1]
	}
	skillsUsed := colMustKey(parsed, "skills_used")
	subagentsUsed := colMustKey(parsed, "subagents_used")

	uuid := colCanonicalUUID(path)
	rowOrigin := colDepRunOrigin(e)
	var other [][]any
	if uuid != "" {
		var err error
		other, err = db.Query("SELECT id, message_count, input_tokens, output_tokens FROM session_log "+
			"WHERE session_uuid = ? AND jsonl_path != ?", uuid, path)
		colMust(err)
		row, err := db.QueryRow("SELECT 1 FROM session_log WHERE session_uuid = ? AND origin = 'cloud' LIMIT 1", uuid)
		if err != nil {
			if store.ColDBErr(err) == nil {
				panic(err)
			}
		} else if row != nil {
			rowOrigin = "cloud"
		}
		mine := colSessionRank(colGet(parsed, "message_count"), colGet(parsed, "total_input_tokens"), colGet(parsed, "total_output_tokens"))
		for _, r := range other {
			if colSessionRank(r[1], r[2], r[3]).cmp(mine) < 0 {
				continue
			}
			// A tie keeps the stored copy, matching _dedupe_session_rows.
			_, err := db.Exec("INSERT OR REPLACE INTO session_log_aliases (jsonl_path, session_uuid, collected_at) "+
				"VALUES (?, ?, ?)", path, uuid, started)
			colMust(err)
			_, ok, err := colSW(db, "UPDATE session_log SET daily_usage_json = NULL WHERE session_uuid = ? AND jsonl_path != ?",
				[]any{uuid, path}, nil)
			if err != nil {
				store.ColDBFail(err)
			}
			if !ok {
				colAbort(db, out)
				return false
			}
			colStampUsageParserVersion(db, path)
			return false
		}
	}

	oCol, oMark, oUpd := "", "", ""
	var oVal []any
	if opt.origin {
		oCol += ", origin"
		oMark += ", ?"
		oVal = append(oVal, rowOrigin)
		oUpd += ",\n               origin=COALESCE(session_log.origin, excluded.origin)"
	}
	if opt.usageVersion {
		oCol += ", usage_parser_version"
		oMark += ", ?"
		oVal = append(oVal, int64(colUsageParserVersion))
		oUpd += ",\n               usage_parser_version=excluded.usage_parser_version"
	}
	if opt.messagesVersion {
		oCol += ", messages_version"
		oMark += ", ?"
		oVal = append(oVal, int64(colMessagesVersion))
		oUpd += ",\n               messages_version=excluded.messages_version"
	}
	sidechain := int64(0)
	if store.ColTruthy(colGet(parsed, "is_sidechain")) {
		sidechain = 1
	}
	var uuidArg any
	if uuid != "" {
		uuidArg = uuid
	}
	args := []any{
		path, date, f.Project,
		colMustKey(parsed, "duration_minutes"),
		colMustKey(parsed, "total_input_tokens"),
		colMustKey(parsed, "total_output_tokens"),
		colMustKey(parsed, "message_count"),
		colGetDef(parsed, "api_calls", int64(0)),
		colMustKey(parsed, "cache_hit_rate"),
		colGetDef(parsed, "total_cache_create_1h", int64(0)),
		colGetDef(parsed, "total_cache_create_5m", int64(0)),
		int64(1),
		colGet(parsed, "avg_call_gap_seconds"),
		colGet(parsed, "max_call_gap_seconds"),
		colGet(parsed, "p95_call_gap_seconds"),
		colDumps(skillsUsed),
		colDumps(subagentsUsed),
		colDumps(colMustKey(parsed, "tool_calls")),
		colDumps(colMustKey(parsed, "model_usage")),
		colDumps(allMU),
		colDumps(colGetDef(parsed, "model_usage_breakdown", pyx.JsonObj{})),
		colMustKey(parsed, "version"),
		colGet(parsed, "slug"),
		colGet(parsed, "topic"),
		started,
		score,
		grade,
		staleWaste,
		sidechain,
		colGet(parsed, "sidechain_reason"),
		colPyInt(colGetDef(parsed, "reported_input_tokens", int64(0))),
		colPyInt(colGetDef(parsed, "reported_output_tokens", int64(0))),
		colDumps(colGetDef(parsed, "reported_model_usage", pyx.JsonObj{})),
		platform,
		uuidArg,
		colDumps(dailyUsage),
	}
	args = append(args, oVal...)
	sql := colSessionLogInsert + oCol + colSessionLogValues + oMark + colSessionLogUpdate + oUpd + colSessionLogWhere
	n, ok, err := colSW(db, sql, args, nil)
	if err != nil {
		store.ColDBFail(err)
	}
	if !ok {
		colAbort(db, out)
		return false
	}
	if n != 1 {
		return false
	}

	callReqs := merged
	if callReqs.len() == 0 {
		callReqs = colReqsOf(colGet(parsed, "request_usage"))
	}
	calls := colDailyCalls(parsed, callReqs)
	var first, last any
	if len(bounds) > 0 {
		first, last = bounds[0], bounds[len(bounds)-1]
	}
	_, ok, err = colSW(db, "UPDATE session_log SET first_activity_day=?, last_activity_day=?, transcript_mtime=?, "+
		"parent_daily_usage_json=?, daily_calls_json=?, daily_metrics_json=? WHERE jsonl_path=?",
		[]any{first, last, f.Mtime, colDumps(parentDaily), colDumps(calls), colDumps(metrics), path}, nil)
	if err != nil {
		store.ColDBFail(err)
	}
	if !ok {
		colAbort(db, out)
		return false
	}
	if merged != nil {
		colClaimRequests(db, owner, merged)
		live[colStableHash63(owner)] = true
		live[colStableHash63(path)] = true
	}
	if uuid != "" {
		// Retire the older copies only now that this row has landed.
		if len(other) > 0 {
			losers, err := db.Query("SELECT jsonl_path, collected_at FROM session_log WHERE session_uuid = ? AND jsonl_path != ?", uuid, path)
			colMust(err)
			aliasRows := make([][]any, len(losers))
			for i, r := range losers {
				aliasRows[i] = []any{r[0], uuid, r[1]}
			}
			colMust(colClaimExecMany(db, "INSERT OR REPLACE INTO session_log_aliases (jsonl_path, session_uuid, collected_at) "+
				"VALUES (?, ?, ?)", aliasRows))
			ids := make([][]any, len(other))
			for i, r := range other {
				ids[i] = []any{r[0]}
			}
			_, ok, err := colSW(db, "DELETE FROM session_log WHERE id = ?", nil, ids)
			if err != nil {
				store.ColDBFail(err)
			}
			if !ok {
				colAbort(db, out)
				return false
			}
		}
		_, err := db.Exec("DELETE FROM session_log_aliases WHERE jsonl_path = ?", path)
		colMust(err)
	}
	return true
}

package collect

// col_loop.go: the per-file ingest of collect_sessions, i.e. colStepCore.
// Port of skills/token-optimizer/scripts/_measure/sessions.py:2230-2621 (the
// pre-loop migrations, the dedupe and the file loop with its budgets) and _is_file_collected (1242), plus what the loop calls elsewhere:
// sessions.score_session_quality (1134) -> quality_continuity.session_quality,
// quality_archive._session_stale_waste_tokens (882), runtime_env.detect_runtime
// (423). store.ColStepAggregates (= _rebuild_aggregate_tables) is installed here too.

import (
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	colStepCore = ColCore
	store.ColStepAggregates = func(e *store.ColEnv) { RebuildAggregateTables(e.DB) }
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
		// over the C runtime's zone, ported as ledger.ColCtdLocalToSeconds.
		if _, set := e.LookupEnv("TZ"); !set {
			if w, err := time.ParseInLocation(layout, s, time.UTC); err == nil && w.Nanosecond()%1000 == 0 {
				if sec, ok := ledger.ColCtdLocalToSeconds(w.Unix(), false); ok {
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

// IsFileCollected is _is_file_collected(conn, path, check_mtime=True).
func IsFileCollected(e *store.ColEnv, db *platform.SQLDB, path string) bool {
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
// path (session_log first, as IsFileCollected looks them up), read once
// before the file loop. A path's collected_at only moves forward and a row
// that leaves session_log becomes an alias with the same value, so a "yes"
// from this snapshot is what the live lookup would answer; anything else is
// asked live.
type colCollectedRows struct {
	at       map[string]any
	observed map[string]any // session_log.transcript_mtime
}

func LoadCollectedRows(db *platform.SQLDB) *colCollectedRows {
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

// IsFileCollectedFast answers from the snapshot when it says collected;
// otherwise it asks IsFileCollected.
func IsFileCollectedFast(e *store.ColEnv, db *platform.SQLDB, rows *colCollectedRows, path string) bool {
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
	return IsFileCollected(e, db, path)
}

// colCollectedSince is the rest of _is_file_collected once the collected_at
// of path is known: no file (or subagent file) changed after it. observed is
// session_log.transcript_mtime when the caller has it (nil: queried).
func colCollectedSince(e *store.ColEnv, db *platform.SQLDB, path string, at any, observed *any) bool {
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
		if observed != nil && !colSameMtime(*observed, keepwarm.ColStatMtime(st)) {
			return false
		}
	}
	for _, p := range append([]string{path}, FindSubagentJSONL(path)...) {
		ps, err := os.Stat(p)
		if err != nil {
			return false
		}
		if !collected.notAfter(keepwarm.ColStatMtime(ps)) {
			return false
		}
		if ps.Size() > colLargeBytes && ledger.ColTSNeedsResume(p) {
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

// ScoreSessionQuality is score_session_quality(parsed): (quality_score
// to store, quality_grade). Python stores sq["score"] only when measured.
func ScoreSessionQuality(e *store.ColEnv, parsed pyx.Dict) (any, any) {
	ct := ColGet(parsed, "context_tokens")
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
	if m := ColGet(parsed, "model"); m != nil {
		s, ok := m.(string)
		if !ok {
			store.ColFail("quality_model_not_str")
		}
		qd.Model = &s
	}
	if w := ColGet(parsed, "model_context_window"); w != nil {
		n, ok := colNum(w)
		if !ok || n.IsF {
			store.ColFail("quality_context_window_not_int")
		}
		qd.ModelContextWindow = &n.I
	}
	c, ok := colNum(GetDef(parsed, "compactions", int64(0)))
	if !ok || c.IsF {
		store.ColFail("quality_compactions_not_int")
	}
	qd.Compactions = c.I
	res, ok := quality.ComputeQualityScore(e.Env, qd, "")
	if !ok {
		store.ColFail("quality_score_unsure")
	}
	grade := ColGet(res, "grade")
	if m, _ := ColGet(res, "measured").(bool); m {
		return ColGet(res, "score"), grade
	}
	return nil, grade
}

// colSessionStaleWasteTokens is _session_stale_waste_tokens(path).
func colSessionStaleWasteTokens(e *store.ColEnv, path string) int64 {
	if waste, ok := colStalePrefetched(path); ok {
		return waste // computed ahead from the same file state (col_prefetch.go)
	}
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

// colMustKey is parsed[key] (KeyError hands off).
func colMustKey(o pyx.Dict, k string) any {
	v, ok := pyx.DictGet(o, k)
	if !ok {
		store.ColFail("parsed_key_error_" + k)
	}
	return v
}

// colAddCounts is `for k, n in add.items(): parsed[key][k] = parsed[key].get(k, 0) + n`.
func colAddCounts(parsed pyx.Dict, key string, add pyx.Dict) pyx.Dict {
	if len(add) == 0 {
		return parsed
	}
	d, ok := colMustKey(parsed, key).(pyx.Dict)
	if !ok {
		store.ColFail("parsed_counts_not_a_dict")
	}
	for _, kv := range add {
		d = quality.JsonObjSet(d, kv.K, colAddNum(GetDef(d, kv.K, int64(0)), kv.V))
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
func colAbort(db *platform.SQLDB, out *colLoopOut) {
	colMust(db.Rollback())
	out.ParseTruncated = true
}

// ColCore is the version upgrade, the dedupe and the per-file loop. Leaves the
// transaction open for the steps that follow.
//
// A rebuild (collect --rebuild) parses every transcript again, collected or
// not, and replaces each session's row in that session's own transaction.
// Nothing is deleted first: a session whose transcript is gone or cannot be
// read keeps its row and its claims, a rebuild stopped half way leaves the
// rest as it was, and rows other processes write meanwhile are not touched.
func ColCore(e *store.ColEnv) colLoopOut {
	db := e.DB
	var out colLoopOut
	cols, err := store.ColTableColumns(db, "session_log")
	colMust(err)
	opt := colLogCols{cols["origin"], cols["usage_parser_version"], cols["messages_version"]}

	rebuild := e.Rebuild
	colUpgradeHistory(e, db)
	files := ColDepFindAllJSONL(e)
	if rebuild && len(files) > 0 && !e.Quiet {
		ledger.ColEnvPrint(e, "[Token Optimizer] Rebuilding trends DB (re-parsing all sessions)...")
	}
	if len(files) == 0 {
		colStampUnsharedMessages(e, db) // needs no transcript
		out.NoFiles = true
		return out
	}
	DedupeSessionRows(db)

	live := colLiveUsageOwners(db)
	lv := &colLive{m: live, dv: colDataVersion(db)}
	colStampUnsharedMessages(e, db)
	stale := colStaleUsageRowPaths(db)
	budgets := budgets(e)
	hasDeadline := budgets.ParseSeconds != 0
	deadline := 0.0
	if hasDeadline {
		deadline = ledger.Monotonic(e) + budgets.ParseSeconds
	}
	maxPerRun := quality.IntEnv(e.Env, "TOKEN_OPTIMIZER_COLLECT_MAX_PER_RUN", colCollectMaxPerRun)

	// Every transcript commits its own writes before the next one is parsed
	// (Python committed every 200), so the trends.db write lock is never held
	// across a parse and hook writers wait for one file's writes at most. A
	// killed collect keeps the files it committed; the next run goes on with
	// the rest (each file's writes are idempotent).
	colCommitFile(db)
	collected := &colCollectedRows{} // a rebuild takes no transcript as collected
	if !rebuild {
		collected = LoadCollectedRows(db) // two queries instead of two per transcript
	}
	pre := colStartLoopPrefetch(e, files, collected, stale)
	defer pre.stop()
	newCount := int64(0)
	for i, f := range files {
		pre.reached(i)
		path := f.Path
		if !rebuild && IsFileCollectedFast(e, db, collected, path) && !stale[path] {
			continue
		}
		if budgets.CountCapped && maxPerRun != 0 && !rebuild && newCount >= maxPerRun {
			out.ParseTruncated = true
			break
		}
		if hasDeadline && !rebuild && ledger.Monotonic(e) > deadline {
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
	pre.stop()
	out.NewCount = int(newCount)
	return out
}

// colOwnerHasClaims says whether owner holds claims (true when it cannot
// tell, so the DELETE still runs).
func colOwnerHasClaims(db *platform.SQLDB, ownerHash int64) bool {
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
func colDataVersion(db *platform.SQLDB) int64 {
	row, err := db.QueryRow("PRAGMA data_version")
	if err != nil || row == nil {
		return -1
	}
	n, ok := platform.SQLColInt(row[0])
	if !ok {
		return -1
	}
	return n
}

// refresh adds the owners another collect made live since lv was read (its
// session rows are committed). False when nothing was committed since.
func (lv *colLive) refresh(db *platform.SQLDB) bool {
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
func colBeginWrite(db *platform.SQLDB) bool {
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
func colCommitFile(db *platform.SQLDB) {
	if err := db.Commit(); err != nil && store.ColDBErr(err) == nil {
		panic(err)
	}
}

// colReadable says whether path can be read now: a file another program locked
// may still open.
func colReadable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Read(make([]byte, 1))
	return err == nil || err == io.EOF
}

// colIndexedWhole says whether every file of a session was read to its end:
// the transcript, its subagents' and its copies'.
func colIndexedWhole(path string, subs, copies []string) bool {
	for _, p := range slices.Concat([]string{path}, subs, copies) {
		if ledger.ColTSNeedsResume(p) {
			return false
		}
	}
	return true
}

// colHasRow says whether the transcript already has a session row (true when it
// cannot tell).
func colHasRow(db *platform.SQLDB, path string) bool {
	row, err := db.QueryRow("SELECT 1 FROM session_log WHERE jsonl_path = ? LIMIT 1", path)
	return err != nil || row != nil
}

// colLogCols says which optional session_log columns this database has.
type colLogCols struct{ origin, usageVersion, messagesVersion bool }

// colIngest is one iteration of the loop after the budget checks; false when
// the file was not counted (continue), with out.ParseTruncated set for a break.
func colIngest(e *store.ColEnv, db *platform.SQLDB, f ColFile, out *colLoopOut, lv *colLive, rebuild bool, opt colLogCols) bool {
	path := f.Path
	started := pyx.PyNowISO(time.Now())
	subs := ColDepSessionSubagentFiles(e, path)
	copies := ColDepSessionCopyFiles(e, path)
	for _, p := range slices.Concat([]string{path}, subs, copies) {
		if _, err := os.Stat(p); err == nil && !colReadable(p) {
			return false // the readable part is not the session; the next run tries again
		}
	}
	raw := Parse(e, path)
	if !store.ColTruthy(raw) {
		colStampUsageParserVersion(db, path)
		return false
	}
	// Rollups must not mutate the parser cache.
	parsed := ledger.ColDeepCopy(raw).(pyx.Dict)
	owner := colUsageOwnerID(path)

	if (rebuild || colHasRow(db, path)) && !colIndexedWhole(path, subs, copies) {
		return false // the indexed part would replace the whole session
	}
	metrics := SessionDailyMetrics(e, parsed, subs)
	for _, s := range subs {
		sk, ag := colDepExtractSkillsAndAgents(e, s)
		parsed = colAddCounts(parsed, "skills_used", sk)
		parsed = colAddCounts(parsed, "subagents_used", ag)
	}

	mu, ok := colMustKey(parsed, "model_usage").(pyx.Dict)
	if !ok {
		store.ColFail("model_usage_not_a_dict")
	}
	allMU := ledger.ColCopyObj(mu)
	for _, s := range subs {
		sp := Parse(e, s)
		if !store.ColTruthy(sp) {
			continue
		}
		if smu := ColGet(sp, "model_usage"); store.ColTruthy(smu) {
			o, ok := smu.(pyx.Dict)
			if !ok {
				store.ColFail("model_usage_not_a_dict")
			}
			for _, kv := range o {
				if strings.HasPrefix(kv.K, "<") {
					continue
				}
				allMU = quality.JsonObjSet(allMU, kv.K, colAddNum(GetDef(allMU, kv.K, int64(0)), kv.V))
			}
		}
		for _, k := range []string{"total_input_tokens", "total_output_tokens", "total_cache_create_1h", "total_cache_create_5m"} {
			parsed = quality.JsonObjSet(parsed, k, colAddNum(ledger.ColOr(ColGet(parsed, k), int64(0)), ledger.ColOr(ColGet(sp, k), int64(0))))
		}
	}

	merged := SessionMergedRequests(e, path, parsed, subs)
	hasCopies := len(copies) > 0
	var dailyUsage pyx.Dict
	if merged == nil {
		dailyUsage = SessionDailyUsage(e, path, parsed, subs, true, nil, nil)
	}
	// What does not depend on the claims is read before the write lock is
	// taken (the stale-waste scan reads the transcript: seconds on a large
	// session). Netting changes none of the fields scoring reads.
	score, grade := ScoreSessionQuality(e, parsed)
	staleWaste := colSessionStaleWasteTokens(e, path)
	platform := ColGet(parsed, "runtime")
	if !store.ColTruthy(platform) {
		platform = keepwarm.ColDetectRuntime(e)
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
	var counted, own map[string]*ColShare
	var retained *colReqs
	if merged != nil {
		ownerHash := StableHash63(owner)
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
			raw := ReqsOf(ColGet(parsed, "request_usage"))
			merged = colNetOfCounted(merged, counted, own)
			parsed = ParsedNetOfCounted(parsed, counted, own)
			// A reply this copy replays leaves the day's messages with its dollars.
			metrics = colNetReplayedMessages(metrics, raw, ReqsOf(ColGet(parsed, "request_usage")))
		}
		if retained.len() > 0 {
			merged = colMergeReqs(merged, retained)
			parsed = colParsedWithRequests(parsed, colMergeReqs(ReqsOf(ColGet(parsed, "request_usage")), retained))
		}
	}
	if merged != nil {
		dailyUsage = ClaimDailyUsage(merged)
	}
	if len(subs) > 0 || len(counted) > 0 || retained.len() > 0 || len(own) > 0 || hasCopies {
		if merged != nil {
			var in, outTok, c1h, c5m int64
			allMU = pyx.Dict{}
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
				model, ok := ledger.ColOr(ColGet(u, "model"), "unknown").(string)
				if !ok {
					store.ColFail("request_model_not_str")
				}
				if strings.HasPrefix(model, "<") {
					continue
				}
				prev := GetDef(allMU, model, int64(0))
				allMU = quality.JsonObjSet(allMU, model, colAddNum(prev, colIntOrZero(u, "inp")+colIntOrZero(u, "cc")+colIntOrZero(u, "out")))
			}
		}
	}

	parentDaily := ledger.ColOr(ColGet(parsed, "daily_usage"), pyx.Dict{})
	bounds := ActivityBounds(dailyUsage, parentDaily, metrics)
	date := ""
	if len(bounds) > 0 {
		date = bounds[len(bounds)-1]
	}
	skillsUsed := colMustKey(parsed, "skills_used")
	subagentsUsed := colMustKey(parsed, "subagents_used")

	uuid := CanonicalUUID(path)
	rowOrigin := colDepRunOrigin(e)
	var other [][]any
	if uuid != "" {
		var err error
		other, err = db.Query("SELECT id, message_count, input_tokens, output_tokens, jsonl_path FROM session_log "+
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
		mine := SessionRank(ColGet(parsed, "message_count"), ColGet(parsed, "total_input_tokens"), ColGet(parsed, "total_output_tokens"))
		for _, r := range other {
			if SessionRank(r[1], r[2], r[3]).Cmp(mine) < 0 {
				continue
			}
			// A tie keeps the stored copy, matching _dedupe_session_rows.
			_, err := db.Exec("INSERT OR REPLACE INTO session_log_aliases (jsonl_path, session_uuid, collected_at) "+
				"VALUES (?, ?, ?)", path, uuid, started)
			colMust(err)
			// The daily backfill reads a stored copy's days again, now with this
			// one. A copy whose transcript cannot be read keeps the days it has.
			for _, o := range other {
				if p, isStr := o[4].(string); !isStr || !colReadable(p) || !store.ColTruthy(Parse(e, p)) {
					continue
				}
				_, ok, err := colSW(db, "UPDATE session_log SET daily_usage_json = NULL WHERE id = ?", []any{o[0]}, nil)
				if err != nil {
					store.ColDBFail(err)
				}
				if !ok {
					colAbort(db, out)
					return false
				}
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
	if store.ColTruthy(ColGet(parsed, "is_sidechain")) {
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
		GetDef(parsed, "api_calls", int64(0)),
		colMustKey(parsed, "cache_hit_rate"),
		GetDef(parsed, "total_cache_create_1h", int64(0)),
		GetDef(parsed, "total_cache_create_5m", int64(0)),
		int64(1),
		ColGet(parsed, "avg_call_gap_seconds"),
		ColGet(parsed, "max_call_gap_seconds"),
		ColGet(parsed, "p95_call_gap_seconds"),
		ledger.ColDumps(skillsUsed),
		ledger.ColDumps(subagentsUsed),
		ledger.ColDumps(colMustKey(parsed, "tool_calls")),
		ledger.ColDumps(colMustKey(parsed, "model_usage")),
		ledger.ColDumps(allMU),
		ledger.ColDumps(GetDef(parsed, "model_usage_breakdown", pyx.Dict{})),
		colMustKey(parsed, "version"),
		ColGet(parsed, "slug"),
		ColGet(parsed, "topic"),
		started,
		score,
		grade,
		staleWaste,
		sidechain,
		ColGet(parsed, "sidechain_reason"),
		PyInt(GetDef(parsed, "reported_input_tokens", int64(0))),
		PyInt(GetDef(parsed, "reported_output_tokens", int64(0))),
		ledger.ColDumps(GetDef(parsed, "reported_model_usage", pyx.Dict{})),
		platform,
		uuidArg,
		ledger.ColDumps(dailyUsage),
	}
	args = append(args, oVal...)
	// One SQL text per option set (at most 8): its statement stays prepared
	// on the connection instead of compiling the upsert for every file.
	sql := colSessionLogInsert + oCol + colSessionLogValues + oMark + colSessionLogUpdate + oUpd + colSessionLogWhere
	n, ok, err := colSWCached(db, sql, args)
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
		callReqs = ReqsOf(ColGet(parsed, "request_usage"))
	}
	calls := DailyCalls(parsed, callReqs)
	var first, last any
	if len(bounds) > 0 {
		first, last = bounds[0], bounds[len(bounds)-1]
	}
	_, ok, err = colSW(db, "UPDATE session_log SET first_activity_day=?, last_activity_day=?, transcript_mtime=?, "+
		"parent_daily_usage_json=?, daily_calls_json=?, daily_metrics_json=? WHERE jsonl_path=?",
		[]any{first, last, f.Mtime, ledger.ColDumps(parentDaily), ledger.ColDumps(calls), ledger.ColDumps(metrics), path}, nil)
	if err != nil {
		store.ColDBFail(err)
	}
	if !ok {
		colAbort(db, out)
		return false
	}
	if merged != nil {
		colClaimRequests(db, owner, merged)
		live[StableHash63(owner)] = true
		live[StableHash63(path)] = true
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

package main

// pt_quality_trends.go: trends._log_compression_event (trends.py 1516-1583)
// for the quality tick's events (loop detection, quality and fresh-session
// nudges), with what it reaches:
// _init_trends_db (trends.py 763-1183), pricing._resolve_session_model
// (pricing.py 306-) and sessions._normalize_model_name (sessions.py 1150).
//
// _init_trends_db creates and migrates the whole trends schema (measure._SCHEMA
// plus dozens of migrations, backfills and one-time repairs). This port runs
// only on a database those have already brought to the current shape (the
// state of every install where measure.py has run once): every table, index,
// column and one-time marker in place, WAL mode, and no per-call backfill that
// would change a row. On such a database _init_trends_db changes nothing, so
// the INSERT is the whole effect. Anything else hands the tick to Python.

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ptQTrendsTables = []string{"counted_reread", "session_log", "session_log_aliases", "usage_request_claims",
	"daily_stats", "skill_daily", "model_daily", "subagent_daily", "savings_events", "compression_events",
	"schema_migrations", "token_optimizer_meta"}

var ptQTrendsIndexes = []string{"idx_counted_reread_session", "idx_usage_request_claims_owner", "idx_session_log_date",
	"idx_session_log_date_collected", "idx_savings_events_ts", "idx_compression_events_ts",
	"idx_usage_request_claims_day", "idx_session_log_uuid_date", "idx_session_log_resume_activity", "idx_savings_events_uuid",
	"idx_savings_events_pause_key", "idx_compression_events_uuid", "idx_compression_events_feature_tier",
	"idx_compression_events_session_feature_ts", "idx_savings_events_session_type_ts"}

var ptQTrendsColumns = map[string][]string{
	"session_log": {"slug", "topic", "cache_create_1h_tokens", "cache_create_5m_tokens", "cache_ttl_scanned",
		"avg_call_gap_seconds", "max_call_gap_seconds", "p95_call_gap_seconds", "model_usage_breakdown_json",
		"all_model_usage_json", "quality_score", "quality_grade", "stale_waste_tokens", "session_uuid", "cost_usd",
		"cost_source", "credits", "platform", "incomplete", "is_sidechain", "sidechain_reason",
		"reported_input_tokens", "reported_output_tokens", "reported_model_usage_json", "daily_usage_json", "origin",
		"usage_parser_version", "first_activity_day", "last_activity_day", "transcript_mtime",
		"parent_daily_usage_json", "daily_calls_json", "daily_metrics_json", "jsonl_path"},
	"usage_request_claims": {"inp", "model", "day"},
	"savings_events":       {"origin", "model", "session_uuid", "unjoinable", "pause_key", "session_id"},
	"compression_events":   {"origin", "session_uuid", "model", "tier", "session_id"},
	"daily_stats":          {"session_count", "total_input", "total_output", "total_duration", "avg_cache_hit", "avg_quality_score", "worst_grade"},
}

// trendsCurrent: _init_trends_db would change nothing on this database.
// Callers use trendsReady (col_schema_ready.go), which migrates when it would.
func trendsCurrent(e *platform.Env) bool {
	path, ok := e.TrendsDB()
	if !ok {
		return false
	}
	if _, err := os.Stat(path); err != nil {
		return false // _init_trends_db would create everything
	}
	db, ok := platform.SqlConnectRO(path, 500*time.Millisecond)
	if !ok {
		return false
	}
	defer db.Close()
	// Not in WAL: the init's connection switches it, except on a network drive
	// (platform.SqlWALAllowed), where the database stays in its mode and is current.
	if row, err := db.QueryRow("PRAGMA journal_mode"); err != nil || row == nil || (row[0] != "wal" && platform.SqlWALAllowed(path)) {
		return false
	}
	rows, err := db.Query("SELECT type, name FROM sqlite_master")
	if err != nil {
		return false
	}
	have := map[string]bool{}
	for _, r := range rows {
		t, _ := r[0].(string)
		n, _ := r[1].(string)
		have[t+":"+n] = true
	}
	if have["view:session_activity"] {
		return false // ensure_activity_schema drops it
	}
	for _, t := range ptQTrendsTables {
		if !have["table:"+t] {
			return false
		}
	}
	for _, i := range ptQTrendsIndexes {
		if !have["index:"+i] {
			return false
		}
	}
	for table, cols := range ptQTrendsColumns {
		info, err := db.Query("PRAGMA table_info(" + table + ")")
		if err != nil {
			return false
		}
		got := map[string]bool{}
		for _, r := range info {
			if n, ok := r[1].(string); ok {
				got[n] = true
			}
		}
		for _, c := range cols {
			if !got[c] {
				return false
			}
		}
	}
	for _, q := range []string{
		"SELECT 1 FROM schema_migrations WHERE name='unmeasured_quality_null_v1'",
		"SELECT 1 FROM schema_migrations WHERE name='activity_dating_v1'",
		"SELECT 1 FROM token_optimizer_meta WHERE key = 'sidechain_classifier_v2_done'",
		"SELECT 1 FROM token_optimizer_meta WHERE key = 'reported_token_backfill_done'",
	} {
		if row, err := db.QueryRow(q); err != nil || row == nil {
			return false
		}
	}
	// The per-call backfills must have nothing to change.
	logRows, err := db.Query("SELECT session_uuid, jsonl_path FROM session_log " +
		"WHERE (session_uuid IS NULL OR session_uuid LIKE 'rollout-%') AND jsonl_path IS NOT NULL")
	if err != nil {
		return false
	}
	for _, r := range logRows {
		jp, ok := r[1].(string)
		if !ok {
			return false
		}
		stem := platform.PathStem(jp)
		if stem == "" || stem == "unknown" {
			continue
		}
		want := pyx.PtExtractSessionUUID(stem)
		if want == "" {
			want = stem
		}
		if cur, _ := r[0].(string); r[0] == nil || cur != want {
			return false
		}
	}
	if strings.TrimSpace(envOr(e, "CLAUDE_CONFIG_DIR")) != "" {
		return false // _claude_projects_like_patterns of a relocated config: not ported
	}
	if row, err := db.QueryRow("SELECT 1 FROM session_log WHERE platform IS NULL AND (REPLACE(jsonl_path, '\\', '/') LIKE ?) LIMIT 1",
		"%/.claude/projects/%"); err != nil || row != nil {
		return false
	}
	seRows, err := db.Query("SELECT session_id, unjoinable FROM savings_events WHERE session_uuid IS NULL AND session_id IS NOT NULL")
	if err != nil {
		return false
	}
	for _, r := range seRows {
		sid, ok := r[0].(string)
		if !ok {
			return false
		}
		if pyx.PtExtractSessionUUID(sid) != "" {
			return false
		}
		switch sid {
		case "unknown", "test-123", "perf_test", "regtest", "demo":
			continue
		}
		if sid != "" && pyx.RuneLen(sid) <= 20 && !strings.Contains(sid, "-") {
			if u, ok := r[1].(int64); !ok || u != 1 {
				return false
			}
		}
	}
	ceRows, err := db.Query("SELECT session_id FROM compression_events WHERE session_uuid IS NULL AND session_id IS NOT NULL")
	if err != nil {
		return false
	}
	for _, r := range ceRows {
		sid, ok := r[0].(string)
		if !ok || pyx.PtExtractSessionUUID(sid) != "" {
			return false
		}
	}
	return true
}

func envOr(e *platform.Env, k string) string {
	v, _ := e.Getenv(k)
	return v
}

var ptQSonnetLegacyRe = pyx.LazyPy(`(?:^|[^0-9])(?:4[-._]?6|4[-._]?5|4[-._]?0|4|3[-._]?7|3[-._]?5|3)(?:[^0-9]|$)`, 0)

// ptQNormalizeModelName is sessions._normalize_model_name ("" for None).
func ptQNormalizeModelName(v any) string {
	m, ok := v.(string)
	if !ok || m == "" || strings.HasPrefix(m, "<") {
		return ""
	}
	l := pyx.PtQLower(m)
	switch {
	case strings.Contains(l, "fable"):
		return "fable"
	case strings.Contains(l, "opus"):
		return "opus"
	case strings.Contains(l, "sonnet"):
		if pyx.ReSearch(ptQSonnetLegacyRe(), l) != nil {
			return "sonnet_legacy"
		}
		return "sonnet"
	case strings.Contains(l, "haiku"):
		return "haiku"
	}
	return m
}

// resolveSessionModel is pricing._resolve_session_model(session_id): the
// session transcript, CLAUDE_MODEL/ANTHROPIC_MODEL, the most recent day of the
// trends session_activity view, else "sonnet".
func resolveSessionModel(e *platform.Env, sessionID string) string {
	if m, ok := resolveSessionModelTier12(e, sessionID); ok {
		return m
	}
	switch m := trendsSessionModel(e); m {
	case "opus", "sonnet", "haiku":
		return m
	}
	return "sonnet"
}

// trendsSessionModel is that third tier; "" when it gives nothing, as on any
// database or JSON error.
func trendsSessionModel(e *platform.Env) string {
	path, ok := e.TrendsDB()
	if !ok || !ptQExists(path) {
		return ""
	}
	// except (sqlite3.Error, json.JSONDecodeError, OSError): pass
	if !trendsReadyOr(e, "_resolve_session_model would run _init_trends_db on an unmigrated trends.db",
		trendsSQLite|trendsOSError) {
		return ""
	}
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
	if !ok {
		return ""
	}
	defer db.Close()
	if colEnsureActivityView(db) != nil { // a TEMP view: allowed on a read-only database
		return ""
	}
	row, err := db.QueryRow("SELECT model_usage_json FROM session_activity " +
		"WHERE model_usage_json IS NOT NULL AND model_usage_json != '' ORDER BY date DESC LIMIT 1")
	if err != nil || len(row) == 0 {
		return ""
	}
	raw, _ := row[0].(string)
	doc, err := pyx.JsonLoads(raw)
	usage, isObj := doc.(pyx.JsonObj)
	if err != nil || !isObj {
		return ""
	}
	counts := map[string]int64{}
	var order []string
	for _, kv := range usage {
		name := ptQNormalizeModelName(kv.K)
		if name == "" {
			name = kv.K
		}
		var n int64
		switch v := kv.V.(type) { // int(v); what it rejects is skipped
		case string:
			i, ok := platform.PyParseIntStr(v)
			if !ok {
				continue
			}
			n = int64(i)
		default:
			f, st := pyx.FloatAny(v)
			if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			n = int64(f)
		}
		if _, seen := counts[name]; !seen {
			order = append(order, name)
		}
		counts[name] += n
	}
	best := ""
	for _, name := range order {
		if best == "" || counts[name] > counts[best] {
			best = name
		}
	}
	return best
}

// resolveSessionModelTier12 is the first two tiers; ok=false when Python
// would go on to the trends view.
func resolveSessionModelTier12(e *platform.Env, sessionID string) (string, bool) {
	if sessionID != "" {
		sid := pyx.PtSanitizeSessionID(sessionID)
		matches, _ := filepath.Glob(filepath.Join(e.ClaudeDir, "projects", "*", sid+".jsonl"))
		// sorted() of WindowsPath compares case-folded parts.
		sort.Slice(matches, func(i, j int) bool {
			a, b := strings.ToLower(matches[i]), strings.ToLower(matches[j])
			if a != b {
				return a < b
			}
			return matches[i] < matches[j]
		})
		if len(matches) > 0 {
			if model := ptQDominantModel(matches[0]); model != "" {
				return model, true
			}
		}
	}
	envModel := envOr(e, "CLAUDE_MODEL")
	if envModel == "" {
		envModel = envOr(e, "ANTHROPIC_MODEL")
	}
	if envModel != "" {
		switch n := ptQNormalizeModelName(envModel); n {
		case "opus", "sonnet", "haiku":
			return n, true
		}
	}
	return "", false
}

// ptQDominantModel is tier 1: the most frequent normalized message.model of
// the transcript (first seen wins ties), "" when none or unreadable.
func ptQDominantModel(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	// Read as text with errors="replace" in universal-newline mode.
	text := strings.ReplaceAll(strings.ReplaceAll(pyx.CmDecodeUTF8Replace(data), "\r\n", "\n"), "\r", "\n")
	counts := map[string]int{}
	var order []string
	for line := range strings.SplitSeq(text, "\n") {
		if line == "" {
			continue
		}
		v, err := (&pyx.SurMasker{}).Loads(line)
		if err != nil {
			continue // not JSON, or a line this port cannot judge
		}
		d, ok := v.(pyx.JsonObj)
		if !ok {
			continue
		}
		msg, ok := pyx.PtQGet(d, "message", nil).(pyx.JsonObj)
		if !ok {
			continue
		}
		m := pyx.PtQGet(msg, "model", nil)
		if !pyx.PtQTruthy(m) {
			continue
		}
		if _, isStr := m.(string); !isStr {
			continue // _normalize_model_name(non-str) is None
		}
		n := ptQNormalizeModelName(m)
		if n == "" {
			continue
		}
		if counts[n] == 0 {
			order = append(order, n)
		}
		counts[n]++
	}
	best := ""
	for _, n := range order {
		if best == "" || counts[n] > counts[best] {
			best = n
		}
	}
	return best
}

// ptQCompressionEvent is one trends._log_compression_event call.
type ptQCompressionEvent struct {
	feature                      string
	originalText, compressedText string
	sessionID                    string // "" = None
	detail                       string // "" = None
	verified                     bool
	tier                         string // "" = None
}

// ptQPlannedEvent is the row the call inserts (timestamp added at run time).
type ptQPlannedEvent struct {
	sessionID, sessionUUID, feature, detail, model, tier any
	original, compressed                                 int64
	ratio                                                any
	verified                                             int64
}

// planCompressionEvent resolves everything _log_compression_event computes
// before the INSERT (read-only). nil: _init_trends_db raises, which the
// function's own `except Exception` swallows (no row). nil too when the
// credential redactor cannot run or refuses a field: the row is not stored
// (fail closed), the hook goes on.
func planCompressionEvent(e *platform.Env, ev ptQCompressionEvent) *ptQPlannedEvent {
	const refusedWhy = "the credential redactor cannot vouch for a compression event; the row is not stored"
	if !ptCompressionLogSure() {
		redact.RdTrace(refusedWhy)
		return nil
	}
	if !trendsReadyOr(e, "trends.db that _init_trends_db would still migrate", trendsAnyErr) {
		return nil
	}
	orig, comp := pyx.PtEstimateTokens(ev.originalText), pyx.PtEstimateTokens(ev.compressedText)
	var ratio any = 0.0
	if orig > 0 {
		ratio = pyx.RoundN(pyx.Fl(1.0-float64(comp)/float64(orig)), 4).Value()
	}
	refused := false
	red := func(s string) string {
		r, ok := redact.RedactCredentials(s, false)
		refused = refused || !ok
		return r
	}
	p := &ptQPlannedEvent{original: orig, compressed: comp, ratio: ratio}
	p.feature = red(ev.feature)
	sid := ""
	if ev.sessionID != "" {
		sid = red(ev.sessionID)
		p.sessionID = sid
	}
	if ev.detail != "" {
		p.detail = red(ev.detail)
	}
	if refused {
		redact.RdTrace(refusedWhy)
		return nil
	}
	if u := pyx.PtExtractSessionUUID(sid); u != "" {
		p.sessionUUID = u
	}
	p.model = resolveSessionModel(e, sid)
	if ev.verified {
		p.verified = 1
	}
	if ev.tier != "" {
		p.tier = ev.tier
	}
	return p
}

// runCompressionEvent is the INSERT (errors are swallowed, as in Python). A
// trends.db that stays locked past a short wait queues the row for collect
// (trends_spool.go) instead of holding the hook up to 5 s.
func runCompressionEvent(e *platform.Env, p *ptQPlannedEvent) {
	if p == nil {
		return
	}
	path, ok := e.TrendsDB()
	if !ok {
		return
	}
	trendsWriteOrSpool(path, ptQCompressionRow(p, nil))
}

// ptQCompressionRow is the compression_events row of a planned event, with
// the command pattern cmd (nil = NULL), stamped now. quality_preserved is the
// facade's default, True.
func ptQCompressionRow(p *ptQPlannedEvent, cmd any) *trendsRow {
	return &trendsRow{Table: "compression_events",
		Cols: []string{"timestamp", "session_id", "session_uuid", "feature", "command_pattern", "original_tokens",
			"compressed_tokens", "compression_ratio", "quality_preserved", "verified", "detail", "model", "tier", "origin"},
		Vals: []any{pyx.PtPyNowISO(time.Now()), p.sessionID, p.sessionUUID, p.feature, cmd, p.original, p.compressed, p.ratio,
			int64(1), p.verified, p.detail, p.model, p.tier, platform.PtRunOrigin()}}
}

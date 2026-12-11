package store

import (
	"os"
	"strings"
	"time"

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
// Callers use TrendsReady (col_schema_ready.go), which migrates when it would.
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
	if strings.TrimSpace(EnvOr(e, "CLAUDE_CONFIG_DIR")) != "" {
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

func EnvOr(e *platform.Env, k string) string {
	v, _ := e.Getenv(k)
	return v
}

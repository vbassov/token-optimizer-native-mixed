package main

// db_model.go: the `data` dict of generate_standalone_dashboard (key order,
// literals, claude_md_health) and _sanitize_dashboard_paths.
// Mirrors skills/token-optimizer/scripts/_measure/dashboard.py.

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// dbFoundationID names the keys db_model.go builds itself in units.json.
const dbFoundationID = "foundation"

// dbModelKeys is the order of the data dict literal.
var dbModelKeys = []string{
	"runway", "snapshot", "audit", "plan", "trends", "health", "coach", "quality", "manage", "hooks",
	"savings", "archive_replacement_check", "cache_health", "feature_health", "coverage_funnel", "holdout",
	"standalone", "auto_plan", "generated_at", "pricing_tier", "pricing_tier_label", "pricing_tiers",
	"ttl_period_summary", "session_turns", "memory_review", "claude_md_health", "v5_recommendation",
	"version", "runtime", "runtime_label",
}

// dbSavingsKeys is the order of data["savings"]; a key Python does not set is skipped.
var dbSavingsKeys = []string{
	"resume_lean_verified", "feature_net", "round_trip_unknown", "expand_round_trip_tokens",
	"expand_round_trip_usd", "total_tokens", "total_cost_usd", "total_events",
	"compression_unpriced_tokens", "oneshot_pricing", "compression_unpriced_credit_tokens",
	"compression_unpriced_debit_tokens", "by_category", "category_labels", "daily_avg_usd",
	"period_days", "pricing_detail", "repriced_to_session_mix", "reprice_detail", "structural_detail",
	"structural_potential", "uncaptured_runtime", "behavioral_estimate", "model_routing",
	"output_waste", "cache_drop", "contamination_exit", "handover_rerun", "retrieval_serve",
	"before_after", "stale_reads_reclaimable", "progressive_disclosure", "one_time_setup",
	"keepwarm_estimated", "autocompact_window_estimated", "mod_fresh_estimated",
	"mod_compaction_actions", "cold_guard_estimated", "hint_followed", "nudge_followed",
	"verbosity_steer", "resume_lean_estimated", "checkpoint_restore_estimated",
	"verbosity_output_estimated", "cost_per_message_trend", "skill_listing_budget", "since_install",
	"routing_window_note", "counted_cumulative", "counted_period", "token_type_breakdown", "token_headline",
	"session_effect", "action_savings", "savings_headline", "counted_headline", "overall_headline",
	"billing_mode", "capacity_gain",
}

var dbFoundationKeys = []string{
	"audit", "standalone", "auto_plan", "generated_at", "pricing_tiers", "claude_md_health",
	"version", "runtime", "runtime_label",
}

func dbFoundationKey(k string) bool { return dbInList(dbFoundationKeys, k) }

// dbPricingTierLabels is {k: v["label"] for k, v in PRICING_TIERS.items()}.
func dbPricingTierLabels() jsonObj {
	return jsonObj{
		{"anthropic", "Anthropic API"},
		{"vertex-global", "Vertex AI Global"},
		{"vertex-regional", "Vertex AI Regional"},
		{"bedrock", "AWS Bedrock"},
	}
}

// dbVersion is TOKEN_OPTIMIZER_VERSION (_read_plugin_version).
func dbVersion(c *dbCtx) (string, error) {
	if c.PluginRoot == "" {
		return "", errors.New("db_model: plugin root unknown")
	}
	f := ptQReadJSON(filepath.Join(c.PluginRoot, ".claude-plugin", "plugin.json"), false)
	if f.state == jsonFileOK {
		if v, ok := dbGet(f.v, "version"); ok {
			if s, ok := v.(string); ok && stripSpace(s) != "" {
				return stripSpace(s), nil
			}
		}
	}
	return "", errors.New("db_model: no version in plugin.json")
}

// dbAssemble lays the unit outputs (keyed by path) out as Python's data dict.
// Keys without a part are left out, so a partial port still yields comparable
// data; the registry's missing() decides whether a page may be written.
func dbAssemble(c *dbCtx, parts map[string]any) (jsonObj, error) {
	version, err := dbVersion(c)
	if err != nil {
		return nil, err
	}
	literals := map[string]any{
		"audit":         jsonObj{},
		"standalone":    true,
		"auto_plan":     true,
		"generated_at":  dbISOFormat(c.Now(), c.Loc),
		"pricing_tiers": dbPricingTierLabels(),
		"version":       version,
		"runtime":       "claude",
		"runtime_label": "Claude Code", // remote hosts are refused by dbNewCtx
	}
	snapshot, haveSnapshot := parts["snapshot"]
	coach, haveCoach := parts["coach"]
	if haveSnapshot && haveCoach {
		literals["claude_md_health"] = dbClaudeMDHealth(snapshot, coach)
	}
	data := jsonObj{}
	for _, k := range dbModelKeys {
		if k == "savings" {
			if s := dbAssembleSavings(parts); s != nil {
				data = append(data, jsonKV{k, s})
			}
			continue
		}
		v, ok := literals[k]
		if !ok {
			v, ok = parts[k]
		}
		if ok {
			data = append(data, jsonKV{k, v})
		}
	}
	dbSanitize(c, data)
	return data, nil
}

func dbAssembleSavings(parts map[string]any) jsonObj {
	var out jsonObj
	for _, k := range dbSavingsKeys {
		if v, ok := parts["savings."+k]; ok {
			out = append(out, jsonKV{k, v})
		}
	}
	return out
}

// dbClaudeMDHealth is the CLAUDE.md summary card; nil where Python's blanket
// except would have left None. The context window is the snapshot's (it is the
// same detect_context_window() call; components never carries one).
func dbClaudeMDHealth(snapshot, coach any) (out any) {
	defer func() {
		if p := recover(); p != nil {
			if u, ok := p.(ptQUnsure); ok {
				panic(u)
			}
			out = nil
		}
	}()
	components, ok := dbGet(snapshot, "components")
	comps, isObj := components.(jsonObj)
	if !ok || !isObj {
		return nil
	}
	window, _ := dbGet(snapshot, "context_window")
	win := dbNum(window)
	tokens := pyI(0)
	for _, kv := range comps {
		if !strings.HasPrefix(kv.k, "claude_md") {
			continue
		}
		entry, isDict := kv.v.(jsonObj)
		if !isDict {
			return nil // AttributeError
		}
		if exists, _ := dbGet(entry, "exists"); !dbTruthy(exists) {
			continue
		}
		if t, ok := dbGet(entry, "tokens"); ok {
			tokens = pyAddN(tokens, dbNum(t))
		}
	}
	pct := pyI(0)
	if win.truthy() {
		pct = pyFl(float64(tokens.float()/win.float()) * 100)
	}
	status := "good"
	if dbTruthy(coach) {
		bad, _ := dbGet(coach, "patterns_bad")
		list, _ := bad.([]any)
		for _, p := range list {
			name, _ := dbGet(p, "name")
			s, _ := name.(string)
			if strings.Contains(s, "CLAUDE.md") || strings.Contains(s, "AGENTS.md") {
				status = "notice"
				if sev, _ := dbGet(p, "severity"); sev == "medium" {
					status = "warning"
				}
				break
			}
		}
	}
	return jsonObj{{"tokens", tokens.value()}, {"pct", pyRoundN(pct, 1).value()}, {"status", status}}
}

// dbNum reads a unit value as a Python number.
func dbNum(v any) pyNum {
	switch x := v.(type) {
	case int:
		return pyI(int64(x))
	case int64:
		return pyI(x)
	case float64:
		return pyFl(x)
	case bool:
		if x {
			return pyI(1)
		}
		return pyI(0)
	case json.Number:
		if pyNumberIsInt(x) {
			i, err := x.Int64()
			if err != nil {
				ptQFail("int beyond int64")
			}
			return pyI(i)
		}
		return pyFl(pyFloatOf(x))
	}
	panic(fmt.Sprintf("TypeError: %T is not a number", v))
}

// dbTruthy is bool(v) for the JSON-like values of the model.
func dbTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case jsonObj:
		return len(x) > 0
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return dbNum(v).truthy()
}

// dbSanitize is _sanitize_dashboard_paths (in place).
func dbSanitize(c *dbCtx, data jsonObj) {
	display := func(o jsonObj, key string, f func(string) string) {
		for i := range o {
			if o[i].k != key || !dbTruthy(o[i].v) {
				continue
			}
			s, ok := o[i].v.(string)
			if !ok {
				ptQFail("db_model_path_not_a_string")
			}
			o[i].v = f(s)
		}
	}
	list := func(v any, key string) []any {
		x, _ := dbGet(v, key)
		l, _ := x.([]any)
		return l
	}
	if trends, ok := dbGet(data, "trends"); ok {
		for _, day := range list(trends, "daily") {
			for _, s := range list(day, "session_details") {
				if o, ok := s.(jsonObj); ok {
					display(o, "jsonl_path", c.DisplayPath)
				}
			}
		}
	}
	if q, ok := dbGet(data, "quality"); ok {
		if o, ok := q.(jsonObj); ok {
			display(o, "session_file", filepath.Base)
		}
	}
	if mr, ok := dbGet(data, "memory_review"); ok {
		if o, ok := mr.(jsonObj); ok {
			display(o, "target", c.DisplayPath)
		}
	}
}

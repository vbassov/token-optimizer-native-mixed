package dbcore

// db_model.go: the `data` dict of generate_standalone_dashboard (key order,
// literals, claude_md_health) and _sanitize_dashboard_paths.
// Mirrors skills/token-optimizer/scripts/_measure/dashboard.py.

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// FoundationID names the keys db_model.go builds itself in units.json.
const FoundationID = "foundation"

// dbModelKeys is the order of the data dict literal.
var dbModelKeys = []string{
	"runway", "snapshot", "audit", "plan", "trends", "health", "coach", "quality", "manage", "hooks",
	"savings", "archive_replacement_check", "cache_health", "feature_health", "coverage_funnel", "holdout",
	"standalone", "auto_plan", "generated_at", "pricing_tier", "pricing_tier_label", "pricing_tiers",
	"ttl_period_summary", "session_turns", "memory_review", "claude_md_health", "v5_recommendation",
	"version", "runtime", "runtime_label",
}

// SavingsKeys is the order of data["savings"]; a key Python does not set is skipped.
var SavingsKeys = []string{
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

var FoundationKeys = []string{
	"audit", "standalone", "auto_plan", "generated_at", "pricing_tiers", "claude_md_health",
	"version", "runtime", "runtime_label",
}

func dbFoundationKey(k string) bool { return InList(FoundationKeys, k) }

// PricingTierLabels is {k: v["label"] for k, v in PRICING_TIERS.items()}.
func PricingTierLabels() pyx.Dict {
	return pyx.Dict{
		{K: "anthropic", V: "Anthropic API"},
		{K: "vertex-global", V: "Vertex AI Global"},
		{K: "vertex-regional", V: "Vertex AI Regional"},
		{K: "bedrock", V: "AWS Bedrock"},
	}
}

// Version is TOKEN_OPTIMIZER_VERSION (_read_plugin_version).
func Version(c *Ctx) (string, error) {
	if c.PluginRoot == "" {
		return "", errors.New("db_model: plugin root unknown")
	}
	f := platform.ReadJSONOrSkip(filepath.Join(c.PluginRoot, ".claude-plugin", "plugin.json"), false)
	if f.State == platform.JsonFileOK {
		if v, ok := DbGet(f.V, "version"); ok {
			if s, ok := v.(string); ok && pyx.StripSpace(s) != "" {
				return pyx.StripSpace(s), nil
			}
		}
	}
	return "", errors.New("db_model: no version in plugin.json")
}

// Assemble lays the unit outputs (keyed by path) out as Python's data dict.
// Keys without a part are left out, so a partial port still yields comparable
// data; the registry's missing() decides whether a page may be written.
func Assemble(c *Ctx, parts map[string]any) (pyx.Dict, error) {
	version, err := Version(c)
	if err != nil {
		return nil, err
	}
	literals := map[string]any{
		"audit":         pyx.Dict{},
		"standalone":    true,
		"auto_plan":     true,
		"generated_at":  ISOFormat(c.Now(), c.Loc),
		"pricing_tiers": PricingTierLabels(),
		"version":       version,
		"runtime":       "claude",
		"runtime_label": "Claude Code", // remote hosts are refused by NewCtx
	}
	snapshot, haveSnapshot := parts["snapshot"]
	coach, haveCoach := parts["coach"]
	if !c.PageOnly && haveSnapshot && haveCoach {
		literals["claude_md_health"] = dbClaudeMDHealth(snapshot, coach)
	}
	data := pyx.Dict{}
	for _, k := range dbModelKeys {
		if k == "savings" {
			if s := dbAssembleSavings(parts); s != nil {
				data = append(data, pyx.DictItem{K: k, V: s})
			}
			continue
		}
		v, ok := literals[k]
		if !ok {
			v, ok = parts[k]
		}
		if ok {
			data = append(data, pyx.DictItem{K: k, V: v})
		}
	}
	Sanitize(c, data)
	return data, nil
}

func dbAssembleSavings(parts map[string]any) pyx.Dict {
	var out pyx.Dict
	for _, k := range SavingsKeys {
		if v, ok := parts["savings."+k]; ok {
			out = append(out, pyx.DictItem{K: k, V: v})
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
			if u, ok := p.(pyx.Unsure); ok {
				panic(u)
			}
			out = nil
		}
	}()
	components, ok := DbGet(snapshot, "components")
	comps, isObj := components.(pyx.Dict)
	if !ok || !isObj {
		return nil
	}
	window, _ := DbGet(snapshot, "context_window")
	win := Num(window)
	tokens := pyx.I(0)
	for _, kv := range comps {
		if !strings.HasPrefix(kv.K, "claude_md") {
			continue
		}
		entry, isDict := kv.V.(pyx.Dict)
		if !isDict {
			return nil // AttributeError
		}
		if exists, _ := DbGet(entry, "exists"); !Truthy(exists) {
			continue
		}
		if t, ok := DbGet(entry, "tokens"); ok {
			tokens = pyx.AddN(tokens, Num(t))
		}
	}
	pct := pyx.I(0)
	if win.Truthy() {
		pct = pyx.Fl(float64(tokens.Float()/win.Float()) * 100)
	}
	status := "good"
	if Truthy(coach) {
		bad, _ := DbGet(coach, "patterns_bad")
		list, _ := bad.([]any)
		for _, p := range list {
			name, _ := DbGet(p, "name")
			s, _ := name.(string)
			if strings.Contains(s, "CLAUDE.md") || strings.Contains(s, "AGENTS.md") {
				status = "notice"
				if sev, _ := DbGet(p, "severity"); sev == "medium" {
					status = "warning"
				}
				break
			}
		}
	}
	return pyx.Dict{{K: "tokens", V: tokens.Value()}, {K: "pct", V: pyx.RoundN(pct, 1).Value()}, {K: "status", V: status}}
}

// Num reads a unit value as a Python number.
func Num(v any) pyx.Num {
	switch x := v.(type) {
	case int:
		return pyx.I(int64(x))
	case int64:
		return pyx.I(x)
	case float64:
		return pyx.Fl(x)
	case bool:
		if x {
			return pyx.I(1)
		}
		return pyx.I(0)
	case json.Number:
		if pyx.NumberIsInt(x) {
			i, err := x.Int64()
			if err != nil {
				pyx.Fail("int beyond int64")
			}
			return pyx.I(i)
		}
		return pyx.Fl(pyx.FloatOf(x))
	}
	panic(fmt.Sprintf("TypeError: %T is not a number", v))
}

// Truthy is bool(v) for the JSON-like values of the model.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case pyx.Dict:
		return len(x) > 0
	case []any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return Num(v).Truthy()
}

// Sanitize is _sanitize_dashboard_paths (in place).
func Sanitize(c *Ctx, data pyx.Dict) {
	display := func(o pyx.Dict, key string, f func(string) string) {
		for i := range o {
			if o[i].K != key || !Truthy(o[i].V) {
				continue
			}
			s, ok := o[i].V.(string)
			if !ok {
				pyx.Fail("db_model_path_not_a_string")
			}
			o[i].V = f(s)
		}
	}
	list := func(v any, key string) []any {
		x, _ := DbGet(v, key)
		l, _ := x.([]any)
		return l
	}
	if trends, ok := DbGet(data, "trends"); ok {
		for _, day := range list(trends, "daily") {
			for _, s := range list(day, "session_details") {
				if o, ok := s.(pyx.Dict); ok {
					display(o, "jsonl_path", c.DisplayPath)
				}
			}
		}
	}
	if q, ok := DbGet(data, "quality"); ok {
		if o, ok := q.(pyx.Dict); ok {
			display(o, "session_file", filepath.Base)
		}
	}
	if mr, ok := DbGet(data, "memory_review"); ok {
		if o, ok := mr.(pyx.Dict); ok {
			display(o, "target", c.DisplayPath)
		}
	}
}

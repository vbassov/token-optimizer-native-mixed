package dashui

import (
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func snapshot(t *testing.T, raw string) obj {
	t.Helper()
	d, e := pyx.Loads(raw)
	if e != nil {
		t.Fatal(e)
	}
	return d.(obj)
}
func TestStudioParity(t *testing.T) {
	d := snapshot(t, `{
"generated_at":"2026-12-19T12:45:00",
"trends":{"period_days":180,"cost_coverage_pct":92,"daily":[
{"date":"2026-12-19","sessions":1,"avg_quality_score":85,"total_cost_usd":10,"skills_used":{"demo":2},"session_details":[{"session_key":"s1","topic":"</script><b>unsafe</b>","model_costs":{"model-a":2,"model-b":8},"cost_usd":10}]},
{"date":"2026-12-12","avg_quality_score":72,"total_cost_usd":40,"session_details":[{"session_key":"s2","jsonl_path":"local.jsonl","cost_usd":40,"model":"model-b"}]}]},
"session_turns":{"s1":[{"turn_index":1,"tools_used":["Grep"],"gap_since_prev_seconds":42}]},
"savings":{"period_days":30,"overall_headline":{"usd":12},"since_install":{"spend_usd":100},"model_routing":{"potential_cost_usd":8},"hook_skips":{"total":2},"note":"</script><b>unsafe</b>"},
"runway":{"windows":[{"key":"seven_day","used_pct":50}]},
"health":{"running_sessions":[{"pid":7,"flags":["STALE","DESKTOP"]},{"pid":9,"flags":["ZOMBIE"]}]},
"manage":{"skills":{"active":[{"name":"demo","tokens":150}]},"mcp_servers":{"active":[{"name":"local"}]},"v5_features":{"override":{"source":"env","enabled":true}}},
"snapshot":{"components":{"mcp_tools":{"server_names":["local","external"],"server_scopes":{"external":"Project"}}}},
"plan":"- [ ] Plain: ~200 tokens\n- [ ] **Bold**: ~5,000 tokens\n- [ ] Tiny: ~32 tokens",
"coach":{"usage_recommendations":{"items":[{"headline":"Compact","numbers":{"net_usd":4},"command":"tokopt compact"}]}},
"hooks":{"session_end":{"installed":true,"uninstall_cmd":"tokopt setup-hook --uninstall"}},
"feature_health":{"features":[{"label":"quiet","warning":true}]}
}`)
	p := build(d)
	if len(p.Windows) != 6 || p.Windows[0].Cost != "$10.00" || p.Windows[1].Cost != "$50.00" || p.Windows[0].Models[0].Value != "$8.00 · 80%" {
		t.Fatal("incorrect window, cost or model share")
	}
	if len(p.Fixes) != 4 || p.Fixes[1].Title != "Compact" || p.Fixes[2].Title != "Bold" {
		t.Fatalf("ranking: %+v", p.Fixes)
	}
	if !p.Stale || p.Running[0].Command != "" || p.Running[1].Command == "" {
		t.Fatal("stale session safeguards")
	}
	if len(p.Warnings) != 3 || len(p.Resources) != 3 || !p.Resources[2].Locked || !p.Controls[0].Locked {
		t.Fatal("warnings or read-only controls")
	}
	h, err := Render(d, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`lang="en"`, "Today", "Spend", "What to fix", "Settings &amp; Health", "Dec 19, 2026", "Copy diagnostics", "Refresh", "Load full history", "Press Ctrl+C to copy.", "Total saved", "56%", "data-turns=\"local.jsonl\"", "Grep", "42 s", "Last used 2026-12-19", "tokopt setup-hook --uninstall", "tokopt compact", "data-name=\"local\"", "<title>", "<polyline", "data-period=\"180\"", "id=\"jump\"", "id=\"notes\"", "tokopt kill-stale", "/api/skill/archive", "/api/skill/restore", "/api/mcp/disable", "/api/mcp/enable", "/api/v5/toggle", "/api/session-turns", "/api/regenerate/status", "/api/savings", "/api/health", "/api/token", "X-TO-Token", "to-theme", "token-optimizer-native-mixed/issues"} {
		if !strings.Contains(h, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"<b>unsafe", "data-name=\"external\"", "data-name=\"override\"", "window.__TOKEN_DATA__", "innerHTML", "?classic"} {
		if strings.Contains(h, bad) {
			t.Errorf("unexpected %q", bad)
		}
	}
	_, tail, ok := strings.Cut(h, SummaryMarker)
	if !ok {
		t.Fatal("summary unavailable")
	}
	summary, _, _ := strings.Cut(tail, "</script>")
	if num(snapshot(t, summary), "savings.period_days") != 30 || strings.Contains(summary, "jsonl_path") {
		t.Fatal("invalid advice summary")
	}
}

func TestSummaryTrailer(t *testing.T) {
	large := strings.Repeat("a", 5<<20) + SummaryMarker + `{"savings":{"period_days":30}}</script>`
	old := `window.__TOKEN_DATA__ = {"savings":{"period_days":30}};`
	for _, html := range []string{large, old} {
		if num(ReadSummary(strings.NewReader(html), int64(len(html)), true), "savings.period_days") != 30 {
			t.Fatal("missing cached summary")
		}
	}
	if ReadSummary(strings.NewReader(old), int64(len(old)), false) != nil {
		t.Fatal("daemon must never return a legacy snapshot")
	}
}

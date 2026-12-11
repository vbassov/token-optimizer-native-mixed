//go:build windows

package analytics

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// dbPlanTagged decides which transcript lines the product scan decodes (and so
// which bad lines mark it incomplete): it must answer exactly as a
// bytes.Contains per tag.
func TestDbPlanTaggedMatchesContains(t *testing.T) {
	want := func(b []byte) bool {
		for _, tag := range dbPlanProductTags {
			if bytes.Contains(b, tag) {
				return true
			}
		}
		return false
	}
	frags := []string{`"`, `_`, `__`, `tool`, `use`, `"tool_use`, `tool_use"`, `"tool_use_id"`, `"tool_use"`,
		`"skill_listing"`, `skill_listing"`, `"skill_`, `"deferred_tools_delta"`, `"deferred_tools_delt`,
		`"mcp_instructions_delta"`, `mcp_instructions_delta"`, `"type":`, `{`, `}`, `\"`, `x`, ` `, "\r", `é`}
	fixed := []string{"", `_`, `"`, `"tool_use"`, `x"tool_use"`, `"tool_use"x`, `""tool_use""`, `"tool__use"`,
		`"tool_use_"`, `_"tool_use"_`, `"skill_listing"`, `"deferred_tools_delta"`, `"mcp_instructions_delta"`,
		`"mcp_instructions_delta`, `{"type":"tool_use_id"}`}
	check := func(s string) {
		b := []byte(s)
		if got := dbPlanTagged(b); got != want(b) {
			t.Fatalf("dbPlanTagged(%q) = %v, bytes.Contains says %v", s, got, !got)
		}
	}
	for _, s := range fixed {
		check(s)
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 200000 {
		var sb bytes.Buffer
		for range r.IntN(12) {
			sb.WriteString(frags[r.IntN(len(frags))])
		}
		check(sb.String())
	}
}

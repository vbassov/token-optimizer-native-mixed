//go:build windows

package analytics

// db_coach_agents_windows.go: what each subagent of the recent sessions cost,
// for the dashboard's per-agent breakdown (no Python twin).
//
// The "Subagent Spend" card groups the subagents by type and prices each
// transcript at its dominant model. This list has one row per agent: the
// description and type Claude Code stores beside its transcript
// (agent-<id>.meta.json), the model, API calls, tokens and the cost priced per
// model and token class (cache writes included), and the session that started
// it, so a batch of background agents can be read off one by one. The
// transcripts are parsed through the shared parse memo (read only).

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

const (
	dbCoachAgentRowsMax = 40 // rows the dashboard receives, costliest first
	dbCoachAgentDescMax = 80
	dbCoachAgentMetaMax = 64 << 10
)

// dbCoachAgentMeta is agent-<id>.meta.json's description, agentType and
// requested model; empty strings where it is missing or unreadable.
func dbCoachAgentMeta(transcript string) (desc, agentType, model string) {
	p := strings.TrimSuffix(transcript, ".jsonl") + ".meta.json"
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > dbCoachAgentMetaMax {
		return
	}
	raw, err := platform.ReadFileShared(p)
	if err != nil {
		return
	}
	v, err := pyx.Loads(string(raw))
	obj, ok := v.(pyx.Dict)
	if err != nil || !ok {
		return
	}
	str := func(k string) string {
		s, _ := pyx.DictGetOr(obj, k, "").(string)
		return strings.TrimSpace(s)
	}
	return str("description"), str("agentType"), str("model")
}

// dbCoachAgentRows is one row per subagent transcript of the session at path.
func dbCoachAgentRows(c *dbcore.Ctx, e *store.ColEnv, path string, parent pyx.Dict, tier string) []pyx.Dict {
	topic, _ := pyx.DictGetOr(parent, "topic", "").(string)
	if topic == "" {
		topic, _ = pyx.DictGetOr(parent, "slug", "").(string)
	}
	sid := platform.PathStem(path)
	var out []pyx.Dict
	for _, sf := range collect.FindSubagentJSONL(path) {
		parsed := ledger.ColParseSessionShared(e, sf) // read only
		if !dbCoachParsedUsable(parsed) {
			continue
		}
		dom, totalIn, totalOut, cost := dbCoachSessionCost(c, parsed, tier)
		if mb, ok := pyx.DictGetOr(parsed, "model_usage_breakdown", nil).(pyx.Dict); ok && len(mb) > 0 {
			if v := dbcore.PricingCostFromBreakdown(c, mb, tier, nil, nil); v > 0 {
				cost = v // every token class at its own rate, cache writes included
			}
		}
		model := dom
		if n, ok := prices.ColNormalizeModelName(dom); ok && n != "" {
			model = n
		}
		desc, agentType, _ := dbCoachAgentMeta(sf)
		if agentType == "" {
			agentType = ledger.McScAgentType(sf)
		}
		if desc == "" {
			desc = agentType
		}
		desc = pyx.RuneHead(desc, dbCoachAgentDescMax)
		var calls int64
		if n, ok := pyx.NumOf(pyx.DictGetOr(parsed, "api_calls", int64(0))); ok && !n.IsF {
			calls = n.I
		}
		var lastActive any
		if st, err := os.Stat(sf); err == nil {
			lastActive = st.ModTime().UTC().Format(time.RFC3339)
		}
		out = append(out, pyx.Dict{
			{K: "description", V: desc},
			{K: "agent_type", V: agentType},
			{K: "agent_id", V: strings.TrimPrefix(filepath.Base(strings.TrimSuffix(sf, ".jsonl")), "agent-")},
			{K: "model", V: model},
			{K: "calls", V: calls},
			{K: "tokens", V: pyx.AddN(totalIn, totalOut).Value()},
			{K: "cost_usd", V: pyx.RoundN(pyx.Fl(cost), 4).Value()},
			{K: "parent_session", V: sid},
			{K: "parent_topic", V: pyx.RuneHead(topic, dbCoachAgentDescMax)},
			{K: "last_active", V: lastActive},
		})
	}
	return out
}

//go:build windows

package fleet

// fa_detect_windows.go: the waste detectors of fleet.py (WasteFinding and
// DETECTOR_REGISTRY, in registry order): HeartbeatModelWaste,
// HeartbeatOverFrequency, BlockingHookDetector, SkillBloat,
// ToolDefinitionBloat, MemoryConfigOverhead, StaleCronConfig,
// EmptyHeartbeatRuns, SessionHistoryBloat, LoopDetection, AbandonedSessions.
//
// Numbers keep their Python types: monthly_waste_usd is the int 0 where
// fleet.py writes a literal 0 and a float otherwise, sums use CPython's
// compensated sum() (pyx.SumN), divisions are float.
//
// BlockingHookDetector's decision:block branch subtracts a naive DB date from
// an aware datetime.now(timezone.utc): Python raises TypeError and the audit
// crashes. The port hands that case off so Python reproduces the crash.

import (
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// faFinding is WasteFinding.
type faFinding struct {
	system, agentName, wasteType string
	tier                         int64
	severity                     string
	confidence                   float64
	description                  string
	usd                          pyx.Num // monthly_waste_usd
	tokens                       int64   // monthly_waste_tokens
	recommendation, fix          string
	evidence                     pyx.JsonObj
}

func faNewFinding(system, wasteType string, tier int64) *faFinding {
	return &faFinding{system: system, wasteType: wasteType, tier: tier,
		severity: "medium", confidence: 0.8, usd: pyx.Fl(0.0), evidence: pyx.JsonObj{}}
}

// faDays is max(1, len({r.timestamp.strftime("%Y-%m-%d") for r in runs})).
func faDays(runs []*faRun) int64 {
	seen := map[string]bool{}
	for _, r := range runs {
		seen[r.date] = true
	}
	return max(1, int64(len(seen)))
}

// faSumCost is sum(r.cost_usd for r in runs).
func faSumCost(runs []*faRun) pyx.Num {
	items := make([]pyx.Num, len(runs))
	for i, r := range runs {
		items[i] = r.cost
	}
	return pyx.SumN(items...)
}

func faSumTotal(runs []*faRun) int64 {
	var n int64
	for _, r := range runs {
		n += r.tokens.total()
	}
	return n
}

// faMonthly is (total / days) * 30.
func faMonthly(total pyx.Num, days int64) float64 {
	return pyx.MulN(pyx.DivN(total, pyx.I(days)), pyx.I(30)).Float()
}

// faAvgInt is int(total / n).
func faAvgInt(total int64, n int) int64 {
	return pyx.TruncInt(pyx.DivN(pyx.I(total), pyx.I(int64(n))).Float())
}

func faItoa(n int) string { return strconv.Itoa(n) }

// detectWaste runs every detector over one system's runs; cfg nil is the {}
// config of a system no adapter answers to.
func (e *faEnv) detectWaste(runs []*faRun, cfg *faConfig, system string) []*faFinding {
	if cfg == nil {
		cfg = &faConfig{hooks: pyx.JsonObj{}}
	}
	var out []*faFinding
	add := func(fs ...*faFinding) { out = append(out, fs...) }
	add(e.faHeartbeatModelWaste(runs, system)...)
	add(faHeartbeatOverFrequency(runs, system)...)
	add(faBlockingHook(cfg, system)...)
	add(e.faSkillBloat(cfg, system)...)
	add(faToolDefinitionBloat(cfg, system)...)
	add(faMemoryConfigOverhead(cfg, system)...)
	add(faStaleCron(cfg, system)...)
	add(faEmptyHeartbeat(runs, system)...)
	add(e.faSessionHistoryBloat(runs, system)...)
	add(faLoopDetection(runs, system)...)
	add(faAbandonedSessions(runs, system)...)
	return out
}

func faIsHeartbeat(r *faRun) bool { return r.runType == "heartbeat" || r.runType == "cron" }

// HeartbeatModelWaste
func (e *faEnv) faHeartbeatModelWaste(runs []*faRun, system string) []*faFinding {
	var expensive []*faRun
	for _, r := range runs {
		if faIsHeartbeat(r) && (r.model == "fable" || r.model == "opus" || r.model == "sonnet") {
			expensive = append(expensive, r)
		}
	}
	if len(expensive) == 0 {
		return nil
	}
	days := faDays(expensive)
	monthly := faMonthly(faSumCost(expensive), days)
	p := e.loadPricing()
	haiku := 0.0
	for _, r := range expensive {
		haiku += p.calculateCost(r.tokens, "haiku", 0, 0, false)
	}
	haikuMonthly := faMonthly(pyx.Fl(haiku), days)
	savings := float64(monthly - haikuMonthly)
	if savings < 0.10 {
		return nil
	}
	seen := map[string]bool{}
	var models []string
	for _, r := range expensive {
		if !seen[r.model] {
			seen[r.model] = true
			models = append(models, r.model)
		}
	}
	sort.Strings(models)
	f := faNewFinding(system, "heartbeat_model_waste", 1)
	f.severity = "medium"
	if savings > 5.0 {
		f.severity = "high"
	}
	f.confidence = 0.9
	f.description = faItoa(len(expensive)) + " heartbeat/cron runs using " + expensive[0].model + " instead of Haiku"
	f.usd = pyx.Fl(savings)
	f.tokens = faSumTotal(expensive)
	f.recommendation = "Route heartbeat/cron tasks to Haiku. Saves ~$" + faF(savings, 2) + "/month."
	f.fix = "# In your agent config, set heartbeat model:\nmodel: \"haiku\"  # was: " + strings.Join(models, "/")
	f.evidence = pyx.JsonObj{{K: "expensive_count", V: int64(len(expensive))}, {K: "models_used", V: maint.MtStrList(models)}}
	return []*faFinding{f}
}

// HeartbeatOverFrequency
func faHeartbeatOverFrequency(runs []*faRun, system string) []*faFinding {
	var hbs []*faRun
	for _, r := range runs {
		if faIsHeartbeat(r) {
			hbs = append(hbs, r)
		}
	}
	sort.SliceStable(hbs, func(i, j int) bool { return hbs[i].tsUS < hbs[j].tsUS })
	if len(hbs) < 3 {
		return nil
	}
	var short []pyx.Num
	for i := 1; i < len(hbs); i++ {
		gap := float64(float64(hbs[i].tsUS-hbs[i-1].tsUS) / 1e6)
		if 0 < gap && gap < 300 {
			short = append(short, pyx.Fl(gap))
		}
	}
	if len(short) < 3 {
		return nil
	}
	avg := pyx.DivN(pyx.SumN(short...), pyx.I(int64(len(short)))).Float()
	avgCost := pyx.DivN(faSumCost(hbs), pyx.I(int64(len(hbs))))
	actual := pyx.DivN(pyx.I(3600), pyx.Fl(avg))
	optimal := pyx.DivN(pyx.I(3600), pyx.I(300))
	extra := pyx.MaxN(pyx.I(0), pyx.SubN(actual, optimal))
	monthlyExtra := pyx.MulN(pyx.MulN(extra, pyx.I(16)), pyx.I(30))
	waste := pyx.MulN(monthlyExtra, avgCost).Float()
	if waste < 0.10 {
		return nil
	}
	f := faNewFinding(system, "heartbeat_over_frequency", 1)
	f.severity = "high"
	if waste < 2.0 {
		f.severity = "medium"
	}
	f.confidence = 0.7
	f.description = "Heartbeats averaging " + faF(avg, 0) + "s interval (" + faItoa(len(short)) + " intervals < 5 min)"
	f.usd = pyx.Fl(waste)
	f.recommendation = "Increase heartbeat interval to 5+ minutes. Current average: " + faF(avg, 0) + "s."
	f.fix = "# Increase heartbeat interval in agent config:\nheartbeat_interval: 300  # 5 minutes"
	f.evidence = pyx.JsonObj{{K: "avg_interval_seconds", V: avg}, {K: "short_count", V: int64(len(short))}}
	return []*faFinding{f}
}

// faHooks is config.get("hooks", {}) for `if not hooks: return []` followed
// by hooks.items(): nil when falsy; a non-dict raises (hand-off).
func faHooks(cfg *faConfig) pyx.JsonObj {
	if !pyx.PtQTruthy(cfg.hooks) {
		return nil
	}
	h, ok := cfg.hooks.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("hooks that is not a dict (.items() raises)")
	}
	return h
}

// BlockingHookDetector
func faBlockingHook(cfg *faConfig, system string) []*faFinding {
	hooks := faHooks(cfg)
	var out []*faFinding
	for _, kv := range hooks {
		list, ok := kv.V.([]any)
		if !ok {
			continue
		}
		for _, entry := range list {
			var cmds []any
			if d, ok := entry.(pyx.JsonObj); ok {
				if v, present := pyx.JsonObjGet(d, "command"); present {
					cmds = append(cmds, v)
				}
				switch inner := pyx.PtQGet(d, "hooks", []any{}).(type) {
				case []any:
					for _, in := range inner {
						if di, ok := in.(pyx.JsonObj); ok {
							cmds = append(cmds, pyx.PtQGet(di, "command", ""))
						}
					}
				case string, pyx.JsonObj:
					// iterating a str or a dict yields str: never a dict
				default:
					pyx.PtQFail("hook entry 'hooks' that is not iterable")
				}
			}
			for _, c := range cmds {
				if !pyx.PtQTruthy(c) {
					continue
				}
				cmd, ok := c.(string)
				if !ok {
					pyx.PtQFail("hook command that is not a str")
				}
				if strings.Contains(cmd, `"decision"`) && strings.Contains(cmd, `"block"`) {
					// datetime.now(timezone.utc) - r.timestamp: the runs audit
					// rebuilds from fleet.db hold naive dates, and there is at
					// least one run here, so Python raises (audit exits 1).
					ledger.McFail("can't subtract offset-naive and offset-aware datetimes (BlockingHookDetector)")
				}
				for _, kw := range []string{"curl ", " anthropic", " openai", " gemini"} {
					if strings.Contains(cmd, kw) {
						f := faNewFinding(system, "heavyweight_hook", 1)
						f.severity = "low"
						f.confidence = 0.6
						f.description = kv.K + " hook calls external API on every invocation"
						f.recommendation = "Consider caching API responses or moving to an async pattern."
						f.evidence = pyx.JsonObj{{K: "hook_event", V: kv.K}, {K: "command_preview", V: pyx.RuneHead(cmd, 80)}}
						out = append(out, f)
						break
					}
				}
			}
		}
	}
	return out
}

// SkillBloat
func (e *faEnv) faSkillBloat(cfg *faConfig, system string) []*faFinding {
	n := len(cfg.skills)
	if n <= 10 {
		return nil
	}
	var total int64
	names := make([]string, 0, n)
	for _, s := range cfg.skills {
		total += s.tokens
		names = append(names, s.name)
	}
	waste := total * 20 * 30
	cost := float64(float64(waste) * faPerM(3.0))
	fix := e.withMeasureCLI("# Move unused skills out of ~/.claude/skills/\n# Check which skills you actually use:\n# python3 measure.py trends --days 30")
	f := faNewFinding(system, "skill_bloat", 1)
	f.severity = "high"
	if n <= 20 {
		f.severity = "medium"
	}
	f.confidence = 0.8
	f.description = faItoa(n) + " skills loaded (" + maint.MtComma(total) + " tokens overhead per API call)"
	f.usd = pyx.Fl(cost)
	f.tokens = waste
	f.recommendation = "Archive unused skills. Each removed skill saves ~100 tokens per API call across all sessions."
	f.fix = fix
	f.evidence = pyx.JsonObj{{K: "skill_count", V: int64(n)}, {K: "skill_names", V: maint.MtStrList(names)}}
	return []*faFinding{f}
}

// ToolDefinitionBloat
func faToolDefinitionBloat(cfg *faConfig, system string) []*faFinding {
	n := int64(len(cfg.mcp))
	if n <= 3 {
		return nil
	}
	totalTools := n * 10
	eager := pyx.TruncInt(float64(float64(totalTools) * 0.3))
	deferred := totalTools - eager
	toolTokens := eager*150 + deferred*15
	pct := float64(float64(float64(toolTokens)/200_000) * 100)
	if pct < 15 {
		return nil
	}
	f := faNewFinding(system, "tool_definition_bloat", 1)
	f.severity = "medium"
	if pct > 30 {
		f.severity = "high"
	}
	f.confidence = 0.6
	f.description = "~" + maint.MtItoa(n) + " MCP servers with ~" + maint.MtItoa(totalTools) + " tools consuming ~" +
		maint.MtComma(toolTokens) + " tokens (" + faF(pct, 0) + "% of 200K context)"
	f.tokens = toolTokens * 20 * 30
	f.usd = pyx.I(0)
	f.recommendation = "Disable unused MCP servers. Use ToolSearch (deferred loading) for large tool sets."
	f.fix = "# Check which MCP servers are actually used:\n# Claude Code: review ~/.claude/settings.json mcpServers section"
	servers := cfg.mcp
	if len(servers) > 10 {
		servers = servers[:10]
	}
	f.evidence = pyx.JsonObj{{K: "mcp_count", V: n}, {K: "servers", V: maint.MtStrList(servers)}}
	return []*faFinding{f}
}

// MemoryConfigOverhead
func faMemoryConfigOverhead(cfg *faConfig, system string) []*faFinding {
	var out []*faFinding
	const label = "CLAUDE.md" // config.get("instruction_file_label", "CLAUDE.md")
	if cm := cfg.claudeMD; cm > 5000 {
		f := faNewFinding(system, "memory_config_overhead", 1)
		f.severity = "high"
		if cm <= 10000 {
			f.severity = "medium"
		}
		f.confidence = 0.9
		f.description = label + " is " + maint.MtComma(cm) + " tokens (injected every API call)"
		f.tokens = cm * 20 * 30
		f.usd = pyx.I(0)
		f.recommendation = "Slim " + label + " to <2,000 tokens. Move reference material to files loaded on demand."
		f.fix = "# Run token-optimizer for guided " + label + " optimization"
		f.evidence = pyx.JsonObj{{K: "claude_md_tokens", V: cm}}
		out = append(out, f)
	}
	if mem := cfg.memoryMD; mem > 5000 {
		f := faNewFinding(system, "memory_config_overhead", 1)
		f.severity = "medium"
		f.confidence = 0.9
		f.description = "MEMORY.md is " + maint.MtComma(mem) + " tokens (injected every API call)"
		f.tokens = mem * 20 * 30
		f.usd = pyx.I(0)
		f.recommendation = "Prune MEMORY.md. Keep it under 200 lines. Move details to individual memory files."
		f.evidence = pyx.JsonObj{{K: "memory_md_tokens", V: mem}}
		out = append(out, f)
	}
	return out
}

// StaleCronConfig
func faStaleCron(cfg *faConfig, system string) []*faFinding {
	hooks := faHooks(cfg)
	var out []*faFinding
	for _, kv := range hooks {
		list, ok := kv.V.([]any)
		if !ok {
			continue
		}
		for _, h := range list {
			d, ok := h.(pyx.JsonObj)
			if !ok {
				continue
			}
			c := pyx.PtQGet(d, "command", "")
			if !pyx.PtQTruthy(c) {
				continue
			}
			cmd, ok := c.(string)
			if !ok {
				pyx.PtQFail("hook command that is not a str (.split() raises)")
			}
			for _, part := range pyx.SplitSpace(cmd) {
				if !strings.HasPrefix(part, "/") || strings.HasPrefix(part, "/usr") || strings.HasPrefix(part, "/bin") {
					continue
				}
				if settings.SsStructExists(part) || strings.HasPrefix(part, "$") {
					continue
				}
				f := faNewFinding(system, "stale_cron", 1)
				f.severity = "low"
				f.confidence = 0.5
				f.description = "Hook '" + kv.K + "' references non-existent path: " + part
				f.recommendation = "Remove or fix the hook referencing a dead path."
				f.evidence = pyx.JsonObj{{K: "hook", V: kv.K}, {K: "command", V: cmd}, {K: "missing_path", V: part}}
				out = append(out, f)
			}
		}
	}
	return out
}

// EmptyHeartbeatRuns
func faEmptyHeartbeat(runs []*faRun, system string) []*faFinding {
	var confirmed []*faRun
	for _, r := range runs {
		t := r.tokens.total()
		if t > 5000 && r.tokens.out < 100 && r.msgCount <= 4 && (t > 50_000 || r.outcome == "empty") {
			confirmed = append(confirmed, r)
		}
	}
	if len(confirmed) < 2 {
		return nil
	}
	monthly := faMonthly(faSumCost(confirmed), faDays(confirmed))
	var in, out int64
	for _, r := range confirmed {
		in += r.tokens.in
		out += r.tokens.out
	}
	f := faNewFinding(system, "empty_heartbeat", 2)
	switch {
	case monthly > 10:
		f.severity = "critical"
	case monthly > 2:
		f.severity = "high"
	default:
		f.severity = "medium"
	}
	f.confidence = 0.85
	f.description = faItoa(len(confirmed)) + " empty runs: high context load, near-zero useful output"
	f.usd = pyx.Fl(monthly)
	f.tokens = faSumTotal(confirmed)
	f.recommendation = "Add guard conditions to skip runs when there's nothing to do. Route idle checks to Haiku."
	f.fix = "# Add early-exit check in heartbeat script:\nif ! has_pending_work; then exit 0; fi"
	f.evidence = pyx.JsonObj{
		{K: "empty_count", V: int64(len(confirmed))},
		{K: "avg_input", V: faAvgInt(in, len(confirmed))},
		{K: "avg_output", V: faAvgInt(out, len(confirmed))},
	}
	return []*faFinding{f}
}

// SessionHistoryBloat
func (e *faEnv) faSessionHistoryBloat(runs []*faRun, system string) []*faFinding {
	var long []*faRun
	var bloat int64
	for _, r := range runs {
		if r.msgCount > 30 && r.tokens.total() > 500_000 {
			long = append(long, r)
			bloat += r.tokens.in
		}
	}
	if len(long) == 0 {
		return nil
	}
	savings := pyx.TruncInt(float64(float64(bloat) * 0.4))
	days := faDays(long)
	fix := e.withMeasureCLI("# Install Smart Compaction:\npython3 measure.py setup-smart-compact")
	f := faNewFinding(system, "session_history_bloat", 2)
	f.severity = "medium"
	f.confidence = 0.6
	f.description = faItoa(len(long)) + " long sessions without apparent compaction (30+ messages, 500K+ input tokens)"
	f.tokens = pyx.TruncInt(faMonthly(pyx.I(savings), days))
	f.recommendation = "Compact earlier than the auto-compact line (about 967K tokens on 1M models unless you set /autocompact): run /compact when the conversation is long or changes topic. " +
		"Set up Smart Compaction for automatic protection."
	f.fix = fix
	f.evidence = pyx.JsonObj{{K: "long_session_count", V: int64(len(long))}, {K: "total_input_tokens", V: bloat}}
	return []*faFinding{f}
}

// LoopDetection
func faLoopDetection(runs []*faRun, system string) []*faFinding {
	var sus []*faRun
	for _, r := range runs {
		if r.msgCount > 20 && r.tokens.out < r.msgCount*2 && r.tokens.total() > 100_000 &&
			r.outcome != "empty" && r.outcome != "abandoned" && r.runType == "manual" {
			sus = append(sus, r)
		}
	}
	if len(sus) < 2 {
		return nil
	}
	monthly := faMonthly(faSumCost(sus), faDays(sus))
	if monthly < 1.00 {
		return nil
	}
	var msgs, out int64
	for _, r := range sus {
		msgs += r.msgCount
		out += r.tokens.out
	}
	f := faNewFinding(system, "loop_detection", 2)
	f.severity = "high"
	if monthly < 10 {
		f.severity = "medium"
	}
	f.confidence = 0.6
	f.description = faItoa(len(sus)) + " sessions with 15+ messages but near-zero output (potential stuck loops)"
	f.usd = pyx.Fl(monthly)
	f.tokens = faSumTotal(sus)
	f.recommendation = "Check these sessions for retry storms or stuck tool calls. Consider adding timeout/loop-break logic."
	f.evidence = pyx.JsonObj{
		{K: "suspect_count", V: int64(len(sus))},
		{K: "avg_messages", V: faAvgInt(msgs, len(sus))},
		{K: "avg_output", V: faAvgInt(out, len(sus))},
	}
	return []*faFinding{f}
}

// AbandonedSessions
func faAbandonedSessions(runs []*faRun, system string) []*faFinding {
	var ab []*faRun
	var in int64
	for _, r := range runs {
		if r.msgCount <= 2 && r.tokens.total() > 10_000 && r.runType == "manual" {
			ab = append(ab, r)
			in += r.tokens.in
		}
	}
	if len(ab) < 3 {
		return nil
	}
	monthly := faMonthly(faSumCost(ab), faDays(ab))
	if monthly < 0.20 {
		return nil
	}
	f := faNewFinding(system, "abandoned_sessions", 2)
	f.severity = "medium"
	if monthly < 1.0 {
		f.severity = "low"
	}
	f.confidence = 0.7
	f.description = faItoa(len(ab)) + " sessions abandoned after 1-2 messages (startup cost wasted)"
	f.usd = pyx.Fl(monthly)
	f.tokens = faSumTotal(ab)
	f.recommendation = "Consider batching quick questions into fewer sessions to amortize startup cost."
	f.evidence = pyx.JsonObj{{K: "abandoned_count", V: int64(len(ab))}, {K: "avg_input", V: faAvgInt(in, len(ab))}}
	return []*faFinding{f}
}

// json is the finding as cmd_audit's --json entry.
func (f *faFinding) json() pyx.JsonObj {
	return pyx.JsonObj{
		{K: "system", V: f.system},
		{K: "waste_type", V: f.wasteType},
		{K: "tier", V: f.tier},
		{K: "severity", V: f.severity},
		{K: "confidence", V: f.confidence},
		{K: "description", V: f.description},
		{K: "monthly_waste_usd", V: f.usd.Value()},
		{K: "monthly_waste_tokens", V: f.tokens},
		{K: "recommendation", V: f.recommendation},
		{K: "fix_snippet", V: f.fix},
		{K: "evidence", V: f.evidence},
	}
}

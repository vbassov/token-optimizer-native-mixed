//go:build windows

package main

// fa_detect_windows.go: the waste detectors of fleet.py (WasteFinding and
// DETECTOR_REGISTRY, in registry order): HeartbeatModelWaste,
// HeartbeatOverFrequency, BlockingHookDetector, SkillBloat,
// ToolDefinitionBloat, MemoryConfigOverhead, StaleCronConfig,
// EmptyHeartbeatRuns, SessionHistoryBloat, LoopDetection, AbandonedSessions.
//
// Numbers keep their Python types: monthly_waste_usd is the int 0 where
// fleet.py writes a literal 0 and a float otherwise, sums use CPython's
// compensated sum() (pySumN), divisions are float.
//
// BlockingHookDetector's decision:block branch subtracts a naive DB date from
// an aware datetime.now(timezone.utc): Python raises TypeError and the audit
// crashes. The port hands that case off so Python reproduces the crash.

import (
	"sort"
	"strconv"
	"strings"
)

// faFinding is WasteFinding.
type faFinding struct {
	system, agentName, wasteType string
	tier                         int64
	severity                     string
	confidence                   float64
	description                  string
	usd                          pyNum // monthly_waste_usd
	tokens                       int64 // monthly_waste_tokens
	recommendation, fix          string
	evidence                     jsonObj
}

func faNewFinding(system, wasteType string, tier int64) *faFinding {
	return &faFinding{system: system, wasteType: wasteType, tier: tier,
		severity: "medium", confidence: 0.8, usd: pyFl(0.0), evidence: jsonObj{}}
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
func faSumCost(runs []*faRun) pyNum {
	items := make([]pyNum, len(runs))
	for i, r := range runs {
		items[i] = r.cost
	}
	return pySumN(items...)
}

func faSumTotal(runs []*faRun) int64 {
	var n int64
	for _, r := range runs {
		n += r.tokens.total()
	}
	return n
}

// faMonthly is (total / days) * 30.
func faMonthly(total pyNum, days int64) float64 {
	return pyMulN(pyDivN(total, pyI(days)), pyI(30)).float()
}

// faAvgInt is int(total / n).
func faAvgInt(total int64, n int) int64 {
	return pyTruncInt(pyDivN(pyI(total), pyI(int64(n))).float())
}

func faItoa(n int) string { return strconv.Itoa(n) }

// detectWaste runs every detector over one system's runs; cfg nil is the {}
// config of a system no adapter answers to.
func (e *faEnv) detectWaste(runs []*faRun, cfg *faConfig, system string) []*faFinding {
	if cfg == nil {
		cfg = &faConfig{hooks: jsonObj{}}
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
	haikuMonthly := faMonthly(pyFl(haiku), days)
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
	f.usd = pyFl(savings)
	f.tokens = faSumTotal(expensive)
	f.recommendation = "Route heartbeat/cron tasks to Haiku. Saves ~$" + faF(savings, 2) + "/month."
	f.fix = "# In your agent config, set heartbeat model:\nmodel: \"haiku\"  # was: " + strings.Join(models, "/")
	f.evidence = jsonObj{{"expensive_count", int64(len(expensive))}, {"models_used", mtStrList(models)}}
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
	var short []pyNum
	for i := 1; i < len(hbs); i++ {
		gap := float64(float64(hbs[i].tsUS-hbs[i-1].tsUS) / 1e6)
		if 0 < gap && gap < 300 {
			short = append(short, pyFl(gap))
		}
	}
	if len(short) < 3 {
		return nil
	}
	avg := pyDivN(pySumN(short...), pyI(int64(len(short)))).float()
	avgCost := pyDivN(faSumCost(hbs), pyI(int64(len(hbs))))
	actual := pyDivN(pyI(3600), pyFl(avg))
	optimal := pyDivN(pyI(3600), pyI(300))
	extra := pyMaxN(pyI(0), pySubN(actual, optimal))
	monthlyExtra := pyMulN(pyMulN(extra, pyI(16)), pyI(30))
	waste := pyMulN(monthlyExtra, avgCost).float()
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
	f.usd = pyFl(waste)
	f.recommendation = "Increase heartbeat interval to 5+ minutes. Current average: " + faF(avg, 0) + "s."
	f.fix = "# Increase heartbeat interval in agent config:\nheartbeat_interval: 300  # 5 minutes"
	f.evidence = jsonObj{{"avg_interval_seconds", avg}, {"short_count", int64(len(short))}}
	return []*faFinding{f}
}

// faHooks is config.get("hooks", {}) for `if not hooks: return []` followed
// by hooks.items(): nil when falsy; a non-dict raises (hand-off).
func faHooks(cfg *faConfig) jsonObj {
	if !ptQTruthy(cfg.hooks) {
		return nil
	}
	h, ok := cfg.hooks.(jsonObj)
	if !ok {
		ptQFail("hooks that is not a dict (.items() raises)")
	}
	return h
}

// BlockingHookDetector
func faBlockingHook(cfg *faConfig, system string) []*faFinding {
	hooks := faHooks(cfg)
	var out []*faFinding
	for _, kv := range hooks {
		list, ok := kv.v.([]any)
		if !ok {
			continue
		}
		for _, entry := range list {
			var cmds []any
			if d, ok := entry.(jsonObj); ok {
				if v, present := jsonObjGet(d, "command"); present {
					cmds = append(cmds, v)
				}
				switch inner := ptQGet(d, "hooks", []any{}).(type) {
				case []any:
					for _, in := range inner {
						if di, ok := in.(jsonObj); ok {
							cmds = append(cmds, ptQGet(di, "command", ""))
						}
					}
				case string, jsonObj:
					// iterating a str or a dict yields str: never a dict
				default:
					ptQFail("hook entry 'hooks' that is not iterable")
				}
			}
			for _, c := range cmds {
				if !ptQTruthy(c) {
					continue
				}
				cmd, ok := c.(string)
				if !ok {
					ptQFail("hook command that is not a str")
				}
				if strings.Contains(cmd, `"decision"`) && strings.Contains(cmd, `"block"`) {
					// datetime.now(timezone.utc) - r.timestamp: the runs audit
					// rebuilds from fleet.db hold naive dates, and there is at
					// least one run here, so Python raises (audit exits 1).
					mcFail("can't subtract offset-naive and offset-aware datetimes (BlockingHookDetector)")
				}
				for _, kw := range []string{"curl ", " anthropic", " openai", " gemini"} {
					if strings.Contains(cmd, kw) {
						f := faNewFinding(system, "heavyweight_hook", 1)
						f.severity = "low"
						f.confidence = 0.6
						f.description = kv.k + " hook calls external API on every invocation"
						f.recommendation = "Consider caching API responses or moving to an async pattern."
						f.evidence = jsonObj{{"hook_event", kv.k}, {"command_preview", runeHead(cmd, 80)}}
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
	f.description = faItoa(n) + " skills loaded (" + mtComma(total) + " tokens overhead per API call)"
	f.usd = pyFl(cost)
	f.tokens = waste
	f.recommendation = "Archive unused skills. Each removed skill saves ~100 tokens per API call across all sessions."
	f.fix = fix
	f.evidence = jsonObj{{"skill_count", int64(n)}, {"skill_names", mtStrList(names)}}
	return []*faFinding{f}
}

// ToolDefinitionBloat
func faToolDefinitionBloat(cfg *faConfig, system string) []*faFinding {
	n := int64(len(cfg.mcp))
	if n <= 3 {
		return nil
	}
	totalTools := n * 10
	eager := pyTruncInt(float64(float64(totalTools) * 0.3))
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
	f.description = "~" + mtItoa(n) + " MCP servers with ~" + mtItoa(totalTools) + " tools consuming ~" +
		mtComma(toolTokens) + " tokens (" + faF(pct, 0) + "% of 200K context)"
	f.tokens = toolTokens * 20 * 30
	f.usd = pyI(0)
	f.recommendation = "Disable unused MCP servers. Use ToolSearch (deferred loading) for large tool sets."
	f.fix = "# Check which MCP servers are actually used:\n# Claude Code: review ~/.claude/settings.json mcpServers section"
	servers := cfg.mcp
	if len(servers) > 10 {
		servers = servers[:10]
	}
	f.evidence = jsonObj{{"mcp_count", n}, {"servers", mtStrList(servers)}}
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
		f.description = label + " is " + mtComma(cm) + " tokens (injected every API call)"
		f.tokens = cm * 20 * 30
		f.usd = pyI(0)
		f.recommendation = "Slim " + label + " to <2,000 tokens. Move reference material to files loaded on demand."
		f.fix = "# Run token-optimizer for guided " + label + " optimization"
		f.evidence = jsonObj{{"claude_md_tokens", cm}}
		out = append(out, f)
	}
	if mem := cfg.memoryMD; mem > 5000 {
		f := faNewFinding(system, "memory_config_overhead", 1)
		f.severity = "medium"
		f.confidence = 0.9
		f.description = "MEMORY.md is " + mtComma(mem) + " tokens (injected every API call)"
		f.tokens = mem * 20 * 30
		f.usd = pyI(0)
		f.recommendation = "Prune MEMORY.md. Keep it under 200 lines. Move details to individual memory files."
		f.evidence = jsonObj{{"memory_md_tokens", mem}}
		out = append(out, f)
	}
	return out
}

// StaleCronConfig
func faStaleCron(cfg *faConfig, system string) []*faFinding {
	hooks := faHooks(cfg)
	var out []*faFinding
	for _, kv := range hooks {
		list, ok := kv.v.([]any)
		if !ok {
			continue
		}
		for _, h := range list {
			d, ok := h.(jsonObj)
			if !ok {
				continue
			}
			c := ptQGet(d, "command", "")
			if !ptQTruthy(c) {
				continue
			}
			cmd, ok := c.(string)
			if !ok {
				ptQFail("hook command that is not a str (.split() raises)")
			}
			for _, part := range splitSpace(cmd) {
				if !strings.HasPrefix(part, "/") || strings.HasPrefix(part, "/usr") || strings.HasPrefix(part, "/bin") {
					continue
				}
				if ssStructExists(part) || strings.HasPrefix(part, "$") {
					continue
				}
				f := faNewFinding(system, "stale_cron", 1)
				f.severity = "low"
				f.confidence = 0.5
				f.description = "Hook '" + kv.k + "' references non-existent path: " + part
				f.recommendation = "Remove or fix the hook referencing a dead path."
				f.evidence = jsonObj{{"hook", kv.k}, {"command", cmd}, {"missing_path", part}}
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
	f.usd = pyFl(monthly)
	f.tokens = faSumTotal(confirmed)
	f.recommendation = "Add guard conditions to skip runs when there's nothing to do. Route idle checks to Haiku."
	f.fix = "# Add early-exit check in heartbeat script:\nif ! has_pending_work; then exit 0; fi"
	f.evidence = jsonObj{
		{"empty_count", int64(len(confirmed))},
		{"avg_input", faAvgInt(in, len(confirmed))},
		{"avg_output", faAvgInt(out, len(confirmed))},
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
	savings := pyTruncInt(float64(float64(bloat) * 0.4))
	days := faDays(long)
	fix := e.withMeasureCLI("# Install Smart Compaction:\npython3 measure.py setup-smart-compact")
	f := faNewFinding(system, "session_history_bloat", 2)
	f.severity = "medium"
	f.confidence = 0.6
	f.description = faItoa(len(long)) + " long sessions without apparent compaction (30+ messages, 500K+ input tokens)"
	f.tokens = pyTruncInt(faMonthly(pyI(savings), days))
	f.recommendation = "Compact earlier than the auto-compact line (about 967K tokens on 1M models unless you set /autocompact): run /compact when the conversation is long or changes topic. " +
		"Set up Smart Compaction for automatic protection."
	f.fix = fix
	f.evidence = jsonObj{{"long_session_count", int64(len(long))}, {"total_input_tokens", bloat}}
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
	f.usd = pyFl(monthly)
	f.tokens = faSumTotal(sus)
	f.recommendation = "Check these sessions for retry storms or stuck tool calls. Consider adding timeout/loop-break logic."
	f.evidence = jsonObj{
		{"suspect_count", int64(len(sus))},
		{"avg_messages", faAvgInt(msgs, len(sus))},
		{"avg_output", faAvgInt(out, len(sus))},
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
	f.usd = pyFl(monthly)
	f.tokens = faSumTotal(ab)
	f.recommendation = "Consider batching quick questions into fewer sessions to amortize startup cost."
	f.evidence = jsonObj{{"abandoned_count", int64(len(ab))}, {"avg_input", faAvgInt(in, len(ab))}}
	return []*faFinding{f}
}

// json is the finding as cmd_audit's --json entry.
func (f *faFinding) json() jsonObj {
	return jsonObj{
		{"system", f.system},
		{"waste_type", f.wasteType},
		{"tier", f.tier},
		{"severity", f.severity},
		{"confidence", f.confidence},
		{"description", f.description},
		{"monthly_waste_usd", f.usd.value()},
		{"monthly_waste_tokens", f.tokens},
		{"recommendation", f.recommendation},
		{"fix_snippet", f.fix},
		{"evidence", f.evidence},
	}
}

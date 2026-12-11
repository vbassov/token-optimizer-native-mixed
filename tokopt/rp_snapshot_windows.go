//go:build windows

package main

// rp_snapshot_windows.go: `report`, `snapshot <label>`, `compare` and the
// no-op `keepwarm-arm` (skills/token-optimizer/scripts/_measure/audit.py
// full_report, take_snapshot, sanitize_label, print_snapshot_summary,
// compare_snapshots; runtime.py _fmt_context_window; trends.py
// _log_savings_event for the compare credit). The measurement is the
// SessionStart port of audit._build_snapshot (ss_struct_*_windows.go).
//
// Hand-offs: a remote host (Cowork prints other labels), `snapshot` without a
// label (the usage text), a snapshot directory that cannot be created (the
// OSError text), snapshot files that do not decode or hold values of an
// unexpected type, an aware or unusual `timestamp`, and whatever the reused
// measurement refuses.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var rpLabelRe = lazyRe(`^[a-zA-Z0-9_-]+$`)

func runKeepwarmArm(args []string) int {
	_, exit := rpGlobalArgs(args)
	if exit >= 0 && exit != rpHandoff {
		return exit
	}
	return 0 // old hook registrations; the Stop flush owns arming
}

func runReport(args []string) int {
	return rpMain(args, func(o *rpOut, _ []string) int {
		sc := rpSSCtx()
		m := newSSStructM(sc)
		if m == nil {
			ptQFail("measure_components: no cwd")
		}
		var comps jsonObj
		var baselines []any
		if ssStructCatch(func() {
			comps = m.measure()
			baselines = ssStructSessionBaselines(m, 10)
		}) {
			ptQFail("measure_components raised")
		}
		totals := ssStructTotals(comps)
		calibration := ssStructCalibration(totals, baselines)
		snap := jsonObj{{"label", "current"}, {"timestamp", ptPyNowISO(time.Now())}, {"components", comps},
			{"session_baselines", baselines}, {"totals", totals}, {"calibration", calibration}}
		rpForwardSS(o, sc)
		o.P("\n" + strings.Repeat("=", 55))
		o.P("  TOKEN OVERHEAD REPORT")
		o.P(strings.Repeat("=", 55))
		rpSnapshotSummary(o, sc.env, snap)
		if len(baselines) > 0 {
			o.P("\n  --- Recent Session Baselines (from JSONL logs) ---")
			for _, b := range baselines {
				dt := runeHead(rpStr(rpIdx(b, "date")), 16)
				o.P("    " + dt + "  " + rpF(rpIdx(b, "baseline_tokens"), ">7,") + " tokens")
			}
		}
		o.P("\n" + strings.Repeat("=", 55))
		return 0
	})
}

func runSnapshot(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		if len(args) < 1 {
			o.out.WriteString(mcCmdText(ptPluginRoot, rpUsageText)) // cli.main's final else
			return 0
		}
		label := args[0]
		if strings.HasSuffix(label, "\n") && rpLabelRe().MatchString(label[:len(label)-1]) {
			ptQFail("label with a trailing newline") // Python's "$" accepts it
		}
		if !rpLabelRe().MatchString(label) {
			o.P("[Error] Snapshot label must contain only letters, numbers, hyphens, underscores.")
			return 1
		}
		sc := rpSSCtx()
		if err := os.MkdirAll(sc.snap, 0o777); err != nil {
			ptQFail("snapshot directory cannot be created")
		}
		if st, err := os.Stat(sc.snap); err != nil || !st.IsDir() || os.Chmod(sc.snap, 0o700) != nil {
			ptQFail("snapshot directory cannot be created")
		}
		var snap jsonObj
		if ssStructCatch(func() { snap = ssStructBuildSnapshot(sc, label) }) {
			ptQFail("_build_snapshot raised")
		}
		rpForwardSS(o, sc)
		path := filepath.Join(sc.snap, "snapshot_"+label+".json")
		if ssMiscExists(path) {
			o.P("  [Note] Overwriting existing snapshot '" + label + "'")
		}
		body := strings.ReplaceAll(jsonDumpsIndent(snap, true), "\n", ssStructFdopenNL)
		o.P("\n[Token Optimizer] Snapshot '" + label + "' saved to " + path)
		o.P("  [Note] Snapshot contains system config details. Do not share publicly.")
		rpSnapshotSummary(o, sc.env, snap)
		// The write comes last: everything above can still hand off.
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			ptQFail("snapshot file cannot be opened") // Python: a traceback
		}
		_, werr := f.WriteString(body)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			o.out.Reset() // the file is half written; Python would raise mid-write
			ptQFail("snapshot write failed")
		}
		return 0
	})
}

// rpFmtContextWindow is runtime._fmt_context_window(size).
func rpFmtContextWindow(size int64) string {
	if size >= 1_000_000 {
		if size%1_000_000 == 0 {
			return rpF(float64(size)/1_000_000, ".0f") + "M"
		}
		return rpF(float64(size)/1_000_000, ".1f") + "M"
	}
	q := size / 1000
	if size < 0 && size%1000 != 0 {
		q--
	}
	return rpStr(q) + "K"
}

// rpSnapshotSummary is audit.print_snapshot_summary(snapshot) off Cowork.
func rpSnapshotSummary(o *rpOut, e *ptQEnv, snapshot jsonObj) {
	c := rpIdx(snapshot, "components")
	t := rpIdx(snapshot, "totals")
	o.P("\n" + strings.Repeat("=", 55))
	o.P("  Snapshot: " + rpStr(rpIdx(snapshot, "label")) + " (" + runeHead(rpStr(rpIdx(snapshot, "timestamp")), 16) + ")")
	o.P(strings.Repeat("=", 55))

	comps, ok := c.(jsonObj)
	if !ok {
		ptQFail("components that are not a dict")
	}
	instructionTotal := pyI(0)
	for _, kv := range comps {
		if !strings.HasPrefix(kv.k, "claude_md") {
			continue
		}
		tokens := rpGet(kv.v, "tokens", int64(0))
		if pyGT(rpNum(tokens), pyI(0)) {
			instructionTotal = pyAddN(instructionTotal, rpNum(tokens))
			lines := rpGet(kv.v, "lines", int64(0))
			o.P("  " + rpF(kv.k, "<35s") + " " + rpF(tokens, ">6,") + " tokens  [" + rpStr(lines) + " lines]")
		}
	}
	if !instructionTotal.truthy() {
		o.P("  " + rpF("CLAUDE.md", "<35s") + "     0 tokens  [not found]")
	}

	if mem, has := jsonObjGet(comps, "memory_md"); has {
		unit := rpStr(rpGet(mem, "lines", int64(0))) + " lines"
		o.P("  " + rpF("MEMORY.md", "<35s") + " " + rpF(rpGet(mem, "tokens", int64(0)), ">6,") + " tokens  [" + unit + "]")
	}

	s := rpGet(comps, "skills", jsonObj{})
	o.P("  " + rpF("Skills (frontmatter)", "<35s") + " " + rpF(rpGet(s, "tokens", int64(0)), ">6,") +
		" tokens  [" + rpStr(rpGet(s, "count", int64(0))) + " skills]")
	ps := rpGet(comps, "plugin_skills", jsonObj{})
	if pyGT(rpNum(rpGet(ps, "count", int64(0))), pyI(0)) {
		disabled := rpGet(ps, "disabled_plugins", []any{})
		suffix := ""
		if ptQTruthy(disabled) {
			suffix = ", " + rpStr(int64(rpLen(disabled))) + " disabled"
		}
		var plugins []string
		for _, p := range rpListAny(rpGet(ps, "plugins", []any{})) {
			switch x := p.(type) {
			case string:
				plugins = append(plugins, x)
			case jsonObj:
				if name := rpGet(x, "name", nil); ptQTruthy(name) {
					plugins = append(plugins, rpStr(name))
				}
			}
		}
		perPlugin := rpDict(rpGet(ps, "per_plugin", nil))
		head := "    " + rpF("+ Plugin skills", "<33s") + " " + rpF(rpGet(ps, "tokens", int64(0)), ">6,") + " tokens  ["
		count := rpStr(rpGet(ps, "count", int64(0)))
		if len(perPlugin) > 0 {
			items := append(jsonObj{}, perPlugin...)
			sort.SliceStable(items, func(i, j int) bool { return items[i].k < items[j].k })
			parts := make([]string, len(items))
			for i, kv := range items {
				parts[i] = rpStr(kv.v) + " " + kv.k
			}
			o.P(head + count + ": " + strings.Join(parts, ", ") + suffix + "]")
		} else {
			label := "plugins"
			if len(plugins) > 0 {
				label = strings.Join(plugins, ", ")
			}
			o.P(head + count + " from " + label + suffix + "]")
		}
		if dupes := rpGet(ps, "duplicate_skills", jsonObj{}); ptQTruthy(dupes) {
			n := pyI(0)
			for _, kv := range rpDict(dupes) {
				n = pyAddN(n, pyI(int64(rpLen(kv.v)-1)))
			}
			o.P("    " + rpF("  ⚠ Duplicate skills", "<33s") + "          [" + n.str() + " extra copies from worktrees/stale installs]")
		}
		if sus := rpGet(ps, "suspicious_paths", []any{}); ptQTruthy(sus) {
			seen := map[string]bool{}
			var reasons []string
			for _, x := range rpListAny(sus) {
				r, isStr := rpIdx(x, "reason").(string)
				if !isStr {
					ptQFail("suspicious path reason that is not a str")
				}
				if !seen[r] {
					seen[r] = true
					reasons = append(reasons, r)
				}
			}
			if len(reasons) > 1 {
				sort.Strings(reasons) // a set: Python's order depends on the hash seed
			}
			o.P("    " + rpF("  ⚠ Suspicious paths", "<33s") + "          [plugins loaded from: " + strings.Join(reasons, ", ") + "]")
		}
	}

	cmd := rpGet(comps, "commands", jsonObj{})
	o.P("  " + rpF("Commands (frontmatter)", "<35s") + " " + rpF(rpGet(cmd, "tokens", int64(0)), ">6,") +
		" tokens  [" + rpStr(rpGet(cmd, "count", int64(0))) + " commands]")
	pc := rpGet(comps, "plugin_commands", jsonObj{})
	if pyGT(rpNum(rpGet(pc, "count", int64(0))), pyI(0)) {
		o.P("    " + rpF("+ Plugin commands", "<33s") + " " + rpF(rpGet(pc, "tokens", int64(0)), ">6,") +
			" tokens  [" + rpStr(rpGet(pc, "count", int64(0))) + " from plugins]")
	}

	mcp := rpGet(comps, "mcp_tools", jsonObj{})
	srvCount := rpGet(mcp, "server_count", int64(0))
	mcpLabel := "MCP tools (" + rpStr(rpGet(mcp, "loading_mode", "deferred")) + ", tool surface)"
	disabledSuffix, pendingSuffix := "", ""
	if d := rpList(rpGet(mcp, "disabled_for_project", nil)); len(d) > 0 {
		disabledSuffix = ", " + rpStr(int64(len(d))) + " disabled for this project"
	}
	if p := rpList(rpGet(mcp, "pending_project_approval", nil)); len(p) > 0 {
		pendingSuffix = ", " + rpStr(int64(len(p))) + " pending approval"
	}
	o.P("  " + rpF(mcpLabel, "<35s") + " " + rpF(rpGet(mcp, "tokens", int64(0)), ">6,") + " tokens  [" +
		rpStr(srvCount) + " servers, ~" + rpStr(rpGet(mcp, "tool_count_estimate", int64(0))) + " tools" +
		disabledSuffix + pendingSuffix + "]")
	if rpEq(rpGet(rpDict(rpGet(mcp, "account_connectors", nil)), "status", nil), "NOT MEASURED") {
		o.P("    " + rpF("+ Account connectors", "<33s") + " " + rpF("NOT MEASURED", ">12s") + "  [server-side at claude.ai, no local config]")
	}
	if rpEq(rpGet(rpDict(rpGet(mcp, "server_instructions", nil)), "status", nil), "NOT MEASURED") && pyGT(rpNum(srvCount), pyI(0)) {
		o.P("    " + rpF("+ Server instructions", "<33s") + " " + rpF("NOT MEASURED", ">12s") + "  [runtime-provided, capped 2 KB each, no local copy]")
	}

	rules := rpGet(comps, "rules", jsonObj{})
	if pyGT(rpNum(rpGet(rules, "count", int64(0))), pyI(0)) {
		o.P("  " + rpF("Rules (.claude/rules/)", "<35s") + " " + rpF(rpGet(rules, "tokens", int64(0)), ">6,") + " tokens  [" +
			rpStr(rpGet(rules, "count", int64(0))) + " files, " + rpStr(rpGet(rules, "always_loaded", int64(0))) + " always-loaded]")
	}
	imports := rpGet(comps, "imports", jsonObj{})
	if pyGT(rpNum(rpGet(imports, "count", int64(0))), pyI(0)) {
		o.P("  " + rpF("@imports in CLAUDE.md", "<35s") + " " + rpF(rpGet(imports, "tokens", int64(0)), ">6,") + " tokens  [" +
			rpStr(rpGet(imports, "count", int64(0))) + " imports]")
	}
	cl := rpGet(comps, "claude_local_md", jsonObj{})
	if ptQTruthy(rpGet(cl, "exists", nil)) {
		o.P("  " + rpF("CLAUDE.local.md", "<35s") + " " + rpF(rpGet(cl, "tokens", int64(0)), ">6,") + " tokens  [" +
			rpStr(rpGet(cl, "lines", int64(0))) + " lines]")
	}
	core := rpGet(comps, "core_system", jsonObj{})
	o.P("  " + rpF("Core system (fixed)", "<35s") + " " + rpF(rpGet(core, "tokens", int64(0)), ">6,") + " tokens")

	o.P("  " + strings.Repeat("=", 53))
	est := rpGet(t, "estimated_total", rpGet(t, "total_overhead", int64(0)))
	o.P("  " + rpF("ESTIMATED TOTAL", "<35s") + " " + rpF(est, ">6,") + " tokens")
	window, _ := detectContextWindow(e)
	var pct any = int64(0)
	if window != 0 {
		pct = pyMulN(pyDivN(rpNum(est), pyI(window)), pyI(100)).value()
	}
	o.P("  " + rpF("Context used before typing", "<35s") + " " + rpF(pct, ">5.1f") + "% of " + rpFmtContextWindow(window) + " window")

	if baselines := rpListAny(rpGet(snapshot, "session_baselines", []any{})); len(baselines) > 0 {
		sum := make([]pyNum, len(baselines))
		for i, b := range baselines {
			sum[i] = rpNum(rpIdx(b, "baseline_tokens"))
		}
		avg := pyDivN(pySumN(sum...), pyI(int64(len(baselines))))
		o.P("\n  Real session baseline (avg of " + rpStr(int64(len(baselines))) + "): " + rpF(avg.value(), ",.0f") + " tokens")
		o.P("  (includes system reminders, conversation history, etc.)")
	}

	exclusion := rpGet(comps, "file_exclusion", jsonObj{})
	hooks := rpGet(comps, "hooks", jsonObj{})
	g := rpLen(rpGet(exclusion, "global_deny_rules", []any{}))
	p := rpLen(rpGet(exclusion, "project_deny_rules", []any{}))
	excl := "NONE"
	if g+p > 0 {
		var parts []string
		if g > 0 {
			parts = append(parts, rpStr(int64(g))+" global")
		}
		if p > 0 {
			parts = append(parts, rpStr(int64(p))+" project")
		}
		excl = rpStr(int64(g+p)) + " deny rules (" + strings.Join(parts, ", ") + ")"
	}
	o.P("\n  File exclusion rules: " + excl)
	hookNames := "NONE"
	if ptQTruthy(rpGet(hooks, "configured", nil)) {
		hookNames = rpJoinStr(rpGet(hooks, "names", []any{}), ", ")
	}
	o.P("  Hooks: " + hookNames)
	for _, hw := range rpListAny(rpGet(hooks, "warnings", []any{})) {
		o.P("    WARNING: " + rpStr(hw))
	}

	if found := rpGet(rpGet(comps, "settings_env", jsonObj{}), "found", jsonObj{}); ptQTruthy(found) {
		var parts []string
		for _, kv := range rpDict(found) {
			parts = append(parts, kv.k+"="+rpStr(kv.v))
		}
		o.P("  Settings env vars: " + strings.Join(parts, ", "))
	}
	if ptQTruthy(rpGet(rpGet(comps, "settings_local", jsonObj{}), "exists", nil)) {
		o.P("  settings.local.json: Found")
	}

	verbose := rpListAny(rpGet(rpGet(comps, "skill_frontmatter_quality", jsonObj{}), "verbose_skills", []any{}))
	var truncated, long []string
	for _, sk := range verbose {
		name := colStripANSI(rpStr(rpIdx(sk, "name")))
		if ptQTruthy(rpGet(sk, "truncated", nil)) {
			truncated = append(truncated, name)
		} else {
			long = append(long, name)
		}
	}
	more := func(names []string) string {
		head := names
		if len(head) > 5 {
			head = head[:5]
		}
		s := strings.Join(head, ", ")
		if len(names) > 5 {
			s += "..."
		}
		return s
	}
	if len(truncated) > 0 {
		o.P("  TRUNCATED skill descriptions (>1,536 chars): " + rpStr(int64(len(truncated))) + " (" + more(truncated) + ")")
	}
	if len(long) > 0 {
		o.P("  Verbose skill descriptions (>200 chars): " + rpStr(int64(len(long))) + " (" + more(long) + ")")
	}

	cal := rpGet(snapshot, "calibration", jsonObj{})
	if ptQTruthy(rpGet(cal, "significant", nil)) {
		o.P("\n  Calibration gap: estimated " + rpF(rpIdx(t, "estimated_total"), ",") + " vs real " +
			rpF(rpIdx(cal, "avg_real_baseline"), ",") + " (" + rpF(rpIdx(cal, "gap_pct"), "+.0f") + "%)")
		o.P("  (Based on " + rpStr(rpIdx(cal, "sessions_sampled")) + " recent sessions. Gap likely from unmeasured system overhead.)")
	}
}

// rpListAny is a value that must be a list (a TypeError on iteration otherwise).
func rpListAny(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		return rpList(x)
	case nil:
		ptQFail("iteration over None")
	}
	ptQFail("iteration over a value that is not a list")
	return nil
}

// rpJoinStr is ", ".join(list): every item must be a str.
func rpJoinStr(v any, sep string) string {
	items := rpListAny(v)
	parts := make([]string, len(items))
	for i, x := range items {
		s, ok := x.(string)
		if !ok {
			ptQFail("join of a non-str")
		}
		parts[i] = s
	}
	return strings.Join(parts, sep)
}

// rpEq is v == s for a str s.
func rpEq(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// ---- compare ---------------------------------------------------------------------------------

var rpNaiveISORe = lazyRe(`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(\.\d{6})?$`)

func runCompare(args []string) int {
	return rpMain(args, func(o *rpOut, _ []string) int {
		e := rpQEnv()
		snap, ok := ptSnapshotDir()
		if !ok {
			ptQFail("snapshot dir")
		}
		beforePath := filepath.Join(snap, "snapshot_before.json")
		afterPath := filepath.Join(snap, "snapshot_after.json")
		if !ssMiscExists(beforePath) {
			o.P(mtMeasureHint("\n[Error] No 'before' snapshot found. Run: python3 measure.py snapshot before"))
			return 0
		}
		if !ssMiscExists(afterPath) {
			o.P(mtMeasureHint("\n[Error] No 'after' snapshot found. Run: python3 measure.py snapshot after"))
			return 0
		}
		load := func(path string) jsonObj {
			f := ptQReadJSON(path, false)
			if f.state != jsonFileOK {
				ptQFail("snapshot file that does not load") // the exception text is Python's
			}
			d, ok := f.v.(jsonObj)
			if !ok {
				ptQFail("snapshot that is not a dict")
			}
			return d
		}
		before, after := load(beforePath), load(afterPath)

		if ts, has := jsonObjGet(before, "timestamp"); has {
			s, isStr := ts.(string)
			if !isStr {
				ptQFail("snapshot timestamp that is not a str")
			}
			m := rpNaiveISORe().FindStringSubmatch(s)
			if m == nil {
				ptQFail("snapshot timestamp this port does not parse")
			}
			at, err := time.Parse("2006-01-02T15:04:05.999999", s)
			if err != nil {
				ptQFail("snapshot timestamp this port does not parse")
			}
			now := time.Now()
			wall := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), now.Second(),
				now.Nanosecond()/1000*1000, time.UTC)
			age := wall.Sub(at).Seconds()
			if age > 86400 {
				o.P("\n  [Warning] 'before' snapshot is " + rpStr(pyTruncInt(age/86400)) + "d old. Consider re-taking it.")
			}
		}
		bc := rpIdx(before, "components")
		ac := rpIdx(after, "components")
		if _, ok := bc.(jsonObj); !ok {
			ptQFail("components that are not a dict")
		}
		if _, ok := ac.(jsonObj); !ok {
			ptQFail("components that are not a dict")
		}
		o.P("\n" + strings.Repeat("=", 65))
		o.P("  TOKEN OPTIMIZER - BEFORE vs AFTER")
		o.P("  Before: " + runeHead(rpStrIdx(before, "timestamp"), 16))
		o.P("  After:  " + runeHead(rpStrIdx(after, "timestamp"), 16))
		o.P(strings.Repeat("=", 65))
		o.P("\n  " + rpF("Component", "<25s") + " " + rpF("Before", ">8s") + " " + rpF("After", ">8s") + " " +
			rpF("Saved", ">8s") + " " + rpF("%", ">6s"))
		o.P("  " + strings.Repeat("-", 57))

		type row struct {
			name   string
			bv, av pyNum
		}
		tok := func(comps any, key string) pyNum {
			return rpNum(rpGet(rpGet(comps, key, jsonObj{}), "tokens", int64(0)))
		}
		claude := func(comps any) pyNum {
			var items []pyNum
			for _, kv := range comps.(jsonObj) {
				if strings.HasPrefix(kv.k, "claude_md") {
					items = append(items, rpNum(rpGet(kv.v, "tokens", int64(0))))
				}
			}
			return pySumN(items...)
		}
		memRow := "MEMORY.md"
		if ptQTruthy(rpGet(rpGet(bc, "memory_md", jsonObj{}), "truncated", nil)) ||
			ptQTruthy(rpGet(rpGet(ac, "memory_md", jsonObj{}), "truncated", nil)) {
			memRow = "MEMORY.md (partial)"
		}
		mcpTok := func(comps any) pyNum {
			return rpNum(rpGet(rpGet(comps, "mcp_tools", rpGet(comps, "mcp_servers", jsonObj{})), "tokens", int64(0)))
		}
		rows := []row{
			{"CLAUDE.md (all)", claude(bc), claude(ac)},
			{memRow, tok(bc, "memory_md"), tok(ac, "memory_md")},
			{"Skills", pyAddN(tok(bc, "skills"), tok(bc, "plugin_skills")), pyAddN(tok(ac, "skills"), tok(ac, "plugin_skills"))},
			{"Commands", pyAddN(tok(bc, "commands"), tok(bc, "plugin_commands")), pyAddN(tok(ac, "commands"), tok(ac, "plugin_commands"))},
			{"MCP tools", mcpTok(bc), mcpTok(ac)},
			{"Rules (.claude/rules/)", tok(bc, "rules"), tok(ac, "rules")},
			{"@imports", tok(bc, "imports"), tok(ac, "imports")},
			{"CLAUDE.local.md", tok(bc, "claude_local_md"), tok(ac, "claude_local_md")},
		}
		totalBefore, totalAfter, totalSaved := pyI(0), pyI(0), pyI(0)
		pctOf := func(saved, base pyNum) string {
			if pyGT(base, pyI(0)) {
				return rpF(pyMulN(pyDivN(saved, base), pyI(100)).value(), ".0f") + "%"
			}
			return "-"
		}
		for _, r := range rows {
			saved := pySubN(r.bv, r.av)
			totalBefore = pyAddN(totalBefore, r.bv)
			totalAfter = pyAddN(totalAfter, r.av)
			totalSaved = pyAddN(totalSaved, saved)
			o.P("  " + rpF(r.name, "<25s") + " " + rpF(r.bv.value(), ">7,") + " " + rpF(r.av.value(), ">7,") + " " +
				rpF(saved.value(), ">+7,") + " " + rpF(pctOf(saved, r.bv), ">6s"))
		}
		o.P("  " + strings.Repeat("-", 57))
		o.P("  " + rpF("CONTROLLABLE TOTAL", "<25s") + " " + rpF(totalBefore.value(), ">7,") + " " + rpF(totalAfter.value(), ">7,") + " " +
			rpF(totalSaved.value(), ">+7,") + " " + rpF(pctOf(totalSaved, totalBefore), ">6s"))

		var credit *rpSavingsCredit
		if pyGT(totalSaved, pyI(0)) {
			window, _ := detectContextWindow(e)
			bp := pyMulN(pyDivN(pyAddN(totalBefore, pyI(15000)), pyI(window)), pyI(100))
			ap := pyMulN(pyDivN(pyAddN(totalAfter, pyI(15000)), pyI(window)), pyI(100))
			o.P("\n  Context budget: " + rpF(bp.value(), ".1f") + "% -> " + rpF(ap.value(), ".1f") + "% of " + rpFmtContextWindow(window) + " window")
			o.P("  That's " + rpF(totalSaved.value(), ",") + " more tokens for actual work per message.")
			credit = rpPlanSavingsEvent(e, "setup_optimization", totalSaved, "compare: "+totalSaved.str()+" tokens reduced")
		}

		deny := func(comps any) int {
			ex := rpGet(comps, "file_exclusion", jsonObj{})
			return rpLen(rpGet(ex, "global_deny_rules", []any{})) + rpLen(rpGet(ex, "project_deny_rules", []any{}))
		}
		orNo := func(n int) string {
			if n == 0 {
				return "No"
			}
			return rpStr(int64(n))
		}
		o.P("\n  File exclusion: " + orNo(deny(bc)) + " deny rules -> " + orNo(deny(ac)) + " deny rules")
		hookStr := func(comps any) string {
			h := rpGet(comps, "hooks", jsonObj{})
			if !ptQTruthy(rpGet(h, "configured", nil)) {
				return "None"
			}
			return rpJoinStr(rpGet(h, "names", []any{}), ", ")
		}
		bh, ah := hookStr(bc), hookStr(ac)
		o.P("  Hooks: " + bh + " -> " + ah)

		archived := func(key string) []string {
			names := func(comps any) map[string]bool {
				out := map[string]bool{}
				for _, n := range rpListAny(rpGet(rpGet(comps, key, jsonObj{}), "names", []any{})) {
					s, ok := n.(string)
					if !ok {
						ptQFail("a name that is not a str")
					}
					out[s] = true
				}
				return out
			}
			b, a := names(bc), names(ac)
			var out []string
			for n := range b {
				if !a[n] {
					out = append(out, n)
				}
			}
			sort.Strings(out)
			return out
		}
		if s := archived("skills"); len(s) > 0 {
			o.P("\n  Skills archived: " + strings.Join(s, ", "))
		}
		if s := archived("commands"); len(s) > 0 {
			o.P("  Commands archived: " + strings.Join(s, ", "))
		}

		bb := rpListAny(rpGet(before, "session_baselines", []any{}))
		ab := rpListAny(rpGet(after, "session_baselines", []any{}))
		if len(bb) > 0 && len(ab) > 0 {
			avg := func(list []any) pyNum {
				items := make([]pyNum, len(list))
				for i, b := range list {
					items[i] = rpNum(rpIdx(b, "baseline_tokens"))
				}
				return pyDivN(pySumN(items...), pyI(int64(len(list))))
			}
			ba, aa := avg(bb), avg(ab)
			if pyLT(pyAbsN(pySubN(ba, aa)), pyI(100)) {
				o.P("\n  Session baselines: " + rpF(ba.value(), ",.0f") + " -> " + rpF(aa.value(), ",.0f") + " tokens")
				o.P("  [Note] These are from the same recent sessions. Start new sessions")
				o.P("         after optimizing to see real baseline changes.")
			} else {
				o.P("\n  Real session baseline: " + rpF(ba.value(), ",.0f") + " -> " + rpF(aa.value(), ",.0f") + " tokens")
			}
		}
		o.P("\n" + strings.Repeat("=", 65))
		if credit != nil {
			credit.write(e) // the only write, after the text is complete
		}
		return 0
	})
}

func rpStrIdx(d jsonObj, key string) string {
	s, ok := rpIdx(d, key).(string)
	if !ok {
		ptQFail("subscript of a value that is not a str")
	}
	return s
}

// ---- trends._log_savings_event(event_type, tokens, detail=...) ---------------------------------

// rpSavingsCredit is one planned _log_savings_event row with session_id=None and model=None.
type rpSavingsCredit struct {
	event, detail, model string
	tokens               pyNum
	cost                 pyNum
}

// rpPlanSavingsEvent resolves what _log_savings_event computes before its INSERT
// (read-only). The model is _resolve_session_model(None); the rate the input
// rate of its card. nil: _init_trends_db raises, which _log_savings_event's
// own `except Exception: pass` swallows (no row).
func rpPlanSavingsEvent(e *ptQEnv, event string, tokens pyNum, detail string) *rpSavingsCredit {
	if !trendsReadyOr(e, "trends.db that _init_trends_db would still migrate", trendsAnyErr) {
		return nil
	}
	model := resolveSessionModel(e, "")
	rate := ptQEnvPriceCard(e, model, pricingTier(e)).in
	cost := pyDivN(pyMulN(tokens, pyFl(rate)), pyFl(1e6))
	return &rpSavingsCredit{event: event, detail: detail, model: model, tokens: tokens, cost: cost}
}

// write is the INSERT; every error is swallowed, as in Python.
func (cr *rpSavingsCredit) write(e *ptQEnv) {
	defer func() { _ = recover() }()
	path, ok := e.trendsDB()
	if !ok {
		return
	}
	db, err := sqlConnect(path, 5*time.Second, false)
	if err != nil {
		return
	}
	defer db.close()
	_, _ = db.exec("PRAGMA busy_timeout=5000")
	_, err = db.exec("INSERT INTO savings_events "+
		"(timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, detail, model, unjoinable, origin) "+
		"SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?",
		ptPyNowISO(time.Now()), cr.event, cr.tokens.value(), cr.cost.value(), nil, nil, cr.detail,
		cr.model, int64(0), ptRunOrigin())
	if err != nil {
		_ = db.rollback()
		return
	}
	_ = db.commit()
}

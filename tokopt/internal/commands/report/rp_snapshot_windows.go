//go:build windows

package report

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var rpLabelRe = pyx.LazyRe(`^[a-zA-Z0-9_-]+$`)

func RunKeepwarmArm(args []string) int {
	_, exit := rpGlobalArgs(args)
	if exit >= 0 && exit != rpHandoff {
		return exit
	}
	return 0 // old hook registrations; the Stop flush owns arming
}

func RunReport(args []string) int {
	return rpMain(args, func(o *rpOut, _ []string) int {
		sc := rpSSCtx()
		m := settings.NewSSStructM(sc)
		if m == nil {
			pyx.PtQFail("measure_components: no cwd")
		}
		var comps pyx.JsonObj
		var baselines []any
		if settings.SsStructCatch(func() {
			comps = m.Measure()
			baselines = settings.SsStructSessionBaselines(m, 10)
		}) {
			pyx.PtQFail("measure_components raised")
		}
		totals := settings.SsStructTotals(comps)
		calibration := settings.SsStructCalibration(totals, baselines)
		snap := pyx.JsonObj{{K: "label", V: "current"}, {K: "timestamp", V: pyx.PtPyNowISO(time.Now())}, {K: "components", V: comps},
			{K: "session_baselines", V: baselines}, {K: "totals", V: totals}, {K: "calibration", V: calibration}}
		rpForwardSS(o, sc)
		o.P("\n" + strings.Repeat("=", 55))
		o.P("  TOKEN OVERHEAD REPORT")
		o.P(strings.Repeat("=", 55))
		rpSnapshotSummary(o, sc.Env, snap)
		if len(baselines) > 0 {
			o.P("\n  --- Recent Session Baselines (from JSONL logs) ---")
			for _, b := range baselines {
				dt := pyx.RuneHead(rpStr(rpIdx(b, "date")), 16)
				o.P("    " + dt + "  " + rpF(rpIdx(b, "baseline_tokens"), ">7,") + " tokens")
			}
		}
		o.P("\n" + strings.Repeat("=", 55))
		return 0
	})
}

func RunSnapshot(args []string) int {
	return rpMain(args, func(o *rpOut, args []string) int {
		if len(args) < 1 {
			o.out.WriteString(keepwarm.McCmdText(platform.PtPluginRoot, rpUsageText)) // cli.main's final else
			return 0
		}
		label := args[0]
		if strings.HasSuffix(label, "\n") && rpLabelRe().MatchString(label[:len(label)-1]) {
			pyx.PtQFail("label with a trailing newline") // Python's "$" accepts it
		}
		if !rpLabelRe().MatchString(label) {
			o.P("[Error] Snapshot label must contain only letters, numbers, hyphens, underscores.")
			return 1
		}
		sc := rpSSCtx()
		if err := os.MkdirAll(sc.Snap, 0o777); err != nil {
			pyx.PtQFail("snapshot directory cannot be created")
		}
		if st, err := os.Stat(sc.Snap); err != nil || !st.IsDir() || os.Chmod(sc.Snap, 0o700) != nil {
			pyx.PtQFail("snapshot directory cannot be created")
		}
		var snap pyx.JsonObj
		if settings.SsStructCatch(func() { snap = settings.SsStructBuildSnapshot(sc, label) }) {
			pyx.PtQFail("_build_snapshot raised")
		}
		rpForwardSS(o, sc)
		path := filepath.Join(sc.Snap, "snapshot_"+label+".json")
		if settings.SsMiscExists(path) {
			o.P("  [Note] Overwriting existing snapshot '" + label + "'")
		}
		body := strings.ReplaceAll(quality.JsonDumpsIndent(snap, true), "\n", settings.SsStructFdopenNL)
		o.P("\n[Token Optimizer] Snapshot '" + label + "' saved to " + path)
		o.P("  [Note] Snapshot contains system config details. Do not share publicly.")
		rpSnapshotSummary(o, sc.Env, snap)
		// The write comes last: everything above can still hand off.
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			pyx.PtQFail("snapshot file cannot be opened") // Python: a traceback
		}
		_, werr := f.WriteString(body)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			o.out.Reset() // the file is half written; Python would raise mid-write
			pyx.PtQFail("snapshot write failed")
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
func rpSnapshotSummary(o *rpOut, e *platform.Env, snapshot pyx.JsonObj) {
	c := rpIdx(snapshot, "components")
	t := rpIdx(snapshot, "totals")
	o.P("\n" + strings.Repeat("=", 55))
	o.P("  Snapshot: " + rpStr(rpIdx(snapshot, "label")) + " (" + pyx.RuneHead(rpStr(rpIdx(snapshot, "timestamp")), 16) + ")")
	o.P(strings.Repeat("=", 55))

	comps, ok := c.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("components that are not a dict")
	}
	instructionTotal := pyx.I(0)
	for _, kv := range comps {
		if !strings.HasPrefix(kv.K, "claude_md") {
			continue
		}
		tokens := cmdmisc.RpGet(kv.V, "tokens", int64(0))
		if pyx.GT(rpNum(tokens), pyx.I(0)) {
			instructionTotal = pyx.AddN(instructionTotal, rpNum(tokens))
			lines := cmdmisc.RpGet(kv.V, "lines", int64(0))
			o.P("  " + rpF(kv.K, "<35s") + " " + rpF(tokens, ">6,") + " tokens  [" + rpStr(lines) + " lines]")
		}
	}
	if !instructionTotal.Truthy() {
		o.P("  " + rpF("CLAUDE.md", "<35s") + "     0 tokens  [not found]")
	}

	if mem, has := pyx.JsonObjGet(comps, "memory_md"); has {
		unit := rpStr(cmdmisc.RpGet(mem, "lines", int64(0))) + " lines"
		o.P("  " + rpF("MEMORY.md", "<35s") + " " + rpF(cmdmisc.RpGet(mem, "tokens", int64(0)), ">6,") + " tokens  [" + unit + "]")
	}

	s := cmdmisc.RpGet(comps, "skills", pyx.JsonObj{})
	o.P("  " + rpF("Skills (frontmatter)", "<35s") + " " + rpF(cmdmisc.RpGet(s, "tokens", int64(0)), ">6,") +
		" tokens  [" + rpStr(cmdmisc.RpGet(s, "count", int64(0))) + " skills]")
	ps := cmdmisc.RpGet(comps, "plugin_skills", pyx.JsonObj{})
	if pyx.GT(rpNum(cmdmisc.RpGet(ps, "count", int64(0))), pyx.I(0)) {
		disabled := cmdmisc.RpGet(ps, "disabled_plugins", []any{})
		suffix := ""
		if pyx.PtQTruthy(disabled) {
			suffix = ", " + rpStr(int64(rpLen(disabled))) + " disabled"
		}
		var plugins []string
		for _, p := range rpListAny(cmdmisc.RpGet(ps, "plugins", []any{})) {
			switch x := p.(type) {
			case string:
				plugins = append(plugins, x)
			case pyx.JsonObj:
				if name := cmdmisc.RpGet(x, "name", nil); pyx.PtQTruthy(name) {
					plugins = append(plugins, rpStr(name))
				}
			}
		}
		perPlugin := rpDict(cmdmisc.RpGet(ps, "per_plugin", nil))
		head := "    " + rpF("+ Plugin skills", "<33s") + " " + rpF(cmdmisc.RpGet(ps, "tokens", int64(0)), ">6,") + " tokens  ["
		count := rpStr(cmdmisc.RpGet(ps, "count", int64(0)))
		if len(perPlugin) > 0 {
			items := append(pyx.JsonObj{}, perPlugin...)
			sort.SliceStable(items, func(i, j int) bool { return items[i].K < items[j].K })
			parts := make([]string, len(items))
			for i, kv := range items {
				parts[i] = rpStr(kv.V) + " " + kv.K
			}
			o.P(head + count + ": " + strings.Join(parts, ", ") + suffix + "]")
		} else {
			label := "plugins"
			if len(plugins) > 0 {
				label = strings.Join(plugins, ", ")
			}
			o.P(head + count + " from " + label + suffix + "]")
		}
		if dupes := cmdmisc.RpGet(ps, "duplicate_skills", pyx.JsonObj{}); pyx.PtQTruthy(dupes) {
			n := pyx.I(0)
			for _, kv := range rpDict(dupes) {
				n = pyx.AddN(n, pyx.I(int64(rpLen(kv.V)-1)))
			}
			o.P("    " + rpF("  ⚠ Duplicate skills", "<33s") + "          [" + n.Str() + " extra copies from worktrees/stale installs]")
		}
		if sus := cmdmisc.RpGet(ps, "suspicious_paths", []any{}); pyx.PtQTruthy(sus) {
			seen := map[string]bool{}
			var reasons []string
			for _, x := range rpListAny(sus) {
				r, isStr := rpIdx(x, "reason").(string)
				if !isStr {
					pyx.PtQFail("suspicious path reason that is not a str")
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

	cmd := cmdmisc.RpGet(comps, "commands", pyx.JsonObj{})
	o.P("  " + rpF("Commands (frontmatter)", "<35s") + " " + rpF(cmdmisc.RpGet(cmd, "tokens", int64(0)), ">6,") +
		" tokens  [" + rpStr(cmdmisc.RpGet(cmd, "count", int64(0))) + " commands]")
	pc := cmdmisc.RpGet(comps, "plugin_commands", pyx.JsonObj{})
	if pyx.GT(rpNum(cmdmisc.RpGet(pc, "count", int64(0))), pyx.I(0)) {
		o.P("    " + rpF("+ Plugin commands", "<33s") + " " + rpF(cmdmisc.RpGet(pc, "tokens", int64(0)), ">6,") +
			" tokens  [" + rpStr(cmdmisc.RpGet(pc, "count", int64(0))) + " from plugins]")
	}

	mcp := cmdmisc.RpGet(comps, "mcp_tools", pyx.JsonObj{})
	srvCount := cmdmisc.RpGet(mcp, "server_count", int64(0))
	mcpLabel := "MCP tools (" + rpStr(cmdmisc.RpGet(mcp, "loading_mode", "deferred")) + ", tool surface)"
	disabledSuffix, pendingSuffix := "", ""
	if d := rpList(cmdmisc.RpGet(mcp, "disabled_for_project", nil)); len(d) > 0 {
		disabledSuffix = ", " + rpStr(int64(len(d))) + " disabled for this project"
	}
	if p := rpList(cmdmisc.RpGet(mcp, "pending_project_approval", nil)); len(p) > 0 {
		pendingSuffix = ", " + rpStr(int64(len(p))) + " pending approval"
	}
	o.P("  " + rpF(mcpLabel, "<35s") + " " + rpF(cmdmisc.RpGet(mcp, "tokens", int64(0)), ">6,") + " tokens  [" +
		rpStr(srvCount) + " servers, ~" + rpStr(cmdmisc.RpGet(mcp, "tool_count_estimate", int64(0))) + " tools" +
		disabledSuffix + pendingSuffix + "]")
	if rpEq(cmdmisc.RpGet(rpDict(cmdmisc.RpGet(mcp, "account_connectors", nil)), "status", nil), "NOT MEASURED") {
		o.P("    " + rpF("+ Account connectors", "<33s") + " " + rpF("NOT MEASURED", ">12s") + "  [server-side at claude.ai, no local config]")
	}
	if rpEq(cmdmisc.RpGet(rpDict(cmdmisc.RpGet(mcp, "server_instructions", nil)), "status", nil), "NOT MEASURED") && pyx.GT(rpNum(srvCount), pyx.I(0)) {
		o.P("    " + rpF("+ Server instructions", "<33s") + " " + rpF("NOT MEASURED", ">12s") + "  [runtime-provided, capped 2 KB each, no local copy]")
	}

	rules := cmdmisc.RpGet(comps, "rules", pyx.JsonObj{})
	if pyx.GT(rpNum(cmdmisc.RpGet(rules, "count", int64(0))), pyx.I(0)) {
		o.P("  " + rpF("Rules (.claude/rules/)", "<35s") + " " + rpF(cmdmisc.RpGet(rules, "tokens", int64(0)), ">6,") + " tokens  [" +
			rpStr(cmdmisc.RpGet(rules, "count", int64(0))) + " files, " + rpStr(cmdmisc.RpGet(rules, "always_loaded", int64(0))) + " always-loaded]")
	}
	imports := cmdmisc.RpGet(comps, "imports", pyx.JsonObj{})
	if pyx.GT(rpNum(cmdmisc.RpGet(imports, "count", int64(0))), pyx.I(0)) {
		o.P("  " + rpF("@imports in CLAUDE.md", "<35s") + " " + rpF(cmdmisc.RpGet(imports, "tokens", int64(0)), ">6,") + " tokens  [" +
			rpStr(cmdmisc.RpGet(imports, "count", int64(0))) + " imports]")
	}
	cl := cmdmisc.RpGet(comps, "claude_local_md", pyx.JsonObj{})
	if pyx.PtQTruthy(cmdmisc.RpGet(cl, "exists", nil)) {
		o.P("  " + rpF("CLAUDE.local.md", "<35s") + " " + rpF(cmdmisc.RpGet(cl, "tokens", int64(0)), ">6,") + " tokens  [" +
			rpStr(cmdmisc.RpGet(cl, "lines", int64(0))) + " lines]")
	}
	core := cmdmisc.RpGet(comps, "core_system", pyx.JsonObj{})
	o.P("  " + rpF("Core system (fixed)", "<35s") + " " + rpF(cmdmisc.RpGet(core, "tokens", int64(0)), ">6,") + " tokens")

	o.P("  " + strings.Repeat("=", 53))
	est := cmdmisc.RpGet(t, "estimated_total", cmdmisc.RpGet(t, "total_overhead", int64(0)))
	o.P("  " + rpF("ESTIMATED TOTAL", "<35s") + " " + rpF(est, ">6,") + " tokens")
	window, _ := quality.DetectContextWindow(e)
	var pct any = int64(0)
	if window != 0 {
		pct = pyx.MulN(pyx.DivN(rpNum(est), pyx.I(window)), pyx.I(100)).Value()
	}
	o.P("  " + rpF("Context used before typing", "<35s") + " " + rpF(pct, ">5.1f") + "% of " + rpFmtContextWindow(window) + " window")

	if baselines := rpListAny(cmdmisc.RpGet(snapshot, "session_baselines", []any{})); len(baselines) > 0 {
		sum := make([]pyx.Num, len(baselines))
		for i, b := range baselines {
			sum[i] = rpNum(rpIdx(b, "baseline_tokens"))
		}
		avg := pyx.DivN(pyx.SumN(sum...), pyx.I(int64(len(baselines))))
		o.P("\n  Real session baseline (avg of " + rpStr(int64(len(baselines))) + "): " + rpF(avg.Value(), ",.0f") + " tokens")
		o.P("  (includes system reminders, conversation history, etc.)")
	}

	exclusion := cmdmisc.RpGet(comps, "file_exclusion", pyx.JsonObj{})
	hooks := cmdmisc.RpGet(comps, "hooks", pyx.JsonObj{})
	g := rpLen(cmdmisc.RpGet(exclusion, "global_deny_rules", []any{}))
	p := rpLen(cmdmisc.RpGet(exclusion, "project_deny_rules", []any{}))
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
	if pyx.PtQTruthy(cmdmisc.RpGet(hooks, "configured", nil)) {
		hookNames = rpJoinStr(cmdmisc.RpGet(hooks, "names", []any{}), ", ")
	}
	o.P("  Hooks: " + hookNames)
	for _, hw := range rpListAny(cmdmisc.RpGet(hooks, "warnings", []any{})) {
		o.P("    WARNING: " + rpStr(hw))
	}

	if found := cmdmisc.RpGet(cmdmisc.RpGet(comps, "settings_env", pyx.JsonObj{}), "found", pyx.JsonObj{}); pyx.PtQTruthy(found) {
		var parts []string
		for _, kv := range rpDict(found) {
			parts = append(parts, kv.K+"="+rpStr(kv.V))
		}
		o.P("  Settings env vars: " + strings.Join(parts, ", "))
	}
	if pyx.PtQTruthy(cmdmisc.RpGet(cmdmisc.RpGet(comps, "settings_local", pyx.JsonObj{}), "exists", nil)) {
		o.P("  settings.local.json: Found")
	}

	verbose := rpListAny(cmdmisc.RpGet(cmdmisc.RpGet(comps, "skill_frontmatter_quality", pyx.JsonObj{}), "verbose_skills", []any{}))
	var truncated, long []string
	for _, sk := range verbose {
		name := ledger.ColStripANSI(rpStr(rpIdx(sk, "name")))
		if pyx.PtQTruthy(cmdmisc.RpGet(sk, "truncated", nil)) {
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

	cal := cmdmisc.RpGet(snapshot, "calibration", pyx.JsonObj{})
	if pyx.PtQTruthy(cmdmisc.RpGet(cal, "significant", nil)) {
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
		pyx.PtQFail("iteration over None")
	}
	pyx.PtQFail("iteration over a value that is not a list")
	return nil
}

// rpJoinStr is ", ".join(list): every item must be a str.
func rpJoinStr(v any, sep string) string {
	items := rpListAny(v)
	parts := make([]string, len(items))
	for i, x := range items {
		s, ok := x.(string)
		if !ok {
			pyx.PtQFail("join of a non-str")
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

var rpNaiveISORe = pyx.LazyRe(`^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(\.\d{6})?$`)

func RunCompare(args []string) int {
	return rpMain(args, func(o *rpOut, _ []string) int {
		e := rpQEnv()
		snap, ok := platform.PtSnapshotDir()
		if !ok {
			pyx.PtQFail("snapshot dir")
		}
		beforePath := filepath.Join(snap, "snapshot_before.json")
		afterPath := filepath.Join(snap, "snapshot_after.json")
		if !settings.SsMiscExists(beforePath) {
			o.P(maint.MtMeasureHint("\n[Error] No 'before' snapshot found. Run: python3 measure.py snapshot before"))
			return 0
		}
		if !settings.SsMiscExists(afterPath) {
			o.P(maint.MtMeasureHint("\n[Error] No 'after' snapshot found. Run: python3 measure.py snapshot after"))
			return 0
		}
		load := func(path string) pyx.JsonObj {
			f := platform.PtQReadJSON(path, false)
			if f.State != platform.JsonFileOK {
				pyx.PtQFail("snapshot file that does not load") // the exception text is Python's
			}
			d, ok := f.V.(pyx.JsonObj)
			if !ok {
				pyx.PtQFail("snapshot that is not a dict")
			}
			return d
		}
		before, after := load(beforePath), load(afterPath)

		if ts, has := pyx.JsonObjGet(before, "timestamp"); has {
			s, isStr := ts.(string)
			if !isStr {
				pyx.PtQFail("snapshot timestamp that is not a str")
			}
			m := rpNaiveISORe().FindStringSubmatch(s)
			if m == nil {
				pyx.PtQFail("snapshot timestamp this port does not parse")
			}
			at, err := time.Parse("2006-01-02T15:04:05.999999", s)
			if err != nil {
				pyx.PtQFail("snapshot timestamp this port does not parse")
			}
			now := time.Now()
			wall := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), now.Second(),
				now.Nanosecond()/1000*1000, time.UTC)
			age := wall.Sub(at).Seconds()
			if age > 86400 {
				o.P("\n  [Warning] 'before' snapshot is " + rpStr(pyx.TruncInt(age/86400)) + "d old. Consider re-taking it.")
			}
		}
		bc := rpIdx(before, "components")
		ac := rpIdx(after, "components")
		if _, ok := bc.(pyx.JsonObj); !ok {
			pyx.PtQFail("components that are not a dict")
		}
		if _, ok := ac.(pyx.JsonObj); !ok {
			pyx.PtQFail("components that are not a dict")
		}
		o.P("\n" + strings.Repeat("=", 65))
		o.P("  TOKEN OPTIMIZER - BEFORE vs AFTER")
		o.P("  Before: " + pyx.RuneHead(rpStrIdx(before, "timestamp"), 16))
		o.P("  After:  " + pyx.RuneHead(rpStrIdx(after, "timestamp"), 16))
		o.P(strings.Repeat("=", 65))
		o.P("\n  " + rpF("Component", "<25s") + " " + rpF("Before", ">8s") + " " + rpF("After", ">8s") + " " +
			rpF("Saved", ">8s") + " " + rpF("%", ">6s"))
		o.P("  " + strings.Repeat("-", 57))

		type row struct {
			name   string
			bv, av pyx.Num
		}
		tok := func(comps any, key string) pyx.Num {
			return rpNum(cmdmisc.RpGet(cmdmisc.RpGet(comps, key, pyx.JsonObj{}), "tokens", int64(0)))
		}
		claude := func(comps any) pyx.Num {
			var items []pyx.Num
			for _, kv := range comps.(pyx.JsonObj) {
				if strings.HasPrefix(kv.K, "claude_md") {
					items = append(items, rpNum(cmdmisc.RpGet(kv.V, "tokens", int64(0))))
				}
			}
			return pyx.SumN(items...)
		}
		memRow := "MEMORY.md"
		if pyx.PtQTruthy(cmdmisc.RpGet(cmdmisc.RpGet(bc, "memory_md", pyx.JsonObj{}), "truncated", nil)) ||
			pyx.PtQTruthy(cmdmisc.RpGet(cmdmisc.RpGet(ac, "memory_md", pyx.JsonObj{}), "truncated", nil)) {
			memRow = "MEMORY.md (partial)"
		}
		mcpTok := func(comps any) pyx.Num {
			return rpNum(cmdmisc.RpGet(cmdmisc.RpGet(comps, "mcp_tools", cmdmisc.RpGet(comps, "mcp_servers", pyx.JsonObj{})), "tokens", int64(0)))
		}
		rows := []row{
			{"CLAUDE.md (all)", claude(bc), claude(ac)},
			{memRow, tok(bc, "memory_md"), tok(ac, "memory_md")},
			{"Skills", pyx.AddN(tok(bc, "skills"), tok(bc, "plugin_skills")), pyx.AddN(tok(ac, "skills"), tok(ac, "plugin_skills"))},
			{"Commands", pyx.AddN(tok(bc, "commands"), tok(bc, "plugin_commands")), pyx.AddN(tok(ac, "commands"), tok(ac, "plugin_commands"))},
			{"MCP tools", mcpTok(bc), mcpTok(ac)},
			{"Rules (.claude/rules/)", tok(bc, "rules"), tok(ac, "rules")},
			{"@imports", tok(bc, "imports"), tok(ac, "imports")},
			{"CLAUDE.local.md", tok(bc, "claude_local_md"), tok(ac, "claude_local_md")},
		}
		totalBefore, totalAfter, totalSaved := pyx.I(0), pyx.I(0), pyx.I(0)
		pctOf := func(saved, base pyx.Num) string {
			if pyx.GT(base, pyx.I(0)) {
				return rpF(pyx.MulN(pyx.DivN(saved, base), pyx.I(100)).Value(), ".0f") + "%"
			}
			return "-"
		}
		for _, r := range rows {
			saved := pyx.SubN(r.bv, r.av)
			totalBefore = pyx.AddN(totalBefore, r.bv)
			totalAfter = pyx.AddN(totalAfter, r.av)
			totalSaved = pyx.AddN(totalSaved, saved)
			o.P("  " + rpF(r.name, "<25s") + " " + rpF(r.bv.Value(), ">7,") + " " + rpF(r.av.Value(), ">7,") + " " +
				rpF(saved.Value(), ">+7,") + " " + rpF(pctOf(saved, r.bv), ">6s"))
		}
		o.P("  " + strings.Repeat("-", 57))
		o.P("  " + rpF("CONTROLLABLE TOTAL", "<25s") + " " + rpF(totalBefore.Value(), ">7,") + " " + rpF(totalAfter.Value(), ">7,") + " " +
			rpF(totalSaved.Value(), ">+7,") + " " + rpF(pctOf(totalSaved, totalBefore), ">6s"))

		var credit *rpSavingsCredit
		if pyx.GT(totalSaved, pyx.I(0)) {
			window, _ := quality.DetectContextWindow(e)
			bp := pyx.MulN(pyx.DivN(pyx.AddN(totalBefore, pyx.I(15000)), pyx.I(window)), pyx.I(100))
			ap := pyx.MulN(pyx.DivN(pyx.AddN(totalAfter, pyx.I(15000)), pyx.I(window)), pyx.I(100))
			o.P("\n  Context budget: " + rpF(bp.Value(), ".1f") + "% -> " + rpF(ap.Value(), ".1f") + "% of " + rpFmtContextWindow(window) + " window")
			o.P("  That's " + rpF(totalSaved.Value(), ",") + " more tokens for actual work per message.")
			credit = rpPlanSavingsEvent(e, "setup_optimization", totalSaved, "compare: "+totalSaved.Str()+" tokens reduced")
		}

		deny := func(comps any) int {
			ex := cmdmisc.RpGet(comps, "file_exclusion", pyx.JsonObj{})
			return rpLen(cmdmisc.RpGet(ex, "global_deny_rules", []any{})) + rpLen(cmdmisc.RpGet(ex, "project_deny_rules", []any{}))
		}
		orNo := func(n int) string {
			if n == 0 {
				return "No"
			}
			return rpStr(int64(n))
		}
		o.P("\n  File exclusion: " + orNo(deny(bc)) + " deny rules -> " + orNo(deny(ac)) + " deny rules")
		hookStr := func(comps any) string {
			h := cmdmisc.RpGet(comps, "hooks", pyx.JsonObj{})
			if !pyx.PtQTruthy(cmdmisc.RpGet(h, "configured", nil)) {
				return "None"
			}
			return rpJoinStr(cmdmisc.RpGet(h, "names", []any{}), ", ")
		}
		bh, ah := hookStr(bc), hookStr(ac)
		o.P("  Hooks: " + bh + " -> " + ah)

		archived := func(key string) []string {
			names := func(comps any) map[string]bool {
				out := map[string]bool{}
				for _, n := range rpListAny(cmdmisc.RpGet(cmdmisc.RpGet(comps, key, pyx.JsonObj{}), "names", []any{})) {
					s, ok := n.(string)
					if !ok {
						pyx.PtQFail("a name that is not a str")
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

		bb := rpListAny(cmdmisc.RpGet(before, "session_baselines", []any{}))
		ab := rpListAny(cmdmisc.RpGet(after, "session_baselines", []any{}))
		if len(bb) > 0 && len(ab) > 0 {
			avg := func(list []any) pyx.Num {
				items := make([]pyx.Num, len(list))
				for i, b := range list {
					items[i] = rpNum(rpIdx(b, "baseline_tokens"))
				}
				return pyx.DivN(pyx.SumN(items...), pyx.I(int64(len(list))))
			}
			ba, aa := avg(bb), avg(ab)
			if pyx.LT(pyx.AbsN(pyx.SubN(ba, aa)), pyx.I(100)) {
				o.P("\n  Session baselines: " + rpF(ba.Value(), ",.0f") + " -> " + rpF(aa.Value(), ",.0f") + " tokens")
				o.P("  [Note] These are from the same recent sessions. Start new sessions")
				o.P("         after optimizing to see real baseline changes.")
			} else {
				o.P("\n  Real session baseline: " + rpF(ba.Value(), ",.0f") + " -> " + rpF(aa.Value(), ",.0f") + " tokens")
			}
		}
		o.P("\n" + strings.Repeat("=", 65))
		if credit != nil {
			credit.write(e) // the only write, after the text is complete
		}
		return 0
	})
}

func rpStrIdx(d pyx.JsonObj, key string) string {
	s, ok := rpIdx(d, key).(string)
	if !ok {
		pyx.PtQFail("subscript of a value that is not a str")
	}
	return s
}

// ---- trends._log_savings_event(event_type, tokens, detail=...) ---------------------------------

// rpSavingsCredit is one planned _log_savings_event row with session_id=None and model=None.
type rpSavingsCredit struct {
	event, detail, model string
	tokens               pyx.Num
	cost                 pyx.Num
}

// rpPlanSavingsEvent resolves what _log_savings_event computes before its INSERT
// (read-only). The model is _resolve_session_model(None); the rate the input
// rate of its card. nil: _init_trends_db raises, which _log_savings_event's
// own `except Exception: pass` swallows (no row).
func rpPlanSavingsEvent(e *platform.Env, event string, tokens pyx.Num, detail string) *rpSavingsCredit {
	if !store.TrendsReadyOr(e, "trends.db that _init_trends_db would still migrate", store.TrendsAnyErr) {
		return nil
	}
	model := quality.ResolveSessionModel(e, "")
	rate := quality.PtQEnvPriceCard(e, model, quality.PricingTier(e)).In
	cost := pyx.DivN(pyx.MulN(tokens, pyx.Fl(rate)), pyx.Fl(1e6))
	return &rpSavingsCredit{event: event, detail: detail, model: model, tokens: tokens, cost: cost}
}

// write is the INSERT; every error is swallowed, as in Python.
func (cr *rpSavingsCredit) write(e *platform.Env) {
	defer func() { _ = recover() }()
	path, ok := e.TrendsDB()
	if !ok {
		return
	}
	db, err := platform.SqlConnect(path, 5*time.Second, false)
	if err != nil {
		return
	}
	defer db.Close()
	_, _ = db.Exec("PRAGMA busy_timeout=5000")
	_, err = db.Exec("INSERT INTO savings_events "+
		"(timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, detail, model, unjoinable, origin) "+
		"SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?",
		pyx.PtPyNowISO(time.Now()), cr.event, cr.tokens.Value(), cr.cost.Value(), nil, nil, cr.detail,
		cr.model, int64(0), platform.PtRunOrigin())
	if err != nil {
		_ = db.Rollback()
		return
	}
	_ = db.Commit()
}

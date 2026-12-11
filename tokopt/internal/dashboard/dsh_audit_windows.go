//go:build windows

package dashboard

// dsh_audit_windows.go: `tokopt dashboard --coord-path DIR`, the audit page of
// _measure/dashboard.py generate_dashboard(coord_path): the audit files and
// the optimization plan of an audit run, on the dashboard-build units, with
// lean_resume_carry.summary(days=30) and _get_compression_coverage(days=30).
// The page goes to DIR/analysis/dashboard.html and is mirrored to the served
// dashboard paths (each behind the downgrade guard). --quiet and --days do
// not apply to this form, as in Python.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/report"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dshAuditFiles are the audit/*.md files, in the order of the audit dict.
var dshAuditFiles = [][2]string{
	{"claudemd", "claudemd.md"}, {"memorymd", "memorymd.md"}, {"skills", "skills.md"},
	{"mcp", "mcp.md"}, {"commands", "commands.md"}, {"advanced", "advanced.md"},
}

// dshCoordKeys are the model keys generate_dashboard computes like the
// standalone build does (plus every savings.* fragment).
var dshCoordKeys = []string{"runway", "snapshot", "plan", "trends", "health", "coach", "quality", "manage",
	"hooks", "cache_health", "feature_health", "coverage_funnel", "holdout"}

func (r *dshRun) coordPath(o dshOpts) (int, string) {
	c, why := dshContext()
	if why != "" {
		return 0, why
	}
	if !o.serve && dshUnderHook() {
		budget := dshHookBudget()
		r.watch = dshStartWatch(budget) // generate_dashboard arms no self-heal
		dshNoteHookBounded(r.args, budget)
	}
	out, code, why := dshCoordGenerate(c, o.coord)
	if why != "" {
		return 0, why
	}
	r.stopWatch()
	if code != 0 {
		return code, ""
	}
	if o.serve && out != "" {
		return dshServe(c, out, o.port, o.host), ""
	}
	return 0, ""
}

// dshCoordGenerate is generate_dashboard(coord): the page path, or an exit
// code, or the reason to hand off (nothing printed or written then).
func dshCoordGenerate(c *dbcore.DbCtx, coord string) (string, int, string) {
	if _, err := os.Stat(coord); err != nil {
		usage := "Usage: " + analytics.DbCoachMeasureCLI(c) + " dashboard --coord-path /tmp/token-optimizer-XXXXXXXXXX"
		sessionstart.DshPrint("Error: coord-path does not exist: " + coord)
		sessionstart.DshPrint(usage)
		return "", 1, ""
	}
	var html, version string
	var lines []string
	err := analytics.DbRecover(func() (err error) {
		html, version, lines, err = dshCoordPage(c, coord)
		return err
	})
	if err != nil {
		return "", 0, err.Error()
	}
	sessionstart.DshPrint(strings.Join(lines, "\n"))

	outDir := dshPathlib(coord)
	if !strings.HasSuffix(outDir, `\`) {
		outDir += `\`
	}
	outDir += "analysis"
	outPath := outDir + `\dashboard.html`
	text := strings.ReplaceAll(html, "\n", "\r\n")
	if err := os.MkdirAll(outDir, 0o777); err != nil {
		fmt.Fprintln(os.Stderr, err) // the OSError Python lets escape
		return "", 1, ""
	}
	if err := os.WriteFile(outPath, []byte(text), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return "", 1, ""
	}
	sessionstart.DshPrint("  Dashboard written to: " + outPath)

	meta := pyx.JsonDumps(pyx.JsonObj{{K: "version", V: version}, {K: "shape", V: analytics.DbShapeMarker}}, true, false)
	wrote, skippedAll := false, true
	for _, mirror := range analytics.DbWritePaths(c) {
		if analytics.DbOnDiskIsNewer(mirror, version) {
			continue
		}
		skippedAll = false
		if analytics.DbReplaceFile(mirror, ".dash-*.tmp", text) && analytics.DbReplaceFile(analytics.DbMetaPath(mirror), ".dashmeta-*.tmp", meta) {
			wrote = true
		}
	}
	if !wrote && !skippedAll {
		sessionstart.DshPrint("  [Warning] Could not mirror dashboard to daemon paths.")
	}
	dshOpen(outPath)
	return outPath, 0, ""
}

// dshCoordPage builds the page and the progress lines Python prints on the way.
func dshCoordPage(c *dbcore.DbCtx, coord string) (html, version string, lines []string, err error) {
	defer c.Close()
	version, err = dbcore.DbVersion(c)
	if err != nil {
		return "", "", nil, sessionstart.DshFallback(err)
	}
	built, err := analytics.DbBuild(c, dshUnitsFor(c, func(k string) bool {
		return dbcore.DbInList(dshCoordKeys, k) || strings.HasPrefix(k, "savings.")
	}))
	if err != nil {
		return "", "", nil, sessionstart.DshFallback(err)
	}
	if len(built.Failed) > 0 {
		return "", "", nil, sessionstart.DshFallback(errors.New(sessionstart.DshFailures(built)))
	}
	need := func(k string) any {
		v, ok := dbcore.DbGet(built.Data, k)
		if !ok {
			pyx.PtQFail("dsh_coord_missing_" + k)
		}
		return v
	}

	audit, found := pyx.JsonObj{}, 0
	for _, f := range dshAuditFiles {
		if text, ok := dshReadText(filepath.Join(coord, "audit", f[1])); ok {
			audit = append(audit, pyx.JsonKV{K: f[0], V: text})
			if text != "" {
				found++
			}
		} else {
			audit = append(audit, pyx.JsonKV{K: f[0], V: nil})
		}
	}
	lines = []string{"  Measuring current token overhead...", fmt.Sprintf("  Loaded %d/%d audit files", found, len(dshAuditFiles))}
	plan, havePlan := dshReadText(filepath.Join(coord, "analysis", "optimization-plan.md"))
	if havePlan {
		lines = append(lines, fmt.Sprintf("  Loaded optimization plan (%d chars)", utf8.RuneCountInString(plan)))
	}
	lines = append(lines, "  Collecting usage trends...", "  Checking session health...",
		"  Generating coach data...", "  Analyzing context quality...", "  Collecting savings data...")

	sv, _ := need("savings").(pyx.JsonObj)
	if sv == nil {
		pyx.PtQFail("dsh_coord_savings_shape")
	}
	lean := dshLeanCarry(c)
	savings, placed := pyx.JsonObj{}, false
	for _, kv := range sv {
		if kv.K == "billing_mode" { // include_billing_mode is the standalone build's
			continue
		}
		if kv.K == "capacity_gain" && !placed {
			savings, placed = append(savings, pyx.JsonKV{K: "lean_resume_carry", V: lean}), true
		}
		savings = append(savings, kv)
	}
	if !placed {
		savings = append(savings, pyx.JsonKV{K: "lean_resume_carry", V: lean})
	}
	coverage := dshSet(report.RpCompressionCoverage(c, 30), "cohort_tripwire", cmdmisc.RpCohortTripwireState(c.SnapshotDir))

	var planV any
	autoPlan := false
	if plan != "" {
		planV = plan
	} else {
		lines = append(lines, "  No LLM plan found, generating auto-recommendations...")
		// generate_auto_recommendations(components, trends=trends, days=30): the
		// standalone unit's plan (its rules do not read days).
		if s, _ := need("plan").(string); s != "" {
			planV, autoPlan = s, true
			lines = append(lines, fmt.Sprintf("  Generated %d auto-recommendations as fallback", sessionstart.DshRecCount(s)))
		}
	}

	data := pyx.JsonObj{
		{K: "runway", V: need("runway")}, {K: "snapshot", V: need("snapshot")}, {K: "audit", V: audit}, {K: "plan", V: planV},
		{K: "trends", V: need("trends")}, {K: "health", V: need("health")}, {K: "coach", V: need("coach")},
		{K: "quality", V: need("quality")}, {K: "manage", V: need("manage")}, {K: "hooks", V: need("hooks")},
		{K: "savings", V: savings}, {K: "compression_coverage", V: coverage}, {K: "cache_health", V: need("cache_health")},
		{K: "feature_health", V: need("feature_health")}, {K: "coverage_funnel", V: need("coverage_funnel")},
		{K: "holdout", V: need("holdout")}, {K: "auto_plan", V: autoPlan}, {K: "generated_at", V: dbcore.DbISOFormat(c.Now(), c.Loc)},
		{K: "version", V: version}, {K: "runtime", V: "claude"}, {K: "runtime_label", V: "Claude Code"},
	}
	dbcore.DbSanitize(c, data) // the unit values are already sanitized: a no-op kept for the contract
	html, err = analytics.DbRender(analytics.DbAssets(), data)
	if err != nil {
		return "", "", nil, sessionstart.DshFallback(err)
	}
	return html, version, lines, nil
}

// dshUnitsFor lists, in build order, the units delivering a key keep accepts.
func dshUnitsFor(c *dbcore.DbCtx, keep func(string) bool) []string {
	reg := c.Registry()
	var ids []string
	for _, id := range analytics.BuildOrder(reg) {
		for _, k := range reg.Units[id].Keys {
			if keep(k) {
				ids = append(ids, id)
				break
			}
		}
	}
	return ids
}

// dshReadText is Path.read_text(encoding="utf-8") behind `if exists()` and
// `except (OSError, UnicodeDecodeError)`: ok=false where Python keeps None.
func dshReadText(p string) (string, bool) {
	data, err := os.ReadFile(p)
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	return dmUniversalNewlines(string(data)), true
}

// dshSet is o[k] = v on a dict.
func dshSet(o pyx.JsonObj, k string, v any) pyx.JsonObj {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, pyx.JsonKV{K: k, V: v})
}

// dshPathlib is str(PureWindowsPath(p)): "/" becomes "\", empty and "."
// components go, ".." stays.
func dshPathlib(p string) string {
	s := strings.ReplaceAll(p, "/", `\`)
	vol := filepath.VolumeName(s)
	rest := s[len(vol):]
	root := ""
	if strings.HasPrefix(rest, `\`) || strings.HasPrefix(vol, `\\`) {
		root = `\`
	}
	var parts []string
	for _, part := range strings.Split(rest, `\`) {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	out := vol + root + strings.Join(parts, `\`)
	if out == "" {
		return "."
	}
	return out
}

// dshLeanCarry is lean_resume_carry.summary(days=30); the events are scored in
// dsh_lean_carry_windows.go.
func dshLeanCarry(c *dbcore.DbCtx) pyx.JsonObj {
	out := pyx.JsonObj{
		{K: "available", V: false}, {K: "evidence", V: "shadow"}, {K: "included_in_totals", V: false}, {K: "days", V: 30},
		{K: "events", V: 0}, {K: "events_with_transcript", V: 0}, {K: "events_priced", V: 0}, {K: "missing_transcript", V: 0},
		{K: "no_post_event_turns", V: 0}, {K: "carry_tokens", V: 0}, {K: "carry_cost_usd", V: 0.0},
		{K: "threshold_source_counts", V: pyx.JsonObj{{K: "observed_auto", V: 0}, {K: "fallback", V: 0}}},
		{K: "method", V: "avoided context x real parent API turns to first compact_boundary, capped when context " +
			"growth exceeds the avoided size or counterfactual context reaches the session's auto-compaction " +
			"threshold; priced per turn at that turn's exact cache-read card"},
		{K: "weaknesses", V: []any{
			"resume_lean rows name the target session, not the session that received the lean block; the target transcript is the resumed-session proxy",
			"the resume trigger is counterfactual, so the carry is shadow evidence only",
			"turns are deduped on requestId/message.id and stop at the first compact_boundary; a request split across the event boundary can be missed",
			"the growth cap uses first-post-event context as the baseline, so sessions that compact without a compact_boundary line are truncated only by the caps or EOF",
			"the auto-compaction threshold is inferred from this session's observed auto compactions or a context-window fallback",
		}},
	}
	analytics.DbCountedInitDB(c) // _init_trends_db(): unsure there hands off
	db, err := c.DB()
	if err != nil {
		return out // `except Exception: return empty`
	}
	rows, err := db.Query("SELECT id, timestamp, tokens_saved, cost_saved_usd, session_id, session_uuid, model, detail "+
		"FROM savings_events WHERE event_type = ? AND timestamp >= ? ORDER BY timestamp",
		"resume_lean", analytics.DbSvCoreCutoffISO(c, 30))
	if err != nil {
		return out
	}
	return dshLeanCarryEvents(c, out, rows)
}

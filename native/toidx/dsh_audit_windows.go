//go:build windows

package main

// dsh_audit_windows.go: `toidx dashboard --coord-path DIR`, the audit page of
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
func dshCoordGenerate(c *dbCtx, coord string) (string, int, string) {
	if _, err := os.Stat(coord); err != nil {
		usage := "Usage: " + dbCoachMeasureCLI(c) + " dashboard --coord-path /tmp/token-optimizer-XXXXXXXXXX"
		dshPrint("Error: coord-path does not exist: " + coord)
		dshPrint(usage)
		return "", 1, ""
	}
	var html, version string
	var lines []string
	err := dbRecover(func() (err error) {
		html, version, lines, err = dshCoordPage(c, coord)
		return err
	})
	if err != nil {
		return "", 0, err.Error()
	}
	dshPrint(strings.Join(lines, "\n"))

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
	dshPrint("  Dashboard written to: " + outPath)

	meta := pyDumps(pyObj{{"version", version}, {"shape", dbShapeMarker}}, true, false)
	wrote, skippedAll := false, true
	for _, mirror := range dbWritePaths(c) {
		if dbOnDiskIsNewer(mirror, version) {
			continue
		}
		skippedAll = false
		if dbReplaceFile(mirror, ".dash-*.tmp", text) && dbReplaceFile(dbMetaPath(mirror), ".dashmeta-*.tmp", meta) {
			wrote = true
		}
	}
	if !wrote && !skippedAll {
		dshPrint("  [Warning] Could not mirror dashboard to daemon paths.")
	}
	dshOpen(outPath)
	return outPath, 0, ""
}

// dshCoordPage builds the page and the progress lines Python prints on the way.
func dshCoordPage(c *dbCtx, coord string) (html, version string, lines []string, err error) {
	defer c.close()
	version, err = dbVersion(c)
	if err != nil {
		return "", "", nil, dshFallback(err)
	}
	built, err := dbBuild(c, dshUnitsFor(c, func(k string) bool {
		return dbInList(dshCoordKeys, k) || strings.HasPrefix(k, "savings.")
	}))
	if err != nil {
		return "", "", nil, dshFallback(err)
	}
	if len(built.Failed) > 0 {
		return "", "", nil, dshFallback(errors.New(dshFailures(built)))
	}
	need := func(k string) any {
		v, ok := dbGet(built.Data, k)
		if !ok {
			ptQFail("dsh_coord_missing_" + k)
		}
		return v
	}

	audit, found := pyObj{}, 0
	for _, f := range dshAuditFiles {
		if text, ok := dshReadText(filepath.Join(coord, "audit", f[1])); ok {
			audit = append(audit, pyKV{f[0], text})
			if text != "" {
				found++
			}
		} else {
			audit = append(audit, pyKV{f[0], nil})
		}
	}
	lines = []string{"  Measuring current token overhead...", fmt.Sprintf("  Loaded %d/%d audit files", found, len(dshAuditFiles))}
	plan, havePlan := dshReadText(filepath.Join(coord, "analysis", "optimization-plan.md"))
	if havePlan {
		lines = append(lines, fmt.Sprintf("  Loaded optimization plan (%d chars)", utf8.RuneCountInString(plan)))
	}
	lines = append(lines, "  Collecting usage trends...", "  Checking session health...",
		"  Generating coach data...", "  Analyzing context quality...", "  Collecting savings data...")

	sv, _ := need("savings").(pyObj)
	if sv == nil {
		ptQFail("dsh_coord_savings_shape")
	}
	lean := dshLeanCarry(c)
	savings, placed := pyObj{}, false
	for _, kv := range sv {
		if kv.k == "billing_mode" { // include_billing_mode is the standalone build's
			continue
		}
		if kv.k == "capacity_gain" && !placed {
			savings, placed = append(savings, pyKV{"lean_resume_carry", lean}), true
		}
		savings = append(savings, kv)
	}
	if !placed {
		savings = append(savings, pyKV{"lean_resume_carry", lean})
	}
	coverage := dshSet(rpCompressionCoverage(c, 30), "cohort_tripwire", rpCohortTripwireState(c.SnapshotDir))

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
			lines = append(lines, fmt.Sprintf("  Generated %d auto-recommendations as fallback", dshRecCount(s)))
		}
	}

	data := pyObj{
		{"runway", need("runway")}, {"snapshot", need("snapshot")}, {"audit", audit}, {"plan", planV},
		{"trends", need("trends")}, {"health", need("health")}, {"coach", need("coach")},
		{"quality", need("quality")}, {"manage", need("manage")}, {"hooks", need("hooks")},
		{"savings", savings}, {"compression_coverage", coverage}, {"cache_health", need("cache_health")},
		{"feature_health", need("feature_health")}, {"coverage_funnel", need("coverage_funnel")},
		{"holdout", need("holdout")}, {"auto_plan", autoPlan}, {"generated_at", dbISOFormat(c.Now(), c.Loc)},
		{"version", version}, {"runtime", "claude"}, {"runtime_label", "Claude Code"},
	}
	dbSanitize(c, data) // the unit values are already sanitized: a no-op kept for the contract
	html, err = dbRender(dbAssets(), data)
	if err != nil {
		return "", "", nil, dshFallback(err)
	}
	return html, version, lines, nil
}

// dshUnitsFor lists, in build order, the units delivering a key keep accepts.
func dshUnitsFor(c *dbCtx, keep func(string) bool) []string {
	reg := c.registry()
	var ids []string
	for _, id := range reg.buildOrder() {
		for _, k := range reg.units[id].Keys {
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
func dshSet(o pyObj, k string, v any) pyObj {
	for i := range o {
		if o[i].k == k {
			o[i].v = v
			return o
		}
	}
	return append(o, pyKV{k, v})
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

// dshLeanCarry is lean_resume_carry.summary(days=30) where no resume_lean row
// falls in the window; scoring events (transcript replay) is the Python one's.
func dshLeanCarry(c *dbCtx) pyObj {
	out := pyObj{
		{"available", false}, {"evidence", "shadow"}, {"included_in_totals", false}, {"days", 30},
		{"events", 0}, {"events_with_transcript", 0}, {"events_priced", 0}, {"missing_transcript", 0},
		{"no_post_event_turns", 0}, {"carry_tokens", 0}, {"carry_cost_usd", 0.0},
		{"threshold_source_counts", pyObj{{"observed_auto", 0}, {"fallback", 0}}},
		{"method", "avoided context x real parent API turns to first compact_boundary, capped when context " +
			"growth exceeds the avoided size or counterfactual context reaches the session's auto-compaction " +
			"threshold; priced per turn at that turn's exact cache-read card"},
		{"weaknesses", []any{
			"resume_lean rows name the target session, not the session that received the lean block; the target transcript is the resumed-session proxy",
			"the resume trigger is counterfactual, so the carry is shadow evidence only",
			"turns are deduped on requestId/message.id and stop at the first compact_boundary; a request split across the event boundary can be missed",
			"the growth cap uses first-post-event context as the baseline, so sessions that compact without a compact_boundary line are truncated only by the caps or EOF",
			"the auto-compaction threshold is inferred from this session's observed auto compactions or a context-window fallback",
		}},
	}
	dbCountedInitDB(c) // _init_trends_db(): unsure there hands off
	db, err := c.DB()
	if err != nil {
		return out // `except Exception: return empty`
	}
	rows, err := db.query("SELECT id, timestamp, tokens_saved, cost_saved_usd, session_id, session_uuid, model, detail "+
		"FROM savings_events WHERE event_type = ? AND timestamp >= ? ORDER BY timestamp",
		"resume_lean", dbSvCoreCutoffISO(c, 30))
	if err != nil {
		return out
	}
	if len(rows) > 0 {
		ptQFail("dsh_lean_resume_carry_events")
	}
	out[0].v = true
	return append(out, pyKV{"event_details", []any{}})
}

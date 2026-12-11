//go:build windows

package fleet

// fa_cmds_windows.go: fleet.py cmd_detect, cmd_scan, cmd_audit and
// cmd_report. Each plans read-only (hand-offs happen there), then writes
// fleet.db, then returns the output it built during planning.
//
// After the plan, a failing _init_fleet_db (nothing but the idempotent schema
// set-up has run) or a failing insert before its commit (rolled back) still
// hands off: fleet.db is as Python would find it. A failure after rows were
// committed prints the error on stderr and exits 1 (Python prints a traceback).

import (
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// faDBFail rolls back what is not committed and hands off.
func faDBFail(db *platform.SqlDB, err error) {
	if db != nil {
		_ = db.Rollback()
		db.Close()
	}
	pyx.PtQFail("fleet.db write failed before commit: " + err.Error())
}

// faAfterCommitFail is the result of a database error once rows are committed.
func faAfterCommitFail(db *platform.SqlDB, err error) *faResult {
	if db != nil {
		_ = db.Rollback()
		db.Close()
	}
	return &faResult{stderr: "  fleet.db error: " + err.Error() + "\n", code: 1}
}

// ---- detect -------------------------------------------------------------------------

func (e *faEnv) cmdDetect(args []string) *faResult {
	found, conf, detail := e.detectClaude()
	if settings.ContainsStr(args, "--json") {
		v := []any{pyx.JsonObj{
			{K: "system", V: "claude"},
			{K: "display_name", V: "Claude Code"},
			{K: "found", V: found},
			{K: "confidence", V: conf},
			{K: "detail", V: detail},
		}}
		return &faResult{stdout: quality.JsonDumpsIndent(v, true) + "\n"}
	}
	var l faLines
	l.p("\n  Fleet Auditor: System Detection")
	l.p("  " + strings.Repeat("=", 40))
	if found {
		label := "LOW"
		if conf >= 0.8 {
			label = "HIGH"
		} else if conf >= 0.5 {
			label = "MEDIUM"
		}
		l.p("  " + cmdmisc.McPadRight("Claude Code", 15) + "  [" + label + "]  " + detail)
	} else {
		l.p("  No agent systems detected.")
		l.p("  Supported: Claude Code")
	}
	l.p("")
	return &faResult{stdout: l.String()}
}

// ---- scan ---------------------------------------------------------------------------

func (e *faEnv) cmdScan(args []string) *faResult {
	asJSON := settings.ContainsStr(args, "--json")
	quiet := settings.ContainsStr(args, "--quiet") || settings.ContainsStr(args, "-q")
	days, system, hasSystem := faDaysSystem(args)
	if r := faUnknownSystem(system, hasSystem); r != nil {
		return r
	}
	since := faSince(time.Now(), days)

	// Plan: detect and parse with a read-only look at what is collected.
	ro := e.faOpenRO()
	var runs []*faRun
	scanned, elapsedMS := false, int64(0)
	if found, conf, _ := e.detectClaude(); found && conf >= 0.3 {
		t0 := time.Now()
		runs = e.scanClaude(since, ro.collected())
		elapsedMS = pyx.TruncInt(float64(time.Since(t0).Seconds() * 1000))
		scanned = true
	}
	ro.close()
	unpriced := e.unpricedSummary(runs)

	// Write.
	db, err := e.faInitDB()
	if err != nil {
		faDBFail(nil, err)
	}
	newCount := int64(0)
	if scanned {
		for _, r := range runs {
			done, err := faIsCollected(db, r.system, r.sourcePath, r.sessionID)
			if err != nil {
				faDBFail(db, err)
			}
			if !done {
				if err := faInsertRun(db, r); err != nil {
					faDBFail(db, err)
				}
				newCount++
			}
		}
		if err := db.Commit(); err != nil {
			faDBFail(db, err)
		}
	}
	if err := faUpdateDaily(db); err != nil {
		return faAfterCommitFail(db, err)
	}
	db.Close()

	var errs []string
	pricingPath := e.dbDir + `\pricing.json`
	if len(unpriced) > 0 {
		names := strings.Join(faSortedKeys(unpriced), ", ")
		errs = append(errs, maint.MtItoa(faSumCounts(unpriced))+" session(s) on "+faItoa(len(unpriced))+
			" unpriced model(s) ("+names+"): cost shown as $0.00 is UNKNOWN, not free. Add rates to "+
			pricingPath+" to price them.")
	}
	if asJSON {
		systems := []any{}
		if scanned {
			systems = append(systems, pyx.JsonObj{
				{K: "system", V: "claude"},
				{K: "scanned", V: int64(len(runs))},
				{K: "new", V: newCount},
				{K: "errors", V: int64(0)},
				{K: "elapsed_ms", V: elapsedMS},
			})
		}
		return &faResult{stdout: quality.JsonDumpsIndent(pyx.JsonObj{
			{K: "total_new", V: newCount},
			{K: "systems", V: systems},
			{K: "errors", V: maint.MtStrList(errs)},
			{K: "unpriced_models", V: unpriced},
		}, true) + "\n"}
	}
	if quiet {
		return &faResult{}
	}
	var l faLines
	l.p("\n  Fleet Scan: " + maint.MtItoa(newCount) + " new runs collected (" + maint.MtItoa(days) + "-day window)")
	if scanned {
		l.p("    " + cmdmisc.McPadRight("claude", 12) + "  " + maint.MtPadL(maint.MtItoa(newCount), 4) + " new / " +
			maint.MtPadL(faItoa(len(runs)), 4) + " scanned  (" + maint.MtItoa(elapsedMS) + "ms)")
	}
	if len(errs) > 0 {
		l.p("  Warnings: " + faItoa(len(errs)))
		for _, m := range errs[:min(5, len(errs))] {
			l.p("    - " + m)
		}
	}
	if len(unpriced) > 0 {
		names := strings.Join(faSortedKeys(unpriced), ", ")
		l.p("  ⚠ Unpriced: " + maint.MtItoa(faSumCounts(unpriced)) + " session(s) on " + names + " priced at $0.00 (unknown, not free).")
		l.p("    Add rates to " + pricingPath + ".")
	}
	l.p("")
	return &faResult{stdout: l.String()}
}

// ---- audit --------------------------------------------------------------------------

// faParseDBDate is datetime.fromisoformat(date) for the dates scan writes
// ("YYYY-MM-DD"): the naive midnight in wall microseconds. Other shapes (that
// 3.11+ also reads) and invalid dates hand off.
func faParseDBDate(s string) int64 {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		pyx.PtQFail("fleet_runs.date that is not YYYY-MM-DD")
	}
	y, ok1 := ledger.ColCtdDigits(s, 0, 4)
	m, ok2 := ledger.ColCtdDigits(s, 5, 2)
	d, ok3 := ledger.ColCtdDigits(s, 8, 2)
	if !ok1 || !ok2 || !ok3 || y < 1000 || m < 1 || m > 12 || d < 1 {
		pyx.PtQFail("fleet_runs.date that fromisoformat rejects or strftime pads differently")
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d {
		pyx.PtQFail("fleet_runs.date that is not a calendar date")
	}
	return t.UnixMicro()
}

// faColText is a TEXT column with an `x or default` fallback.
func faColText(v any, def, what string) string {
	if v == nil {
		return def
	}
	s, ok := v.(string)
	if !ok {
		pyx.PtQFail(what + " that is not text")
	}
	s, _ = faColStr(s)
	if s == "" {
		return def
	}
	return s
}

// faAuditRuns is cmd_audit's AgentRun reconstruction, grouped by system in
// the order the systems first appear.
func (e *faEnv) faAuditRuns(days int64, system string, hasSystem bool) ([]string, map[string][]*faRun) {
	cutoff := faYMD(faSince(time.Now(), days))
	q := "SELECT system, date, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, " +
		"cost_usd, model, run_type, outcome, message_count FROM fleet_runs WHERE date >= ?"
	params := []any{cutoff}
	if hasSystem {
		q += " AND system = ?"
		params = append(params, system)
	}
	ro := e.faOpenRO()
	rows := ro.query("fleet_runs", q, params...)
	ro.close()
	var order []string
	by := map[string][]*faRun{}
	for _, row := range rows {
		sys, ok := faColStr(row[0])
		if !ok {
			pyx.PtQFail("fleet_runs.system that is NULL")
		}
		date, ok := faColStr(row[1])
		if !ok || date == "" {
			pyx.PtQFail("fleet_runs.date that is empty")
		}
		model := ""
		if row[7] != nil {
			model = faColText(row[7], "", "fleet_runs.model")
		}
		r := &faRun{
			system:   sys,
			date:     date,
			tsUS:     faParseDBDate(date),
			tokens:   faTokens{faColInt(row[2]), faColInt(row[3]), faColInt(row[4]), faColInt(row[5])},
			cost:     faOr0(row[6]),
			model:    model,
			runType:  faColText(row[8], "manual", "fleet_runs.run_type"),
			outcome:  faColText(row[9], "success", "fleet_runs.outcome"),
			msgCount: faColInt(row[10]),
		}
		if _, seen := by[sys]; !seen {
			order = append(order, sys)
		}
		by[sys] = append(by[sys], r)
	}
	return order, by
}

var faSeverityRank = map[string]int{"critical": 0, "high": 1, "medium": 2, "low": 3}

func faRank(sev string) int {
	if r, ok := faSeverityRank[sev]; ok {
		return r
	}
	return 4
}

func (e *faEnv) cmdAudit(args []string) *faResult {
	asJSON := settings.ContainsStr(args, "--json")
	days, system, hasSystem := faDaysSystem(args)
	if r := faUnknownSystem(system, hasSystem); r != nil {
		return r
	}
	if !settings.SsStructExists(e.dbPath) {
		return &faResult{stdout: keepwarm.McCmdText(platform.PtPluginRoot, "  No fleet.db found. Run 'fleet.py scan' first.\n"), code: 1}
	}
	order, by := e.faAuditRuns(days, system, hasSystem)
	var all []*faRun
	for _, s := range order {
		all = append(all, by[s]...)
	}
	unpriced := e.unpricedSummary(all)
	var findings []*faFinding
	for _, s := range order {
		var cfg *faConfig
		if s == "claude" {
			cfg = e.parseConfig()
		}
		for _, f := range e.detectWaste(by[s], cfg, s) {
			if f.confidence >= 0.4 {
				findings = append(findings, f)
			}
		}
	}

	// Plan the output before writing.
	var stdout string
	if asJSON {
		list := []any{}
		for _, f := range findings {
			list = append(list, f.json())
		}
		stdout = quality.JsonDumpsIndent(list, true) + "\n"
	} else {
		stdout = e.faAuditText(findings, unpriced)
	}

	db, err := e.faInitDB()
	if err != nil {
		faDBFail(nil, err)
	}
	if _, err := db.Exec("DELETE FROM fleet_waste"); err != nil {
		faDBFail(db, err)
	}
	for _, f := range findings {
		if err := faInsertWaste(db, f); err != nil {
			faDBFail(db, err)
		}
	}
	if err := db.Commit(); err != nil {
		faDBFail(db, err)
	}
	db.Close()
	return &faResult{stdout: stdout}
}

// faAuditText is cmd_audit's text report (it sorts the findings in place,
// as Python does, after the --json branch would have printed them unsorted).
func (e *faEnv) faAuditText(findings []*faFinding, unpriced pyx.JsonObj) string {
	var l faLines
	l.p("\n  Fleet Audit: Waste Pattern Analysis")
	l.p("  " + strings.Repeat("=", 50))
	if len(unpriced) > 0 {
		names := strings.Join(faSortedKeys(unpriced), ", ")
		l.p("  ⚠ Unpriced: " + maint.MtItoa(faSumCounts(unpriced)) + " session(s) on " + names + " counted at $0.00 (unknown, not free).")
		l.p("    Costs and waste figures below UNDERSTATE these. Add rates to " + e.dbDir + `\pricing.json` + ".")
	}
	if len(findings) == 0 {
		l.p("  No waste patterns detected. Your fleet looks clean!")
		l.p("")
		return l.String()
	}
	sorted := append([]*faFinding(nil), findings...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ri, rj := faRank(sorted[i].severity), faRank(sorted[j].severity)
		if ri != rj {
			return ri < rj
		}
		return -sorted[i].usd.Float() < -sorted[j].usd.Float()
	})
	usds := make([]pyx.Num, len(sorted))
	for i, f := range sorted {
		usds[i] = f.usd
	}
	total := pyx.SumN(usds...)
	for i, f := range sorted {
		l.p("\n  " + faItoa(i+1) + ". [" + cmdmisc.McPadRight(strings.ToUpper(f.severity), 8) + "] " + f.description)
		l.p("     System: " + f.system + " | Tier " + maint.MtItoa(f.tier) + " | Confidence: " + faPct0(f.confidence))
		if f.usd.Float() > 0 {
			l.p("     Est. waste: $" + faF(f.usd.Float(), 2) + "/month")
		}
		if f.tokens > 0 {
			l.p("     Tokens: " + maint.MtComma(f.tokens) + "/month")
		}
		l.p("     Fix: " + f.recommendation)
		if f.fix != "" {
			for _, line := range strings.Split(f.fix, "\n") {
				l.p("       " + line)
			}
		}
	}
	if total.Float() > 0 {
		l.p("\n  " + strings.Repeat("=", 50))
		l.p("  Total estimated waste: $" + faF(total.Float(), 2) + "/month")
	}
	l.p("")
	return l.String()
}

// ---- report -------------------------------------------------------------------------

func (e *faEnv) cmdReport(args []string) *faResult {
	asJSON := settings.ContainsStr(args, "--json")
	days, system, hasSystem := faDaysSystem(args)
	if r := faUnknownSystem(system, hasSystem); r != nil {
		return r
	}
	if !settings.SsStructExists(e.dbPath) {
		return &faResult{stdout: keepwarm.McCmdText(platform.PtPluginRoot, "  No fleet.db found. Run 'fleet.py scan' first.\n"), code: 1}
	}
	cutoff := faYMD(faSince(time.Now(), days))
	where := "WHERE date >= ?"
	params := []any{cutoff}
	if hasSystem {
		where += " AND system = ?"
		params = append(params, system)
	}
	ro := e.faOpenRO()
	stats := ro.query("fleet_runs", `
        SELECT
            system,
            COUNT(*) as runs,
            SUM(input_tokens) as total_input,
            SUM(output_tokens) as total_output,
            SUM(cost_usd) as total_cost,
            SUM(CASE WHEN outcome = 'empty' THEN 1 ELSE 0 END) as empty_runs,
            SUM(CASE WHEN outcome = 'abandoned' THEN 1 ELSE 0 END) as abandoned_runs,
            AVG(duration_seconds) as avg_duration,
            COUNT(DISTINCT date) as active_days
        FROM fleet_runs
        `+where+`
        GROUP BY system
    `, params...)
	waste := ro.query("fleet_waste", `
        SELECT system, waste_type, severity, description, monthly_waste_usd, recommendation
        FROM fleet_waste
        ORDER BY monthly_waste_usd DESC
    `)
	ro.close()

	var stdout string
	if asJSON {
		systems, findings := []any{}, []any{}
		totalCost, totalWaste := pyx.I(0), pyx.I(0)
		for _, row := range stats {
			cost := faOr0(row[4])
			systems = append(systems, pyx.JsonObj{
				{K: "system", V: faColAny(row[0])},
				{K: "runs", V: faColAny(row[1])},
				{K: "total_input", V: faOr0(row[2]).Value()},
				{K: "total_output", V: faOr0(row[3]).Value()},
				{K: "total_cost", V: cost.Value()},
				{K: "empty_runs", V: faOr0(row[5]).Value()},
				{K: "abandoned_runs", V: faOr0(row[6]).Value()},
				{K: "avg_duration_s", V: faOr0(row[7]).Value()},
				{K: "active_days", V: faOr0(row[8]).Value()},
			})
			totalCost = pyx.AddN(totalCost, cost)
		}
		for _, wr := range waste {
			usd := faOr0(wr[4])
			findings = append(findings, pyx.JsonObj{
				{K: "system", V: faColAny(wr[0])},
				{K: "type", V: faColAny(wr[1])},
				{K: "severity", V: faColAny(wr[2])},
				{K: "description", V: faColAny(wr[3])},
				{K: "monthly_waste_usd", V: usd.Value()},
				{K: "recommendation", V: faColAny(wr[5])},
			})
			totalWaste = pyx.AddN(totalWaste, usd)
		}
		stdout = quality.JsonDumpsIndent(pyx.JsonObj{
			{K: "period_days", V: days},
			{K: "systems", V: systems},
			{K: "waste_findings", V: findings},
			{K: "total_cost", V: totalCost.Value()},
			{K: "total_waste", V: totalWaste.Value()},
		}, true) + "\n"
	} else {
		stdout = faReportText(days, stats, waste)
	}

	if err := e.faInitOnly(); err != nil {
		faDBFail(nil, err)
	}
	return &faResult{stdout: stdout}
}

func faReportText(days int64, stats, waste [][]any) string {
	var l faLines
	l.p("\n  Fleet Report")
	l.p("  " + strings.Repeat("=", 60))
	l.p("  Period: last " + maint.MtItoa(days) + " days")
	totalCost := pyx.Fl(0.0)
	totalRuns := int64(0)
	for _, row := range stats {
		system := pyx.PtQStr(faColAny(row[0]))
		runs := faColInt(row[1])
		cost := faOr0(row[4])
		empty, abandoned := faOr0(row[5]), faOr0(row[6])
		avgDur := faOr0(row[7])
		totalCost = pyx.AddN(totalCost, cost)
		totalRuns += runs
		name := system
		if system == "claude" {
			name = "Claude Code"
		}
		l.p("\n  " + name)
		l.p("    Runs: " + maint.MtItoa(runs) + " (" + faOr0(row[8]).Str() + " active days)")
		l.p("    Tokens: " + faComma(faOr0(row[2])) + " input / " + faComma(faOr0(row[3])) + " output")
		l.p("    Cost: $" + faF(cost.Float(), 2))
		if empty.Truthy() {
			pct := pyx.MulN(pyx.DivN(empty, pyx.I(runs)), pyx.I(100)).Float()
			l.p("    Empty runs: " + empty.Str() + " (" + faF(pct, 0) + "%)")
		}
		if abandoned.Truthy() {
			l.p("    Abandoned: " + abandoned.Str())
		}
		if avgDur.Truthy() {
			l.p("    Avg duration: " + faF(pyx.DivN(avgDur, pyx.I(60)).Float(), 1) + " min")
		}
	}
	l.p("\n  " + strings.Repeat("=", 60))
	l.p("  Total: " + maint.MtItoa(totalRuns) + " runs, $" + faF(totalCost.Float(), 2))
	if len(waste) > 0 {
		usds := make([]pyx.Num, len(waste))
		for i, wr := range waste {
			usds[i] = faOr0(wr[4])
		}
		l.p("\n  Waste detected: $" + faF(pyx.SumN(usds...).Float(), 2) + "/month potential savings")
		l.p(keepwarm.McCmdText(platform.PtPluginRoot, "  Run 'fleet.py audit' for detailed recommendations."))
	}
	l.p("")
	return l.String()
}

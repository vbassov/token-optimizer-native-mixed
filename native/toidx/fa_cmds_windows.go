//go:build windows

package main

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
)

// faDBFail rolls back what is not committed and hands off.
func faDBFail(db *sqlDB, err error) {
	if db != nil {
		_ = db.rollback()
		db.close()
	}
	ptQFail("fleet.db write failed before commit: " + err.Error())
}

// faAfterCommitFail is the result of a database error once rows are committed.
func faAfterCommitFail(db *sqlDB, err error) *faResult {
	if db != nil {
		_ = db.rollback()
		db.close()
	}
	return &faResult{stderr: "  fleet.db error: " + err.Error() + "\n", code: 1}
}

// ---- detect -------------------------------------------------------------------------

func (e *faEnv) cmdDetect(args []string) *faResult {
	found, conf, detail := e.detectClaude()
	if containsStr(args, "--json") {
		v := []any{jsonObj{
			{"system", "claude"},
			{"display_name", "Claude Code"},
			{"found", found},
			{"confidence", conf},
			{"detail", detail},
		}}
		return &faResult{stdout: jsonDumpsIndent(v, true) + "\n"}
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
		l.p("  " + mcPadRight("Claude Code", 15) + "  [" + label + "]  " + detail)
	} else {
		l.p("  No agent systems detected.")
		l.p("  Supported: Claude Code")
	}
	l.p("")
	return &faResult{stdout: l.String()}
}

// ---- scan ---------------------------------------------------------------------------

func (e *faEnv) cmdScan(args []string) *faResult {
	asJSON := containsStr(args, "--json")
	quiet := containsStr(args, "--quiet") || containsStr(args, "-q")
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
		elapsedMS = pyTruncInt(float64(time.Since(t0).Seconds() * 1000))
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
		if err := db.commit(); err != nil {
			faDBFail(db, err)
		}
	}
	if err := faUpdateDaily(db); err != nil {
		return faAfterCommitFail(db, err)
	}
	db.close()

	var errs []string
	pricingPath := e.dbDir + `\pricing.json`
	if len(unpriced) > 0 {
		names := strings.Join(faSortedKeys(unpriced), ", ")
		errs = append(errs, mtItoa(faSumCounts(unpriced))+" session(s) on "+faItoa(len(unpriced))+
			" unpriced model(s) ("+names+"): cost shown as $0.00 is UNKNOWN, not free. Add rates to "+
			pricingPath+" to price them.")
	}
	if asJSON {
		systems := []any{}
		if scanned {
			systems = append(systems, jsonObj{
				{"system", "claude"},
				{"scanned", int64(len(runs))},
				{"new", newCount},
				{"errors", int64(0)},
				{"elapsed_ms", elapsedMS},
			})
		}
		return &faResult{stdout: jsonDumpsIndent(jsonObj{
			{"total_new", newCount},
			{"systems", systems},
			{"errors", mtStrList(errs)},
			{"unpriced_models", unpriced},
		}, true) + "\n"}
	}
	if quiet {
		return &faResult{}
	}
	var l faLines
	l.p("\n  Fleet Scan: " + mtItoa(newCount) + " new runs collected (" + mtItoa(days) + "-day window)")
	if scanned {
		l.p("    " + mcPadRight("claude", 12) + "  " + mtPadL(mtItoa(newCount), 4) + " new / " +
			mtPadL(faItoa(len(runs)), 4) + " scanned  (" + mtItoa(elapsedMS) + "ms)")
	}
	if len(errs) > 0 {
		l.p("  Warnings: " + faItoa(len(errs)))
		for _, m := range errs[:min(5, len(errs))] {
			l.p("    - " + m)
		}
	}
	if len(unpriced) > 0 {
		names := strings.Join(faSortedKeys(unpriced), ", ")
		l.p("  ⚠ Unpriced: " + mtItoa(faSumCounts(unpriced)) + " session(s) on " + names + " priced at $0.00 (unknown, not free).")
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
		ptQFail("fleet_runs.date that is not YYYY-MM-DD")
	}
	y, ok1 := colCtdDigits(s, 0, 4)
	m, ok2 := colCtdDigits(s, 5, 2)
	d, ok3 := colCtdDigits(s, 8, 2)
	if !ok1 || !ok2 || !ok3 || y < 1000 || m < 1 || m > 12 || d < 1 {
		ptQFail("fleet_runs.date that fromisoformat rejects or strftime pads differently")
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d {
		ptQFail("fleet_runs.date that is not a calendar date")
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
		ptQFail(what + " that is not text")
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
			ptQFail("fleet_runs.system that is NULL")
		}
		date, ok := faColStr(row[1])
		if !ok || date == "" {
			ptQFail("fleet_runs.date that is empty")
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
	asJSON := containsStr(args, "--json")
	days, system, hasSystem := faDaysSystem(args)
	if r := faUnknownSystem(system, hasSystem); r != nil {
		return r
	}
	if !ssStructExists(e.dbPath) {
		return &faResult{stdout: mcCmdText(ptPluginRoot, "  No fleet.db found. Run 'fleet.py scan' first.\n"), code: 1}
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
		stdout = jsonDumpsIndent(list, true) + "\n"
	} else {
		stdout = e.faAuditText(findings, unpriced)
	}

	db, err := e.faInitDB()
	if err != nil {
		faDBFail(nil, err)
	}
	if _, err := db.exec("DELETE FROM fleet_waste"); err != nil {
		faDBFail(db, err)
	}
	for _, f := range findings {
		if err := faInsertWaste(db, f); err != nil {
			faDBFail(db, err)
		}
	}
	if err := db.commit(); err != nil {
		faDBFail(db, err)
	}
	db.close()
	return &faResult{stdout: stdout}
}

// faAuditText is cmd_audit's text report (it sorts the findings in place,
// as Python does, after the --json branch would have printed them unsorted).
func (e *faEnv) faAuditText(findings []*faFinding, unpriced jsonObj) string {
	var l faLines
	l.p("\n  Fleet Audit: Waste Pattern Analysis")
	l.p("  " + strings.Repeat("=", 50))
	if len(unpriced) > 0 {
		names := strings.Join(faSortedKeys(unpriced), ", ")
		l.p("  ⚠ Unpriced: " + mtItoa(faSumCounts(unpriced)) + " session(s) on " + names + " counted at $0.00 (unknown, not free).")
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
		return -sorted[i].usd.float() < -sorted[j].usd.float()
	})
	usds := make([]pyNum, len(sorted))
	for i, f := range sorted {
		usds[i] = f.usd
	}
	total := pySumN(usds...)
	for i, f := range sorted {
		l.p("\n  " + faItoa(i+1) + ". [" + mcPadRight(strings.ToUpper(f.severity), 8) + "] " + f.description)
		l.p("     System: " + f.system + " | Tier " + mtItoa(f.tier) + " | Confidence: " + faPct0(f.confidence))
		if f.usd.float() > 0 {
			l.p("     Est. waste: $" + faF(f.usd.float(), 2) + "/month")
		}
		if f.tokens > 0 {
			l.p("     Tokens: " + mtComma(f.tokens) + "/month")
		}
		l.p("     Fix: " + f.recommendation)
		if f.fix != "" {
			for _, line := range strings.Split(f.fix, "\n") {
				l.p("       " + line)
			}
		}
	}
	if total.float() > 0 {
		l.p("\n  " + strings.Repeat("=", 50))
		l.p("  Total estimated waste: $" + faF(total.float(), 2) + "/month")
	}
	l.p("")
	return l.String()
}

// ---- report -------------------------------------------------------------------------

func (e *faEnv) cmdReport(args []string) *faResult {
	asJSON := containsStr(args, "--json")
	days, system, hasSystem := faDaysSystem(args)
	if r := faUnknownSystem(system, hasSystem); r != nil {
		return r
	}
	if !ssStructExists(e.dbPath) {
		return &faResult{stdout: mcCmdText(ptPluginRoot, "  No fleet.db found. Run 'fleet.py scan' first.\n"), code: 1}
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
		totalCost, totalWaste := pyI(0), pyI(0)
		for _, row := range stats {
			cost := faOr0(row[4])
			systems = append(systems, jsonObj{
				{"system", faColAny(row[0])},
				{"runs", faColAny(row[1])},
				{"total_input", faOr0(row[2]).value()},
				{"total_output", faOr0(row[3]).value()},
				{"total_cost", cost.value()},
				{"empty_runs", faOr0(row[5]).value()},
				{"abandoned_runs", faOr0(row[6]).value()},
				{"avg_duration_s", faOr0(row[7]).value()},
				{"active_days", faOr0(row[8]).value()},
			})
			totalCost = pyAddN(totalCost, cost)
		}
		for _, wr := range waste {
			usd := faOr0(wr[4])
			findings = append(findings, jsonObj{
				{"system", faColAny(wr[0])},
				{"type", faColAny(wr[1])},
				{"severity", faColAny(wr[2])},
				{"description", faColAny(wr[3])},
				{"monthly_waste_usd", usd.value()},
				{"recommendation", faColAny(wr[5])},
			})
			totalWaste = pyAddN(totalWaste, usd)
		}
		stdout = jsonDumpsIndent(jsonObj{
			{"period_days", days},
			{"systems", systems},
			{"waste_findings", findings},
			{"total_cost", totalCost.value()},
			{"total_waste", totalWaste.value()},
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
	l.p("  Period: last " + mtItoa(days) + " days")
	totalCost := pyFl(0.0)
	totalRuns := int64(0)
	for _, row := range stats {
		system := ptQStr(faColAny(row[0]))
		runs := faColInt(row[1])
		cost := faOr0(row[4])
		empty, abandoned := faOr0(row[5]), faOr0(row[6])
		avgDur := faOr0(row[7])
		totalCost = pyAddN(totalCost, cost)
		totalRuns += runs
		name := system
		if system == "claude" {
			name = "Claude Code"
		}
		l.p("\n  " + name)
		l.p("    Runs: " + mtItoa(runs) + " (" + faOr0(row[8]).str() + " active days)")
		l.p("    Tokens: " + faComma(faOr0(row[2])) + " input / " + faComma(faOr0(row[3])) + " output")
		l.p("    Cost: $" + faF(cost.float(), 2))
		if empty.truthy() {
			pct := pyMulN(pyDivN(empty, pyI(runs)), pyI(100)).float()
			l.p("    Empty runs: " + empty.str() + " (" + faF(pct, 0) + "%)")
		}
		if abandoned.truthy() {
			l.p("    Abandoned: " + abandoned.str())
		}
		if avgDur.truthy() {
			l.p("    Avg duration: " + faF(pyDivN(avgDur, pyI(60)).float(), 1) + " min")
		}
	}
	l.p("\n  " + strings.Repeat("=", 60))
	l.p("  Total: " + mtItoa(totalRuns) + " runs, $" + faF(totalCost.float(), 2))
	if len(waste) > 0 {
		usds := make([]pyNum, len(waste))
		for i, wr := range waste {
			usds[i] = faOr0(wr[4])
		}
		l.p("\n  Waste detected: $" + faF(pySumN(usds...).float(), 2) + "/month potential savings")
		l.p(mcCmdText(ptPluginRoot, "  Run 'fleet.py audit' for detailed recommendations."))
	}
	l.p("")
	return l.String()
}

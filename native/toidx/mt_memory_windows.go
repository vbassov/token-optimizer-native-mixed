//go:build windows

package main

// mt_memory_windows.go: `toidx memory-review [--json] [--apply]
// [--stale-days N] [--project-dir PATH]` (cli.py "memory-review"; audit.py
// memory_review, _mr_parse_memory_index, _mr_scan_topic_files, the
// _mr_detect_* detectors, _mr_compute_savings and _mr_apply_fixes, which only
// prints: --apply rewrites nothing). The CLAUDE.md cross-check reads the
// claude_md* components of measure_components (ss_struct_measure_windows.go);
// the topic-file scan and link names are db_small_memory.go's.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const mtMRLineLimit = 200

type mtMRLine struct {
	no   int64
	text string
}

type mtMREntry struct {
	heading   string
	lineStart int64
	date      string
	raw       []mtMRLine
	links     int
}

type mtMRLink struct {
	target string
	line   int64
}

func mtMRLinkRe() string { return `\[([^\]]*)\]\((?!https?://)([^)]+\.md)\)` }

// mtMRParse is _mr_parse_memory_index(path).
func mtMRParse(path string) (entries []*mtMREntry, links []mtMRLink, total int64) {
	raw, err := os.ReadFile(path)
	if err != nil {
		mcFail("cannot read " + path + ": " + mtErrText(err)) // open() is not guarded in Python
	}
	text := ssDmnUniversalNewlines(mtDecodeReplace(raw))
	if text == "" {
		return nil, nil, 0
	}
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	total = int64(len(lines))
	linkRe := mtRe(mtMRLinkRe(), 0)
	dateRe := mtRe(`(?:Set|Updated|Added|Created)\s+(\d{4}-\d{2}-\d{2})`, 0)
	var cur *mtMREntry
	for i, l := range lines {
		stripped := strings.TrimRight(l, "\n")
		switch {
		case strings.HasPrefix(stripped, "## "):
			if cur != nil {
				entries = append(entries, cur)
			}
			heading := stripSpace(stripped[3:])
			cur = &mtMREntry{heading: heading, lineStart: int64(i)}
			if ds := mtFindAll(dateRe, heading); len(ds) > 0 {
				cur.date = ds[len(ds)-1].GroupByNumber(1).String()
			}
		case strings.HasPrefix(stripped, "# "):
			if cur != nil {
				entries = append(entries, cur)
				cur = nil
			}
		default:
			if cur != nil {
				cur.raw = append(cur.raw, mtMRLine{int64(i), stripped})
			}
			for _, m := range mtFindAll(linkRe, stripped) {
				links = append(links, mtMRLink{m.GroupByNumber(2).String(), int64(i)})
				if cur != nil {
					cur.links++
				}
			}
		}
	}
	if cur != nil {
		entries = append(entries, cur)
	}
	return entries, links, total
}

func mtFinding(kv ...jsonKV) jsonObj { return jsonObj(kv) }

// mtMRDateAge is (datetime.now() - datetime.strptime(date, "%Y-%m-%d")).days;
// ok=false where strptime raises ValueError.
func mtMRDateAge(e *ptQEnv, date string) (int64, bool) {
	if !ptQASCII(date) {
		ptQFail("non-ASCII digits in a MEMORY.md date")
	}
	d, err := time.Parse("2006-01-02", date)
	if err != nil || d.Year() == 0 {
		return 0, false
	}
	now := mtEnvLocalNaive(e, time.Now())
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return (today.Unix() - d.Unix()) / 86400, true
}

// mtMRRules is _extract_rules(text_lines).
func mtMRRules(lines []string) []string {
	re := mtRe(`\b(NEVER|ALWAYS|MUST|CRITICAL|NON-NEGOTIABLE)\b`, 0)
	var out []string
	for _, l := range lines {
		if !mtSearch(re, l) {
			continue
		}
		n := mtLower(stripSpace(l))
		for _, p := range []string{"- ", "* ", "> "} {
			if strings.HasPrefix(n, p) {
				n = n[len(p):]
				break
			}
		}
		out = append(out, n)
	}
	return out
}

func (en *mtMREntry) texts() []string {
	out := make([]string, len(en.raw))
	for i, l := range en.raw {
		out[i] = l.text
	}
	return out
}

// mtMRFindings runs the detectors in memory_review's order.
func mtMRFindings(e *ptQEnv, entries []*mtMREntry, links []mtMRLink, total int64, files []string, claudeMDs []string, staleDays int64) []jsonObj {
	var all []jsonObj
	linkRe := mtRe(mtMRLinkRe(), 0)
	filesSet := map[string]bool{}
	for _, f := range files {
		filesSet[f] = true
	}

	// _mr_detect_orphans
	linked := map[string]bool{}
	for _, l := range links {
		linked[dbMRPathName(l.target)] = true
	}
	for _, l := range links {
		if !filesSet[dbMRPathName(l.target)] {
			all = append(all, mtFinding(
				jsonKV{"category", "broken_link"}, jsonKV{"severity", "medium"},
				jsonKV{"detail", "Link to '" + l.target + "' at line " + mtItoa(l.line+1) + " points to non-existent file"},
				jsonKV{"line", l.line}, jsonKV{"fix", "Remove or fix the broken link to " + l.target}, jsonKV{"savings", int64(0)}))
		}
	}
	var orphans []string
	for f := range filesSet {
		if !linked[f] {
			orphans = append(orphans, f)
		}
	}
	sort.Strings(orphans)
	for _, f := range orphans {
		all = append(all, mtFinding(
			jsonKV{"category", "orphan"}, jsonKV{"severity", "low"},
			jsonKV{"detail", "Topic file '" + f + "' exists but is not linked from MEMORY.md"},
			jsonKV{"file", f}, jsonKV{"fix", "Add index entry linking to " + f + ", or delete if no longer needed"},
			jsonKV{"savings", int64(0)}))
	}

	// _mr_detect_inline_content
	for idx, en := range entries {
		var n int64
		found := false
		for _, l := range en.raw {
			if mtSearch(linkRe, l.text) {
				found = true
				break
			}
			if stripSpace(l.text) != "" {
				n++
			}
		}
		if n > 3 {
			detail := "Entry '" + runeHead(en.heading, 60) + "' has " + mtItoa(n) + " lines of inline content"
			if !found && en.links == 0 {
				detail += " (no topic file link)"
			}
			all = append(all, mtFinding(
				jsonKV{"category", "inline_content"}, jsonKV{"severity", "low"}, jsonKV{"detail", detail},
				jsonKV{"line", en.lineStart}, jsonKV{"entry_idx", int64(idx)},
				jsonKV{"fix", "Move inline content to a topic file and add a one-line index entry with link"},
				jsonKV{"savings", n * 15}))
		}
	}

	// _mr_detect_staleness
	staleRe := mtRe(`\b(RESOLVED|SUPERSEDED|PRIOR STATE|Old notes|DEPRECATED)\b`, reI)
	for idx, en := range entries {
		keyword := false
		for _, l := range en.raw {
			if mtSearch(staleRe, l.text) {
				keyword = true
				all = append(all, mtFinding(
					jsonKV{"category", "stale_keyword"}, jsonKV{"severity", "low"},
					jsonKV{"detail", "Entry '" + runeHead(en.heading, 60) + "' contains staleness marker"},
					jsonKV{"line", en.lineStart}, jsonKV{"entry_idx", int64(idx)},
					jsonKV{"fix", "Remove resolved/superseded entry or move to archive"},
					jsonKV{"savings", int64(len(en.raw)) * 15}))
				break
			}
		}
		if en.date == "" {
			continue
		}
		age, ok := mtMRDateAge(e, en.date)
		if ok && age > staleDays && !keyword {
			all = append(all, mtFinding(
				jsonKV{"category", "stale_date"}, jsonKV{"severity", "low"},
				jsonKV{"detail", "Entry '" + runeHead(en.heading, 60) + "' is " + mtItoa(age) + " days old (threshold: " + mtItoa(staleDays) + ")"},
				jsonKV{"line", en.lineStart}, jsonKV{"entry_idx", int64(idx)},
				jsonKV{"fix", "Review if still relevant. Remove or update if stale."},
				jsonKV{"savings", int64(0)}))
		}
	}

	// _mr_detect_duplicates
	type loc struct{ headings []string }
	var order []string
	locs := map[string]*loc{}
	memoryRules := map[string]bool{}
	for _, en := range entries {
		for _, r := range mtMRRules(en.texts()) {
			memoryRules[r] = true
			l := locs[r]
			if l == nil {
				l = &loc{}
				locs[r] = l
				order = append(order, r)
			}
			l.headings = append(l.headings, runeHead(en.heading, 60))
		}
	}
	for _, r := range order {
		h := locs[r].headings
		if len(h) > 1 {
			all = append(all, mtFinding(
				jsonKV{"category", "duplicate_internal"}, jsonKV{"severity", "low"},
				jsonKV{"detail", "Similar rule appears in " + mtItoa(int64(len(h))) + " entries: " + strings.Join(h[:min(3, len(h))], ", ")},
				jsonKV{"fix", "Consolidate duplicate rules into a single entry"},
				jsonKV{"savings", int64(len(h)-1) * 15}))
		}
	}
	if len(claudeMDs) > 0 {
		claudeRules := map[string]bool{}
		for _, c := range claudeMDs {
			for _, r := range mtMRRules(splitLines(c)) {
				claudeRules[r] = true
			}
		}
		var overlap int64
		for r := range memoryRules {
			if claudeRules[r] {
				overlap++
			}
		}
		if overlap > 0 {
			all = append(all, mtFinding(
				jsonKV{"category", "duplicate_cross"}, jsonKV{"severity", "low"},
				jsonKV{"detail", mtItoa(overlap) + " rule(s) in MEMORY.md also appear in CLAUDE.md (may be intentional)"},
				jsonKV{"fix", "CLAUDE.md is always loaded. Rules duplicated there waste MEMORY.md budget."},
				jsonKV{"savings", overlap * 15}))
		}
	}

	// _mr_detect_task_leakage
	taskRe := mtRe(`^##\s+(TODO|Backlog|Open Tasks|OPEN TASKS|Action Items)`, reI)
	boxRe := mtRe(`^\s*-\s*\[[ x]\]`, 0)
	for idx, en := range entries {
		if mtMatch(taskRe, "## "+en.heading) {
			all = append(all, mtFinding(
				jsonKV{"category", "task_leakage"}, jsonKV{"severity", "low"},
				jsonKV{"detail", "Task-tracking section '" + runeHead(en.heading, 60) + "' should be in a task tracker"},
				jsonKV{"line", en.lineStart}, jsonKV{"entry_idx", int64(idx)},
				jsonKV{"fix", "Move to project PLANS.md or task tracker. Memory is for durable facts, not ephemeral tasks."},
				jsonKV{"savings", int64(len(en.raw)) * 15}))
			continue
		}
		var boxes int64
		for _, l := range en.raw {
			if mtMatch(boxRe, l.text) {
				boxes++
			}
		}
		if boxes >= 2 {
			all = append(all, mtFinding(
				jsonKV{"category", "task_leakage"}, jsonKV{"severity", "low"},
				jsonKV{"detail", "Entry '" + runeHead(en.heading, 60) + "' contains " + mtItoa(boxes) + " task checkboxes"},
				jsonKV{"line", en.lineStart}, jsonKV{"entry_idx", int64(idx)},
				jsonKV{"fix", "Move task list to project PLANS.md or task tracker"},
				jsonKV{"savings", boxes * 15}))
		}
	}

	// _mr_detect_truncation_waste
	if total > mtMRLineLimit {
		var hidden []*mtMREntry
		for _, en := range entries {
			if en.lineStart >= mtMRLineLimit {
				hidden = append(hidden, en)
			}
		}
		var hiddenLinks int64
		for _, l := range links {
			if l.line >= mtMRLineLimit {
				hiddenLinks++
			}
		}
		if len(hidden) > 0 {
			var heads []string
			for _, en := range hidden[:min(5, len(hidden))] {
				heads = append(heads, runeHead(en.heading, 50))
			}
			detail := mtItoa(int64(len(hidden))) + " entries below line 200 (invisible to Claude): " + strings.Join(heads, ", ")
			if more := len(hidden) - 5; more > 0 {
				detail += " (+" + mtItoa(int64(more)) + " more)"
			}
			all = append(all, mtFinding(
				jsonKV{"category", "truncation"}, jsonKV{"severity", "medium"}, jsonKV{"detail", detail},
				jsonKV{"fix", "Promote important entries above line 200 or remove low-value ones to make room. " +
					"Currently " + mtItoa(total) + " lines, " + mtItoa(total-mtMRLineLimit) + " over the limit."},
				jsonKV{"savings", (total - mtMRLineLimit) * 15}))
		}
		if hiddenLinks > 0 {
			all = append(all, mtFinding(
				jsonKV{"category", "truncation_links"}, jsonKV{"severity", "medium"},
				jsonKV{"detail", mtItoa(hiddenLinks) + " topic file links below line 200 — their topic files are effectively orphaned"},
				jsonKV{"fix", "Move these links above line 200 so Claude can discover the topic files"},
				jsonKV{"savings", int64(0)}))
		}
	}

	// _mr_detect_taxonomy
	var untyped []string
	for _, f := range files {
		typed := false
		for _, p := range []string{"feedback_", "project_", "session_", "reference_", "user_"} {
			if strings.HasPrefix(f, p) {
				typed = true
				break
			}
		}
		if !typed {
			untyped = append(untyped, f)
		}
	}
	if len(untyped) >= 3 {
		sorted := append([]string(nil), untyped...)
		sort.Strings(sorted)
		detail := mtItoa(int64(len(untyped))) + " topic files lack standard prefix (feedback_/project_/session_/reference_/user_): " +
			strings.Join(sorted[:min(5, len(sorted))], ", ")
		if len(untyped) > 5 {
			detail += " (+" + mtItoa(int64(len(untyped)-5)) + " more)"
		}
		all = append(all, mtFinding(
			jsonKV{"category", "taxonomy"}, jsonKV{"severity", "low"}, jsonKV{"detail", detail},
			jsonKV{"fix", "Consider renaming for consistency. This is advisory, not a requirement."},
			jsonKV{"savings", int64(0)}))
	}
	return all
}

func mtFStr(f jsonObj, k string) string {
	s, _ := ptQGet(f, k, "").(string)
	return s
}

func mtFInt(f jsonObj, k string) int64 {
	n, _ := ptQGet(f, k, int64(0)).(int64)
	return n
}

// mtTitle is str.title() of an ASCII snake_case category with "_" replaced.
func mtTitle(s string) string {
	b := []byte(s)
	prev := false
	for i, c := range b {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		switch {
		case letter && !prev && c >= 'a' && c <= 'z':
			b[i] = c - 32
		case letter && prev && c >= 'A' && c <= 'Z':
			b[i] = c + 32
		}
		prev = letter
	}
	return string(b)
}

// mtWithCtx runs fn with the measure context, buffering stdout and stderr; a
// ptQFail exits 75 with nothing printed, an mcFail (input Python crashes on)
// prints its error and exits 1.
func mtWithCtx(fn func(c *ssCtx, out *strings.Builder) int) (code int) {
	var out strings.Builder
	var c *ssCtx
	defer func() {
		if r := recover(); r != nil {
			switch b := r.(type) {
			case ptQUnsure:
				code = dmExitHandoff
			case mcBroken:
				_, _ = io.WriteString(os.Stderr, "[Token Optimizer] error: "+b.why+"\n")
				code = 1
			default:
				panic(r)
			}
			return
		}
		if c != nil {
			_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String())
		}
		_, _ = io.WriteString(ptTextStdout(os.Stdout), out.String())
	}()
	ctx, ok := dmCLIContext("")
	if !ok {
		return avNoPort("Cowork or remote host, or no Claude home, snapshot directory or plugin root")
	}
	c = ctx
	return fn(c, &out)
}

func runMemoryReview(args []string) int {
	asJSON := containsStr(args, "--json")
	apply := containsStr(args, "--apply")
	return mtWithCtx(func(c *ssCtx, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		staleDays := int64(180)
		projDir := ""
		for i, a := range args {
			switch {
			case a == "--stale-days" && i+1 < len(args):
				n, valid, sure := pyIntStr(args[i+1])
				if !sure {
					ptQFail("--stale-days this port does not parse")
				}
				if valid {
					staleDays = n
				}
			case a == "--project-dir" && i+1 < len(args):
				projDir = args[i+1]
			}
		}
		emit := func(v jsonObj) int {
			line(jsonDumpsIndent(v, true))
			return 0
		}

		var projects string
		if projDir != "" {
			resolved, ok := mtResolvePath(projDir, c.env.cwd)
			remote := false
			if !ok {
				// A network path resolves to a network path (\\server\share\...
				// or \\?\UNC\...), never under a local home.
				if !mtMRResolvesRemote(projDir) {
					ptQFail("--project-dir Path.resolve() not reproduced (other drive's cwd, or no cwd)")
				}
				remote = true
			}
			home, ok := ptResolveExisting(mtHome())
			if !ok {
				ptQFail("Path.home().resolve() not reproduced")
			}
			if remote || !strings.HasPrefix(resolved, home) {
				if asJSON {
					return emit(jsonObj{{"error", "project-dir must be under user home directory"},
						{"findings", []any{}}, {"summary", jsonObj{}}})
				}
				line("  [Error] --project-dir must be under your home directory.")
				return 0
			}
			projects = resolved
		} else {
			m := newSSStructM(c)
			if m == nil {
				ptQFail("no cwd for find_projects_dir")
			}
			pd, ok := m.findProjectsDir(true)
			if ok {
				projects = pd
			}
		}
		if projects == "" {
			if asJSON {
				return emit(jsonObj{{"error", "No project directory found"}, {"findings", []any{}}, {"summary", jsonObj{}}})
			}
			line("  [Error] No Claude Code project directory found.")
			line("  Use --project-dir PATH to specify manually.")
			return 0
		}
		memDir := filepath.Join(projects, "memory")
		memPath := filepath.Join(memDir, "MEMORY.md")
		if !ssStructExists(memPath) {
			if asJSON {
				return emit(jsonObj{{"error", "No MEMORY.md found"}, {"target", memDir}, {"findings", []any{}}, {"summary", jsonObj{}}})
			}
			line("  [Info] No MEMORY.md found at " + memDir)
			return 0
		}
		entries, links, total := mtMRParse(memPath)
		files := dbMRScanTopicFiles(memDir)

		// measure_components() for the CLAUDE.md cross-check (an exception it
		// lets escape crashes memory_review: hand off).
		var comps jsonObj
		m := newSSStructM(c)
		if m == nil || ssStructCatch(func() { comps = m.measure() }) {
			ptQFail("measure_components raised")
		}
		var claudeMDs []string
		for _, kv := range comps {
			if !strings.HasPrefix(kv.k, "claude_md") {
				continue
			}
			comp, ok := kv.v.(jsonObj)
			if !ok || !ptQTruthy(ptQGet(comp, "exists", nil)) {
				continue
			}
			p, _ := ptQGet(comp, "path", nil).(string)
			if p == "" || !ssStructExists(p) {
				continue
			}
			if text, err := mtReadText(p); err == nil {
				claudeMDs = append(claudeMDs, text)
			}
		}

		findings := mtMRFindings(c.env, entries, links, total, files, claudeMDs, staleDays)
		byCat := jsonObj{}
		var totalSavings int64
		sev := jsonObj{{"high", int64(0)}, {"medium", int64(0)}, {"low", int64(0)}}
		cats := jsonObj{}
		for _, f := range findings {
			byCat = mtInc(byCat, mtFStr(f, "category"), mtFInt(f, "savings"))
			totalSavings += mtFInt(f, "savings")
		}
		for _, f := range findings {
			sev = mtInc(sev, mtFStr(f, "severity"), 1)
		}
		for _, f := range findings {
			cats = mtInc(cats, mtFStr(f, "category"), 1)
		}
		ruleRe := mtRe(`\b(NEVER|ALWAYS|MUST|CRITICAL|NON-NEGOTIABLE)\b`, 0)
		inventory := []any{}
		for _, en := range entries {
			for _, l := range en.raw {
				if mtSearch(ruleRe, l.text) {
					inventory = append(inventory, jsonObj{{"text", stripSpace(l.text)}, {"source", "MEMORY.md"},
						{"entry", runeHead(en.heading, 80)}, {"line", l.no + 1}})
				}
			}
		}
		for _, content := range claudeMDs {
			for i, l := range splitLines(content) {
				if mtSearch(ruleRe, l) {
					inventory = append(inventory, jsonObj{{"text", stripSpace(l)}, {"source", "CLAUDE.md"},
						{"entry", ""}, {"line", int64(i + 1)}})
				}
			}
		}
		filesSet := map[string]bool{}
		for _, f := range files {
			filesSet[f] = true
		}
		linkedNames := map[string]bool{}
		targets := map[string]bool{}
		for _, l := range links {
			targets[l.target] = true
			if n := dbMRPathName(l.target); filesSet[n] {
				linkedNames[n] = true
			}
		}
		linkedCount := int64(len(linkedNames))
		findingList := make([]any, len(findings))
		for i, f := range findings {
			findingList[i] = f
		}
		result := jsonObj{
			{"target", memPath},
			{"total_lines", total},
			{"entry_count", int64(len(entries))},
			{"topic_files_count", int64(len(files))},
			{"linked_files_count", linkedCount},
			{"findings", findingList},
			{"severity_counts", sev},
			{"category_counts", cats},
			{"savings", jsonObj{{"total_tokens", totalSavings}, {"by_category", byCat}}},
			{"truncated", total > mtMRLineLimit},
			{"truncated_lines", max(0, total-mtMRLineLimit)},
			{"rule_inventory", inventory},
		}
		if asJSON {
			return emit(result)
		}

		line("\n" + strings.Repeat("=", 55))
		line("  MEMORY REVIEW")
		line(strings.Repeat("=", 55))
		line("\n  Target: " + memPath)
		status := " (OK)"
		if total > mtMRLineLimit {
			status = " (" + mtItoa(total-mtMRLineLimit) + " over)"
		}
		line("  Lines: " + mtItoa(total) + " / 200 limit" + status)
		line("  Entries: " + mtItoa(int64(len(entries))) + " | Topic files: " + mtItoa(int64(len(files))) +
			" | Linked: " + mtItoa(int64(len(targets))))
		if len(findings) == 0 {
			line("\n  No structural issues found.")
			return 0
		}
		sevCount := func(k string) int64 { n, _ := ptQGet(sev, k, int64(0)).(int64); return n }
		line("\n  Found " + mtItoa(int64(len(findings))) + " issue(s): " + mtItoa(sevCount("medium")) + " warnings, " +
			mtItoa(sevCount("low")) + " notices, " + mtItoa(sevCount("info")) + " info")
		labels := map[string]string{"high": "CRITICAL", "medium": "WARNING", "low": "NOTICE"}
		colors := map[string]string{"high": "\033[31m", "medium": "\033[33m", "low": "\033[36m"}
		for _, s := range []string{"high", "medium", "low"} {
			var list []jsonObj
			for _, f := range findings {
				if mtFStr(f, "severity") == s {
					list = append(list, f)
				}
			}
			if len(list) == 0 {
				continue
			}
			line("\n  [" + labels[s] + "]")
			for _, f := range list {
				line("  " + colors[s] + "  " + mtFStr(f, "detail") + "\033[0m")
				if fix := mtFStr(f, "fix"); fix != "" {
					line("      Fix: " + fix)
				}
			}
		}
		if totalSavings > 0 {
			line("\n  Estimated savings: ~" + mtComma(totalSavings) + " tokens")
			sorted := append(jsonObj(nil), byCat...)
			sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].v.(int64) > sorted[j].v.(int64) })
			for _, kv := range sorted {
				if n := kv.v.(int64); n > 0 {
					line("    " + mtTitle(strings.ReplaceAll(kv.k, "_", " ")) + ": ~" + mtComma(n) + " tokens")
				}
			}
		}
		count := func(cats ...string) int64 {
			var n int64
			for _, f := range findings {
				if containsStr(cats, mtFStr(f, "category")) {
					n++
				}
			}
			return n
		}
		removable := count("inline_content")*4 + count("stale_keyword", "stale_date")*3 + count("task_leakage")*5
		projected := max(0, total-removable)
		orphanCount := count("orphan")
		line("\n  After cleanup (projected):")
		limitNote := ""
		if total > mtMRLineLimit {
			word := "under"
			if projected > mtMRLineLimit {
				word = "still over"
			}
			limitNote = " — " + word + " 200-line limit"
		}
		line("    Lines: ~" + mtItoa(projected) + " (currently " + mtItoa(total) + ")" + limitNote)
		line("    Tokens saved: ~" + mtComma(totalSavings))
		line("    Topic files reachable: " + mtItoa(linkedCount+orphanCount) + " of " + mtItoa(int64(len(files))) +
			" (currently " + mtItoa(linkedCount) + ")")
		if total > mtMRLineLimit && projected <= mtMRLineLimit {
			line("    Truncation: eliminated (0 lines lost)")
		} else if total > mtMRLineLimit {
			line("    Truncation: ~" + mtItoa(projected-mtMRLineLimit) + " lines still over (down from " + mtItoa(total-mtMRLineLimit) + ")")
		}
		line("")
		if apply {
			mtMRApply(findings, line)
		}
		return 0
	})
}

// mtMRApply is _mr_apply_fixes: it only prints the fixes.
func mtMRApply(findings []jsonObj, line func(string)) {
	var actionable []jsonObj
	for _, f := range findings {
		if mtFStr(f, "fix") == "" {
			continue
		}
		switch mtFStr(f, "category") {
		case "broken_link", "stale_keyword", "task_leakage", "inline_content", "truncation", "truncation_links", "orphan":
			actionable = append(actionable, f)
		}
	}
	if len(actionable) == 0 {
		line("  No actionable fixes found.")
		return
	}
	line("\n  " + mtItoa(int64(len(actionable))) + " actionable fix(es):")
	line("  (Copy these into a Claude session to apply, or edit MEMORY.md manually)\n")
	for i, f := range actionable {
		line("  " + mtItoa(int64(i+1)) + ". [" + mtFStr(f, "category") + "] " + mtFStr(f, "detail"))
		line("     Fix: " + mtFStr(f, "fix"))
		if n := mtFInt(f, "savings"); n > 0 {
			line("     Saves: ~" + mtItoa(n) + " tokens")
		}
		line("")
	}
}

// mtMRRealpathAllowed is ntpath._getfinalpathname_nonstrict's
// allowed_winerror (CPython 3.12): resolution stops at these errors, any
// other one raises.
var mtMRRealpathAllowed = map[syscall.Errno]bool{1: true, 2: true, 3: true, 5: true, 21: true, 32: true,
	50: true, 53: true, 65: true, 67: true, 87: true, 123: true, 161: true, 1920: true, 1921: true}

// mtMRFinalPath is nt._getfinalpathname(p): CreateFileW (no access, no
// sharing, backup semantics) then GetFinalPathNameByHandleW (normalized,
// DOS volume name). err is what either call failed with.
func mtMRFinalPath(p string) (string, error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(name, 0, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

// mtMRResolvesRemote reports whether Path(p).resolve() (ntpath.realpath,
// strict=False) returns a network path without raising, for an absolute p
// (a UNC path, or a drive path whose final path is on a share): the longest
// prefix that opens has a \\?\UNC\ final path, or none opens and the walk
// ends on a UNC root. false = not sure: an error realpath raises on, a
// reparse point _readlink_deep may follow, a local result, or a symlink loop
// that resolve()'s closing stat() turns into RuntimeError.
func mtMRResolvesRemote(p string) bool {
	d, r, parts := mtPure(p)
	if d == "" || r == "" {
		return false
	}
	var clean []string // normpath
	for _, part := range parts {
		if part == ".." {
			if len(clean) > 0 {
				clean = clean[:len(clean)-1]
			}
			continue
		}
		clean = append(clean, part)
	}
	remote, probe := false, ""
	for k := len(clean); ; k-- {
		path := mtJoinPure(d, r, clean[:k])
		final, err := mtMRFinalPath(path)
		if err == nil {
			remote, probe = strings.HasPrefix(final, `\\?\UNC\`), final
			break
		}
		var errno syscall.Errno
		if !errors.As(err, &errno) || !mtMRRealpathAllowed[errno] {
			return false
		}
		if st, lerr := os.Lstat(path); lerr == nil && st.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return false
		}
		if k == 0 { // the root: realpath returns it joined with the tail
			remote, probe = strings.HasPrefix(d, `\\`), mtJoinPure(d, r, clean)
			break
		}
	}
	if !remote {
		return false
	}
	if _, err := os.Stat(probe); errors.Is(err, syscall.Errno(1921)) { // ERROR_CANT_RESOLVE_FILENAME
		return false
	}
	return true
}

//go:build windows

package main

// mc_restore_windows.go: cli.py "compact-restore", "continue-last",
// "checkpoint-trigger" and "compact-instructions" run by hand. The engines are
// the hook ports: ssCompactRestore, ssNewSessionPointer and pfPlan.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// mcStdinPayload is _read_stdin_hook_input: {} on a terminal or for blank
// input; ok=false for input this port cannot decode.
func mcStdinPayload() (map[string]any, bool) {
	st, err := os.Stdin.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice != 0 {
		return map[string]any{}, true
	}
	raw := readHookInput(os.Stdin, pcMeasureStdinCap, hookStdinSilence, hookStdinTotal)
	if len(strings.TrimSpace(string(raw.buf))) == 0 {
		return map[string]any{}, true
	}
	in, ok := ptParsePayload(raw.buf)
	return in, ok
}

// mcStrOf is str(v or ""); a truthy non-str goes to Python.
func mcStrOf(v any) string {
	if !pyTruthy(v) {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		ptQFail("payload value that is not a string")
	}
	return s
}

// ---- compact-restore and continue-last ---------------------------------------

func runCompactRestoreCmd(args []string) int {
	in, ok := mcStdinPayload()
	if !ok {
		return dmExitHandoff
	}
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		c.in = in
		newOnly := containsStr(args, "--new-session-only")
		source := mcStrOf(in["source"])
		if source == "" {
			source = mcStrOf(in["hook_event_name"])
		}
		source = strings.ToLower(source)
		isCompact := pyTruthy(in["is_compact"]) || source == "compact" || containsStr(args, "--compact")
		if event := mcStrOf(in["hook_event_name"]); event != "" && event != "SessionStart" {
			return dmExitHandoff // the envelope of another event
		}
		once := newOnly && containsStr(args, "--once-mark")
		if !once && newOnly && containsStr(args, "--once-per-session") {
			return dmExitHandoff // the Cowork UserPromptSubmit copy
		}
		sidV := in["session_id"]
		sid := ssSIDArg(sidV)
		if isCompact || source == "clear" {
			ssClearResumeDedup(c.env, sidV)
		}
		if once {
			c.markRan("compact-restore-new-session", sidV)
		}
		if budget := c.env.intEnv("TOKEN_OPTIMIZER_COMPACT_RESTORE_BUDGET", 8); budget > 0 {
			dl := startPtDeadline(float64(budget), io.Discard)
			defer dl.cancel()
		}
		text := ""
		switch {
		case newOnly:
			text = ssNewSessionPointer(c, sid)
		case isCompact:
			text = ssCompactRestore(c, sid)
		}
		out.WriteString(ssEnvelope([]string{text}))
		mcFlushWarnings(c)
		return 0
	})
}

func mcFlushWarnings(c *ssCtx) {
	if c.err.Len() > 0 {
		_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String())
		c.err.Reset()
	}
}

func runContinueLast([]string) int {
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		out.WriteString(ssNewSessionPointer(c, ""))
		mcFlushWarnings(c)
		return 0
	})
}

// ---- checkpoint-trigger ------------------------------------------------------

// mcMilestoneSafe: names the port can put in a checkpoint file name and sort
// the way Python does.
func mcMilestoneSafe(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	return ssSafeFlagName(s) == s
}

func runCheckpointTriggerCmd(args []string) (code int) {
	quiet := containsStr(args, "--quiet") || containsStr(args, "-q")
	milestone := ""
	for i, a := range args {
		if a == "--milestone" && i+1 < len(args) {
			milestone = args[i+1]
		}
	}
	in, ok := mcStdinPayload()
	if !ok {
		return dmExitHandoff
	}
	if milestone == "" && pyTruthy(in["milestone"]) {
		s, isStr := in["milestone"].(string)
		if !isStr {
			return dmExitHandoff
		}
		milestone = s
	}
	if milestone == "" {
		milestone = "manual"
	}
	sid, exact := pfSessionID(in)
	if !mcMilestoneSafe(milestone) || !exact {
		return dmExitHandoff
	}
	ptPluginRoot = exFindPluginRoot()
	j, ok := pfPlan(pyObj{{"session_id", sid}}, milestone, time.Now())
	if !ok {
		return dmExitHandoff
	}
	if j == nil {
		return 0
	}
	defer func() { _ = recover() }() // past the plan nothing can be handed off
	rdCustomReset()
	if path := j.capture(); path != "" && !quiet {
		_, _ = io.WriteString(ptTextStdout(os.Stdout),
			"[Token Optimizer] Captured "+j.trigger()+" checkpoint: "+path+"\n")
	}
	return 0
}

// ---- compact-instructions ----------------------------------------------------

const (
	mcInstrHead   = "When summarizing this session, pay special attention to:"
	mcInstrTail   = "Always include the specific next step with enough detail to continue without asking."
	mcInstrMarker = "\n\n# Token Optimizer additions:\n"
	mcInstrAgents = "- Agent/team state (task assignments, completion status)"
	mcInstrSkills = "- Skill invocations and their outcomes"
)

var mcInstrBullets = []string{
	"- Architectural decisions and their reasoning",
	mcInstrSkills,
	"- External service interactions and their results",
	"- Modified file paths with line ranges",
	"- Error-fix sequences (what was tried, what failed, what worked)",
	"- Open questions and unresolved TODOs",
	mcInstrAgents,
}

// mcSplitInstructions is _split_compact_instructions: (user part, ours present).
func mcSplitInstructions(text string) (string, bool) {
	if before, _, found := strings.Cut(text, mcInstrMarker); found {
		return pyRstrip(before), true
	}
	lines := strings.Split(pyStrip(text), "\n")
	if len(lines) < 2 || lines[0] != mcInstrHead || lines[len(lines)-1] != mcInstrTail {
		return text, false
	}
	for _, l := range lines[1 : len(lines)-1] {
		if !containsStr(mcInstrBullets, l) {
			return text, false
		}
	}
	return "", true
}

// mcRecentSubagents is bool(_collect_trends_from_db(days=7)["subagents"]).
func mcRecentSubagents(c *ssCtx) bool {
	path := filepath.Join(c.snap, "trends.db")
	db, exists := pyConnectRO(path, 3*time.Second)
	if !exists {
		if _, err := os.Lstat(path); err == nil {
			ptQFail("trends.db this port cannot open")
		}
		return false
	}
	defer db.close()
	cutoff := c.env.localNaive(c.env.now).AddDate(0, 0, -7).Format("2006-01-02")
	sub, err := db.queryRow("SELECT 1 FROM subagent_daily WHERE date >= ? LIMIT 1", cutoff)
	if err != nil {
		ptQFail("trends.db without subagent_daily")
	}
	if sub == nil {
		return false
	}
	row, err := db.queryRow("SELECT 1 FROM session_activity WHERE date >= ? LIMIT 1", cutoff)
	if err != nil || row == nil {
		ptQFail("trends.db window this port cannot judge")
	}
	return true
}

// mcInstructions builds the block. cli.py looks up the components "claude_md"
// and "mcp", which measure_components never returns, so those two bullets of
// the generator are unreachable and only the skills one depends on the setup.
func mcInstructions(c *ssCtx) string {
	m := newSSStructM(c)
	if m == nil {
		ptQFail("current directory unknown")
	}
	var comps pyObj
	if ssStructCatch(func() { comps = m.measure() }) {
		ptQFail("measure_components raised")
	}
	parts := []string{mcInstrHead}
	skills, _ := ptQGet(comps, "skills", nil).(pyObj)
	many := false
	switch n := ptQGet(skills, "count", nil).(type) {
	case int:
		many = n > 5
	case int64:
		many = n > 5
	}
	if many {
		parts = append(parts, mcInstrSkills)
	}
	parts = append(parts,
		"- Modified file paths with line ranges",
		"- Error-fix sequences (what was tried, what failed, what worked)",
		"- Open questions and unresolved TODOs")
	if mcRecentSubagents(c) {
		parts = append(parts, mcInstrAgents)
	}
	return strings.Join(append(parts, mcInstrTail), "\n")
}

func runCompactInstructions(args []string) int {
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		text := mcInstructions(c)
		line := func(s string) { out.WriteString(s + "\n") }
		switch {
		case containsStr(args, "--json"):
			line(pyDumpsIndent(pyObj{
				{"compact_instructions", text},
				{"install_location", "Add to .claude/settings.json under 'compactInstructions' key, or append to project CLAUDE.md"},
			}, true))
		case containsStr(args, "--install"):
			mcInstallInstructions(c, out, text, containsStr(args, "--dry-run"))
		default:
			line("\n  Generated Compact Instructions")
			line("  " + strings.Repeat("=", 40))
			line("")
			line("  " + text)
			line("")
			line("  To activate automatically:")
			line("    " + ssDmnMeasureCLI(c) + " compact-instructions --install")
			line("")
			line("  Or manually add to .claude/settings.json:")
			line(`    {"compactInstructions": "<paste above>"}`)
			line("")
		}
		mcFlushWarnings(c)
		return 0
	})
}

// mcInstallInstructions is the install branch of generate_compact_instructions.
func mcInstallInstructions(c *ssCtx, out *strings.Builder, text string, dry bool) {
	path := ssSettingsPath(c)
	var settings pyObj
	ok := true
	if ptQExists(path) {
		settings, ok = ssSettingsReadForWrite(c)
	} else { // _read_settings_for_write(allow_missing=True)
		ssSettingsState.snapshot = &ssSettingsSnapshot{path: ssResolveLoose(path), base: pyObj{}}
		settings = pyObj{}
	}
	if !ok {
		c.Warn("[Token Optimizer] settings.json is unreadable or malformed; refusing to write compact instructions.\n")
		return
	}
	line := func(s string) { out.WriteString(s + "\n") }
	existingV := ptQGet(settings, "compactInstructions", "")
	existing, isStr := existingV.(string)
	if !isStr && pyTruthy(existingV) {
		ptQFail("compactInstructions that is not a string")
	}
	userPart, ours := mcSplitInstructions(existing)
	value, done := text, "installed to "+path
	switch {
	case existing != "" && ours:
		if dry {
			line("\n  [Dry run] Would update existing compact instructions in " + path)
			line("\n  Compact instructions preview:\n  " + text + "\n")
			return
		}
		if userPart != "" {
			value = userPart + mcInstrMarker + text
		}
		done = "updated in " + path
	case existing != "":
		if dry {
			line("\n  [Dry run] Would append to existing compact instructions in " + path)
			line("\n  Appended:\n  " + text + "\n")
			return
		}
		value = pyRstrip(existing) + mcInstrMarker + text
	case dry:
		line("\n  [Dry run] Would install compact instructions to " + path)
		line("\n  Instructions:\n  " + text + "\n")
		return
	}
	update := existing != "" && ours
	if !ssWriteSettingsUser(c, pyObjSet(ssObjCopy(settings), "compactInstructions", value)) {
		verb := "installed"
		if update {
			verb = "updated"
		}
		c.Warn("[Error] settings.json write was refused; compact instructions were not " + verb + ".\n")
		return
	}
	line("[Token Optimizer] Compact Instructions " + done)
	if !update {
		line("  These guide Claude on WHAT to preserve during compaction.")
	}
}

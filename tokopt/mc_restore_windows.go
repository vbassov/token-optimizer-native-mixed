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
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// mcStdinPayload is _read_stdin_hook_input: {} on a terminal or for blank
// input, invalid JSON or a JSON value that is not an object (mcHookPayload);
// why is set for input json.loads may read differently.
func mcStdinPayload() (map[string]any, string) {
	st, err := os.Stdin.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice != 0 {
		return map[string]any{}, ""
	}
	raw := readHookInput(os.Stdin, pcMeasureStdinCap, hookStdinSilence, hookStdinTotal)
	if len(strings.TrimSpace(string(raw.buf))) == 0 {
		return map[string]any{}, ""
	}
	return mcHookPayload(raw.buf)
}

// mcStrOf is str(v or "") for a str or scalar; a truthy container (whose
// repr this port does not build) hands off.
func mcStrOf(v any) string {
	if !pyx.PyTruthy(v) {
		return ""
	}
	s, ok := pyx.StrScalar(v)
	if !ok {
		pyx.PtQFail("payload value that is a list or object where a string is expected")
	}
	return s
}

// mcEnvelope is _emit_hook_stdout_envelope(text, event): ssEnvelope with the
// firing event as hookEventName ("" = nothing to print).
func mcEnvelope(text, event string) string {
	if pyx.StripSpace(text) == "" {
		return ""
	}
	payload, ok := ssCollapse(text)
	if !ok {
		return ""
	}
	if hso, isObj := pyx.PtQGet(payload, "hookSpecificOutput", nil).(pyx.JsonObj); isObj && event != ssEvent {
		payload = quality.JsonObjSet(payload, "hookSpecificOutput", quality.JsonObjSet(ssObjCopy(hso), "hookEventName", event))
	}
	return pyx.JsonDumps(payload, true, false) + "\n"
}

// ---- compact-restore and continue-last ---------------------------------------

func runCompactRestoreCmd(args []string) int {
	in, why := mcStdinPayload()
	if why != "" {
		return avNoPort(why)
	}
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		c.in = in
		newOnly := containsStr(args, "--new-session-only")
		source := mcStrOf(in["source"])
		if source == "" {
			source = mcStrOf(in["hook_event_name"])
		}
		source = strings.ToLower(source)
		isCompact := pyx.PyTruthy(in["is_compact"]) || source == "compact" || containsStr(args, "--compact")
		event := mcStrOf(in["hook_event_name"])
		if event == "" {
			event = ssEvent
		}
		once := newOnly && containsStr(args, "--once-mark")
		perSession := !once && newOnly && containsStr(args, "--once-per-session")
		sidV := in["session_id"]
		sid := ssSIDArg(sidV)
		budget := quality.IntEnv(c.env, "TOKEN_OPTIMIZER_COMPACT_RESTORE_BUDGET", 8)
		if !(isCompact || source == "clear" || once || perSession) {
			return mcRestoreText(c, out, newOnly, isCompact, sid, event, budget)
		}
		// Past the first write (marker removal or claim) nothing hands off:
		// what this port cannot judge prints nothing, as a hook budget exit does.
		return mcAfterWrite(func() int {
			if isCompact || source == "clear" {
				ssClearResumeDedup(c.env, sidV)
			}
			if once {
				markRan(c, "compact-restore-new-session", sidV)
			} else if perSession {
				// The UserPromptSubmit copy: _ran_once_this_session claims the
				// marker, or the session already ran it and nothing is printed.
				var ops []quality.PtQMarkerOp
				if quality.RanOnce(c.env, "compact-restore-new-session", sid, &ops) {
					return 0
				}
				for _, op := range ops {
					op.Run()
				}
			}
			return mcRestoreText(c, out, newOnly, isCompact, sid, event, budget)
		})
	})
}

// mcRestoreText runs compact_restore under its budget and prints the envelope.
func mcRestoreText(c *ssCtx, out *strings.Builder, newOnly, isCompact bool, sid, event string, budget int64) int {
	if budget > 0 {
		dl := startPtDeadline(float64(budget), io.Discard)
		defer cancel(dl)
	}
	text := ""
	switch {
	case newOnly:
		text = ssNewSessionPointer(c, sid)
	case isCompact:
		text = ssCompactRestore(c, sid)
	}
	out.WriteString(mcEnvelope(text, event))
	mcFlushWarnings(c)
	return 0
}

// mcAfterWrite runs fn, whose first step writes: a hand-off inside it becomes
// exit 0 with nothing printed by fn.
func mcAfterWrite(fn func() int) int { return platform.SkipOr(0, fn) }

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

// runCheckpointTriggerCmd is checkpoint_trigger(milestone, quiet). Any str is
// a milestone: compact_capture's _sanitize_trigger turns a trigger it does not
// accept into "auto" for the file name, while the cache and the printed line
// keep "milestone-<name>"; Go's byte order sorts UTF-8 names in Python's code
// point order.
func runCheckpointTriggerCmd(args []string) (code int) {
	quiet := containsStr(args, "--quiet") || containsStr(args, "-q")
	milestone := ""
	for i, a := range args {
		if a == "--milestone" && i+1 < len(args) {
			milestone = args[i+1]
		}
	}
	if strings.ContainsRune(milestone, utf8.RuneError) {
		return avNoPort("a --milestone with characters Windows hands over as U+FFFD (lone surrogates)")
	}
	in, why := mcStdinPayload()
	if why != "" {
		return avNoPort(why)
	}
	if milestone == "" && pyx.PyTruthy(in["milestone"]) {
		s, isStr := in["milestone"].(string)
		if !isStr {
			return avNoPort("a payload milestone that is not a string")
		}
		milestone = s
	}
	if milestone == "" {
		milestone = "manual"
	}
	sid, exact := pfSessionID(in)
	if !exact {
		return avNoPort("a payload session_id that is not a string")
	}
	j, ok := pfPlan(pyx.JsonObj{{K: "session_id", V: sid}}, milestone, time.Now())
	if !ok {
		return avNoPort(platform.PtHandOffReason("a checkpoint this port cannot plan"))
	}
	if j == nil {
		return 0
	}
	defer func() { _ = recover() }() // past the plan nothing can be handed off
	redact.RdCustomReset()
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
		return stripSpaceRight(before), true
	}
	lines := strings.Split(pyx.StripSpace(text), "\n")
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

// mcRecentSubagents is bool(trends and trends.get("subagents")) for
// _collect_trends_from_db(days=7) inside generate_compact_instructions'
// `except Exception: pass`. trends.db is brought to the current schema first
// (_init_trends_db, as Python does); a failure anywhere is False. The trends
// dict exists when the window has a session_activity row or the activity
// coverage is incomplete, and "subagents" is truthy when subagent_daily has a
// row in the window. The read-path upkeep Python runs before its queries is
// not repeated here.
func mcRecentSubagents(c *ssCtx) bool {
	path := filepath.Join(c.snap, "trends.db")
	if !quality.PtQExists(path) || !store.TrendsReadyOr(c.env, "trends.db that _init_trends_db cannot ready natively", store.TrendsAnyErr) {
		return false
	}
	db, ok := platform.SqlConnectRO(path, 3*time.Second)
	if !ok {
		return false
	}
	defer db.Close()
	cutoff := quality.LocalNaive(c.env, c.env.Now).AddDate(0, 0, -7).Format("2006-01-02")
	sub, err := db.QueryRow("SELECT 1 FROM subagent_daily WHERE date >= ? LIMIT 1", cutoff)
	if err != nil || sub == nil {
		return false
	}
	row, err := db.QueryRow("SELECT 1 FROM session_activity WHERE date >= ? LIMIT 1", cutoff)
	if err != nil {
		return false
	}
	if row != nil {
		return true
	}
	cov, err := dbcore.SsStructActivityCoverage(db)
	if err != nil {
		return false
	}
	complete, _ := pyx.JsonObjGet(cov, "complete")
	return complete != true
}

// mcInstructions builds the block. cli.py looks up the components "claude_md"
// and "mcp", which measure_components never returns, so those two bullets of
// the generator are unreachable and only the skills one depends on the setup.
func mcInstructions(c *ssCtx) string {
	m := newSSStructM(c)
	if m == nil {
		mcFail("the current directory does not resolve")
	}
	var comps pyx.JsonObj
	if ssStructCatch(func() { comps = m.measure() }) {
		mcFail("measuring the setup failed")
	}
	parts := []string{mcInstrHead}
	skills, _ := pyx.PtQGet(comps, "skills", nil).(pyx.JsonObj)
	many := false
	switch n := pyx.PtQGet(skills, "count", nil).(type) {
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
		asJSON, install := containsStr(args, "--json"), containsStr(args, "--install")
		// The install branch reads settings.json after the trends query in
		// Python; reading it first (no side effects) settles what this port
		// cannot judge before the query's schema migration may write.
		var st mcInstallSettings
		if install && !asJSON {
			st = mcReadInstallSettings(c)
		}
		text := mcInstructions(c)
		line := func(s string) { out.WriteString(s + "\n") }
		switch {
		case asJSON:
			line(quality.JsonDumpsIndent(pyx.JsonObj{
				{K: "compact_instructions", V: text},
				{K: "install_location", V: "Add to .claude/settings.json under 'compactInstructions' key, or append to project CLAUDE.md"},
			}, true))
		case install:
			mcInstallInstructions(c, out, st, text, containsStr(args, "--dry-run"))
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

// mcInstallSettings is what the install branch read from settings.json.
type mcInstallSettings struct {
	settings pyx.JsonObj
	ok       bool
	existing string // compactInstructions ("" also for a falsy non-str)
}

// mcReadInstallSettings is _read_settings_for_write(allow_missing=True) and
// settings.get("compactInstructions", ""). A truthy value that is not a str
// makes Python crash on existing.rstrip(): a clear error here.
func mcReadInstallSettings(c *ssCtx) mcInstallSettings {
	path := ssSettingsPath(c)
	st := mcInstallSettings{ok: true}
	if quality.PtQExists(path) {
		st.settings, st.ok = ssSettingsReadForWrite(c)
	} else {
		c.settings.snapshot = &ssSettingsSnapshot{path: ssResolveLoose(path), base: pyx.JsonObj{}}
		st.settings = pyx.JsonObj{}
	}
	if !st.ok {
		return st
	}
	existingV := pyx.PtQGet(st.settings, "compactInstructions", "")
	existing, isStr := existingV.(string)
	if !isStr && pyx.PyTruthy(existingV) {
		mcFail("compactInstructions in settings.json is not a string; fix or remove it first")
	}
	st.existing = existing
	return st
}

// mcReadInstallSettingsAfterWrite is mcReadInstallSettings past a settings
// write: what this port cannot judge reads as an unreadable file (the
// instructions are then not written), never a hand-off.
func mcReadInstallSettingsAfterWrite(c *ssCtx) mcInstallSettings {
	return platform.SkipOr(mcInstallSettings{}, func() mcInstallSettings { return mcReadInstallSettings(c) })
}

// mcInstallInstructions is the install branch of generate_compact_instructions.
func mcInstallInstructions(c *ssCtx, out *strings.Builder, st mcInstallSettings, text string, dry bool) {
	path := ssSettingsPath(c)
	if !st.ok {
		c.Warn("[Token Optimizer] settings.json is unreadable or malformed; refusing to write compact instructions.\n")
		return
	}
	settings, existing := st.settings, st.existing
	line := func(s string) { out.WriteString(s + "\n") }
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
		value = stripSpaceRight(existing) + mcInstrMarker + text
	case dry:
		line("\n  [Dry run] Would install compact instructions to " + path)
		line("\n  Instructions:\n  " + text + "\n")
		return
	}
	update := existing != "" && ours
	if !ssWriteSettingsUser(c, quality.JsonObjSet(ssObjCopy(settings), "compactInstructions", value)) {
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

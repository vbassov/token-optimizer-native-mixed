//go:build windows

package main

// mc_quality_windows.go: `quality [session-id|current] [--json]`
// (quality_analyzer). The parse and the score are the PostToolUse quality port.
// Remote hosts, which label the runtime differently, are refused by
// quality.PtQualityEnvLive.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// mcTranscripts is CLAUDE_DIR/projects/*/<match>; a listing error fails as
// Python's traceback does.
func mcTranscripts(e *platform.Env, visit func(dir string)) {
	base := filepath.Join(e.ClaudeDir, "projects")
	if !quality.PtQExists(base) {
		return
	}
	dirs, err := os.ReadDir(base)
	if err != nil {
		ledger.McFail("the projects directory does not list: " + err.Error()) // iterdir() raises
	}
	for _, d := range dirs {
		dir := filepath.Join(base, d.Name())
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			visit(dir)
		}
	}
}

// mcQualityTranscript is _find_session_jsonl_by_id or, for "" and "current",
// _find_current_session_jsonl. "" = None.
func mcQualityTranscript(e *platform.Env, sid string) string {
	best := ""
	if sid != "" && sid != "current" {
		safe := pyx.PtSanitizeSessionID(sid)
		if safe == "unknown" {
			return ""
		}
		mcTranscripts(e, func(dir string) {
			if p := filepath.Join(dir, safe+".jsonl"); best == "" && quality.PtQExists(p) {
				best = p
			}
		})
		return best
	}
	var newest time.Time
	mcTranscripts(e, func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return // glob() skips a directory it cannot list
		}
		for _, en := range entries {
			if !strings.HasSuffix(strings.ToLower(en.Name()), ".jsonl") {
				continue
			}
			p := filepath.Join(dir, en.Name())
			st, err := os.Stat(p)
			if err != nil {
				ledger.McFail("a transcript does not stat: " + err.Error()) // max(key=stat) raises
			}
			if best == "" || st.ModTime().After(newest) {
				best, newest = p, st.ModTime()
			}
		}
	})
	return best
}

// mcKey is d[key]; a missing key or a non-dict fails as Python's KeyError or
// TypeError traceback does (a hand-edited quality cache).
func mcKey(d any, key string) any {
	o, ok := d.(pyx.JsonObj)
	if !ok {
		ledger.McFail("a quality cache value that is not a dict (looking up " + key + ")")
	}
	v, ok := pyx.JsonObjGet(o, key)
	if !ok {
		ledger.McFail("a quality cache entry without " + key)
	}
	return v
}

// mcCount is an int formatted with :3d (a float raises ValueError).
func mcCount(d any, key string) int64 {
	n := pyx.PtQMustNum(mcKey(d, key))
	if n.IsF {
		ledger.McFail("a quality cache count that is a float (" + key + ")")
	}
	return n.I
}

func runQuality(args []string) int {
	sid := ""
	for _, a := range args {
		if a != "--json" {
			sid = a
			break
		}
	}
	asJSON := settings.ContainsStr(args, "--json")
	return mcRun(func(e *platform.Env, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		unmeasurable := func(msg string, reason string) int {
			if !asJSON {
				line("[Token Optimizer] " + msg)
				return 0
			}
			obj := pyx.JsonObj{{K: "error", V: msg}}
			if reason != "" {
				obj = append(obj, pyx.JsonKV{K: "reason", V: reason})
			}
			line(pyx.JsonDumps(obj, true, false))
			return 0
		}
		file := mcQualityTranscript(e, sid)
		if file == "" {
			return unmeasurable("No session logs found. Run a Claude Code session first.", "")
		}
		result := quality.PtQReadQualityCache(quality.CachePathFor(e, file))
		version, _ := pyx.PtQNumOf(pyx.PtQGet(result, "score_version", nil))
		name, _ := pyx.PtQGet(result, "session_file", nil).(string)
		if version.Float() != float64(quality.PtQualityScoreVersion) || name != quality.PtQPathName(file) {
			qd, reason := quality.ParseJSONLForQualityRaw(e, file, nil)
			if qd == nil {
				return unmeasurable("Session log is unmeasurable.", reason)
			}
			result = quality.ComputeQualityScoreRaw(e, qd, "")
			result = quality.JsonObjSet(result, "session_file", quality.PtQPathName(file))
			result = quality.JsonObjSet(result, "total_messages", int64(len(qd.Messages)))
			result = quality.JsonObjSet(result, "decisions_found", int64(len(qd.Decisions)))
		}
		var kept pyx.JsonObj
		for _, kv := range result {
			if kv.K != "_quality_checkpoint" {
				kept = append(kept, kv)
			}
		}
		result = quality.JsonObjSet(kept, "runtime", "claude")
		result = quality.JsonObjSet(result, "runtime_label", "Claude Code")
		if asJSON {
			line(quality.JsonDumpsIndent(result, true))
			return 0
		}
		mcQualityReport(result, line)
		return 0
	})
}

func mcQualityReport(result pyx.JsonObj, line func(string)) {
	if v, ok := pyx.PtQGet(result, "measured", nil).(bool); ok && !v {
		line("\n  Context Quality: ~" + checkpoint.UpsFmtAny(mcKey(result, "score")) + " (unmeasured)\n")
		return
	}
	scoreV := mcKey(result, "score")
	score := pyx.PtQMustNum(scoreV).Float()
	bd := mcKey(result, "breakdown")
	bdo, _ := bd.(pyx.JsonObj)
	band := "Critical"
	switch {
	case score >= 85:
		band = "Excellent"
	case score >= 70:
		band = "Good"
	case score >= 50:
		band = "Degraded"
	}
	cfd, _ := pyx.PtQGet(bdo, "context_fill_degradation", pyx.JsonObj{}).(pyx.JsonObj)
	grade := pyx.PtQGet(result, "grade", nil)
	if grade == nil {
		grade = quality.PtScoreToGrade(pyx.PtQMustNum(pyx.RoundN(pyx.PtQMustNum(scoreV), 0).Value()).I)
	}
	comma := func(d any, key string) string { return dbDetectCommaN(pyx.PtQMustNum(mcKey(d, key))) }

	line("\n  Context Quality Report")
	line("  " + strings.Repeat("=", 40))
	line("  Content quality:     " + checkpoint.UpsFmtAny(grade) + " (" + checkpoint.UpsFmtAny(scoreV) + "/100) (" + band + ")")
	if fill := pyx.PtQGet(cfd, "band", ""); pyx.PtQTruthy(fill) {
		line(fmt.Sprintf("  Degradation band:    %s (%.0f%% fill, ~%s/100 MRCR)", checkpoint.UpsFmtAny(fill),
			pyx.PtQMustNum(pyx.PtQGet(cfd, "fill_pct", int64(0))).Float(),
			checkpoint.UpsFmtAny(pyx.PtQGet(cfd, "quality_estimate", int64(0)))))
	}
	if drag := pyx.PtQGet(result, "top_drag", nil); pyx.PtQTruthy(drag) {
		line("  Biggest drag:        " + checkpoint.UpsFmtAny(mcKey(drag, "label")) + " (-" + checkpoint.UpsFmtAny(mcKey(drag, "points")) + " pts)")
	}
	decisions := mcKey(result, "decisions_found")
	line("  Messages analyzed:   " + checkpoint.UpsFmtAny(mcKey(result, "total_messages")))
	line("  Decisions captured:  " + checkpoint.UpsFmtAny(decisions))
	line("")

	var issues []string
	wasted := func(key, format string) int64 {
		d := mcKey(bd, key)
		n := mcCount(d, "count")
		if n > 0 {
			issues = append(issues, fmt.Sprintf(format, n, comma(d, "estimated_waste_tokens")))
		}
		return n
	}
	wasted("stale_reads", "  %3d stale file reads    (%s tokens est.)  files edited since reading")
	bloated := wasted("bloated_results", "  %3d bloated results     (%s tokens est.)  tool outputs never referenced again")
	wasted("duplicates", "  %3d duplicate reminders (%s tokens est.)  repeated system-reminder injections")
	compactions := mcCount(mcKey(bd, "compactions"), "count")
	if compactions > 0 {
		issues = append(issues, fmt.Sprintf("  %3d compaction(s)  %s", compactions,
			checkpoint.UpsFmtAny(mcKey(mcKey(bd, "compaction_recovery"), "detail"))))
	}
	if len(issues) > 0 {
		line("  Issues found:")
		for _, s := range issues {
			line(s)
		}
		line("")
	}

	dd, ae := mcKey(bd, "decision_density"), mcKey(bd, "agent_efficiency")
	line("  Signal-to-noise:")
	line("    Decision density:  " + checkpoint.UpsFmtAny(mcKey(dd, "ratio")) + " (" + checkpoint.UpsFmtAny(mcKey(dd, "detail")) + ")")
	line("    Agent efficiency:  " + checkpoint.UpsFmtAny(mcKey(ae, "detail")))
	line("")

	waste := pyx.PtQMustNum(mcKey(bd, "total_estimated_waste_tokens"))
	if waste.Float() > 0 {
		line("  Recommendation:")
		line("    /compact would free ~" + dbDetectCommaN(waste) + " tokens of low-value content")
		if score < 70 {
			line("    Consider /clear with checkpoint if quality below 50")
		}
		if pyx.PtQMustNum(decisions).Float() > 0 {
			line("    Smart Compact checkpoint would preserve " + checkpoint.UpsFmtAny(decisions) + " decision(s)")
		}
	} else if score >= 85 {
		line("  Session is clean. No action needed.")
	}

	if compactions > 0 {
		line("  Cache impact:")
		line(fmt.Sprintf("    %d compaction(s) triggered full cache rebuilds this session.", compactions))
		line("    Each rebuild re-bills all context at full input price (not cached 10% rate).")
		if bloated > 0 {
			line(fmt.Sprintf("    %d bloated tool results detected. For API users: Anthropic's", bloated))
			line("    Context Editing API (clear_tool_uses) can evict stale results WITHOUT")
			line("    triggering compaction, preserving your cache prefix.")
		}
		line("    To reduce compactions: keep context lean, use Smart Compaction to")
		line("    preserve state when compaction does fire.")
	}

	if compactions > 0 || (waste.Float() > 5000 && score < 80) {
		line("")
		line("  When to compact (timing matters for cache preservation):")
		line("    After research/exploration, before execution  -- bulky context, plan is the output")
		line("    After debugging, before next feature           -- debug traces pollute unrelated work")
		line("    After a failed approach, before retrying        -- clear dead-end reasoning")
		line("    After completing a milestone (commit/merge)     -- natural checkpoint, fresh start")
		line("    NOT mid-implementation                          -- losing file paths and partial state is costly")
		line("    NOT mid-debugging                               -- losing hypothesis state forces re-investigation")
		line("    NOT during multi-step operations                -- breaks continuity across related steps")
	}
	line("")
}

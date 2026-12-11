package main

// pf_run.go: the pre-fanout checkpoint (hooks.json PreToolUse on `Agent|Task`:
// `run.py skills/token-optimizer/scripts/measure.py checkpoint-trigger
// --milestone pre-fanout --quiet`, continuity.checkpoint_trigger) in Go.
//
// The hook is async and prints nothing (--quiet). Before the host fans work out
// to subagents it takes one milestone checkpoint of the session:
//
//	transcript   the payload's session_id looked up under <claude home>/projects,
//	             else the newest *.jsonl of all projects (_current_jsonl_for_hook)
//	guards       none when the per-session quality cache is inside its cooldown
//	             (90 s) or already lists "pre-fanout" in milestones_captured
//	capture      continuity.compact_capture(trigger="milestone-pre-fanout") with
//	             the cache's model-window fill and score (the engine of the
//	             quality tick, pt_quality_capture.go)
//	cache        milestones_captured / milestone_history and the last_checkpoint_*
//	             fields written back to quality-cache-<session>.json
//
// The common calls change nothing (an unknown transcript, a cooldown, a
// milestone taken earlier); those return without writing. Whatever the plan
// cannot judge (a cache in a shape Python would crash on, ...) skips the call
// before anything is written; the reason goes to fanout-handoffs-<day>.log.

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	pfScriptRel = "skills/token-optimizer/scripts/measure.py"
	pfStdinCap  = 65536 // measure._read_stdin_hook_input(max_bytes=65536)
	pfBudget    = 2.0   // hook_runtime.BUDGET_PRETOOL_MEASURE
	pfMilestone = "pre-fanout"
)

func pfEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == pfScriptRel &&
		slices.Equal(scriptArgs, []string{"checkpoint-trigger", "--milestone", pfMilestone, "--quiet"})
}

// runFanout is the pre-fanout checkpoint hook.
func runFanout(plan hookPlan, _ []string) int {
	now := time.Now()
	in := rgNativeStdin(pfStdinCap)
	if in == nil {
		return rgSkip("fanout", "no_stdin", now)
	}
	platform.PtWhy = ""
	if !in.eof {
		return rgSkip("fanout", "stdin", now)
	}
	if pfNativeTo(pfPayload(in.buf), now) {
		hookTrace("fanout-native")
		return 0
	}
	return rgSkip("fanout", platform.PtHandOffReason("plan"), now)
}

// pfPayload: Python reads 64 KiB of stdin, so a longer payload is cut, does
// not parse and counts as {}.
func pfPayload(buf []byte) []byte {
	if len(buf) > pfStdinCap {
		return []byte("{}")
	}
	return buf
}

// pfNativeTo runs one payload; false = hand off (nothing was written).
func pfNativeTo(data []byte, now time.Time) bool {
	var j *pfJob
	if !rgSafe(func() bool {
		var ok bool
		j, ok = pfPlan(data, pfMilestone, now)
		return ok
	}) {
		return false
	}
	if j != nil {
		func() {
			defer func() { _ = recover() }() // past the plan nothing can be handed off any more
			j.run()
		}()
	}
	return true
}

// pfJob is a decided capture; a nil job is a call that changes nothing.
type pfJob struct {
	milestone   string
	e           *platform.Env
	args        ptQCaptureArgs
	cachePath   string
	result      pyx.JsonObj // the quality cache as read
	captured    []string
	history     []any
	fill, score any // the values _record_checkpoint_metadata rounds
}

func (j *pfJob) trigger() string { return "milestone-" + j.milestone }

// pfPlan is checkpoint_trigger up to the capture, in a dry run of it. payload
// is the hook's bytes, or the already decoded object of the command line.
func pfPlan(payload any, milestone string, now time.Time) (j *pfJob, ok bool) {
	if err := platform.CatchSkip(func() { j, ok = pfPlanRaw(payload, milestone, now) }); err != nil {
		platform.PtHandOff("capture_" + ptQWhyCode(platform.SkipWhy(err)))
		return nil, false
	}
	return j, ok
}

func pfPlanRaw(payload any, milestone string, now time.Time) (j *pfJob, ok bool) {
	var in map[string]any
	parsed := true
	switch p := payload.(type) {
	case []byte:
		in, parsed = platform.PtParsePayload(p)
	case pyx.JsonObj:
		in = map[string]any{}
		for _, kv := range p {
			in[kv.K] = kv.V
		}
	}
	if !parsed {
		platform.PtHandOff("payload")
		return nil, false
	}
	hookSID, exact := pfSessionID(in)
	if !exact {
		platform.PtHandOff("payload")
		return nil, false
	}
	e, live := ptQualityEnvLive(now)
	if !live {
		platform.PtHandOff("capture_env")
		return nil, false
	}
	file, found := pfPayloadTranscript(e, in, hookSID)
	if !found {
		file, found = pfCurrentTranscript(e, hookSID)
	}
	if !found {
		return nil, true // checkpoint_trigger returns None
	}
	stem := ptQStemOf(file)
	sidSrc := hookSID
	if sidSrc == "" {
		sidSrc = stem
	}
	sid := pyx.PtSanitizeSessionID(sidSrc)
	cachePath := cachePathFor(e, file)
	result := ptQReadQualityCache(cachePath)
	if cooldownRemaining(e, result, now) > 0 {
		return nil, true
	}
	capV := pyx.PtQGet(result, "milestones_captured", []any{})
	capList, isList := capV.([]any)
	if !isList {
		pyx.PtQFail("milestones_captured that is not a list")
	}
	for _, c := range capList {
		if s, isStr := c.(string); isStr && s == milestone {
			return nil, true // one capture per milestone
		}
	}
	onDisk := result
	if len(result) == 0 { // no cache: checkpoint_trigger starts from {"score": None, "fill_pct": None}
		result = pyx.JsonObj{{K: "score", V: nil}, {K: "fill_pct", V: nil}}
	}
	captured := make([]string, 0, len(capList)+1)
	for _, c := range capList {
		s, isStr := c.(string)
		if !isStr || !pyx.PtQASCII(s) { // sorted(set(...)) of mixed types raises; non-ASCII order is Python's code points
			pyx.PtQFail("milestones_captured entry that is not an ASCII string")
		}
		captured = append(captured, s)
	}
	history, isList := pyx.PtQGet(result, "milestone_history", []any{}).([]any)
	if !isList {
		pyx.PtQFail("milestone_history that is not a list")
	}
	j = &pfJob{milestone: milestone, e: e, cachePath: cachePath, result: result, captured: captured, history: history,
		fill: pyx.PtQGet(result, "fill_pct", nil), score: pyx.PtQGet(result, "score", nil)}
	// round(x, 1) of a non-number raises in _record_checkpoint_metadata, after the capture
	for _, v := range []any{j.fill, j.score} {
		if v != nil {
			pyx.RoundN(pyx.PtQMustNum(v), 1)
		}
	}
	j.args = ptQCaptureArgs{transcript: file, sessionID: sid, trigger: j.trigger(),
		fillPct: pfModelFill(result), qualityScore: j.score, cache: onDisk, parseCold: true}
	if compactCapture(e, j.args, true) == "" {
		return nil, true // compact_capture returned None: nothing is recorded
	}
	var once sync.Once
	e.RedactStatus = func() { once.Do(func() { redact.WriteRedactStatus(time.Now()) }) }
	return j, true
}

// pfSessionID is hook_input.get("session_id", "") for the lookup: exact=false
// for a truthy value that is not a str.
func pfSessionID(in map[string]any) (string, bool) {
	switch x := in["session_id"].(type) {
	case nil:
		return "", true
	case string:
		return x, true
	case bool:
		return "", !x
	}
	return "", false
}

// pfModelFill is _model_window_fill(result).
func pfModelFill(result pyx.JsonObj) any {
	if pyx.PtQTruthy(pyx.PtQGet(result, "compact_window_reduced", nil)) {
		if v := pyx.PtQGet(result, "model_fill_pct", nil); v != nil {
			if _, num := pyx.PtQNumOf(v); num {
				return v
			}
		}
	}
	return pyx.PtQGet(result, "fill_pct", nil)
}

// run is the hook entry's rest of checkpoint_trigger, under its budget.
func (j *pfJob) run() {
	redact.RdCustomReset()
	if secs, on := pfBudgetSeconds(); on {
		dl := startPtDeadline(secs, io.Discard) // the entry budget is silent (message=b"")
		defer cancel(dl)
	}
	j.capture()
}

// capture takes the checkpoint, then updates the cache; "" when none was taken.
func (j *pfJob) capture() string {
	e := j.e
	cp := compactCapture(e, j.args, false)
	if cp == "" {
		return ""
	}
	result := ptQDeepCopy(j.result).(pyx.JsonObj)
	names := append(slices.Clone(j.captured), j.milestone)
	slices.Sort(names)
	names = slices.Compact(names)
	list := make([]any, len(names))
	for i, n := range names {
		list[i] = n
	}
	result = jsonObjSet(result, "milestones_captured", list)
	hist := append(slices.Clone(j.history), pyx.JsonObj{{K: "trigger", V: j.trigger()}, {K: "timestamp", V: ptQUTCISO(time.Now())}})
	if len(hist) > 10 {
		hist = hist[len(hist)-10:]
	}
	result = jsonObjSet(result, "milestone_history", hist)
	// _record_checkpoint_metadata
	result = jsonObjSet(result, "last_checkpoint_epoch", time.Now().Unix())
	result = jsonObjSet(result, "last_checkpoint_trigger", j.trigger())
	result = jsonObjSet(result, "last_checkpoint_path", cp)
	if j.fill != nil {
		result = jsonObjSet(result, "last_checkpoint_fill_pct", pyx.RoundN(pyx.PtQMustNum(j.fill), 1).Value())
	}
	if j.score != nil {
		result = jsonObjSet(result, "last_checkpoint_quality_score", pyx.RoundN(pyx.PtQMustNum(j.score), 1).Value())
	}
	ptQWriteQualityCache(e.CacheDir, j.cachePath, throttleMarkerFor(e, j.cachePath), result)
	return cp
}

// pfBudgetSeconds is hook_runtime.resolve_entry_budget for this entry:
// TOKEN_OPTIMIZER_HOOK_BUDGET_MS replaces 2 s, and 0 or less turns it off.
func pfBudgetSeconds() (float64, bool) {
	raw := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_HOOK_BUDGET_MS"))
	if raw == "" {
		return pfBudget, true
	}
	ms, ok := platform.PyParseIntStr(raw)
	if !ok {
		return pfBudget, true
	}
	if ms <= 0 {
		return 0, false
	}
	return float64(ms) / 1000, true
}

// pfPayloadTranscript is the hook payload's transcript_path when it is the
// session's transcript as pfCurrentTranscript would find it by id: an existing
// <projects>/<dir>/<session id>.jsonl. It spares listing every project folder
// (audit E9: the hooks grew with the number of projects). Anything else is
// found=false and the search runs as before.
func pfPayloadTranscript(e *platform.Env, in map[string]any, hookSID string) (string, bool) {
	tp, isStr := in["transcript_path"].(string)
	safe := pyx.PtSanitizeSessionID(hookSID)
	if !isStr || tp == "" || hookSID == "" || safe == "unknown" || !filepath.IsAbs(tp) {
		return "", false
	}
	if !strings.EqualFold(filepath.Base(tp), safe+".jsonl") ||
		!platform.SamePath(filepath.Dir(filepath.Dir(tp)), filepath.Join(e.ClaudeDir, "projects")) {
		return "", false
	}
	if st, err := os.Stat(tp); err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	return filepath.Join(e.ClaudeDir, "projects", filepath.Base(filepath.Dir(tp)), safe+".jsonl"), true
}

// pfCurrentTranscript is _current_jsonl_for_hook(session_id): the session's
// transcript by id, else the newest one of all projects. found=false is None.
func pfCurrentTranscript(e *platform.Env, hookSID string) (string, bool) {
	projects := filepath.Join(e.ClaudeDir, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		pyx.PtQFail("projects directory that cannot be listed")
	}
	var dirs []string
	for _, en := range entries {
		if st, err := os.Stat(filepath.Join(projects, en.Name())); err == nil && st.IsDir() {
			dirs = append(dirs, en.Name())
		}
	}
	if safe := pyx.PtSanitizeSessionID(hookSID); hookSID != "" && safe != "unknown" {
		var hit string
		var hitAt time.Time
		for _, d := range dirs {
			cand := filepath.Join(projects, d, safe+".jsonl")
			// Several projects can hold the id: the newest copy is the session's.
			if st, err := os.Stat(cand); err == nil && (hit == "" || st.ModTime().After(hitAt)) {
				hit, hitAt = cand, st.ModTime()
			}
		}
		if hit != "" {
			return hit, true
		}
	}
	var best string
	var bestAt float64 // st_mtime: max() keeps the first of two equal floats
	for _, d := range dirs {
		files, err := os.ReadDir(filepath.Join(projects, d))
		if err != nil {
			pyx.PtQFail("project directory that cannot be listed")
		}
		for _, f := range files {
			name := f.Name()
			if len(name) < 6 || !strings.EqualFold(name[len(name)-6:], ".jsonl") || !pyx.PtQASCII(name[len(name)-6:]) {
				continue // glob("*.jsonl"): case-insensitive on Windows
			}
			p := filepath.Join(projects, d, name)
			st, err := os.Stat(p)
			if err != nil {
				pyx.PtQFail("transcript that cannot be stat'ed")
			}
			at := float64(st.ModTime().Unix()) + float64(st.ModTime().Nanosecond())*1e-9
			if best == "" || at > bestAt {
				best, bestAt = p, at
			}
		}
	}
	return best, best != ""
}

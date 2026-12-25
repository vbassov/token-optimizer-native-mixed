package quality

// pt_quality_capture.go: continuity.compact_capture for the PostToolUse tick:
// the progressive, quality and
// milestone checkpoints a due quality tick can take. Hook-supplied transcript
// path only (the _trusted_transcript branch belongs to other callers).
//
// CompactCapture runs in two modes over the same code: dry builds every
// string it would write (so anything this port cannot judge hands the tick to
// Python before a single write happens) and exec does the writes, the git
// spawn, the cleanups and the event.

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ptQTriggerAllowedRe = pyx.LazyPy(`^[a-z0-9][a-z0-9-]{0,31}$`, 0)

type PtQCaptureArgs struct {
	Transcript   string
	SessionID    string // "" is None
	Trigger      string
	cwd          string   // "" is None
	FillPct      any      // nil is None
	QualityScore any      // nil is None
	Cache        pyx.Dict // dry: the quality cache file as it would be on disk
	ParseCold    bool     // a cold quality cache is scored from the transcript (pf_cold.go) instead of handing off
	// resolveMissing: a transcript path that does not exist yet resolves like Path.resolve()
	// and takes the placeholder checkpoint (Stop, st_capture.go) instead of handing off.
	ResolveMissing bool
	// Confined: what ConfineTranscriptPathOpt(Transcript, ResolveMissing) gave the
	// plan just before its dry run ("" = not known). Only the dry run uses it
	// (it follows at once); the live run confines the path again, so a link
	// swapped in between plan and run is still refused.
	Confined string
	// Git: the same prefetch in the dry and the live run starts the git query
	// when the dry run finishes (pt_quality_git_windows.go). nil = the live run
	// asks git when it gets there.
	Git      *PtQGitPrefetch
	inferred string // transcript == "": the transcript InferredCaptureArgs found ("" = none)
}

// InferredCaptureArgs is compact_capture without a transcript path: the
// session's own transcript by id, else the newest one (_current_jsonl_for_hook).
// With neither, the placeholder checkpoint is written.
func InferredCaptureArgs(e *platform.Env, sid, trigger string) PtQCaptureArgs {
	a := PtQCaptureArgs{SessionID: sid, Trigger: trigger, ParseCold: true}
	if found, has := PfCurrentTranscript(e, sid); has && PtQExists(found) {
		a.inferred, a.Cache = found, PtQReadQualityCache(CachePathFor(e, found))
	}
	return a
}

// ptQSanitizeTrigger is _sanitize_trigger(trigger) for a str.
func ptQSanitizeTrigger(trigger string) string {
	if pyx.ReMatch(ptQTriggerAllowedRe(), trigger) == nil {
		return "auto"
	}
	return trigger
}

// ConfineTranscriptPathOpt is _confine_transcript_path(path): the resolved
// path, or ok=false for None. missingOK resolves a path that does not exist yet
// the way Path.resolve() does (ptQResolveMissing, st_capture.go) instead of
// handing the call off.
func ConfineTranscriptPathOpt(e *platform.Env, p string, missingOK bool) (string, bool) {
	p, ok := platform.ExpandUser(p)
	if !ok {
		return "", false // expanduser() raises: _confine_transcript_path gives None
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		pyx.Fail("transcript path that does not resolve")
	}
	if li, err := os.Lstat(abs); err == nil && li.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if !platform.HookResolveSoftErr(err) {
			return "", false // OSError in resolve(): None
		}
		if !missingOK {
			pyx.Fail("transcript path that does not exist yet")
		}
		if resolved, ok = ptQResolveMissing(abs); !ok {
			return "", false
		}
	}
	root, err := platform.HookResolveNonStrict(filepath.Join(e.ClaudeDir, "projects"))
	if err != nil {
		pyx.Fail("projects directory that does not resolve") // an OSError Python does not catch
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return resolved, true
}

// PtQRedactDeep is credential_patterns.redact_credentials_deep(value): every
// string redacted once per call, dict keys included, containers rebuilt.
// ok=false: the redactor refused a string, and the caller stores nothing.
func PtQRedactDeep(v any) (any, bool) {
	memo := map[string]string{}
	refused := false
	red := func(s string) string {
		if r, ok := memo[s]; ok {
			return r
		}
		r, ok := ptQRedactIngest(s)
		refused = refused || !ok
		memo[s] = r
		return r
	}
	var walk func(x any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case string:
			return red(t)
		case pyx.Dict:
			out := make(pyx.Dict, 0, len(t))
			for _, kv := range t { // two keys that redact alike merge, as in Python
				out = JsonObjSet(out, red(kv.K), walk(kv.V))
			}
			return out
		case []any:
			out := make([]any, len(t))
			for i, it := range t {
				out[i] = walk(it)
			}
			return out
		case []string:
			out := make([]any, len(t))
			for i, it := range t {
				out[i] = red(it)
			}
			return out
		case pyx.Num:
			return t.Value()
		}
		return x
	}
	out := walk(v)
	if refused {
		return nil, false
	}
	return out, true
}

// ptQJSONVal normalises a value for json output (pyx.Num -> int/float).
func ptQJSONVal(v any) any {
	if n, ok := v.(pyx.Num); ok {
		return n.Value()
	}
	return v
}

func ptQFmt1f(n pyx.Num) string {
	f := n.Float()
	if f != f || f-f != 0 {
		pyx.Fail("format of a non-finite float")
	}
	return strconv.FormatFloat(f, 'f', 1, 64)
}

// SnapshotDir is measure.SNAPSHOT_DIR (the directory of TRENDS_DB).
func SnapshotDir(e *platform.Env) string {
	db, ok := e.TrendsDB()
	if !ok {
		pyx.Fail("snapshot dir does not resolve")
	}
	return filepath.Dir(db)
}

// readArchiveManifest is the manifest.jsonl read of compact_capture.
func readArchiveManifest(e *platform.Env, sid string) []pyx.Dict {
	dir := filepath.Join(SnapshotDir(e), "tool-archive", sid)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil
	}
	path := filepath.Join(dir, "manifest.jsonl")
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil // OSError: archive_entries = []
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	if !utf8.Valid(data) {
		pyx.Fail("archive manifest that is not UTF-8 (UnicodeDecodeError is not caught)")
	}
	var entries []pyx.Dict
	for _, line := range PtQUniversalLines(data) {
		s := pyx.StripSpace(string(line))
		if s == "" {
			continue
		}
		v, err := pyx.Loads(s)
		if err != nil {
			if err == pyx.ErrPyJSONUnsure {
				pyx.Fail("manifest JSON this port cannot judge")
			}
			continue
		}
		if d, ok := v.(pyx.Dict); ok {
			entries = append(entries, d)
		}
	}
	return entries
}

// CompactCapture is continuity.compact_capture(transcript_path=..., session_id=...,
// trigger=..., cwd=..., fill_pct=..., quality_score=...): the checkpoint path,
// or "" for None.
func CompactCapture(e *platform.Env, a PtQCaptureArgs, dry bool) string {
	trigger := ptQSanitizeTrigger(a.Trigger)
	dir := CheckpointDir(e)
	if !dry {
		_ = os.MkdirAll(dir, 0o777)
	}
	now := e.Now
	if !dry {
		now = time.Now()
	}
	// datetime.now().astimezone() as the C runtime sees TZ
	ln := now.In(time.FixedZone("", int(platform.MtEnvLocalNaive(e, now.Truncate(time.Second)).Unix()-now.Unix())))
	ts := ln.Format("2006-01-02T15:04:05-0700")
	tsFile := ln.Format("20060102-150405") + "-u" + PtQRandHex(8)

	filePath := a.inferred // an inferred transcript is not confined
	if a.Transcript != "" {
		if dry && a.Confined != "" {
			filePath = a.Confined
		} else {
			var ok bool
			if filePath, ok = ConfineTranscriptPathOpt(e, a.Transcript, a.ResolveMissing); !ok {
				return ""
			}
		}
	}
	triggerSuffix := ""
	if trigger != "" && trigger != "auto" {
		triggerSuffix = "-" + trigger
	}
	fmtFill := func(fill any) string {
		if fill == nil {
			return ""
		}
		return " | Fill: " + PtQFmt0f(pyx.MustNum(fill)) + "%"
	}
	fmtQuality := func(q any) string {
		if q == nil {
			return ""
		}
		return " | Quality: " + ptQFmt1f(pyx.MustNum(q))
	}

	if !PtQExists(filePath) {
		sid := pyx.SanitizeSessionID(a.SessionID)
		cpPath := filepath.Join(dir, sid+"-"+tsFile+triggerSuffix+".md")
		content := "# Session State Checkpoint\nGenerated: " + ts + " | Trigger: " + trigger +
			fmtFill(a.FillPct) + fmtQuality(a.QualityScore) + " | Note: No transcript data available\n"
		if dry {
			return cpPath
		}
		if !writeCheckpointAtomic(e, cpPath, content) {
			return ""
		}
		trig := trigger
		if trig == "" {
			trig = "auto"
		}
		appendCheckpointEvent(e, false, sid, trig, cpPath, a.FillPct, a.QualityScore, true, false)
		return cpPath
	}

	if !e.SkipRedactGuard && (redact.CustomInPlay() || !redact.StatusSure()) {
		pyx.Fail("custom redaction or an unwritable redaction status: " + redact.StatusWhy())
	}
	if !dry && e.RedactStatus != nil {
		e.RedactStatus()
	}
	sidSrc := a.SessionID
	if sidSrc == "" {
		sidSrc = PtQStemOf(filePath)
	}
	prev := previousSidecar(dir, pyx.SanitizeSessionID(sidSrc))
	state, ok := extractSessionState(e, filePath, prev)
	if !ok || len(state) == 0 {
		return ""
	}
	prevTask, _ := pyx.DictGetOr(prev, "task_state", nil).(pyx.Dict)
	task, _ := PtQOr(pyx.DictGetOr(state, "task_state", nil), pyx.Dict{}).(pyx.Dict)
	task = JsonObjSet(task, "user_constraints", ptQListOrEmpty(ptQMergeConstraints(
		pyx.DictGetOr(task, "user_constraints", nil), pyx.DictGetOr(prevTask, "user_constraints", nil))))
	if !pyx.PtQTruthy(pyx.DictGetOr(task, "current_direction", nil)) {
		task = JsonObjSet(task, "current_direction", PtQOr(pyx.DictGetOr(prevTask, "current_direction", nil), []any{}))
	}
	state = JsonObjSet(state, "task_state", task)
	rs, ok := PtQRedactDeep(state)
	if !ok {
		return "" // fail closed: no checkpoint
	}
	state = rs.(pyx.Dict)

	sid := pyx.SanitizeSessionID(sidSrc)

	// quality summary
	var qs pyx.Dict
	qualityMeasured := true
	fillPct, qualityScore := a.FillPct, a.QualityScore
	var cached pyx.Dict
	if dry {
		cached = a.Cache
	} else {
		cached = PtQReadQualityCache(CachePathFor(e, filePath))
	}
	if len(cached) == 0 || pyx.DictGetOr(cached, "score", nil) == nil {
		if !a.ParseCold {
			pyx.Fail("cold quality cache: compact_capture would parse the transcript")
		}
		cached = coldQualitySummary(e, filePath)
	}
	qs = cached
	if qualityScore == nil {
		qualityScore = pyx.DictGetOr(qs, "score", nil)
	}
	failed := false // an AttributeError inside Python's try block
	if fillPct == nil {
		var cfd pyx.Dict
		if v, has := pyx.DictGet(qs, "breakdown"); has {
			b, isObj := v.(pyx.Dict)
			if !isObj {
				failed = true
			} else if c, has := pyx.DictGet(b, "context_fill_degradation"); has {
				if cfd, isObj = c.(pyx.Dict); !isObj {
					failed = true
				}
			}
		}
		if !failed {
			fillPct = pyx.DictGetOr(cfd, "fill_pct", nil)
		}
	}
	if !failed {
		qualityMeasured = pyx.DictGetOr(qs, "measured", nil) != false
	} else {
		qs = nil // an AttributeError in Python's try block
	}
	if len(qs) > 0 {
		rq, ok := PtQRedactDeep(qs)
		if !ok {
			return ""
		}
		qs = rq.(pyx.Dict)
	}

	var gitBranch, gitSHA *string
	if !dry {
		if a.Git != nil {
			gitBranch, gitSHA = a.Git.wait(a.cwd)
		} else {
			gitBranch, gitSHA = ptQGitState(a.cwd)
		}
	}
	gitLine := ""
	if gitBranch != nil || gitSHA != nil {
		b, s := "?", "?"
		if gitBranch != nil {
			b = *gitBranch
		}
		if gitSHA != nil {
			s = *gitSHA
		}
		gitLine = " | Git: " + b + "@" + s
	}

	entries := readArchiveManifest(e, sid)
	var pointers []any
	last := entries
	if len(last) > 10 {
		last = last[len(last)-10:]
	}
	for _, en := range last {
		pointers = append(pointers, pyx.Str(pyx.DictGetOr(en, "tool_name", "?"))+":"+pyx.Str(pyx.DictGetOr(en, "tool_use_id", "?")))
	}
	rp, ok := PtQRedactDeep(pointers)
	if !ok {
		return ""
	}
	pointers = ptQListOrEmpty(rp.([]any))
	if ts2, ok := pyx.DictGetOr(state, "task_state", nil).(pyx.Dict); ok {
		state = JsonObjSet(state, "task_state", JsonObjSet(ts2, "archive_pointers", pointers))
	}

	sections := ptQCheckpointSections(state, qs, entries)
	budget := IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_RENDER_BUDGET", 12000)
	body := ptQRenderCheckpointSections(sections, budget)
	lines := []string{"# Session State Checkpoint",
		"Generated: " + ts + " | Trigger: " + trigger + fmtFill(fillPct) + fmtQuality(qualityScore) + gitLine, ""}
	if body != "" {
		lines = append(lines, body)
	}
	for i := range lines {
		lines[i] = PtQStripANSI(lines[i])
	}
	content := strings.Join(lines, "\n") + "\n"
	cpPath := filepath.Join(dir, sid+"-"+tsFile+triggerSuffix+".md")

	currentStep, _ := pyx.DictGetOr(state, "current_step", nil).(pyx.Dict)
	lastUser := ptQNeedStr(pyx.DictGetOr(currentStep, "last_user", ""), "last_user")
	lastAssistant := ptQNeedStr(pyx.DictGetOr(currentStep, "last_assistant", ""), "last_assistant")
	pairsOf := func(key string, k1, k2 string) []any {
		var out []any
		for _, it := range ptQOrList(pyx.DictGetOr(state, key, nil)) {
			p, ok := it.([]any)
			if !ok || len(p) != 2 {
				pyx.Fail(key + " entry that is not a pair")
			}
			out = append(out, pyx.Dict{{K: k1, V: p[0]}, {K: k2, V: p[1]}})
		}
		return ptQListOrEmpty(out)
	}
	var modified []any
	for _, it := range ptQOrList(pyx.DictGetOr(state, "active_files", nil)) {
		p, ok := it.([]any)
		if !ok || len(p) != 3 {
			pyx.Fail("active_files entry that is not a triple")
		}
		modified = append(modified, pyx.Dict{{K: "path", V: p[0]}, {K: "action", V: p[1]}, {K: "range", V: p[2]}})
	}
	var activeTask, continuation any
	if lastUser != "" {
		activeTask = lastUser
	}
	if lastAssistant != "" {
		continuation = pyx.RuneHead(lastAssistant, 500)
	}
	var qsAny any
	if qs != nil {
		qsAny = qs
	}
	sidecar := pyx.Dict{
		{K: "version", V: int64(2)},
		{K: "generated", V: ts},
		{K: "trigger", V: trigger},
		{K: "fill_pct", V: ptQJSONVal(fillPct)},
		{K: "quality_score", V: ptQJSONVal(qualityScore)},
		{K: "quality", V: qsAny},
		{K: "session_id", V: sid},
		{K: "git", V: pyx.Dict{{K: "branch", V: ptQOptStr(gitBranch)}, {K: "sha", V: ptQOptStr(gitSHA)}}},
		{K: "active_task", V: activeTask},
		{K: "active_plan", V: pyx.DictGetOr(state, "active_plan", nil)},
		{K: "todos", V: pairsOf("todos", "content", "status")},
		{K: "modified_files", V: ptQListOrEmpty(modified)},
		{K: "recent_reads", V: ptQListOrEmpty(ptQOrList(pyx.DictGetOr(state, "recent_reads", nil)))},
		{K: "decisions", V: pyx.DictGetOr(state, "decisions", []any{})},
		{K: "open_questions", V: pyx.DictGetOr(state, "open_questions", []any{})},
		{K: "error_context", V: pairsOf("error_context", "error", "fix")},
		{K: "agent_state", V: pairsOf("agent_state", "type", "desc")},
		{K: "continuation", V: continuation},
		{K: "task_state", V: pyx.DictGetOr(state, "task_state", nil)},
	}
	if launch := pyx.DictGetOr(state, "project_cwd", nil); pyx.PtQTruthy(launch) {
		sidecar = append(sidecar, pyx.DictItem{K: "project_cwd", V: launch})
	}
	if history := pyx.DictGetOr(state, "history", nil); history != nil {
		sidecar = append(sidecar, pyx.DictItem{K: "history", V: history})
	}
	sidecarJSON := JsonDumpsIndent(sidecar, true)

	if dry {
		cleanupCheckpoints(e, true)
		CleanupQualityCache(e, true)
		RotateCheckpointEvents(e, true)
		if a.Git != nil {
			a.Git.start(a.cwd) // the live run will ask git at the same point
		}
		return cpPath
	}
	if !writeCheckpointAtomic(e, cpPath, content) {
		return ""
	}
	_ = writeCheckpointAtomic(e, strings.TrimSuffix(cpPath, filepath.Ext(cpPath))+".json", sidecarJSON)
	cleanupCheckpoints(e, false)
	CleanupQualityCache(e, false)
	RotateCheckpointEvents(e, false)
	var evScore any
	if qualityMeasured {
		evScore = qualityScore
	}
	trig := trigger
	if trig == "" {
		trig = "auto"
	}
	appendCheckpointEvent(e, false, sid, trig, cpPath, fillPct, evScore, false, !qualityMeasured)
	return cpPath
}

func ptQOptStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

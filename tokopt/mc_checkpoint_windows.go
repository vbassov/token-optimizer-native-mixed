//go:build windows

package main

// mc_checkpoint_windows.go: the checkpoint commands that skills and the desktop
// mod run by hand (cli.py "compact-capture", "resume-lean",
// "list-checkpoints"). The engines are the hook ports: quality.CompactCapture,
// upsBuildLean and quality.ListCheckpoints. Each command prints only at the end; what
// the port cannot judge exits 75 with nothing printed.

import (
	"encoding/json"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// mcBroken is the panic value of mcFail: input Python itself would crash on
// (a traceback). After the cut-over a clear message and exit 1 replace it.
type mcBroken struct{ why string }

// mcFail ends an mcRun command with "[Token Optimizer] error: why" on stderr
// and exit 1, nothing on stdout.
func mcFail(why string) { panic(mcBroken{why}) }

// mcPanicWhy is the hand-off reason of a recovered panic.
func mcPanicWhy(r any) string {
	switch v := r.(type) {
	case pyx.PtQUnsure:
		return v.Why
	case store.ColHandoff:
		return v.Why
	case mcBroken:
		return v.why
	case dbcore.DkModExc:
		return "a Python " + v.Class + " this port does not word"
	case dbcore.SsStructRaise:
		return "a Python exception (" + v.What + ") this port does not word"
	case store.ColDBError:
		return "a trends.db error (" + v.Err.Error() + ")"
	case error:
		return "an internal error (" + v.Error() + ")"
	}
	if pyx.AvWhy != "" {
		return pyx.AvWhy
	}
	return "an internal error"
}

// mcEnvWhy names why quality.PtQualityEnvLive refused this process.
func mcEnvWhy() string {
	if !platform.PtLocalHost() {
		return avWhyRemoteHost
	}
	return "a Claude home that does not resolve"
}

// mcRun runs fn with a live environment and flushes its output.
func mcRun(fn func(e *platform.Env, out *strings.Builder) int) (code int) {
	var out strings.Builder
	defer func() {
		if r := recover(); r != nil {
			switch b := r.(type) {
			case pyx.PtQUnsure:
				code = avNoPort(b.Why)
			case mcBroken:
				_, _ = io.WriteString(os.Stderr, "[Token Optimizer] error: "+b.why+"\n")
				code = 1
			default:
				panic(r)
			}
			return
		}
		if out.Len() > 0 {
			_, _ = io.WriteString(ptTextStdout(os.Stdout), out.String())
		}
	}()
	e, ok := quality.PtQualityEnvLive(time.Now())
	if !ok {
		return avNoPort(mcEnvWhy())
	}
	return fn(e, &out)
}

// ---- compact-capture ---------------------------------------------------------

// mcCaptureBudget is _compact_capture_budget_seconds(args).
func mcCaptureBudget(args []string) float64 {
	for i, a := range args {
		if a != "--budget-seconds" {
			continue
		}
		if i+1 < len(args) {
			v, err := strconv.ParseFloat(strings.TrimSpace(args[i+1]), 64)
			if err == nil && v > 0 {
				return min(v, 60)
			}
		}
		break
	}
	return pcCaptureBudgetS
}

func runCompactCaptureCmd(args []string) (code int) {
	trigger := "auto"
	for i, a := range args {
		if a == "--trigger" && i+1 < len(args) {
			trigger = args[i+1]
		}
	}
	in := map[string]any{}
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice == 0 {
		raw := readHookInput(os.Stdin, pcMeasureStdinCap, hookStdinSilence, hookStdinTotal)
		v, why := mcHookPayload(raw.buf)
		if why != "" {
			return avNoPort(why)
		}
		in = v
	}
	return mcRun(func(e *platform.Env, out *strings.Builder) int {
		j := mcPlanCapture(e, in, trigger)
		if j == nil {
			return avNoPort(platform.PtHandOffReason("a hook payload this port cannot judge"))
		}
		path := mcCapture(j, mcCaptureBudget(args))
		if path != "" && !containsStr(args, "--quiet") {
			out.WriteString("[Token Optimizer] Checkpoint saved: " + path + "\n")
		}
		return 0
	})
}

// mcHookPayload is hook_io.read_stdin_hook_input's parse of raw: the bytes
// decoded with errors="replace", invalid JSON read as {}, a JSON value that is
// not an object read as {} after the stderr warning. why is set for a
// document json.loads may read differently (deep nesting, lone surrogates).
func mcHookPayload(raw []byte) (map[string]any, string) {
	if v, ok := platform.PtParsePayload(raw); ok {
		return v, ""
	}
	v, err := pyx.JsonLoads(pyx.CmDecodeUTF8Replace(raw))
	switch {
	case err == pyx.ErrPyJSONUnsure:
		return nil, "a hook payload json.loads may read differently"
	case err != nil:
		return map[string]any{}, ""
	}
	obj, isObj := v.(pyx.JsonObj)
	if !isObj {
		_, _ = io.WriteString(os.Stderr, "[hook_io] stdin JSON is "+mcPyTypeName(v)+
			", not a dict; treating as empty (hook will no-op)\n")
		return map[string]any{}, ""
	}
	// Only the identity fields are read; containers keep their truth value.
	in := map[string]any{}
	for _, kv := range obj {
		switch t := kv.V.(type) {
		case pyx.JsonObj:
			if len(t) == 0 {
				in[kv.K] = map[string]any{}
			} else {
				in[kv.K] = []any{t}
			}
		default:
			in[kv.K] = t
		}
	}
	return in, ""
}

// mcPyTypeName is type(v).__name__ for a json.loads value.
func mcPyTypeName(v any) string {
	switch t := v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case float64:
		return "float"
	case json.Number:
		if strings.ContainsAny(string(t), ".eE") {
			return "float"
		}
		return "int"
	case []any:
		return "list"
	case pyx.JsonObj:
		return "dict"
	}
	return "object"
}

// mcPlanCapture is pcPlanCapture for cli.py's compact-capture: a transcript
// path that does not exist yet resolves as Path.resolve() does and takes the
// placeholder checkpoint; with no transcript path the session's own transcript
// is inferred, and with none at all the placeholder is written too.
func mcPlanCapture(e *platform.Env, in map[string]any, trigger string) *pcCaptureJob {
	transcript, ok1 := pcCaptureText(in, "transcript_path")
	sid, ok2 := pcCaptureText(in, "session_id")
	if !ok1 || !ok2 {
		platform.PtHandOff("a transcript_path or session_id that is not a str")
		return nil
	}
	var once sync.Once
	e.RedactStatus = func() { once.Do(func() { redact.WriteRedactStatus(time.Now()) }) }
	j := &pcCaptureJob{e: e}
	if transcript == "" {
		j.args = quality.InferredCaptureArgs(e, sid, trigger)
	} else {
		file, inside := quality.ConfineTranscriptPathOpt(e, transcript, true)
		if !inside {
			j.noticeGuard()
			j.outside = true
			return j
		}
		var cache pyx.JsonObj
		if quality.PtQExists(file) {
			cache = quality.PtQReadQualityCache(quality.CachePathFor(e, file))
		}
		j.args = quality.PtQCaptureArgs{Transcript: transcript, SessionID: sid, Trigger: trigger, Cache: cache,
			ParseCold: true, ResolveMissing: true}
	}
	if quality.CompactCapture(e, j.args, true) == "" {
		j.noticeGuard()
	}
	return j
}

// mcCapture is pcCaptureJob.run keeping the checkpoint path. Past the plan
// nothing is handed off: cli.py swallows every error and exits 0.
func mcCapture(j *pcCaptureJob, budget float64) (path string) {
	defer func() { _ = recover() }()
	redact.RdCustomReset()
	var once sync.Once
	status := j.e.RedactStatus
	if status != nil {
		j.e.RedactStatus = func() { once.Do(status) }
	}
	dl := startPtDeadline(budget, io.Discard)
	defer cancel(dl)
	if j.outside {
		_ = os.MkdirAll(quality.CheckpointDir(j.e), 0o777) // compact_capture makes it before confining
	} else {
		path = quality.CompactCapture(j.e, j.args, false)
	}
	if path == "" && j.e.RedactStatus != nil {
		j.e.RedactStatus()
	}
	return path
}

// ---- list-checkpoints --------------------------------------------------------

func mcPadRight(s string, width int) string {
	if n := width - pyx.RuneLen(s); n > 0 {
		return s + strings.Repeat(" ", n)
	}
	return s
}

func runListCheckpoints(args []string) int {
	return mcRun(func(e *platform.Env, out *strings.Builder) int {
		cps := quality.ListCheckpoints(e)
		if len(cps) == 0 {
			out.WriteString("[Token Optimizer] No checkpoints found.\n")
			return 0
		}
		out.WriteString("\n  Session Checkpoints (" + strconv.Itoa(len(cps)) + " found)\n")
		out.WriteString("  " + strings.Repeat("=", 40) + "\n")
		now := quality.LocalNaive(e, time.Now())
		for _, cp := range cps[:min(20, len(cps))] {
			s := now.Sub(cp.Created).Seconds()
			age := strconv.Itoa(int(s/3600)) + "h ago"
			if s < 3600 {
				age = strconv.Itoa(int(s/60)) + "m ago"
			}
			out.WriteString("    " + mcPadRight(cp.Filename, 50) + " " + age + "\n")
		}
		out.WriteString("\n")
		return 0
	})
}

// ---- checkpoint-stats --------------------------------------------------------

type mcEvent struct {
	ts  time.Time
	obj pyx.JsonObj
}

// mcCheckpointEvents reads the telemetry log, dropping what Python drops.
// Where Python would crash (bytes that are not UTF-8, a line that is JSON but
// not an object, a timestamp without a UTC offset, which cannot be compared
// with the aware cutoff) the line is skipped instead; a line json.loads may
// read differently (deep nesting, huge numbers) is skipped too: the log is
// written by this tool and never holds one.
func mcCheckpointEvents(path string) []mcEvent {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var events []mcEvent
	for _, line := range strings.Split(ssDmnUniversalNewlines(pyx.CmDecodeUTF8Replace(raw)), "\n") {
		if line = pyx.StripSpace(line); line == "" {
			continue
		}
		v, err := pyx.JsonLoads(line)
		if err != nil {
			continue
		}
		obj, isObj := v.(pyx.JsonObj)
		if !isObj {
			continue
		}
		s, isStr := pyx.PtQGet(obj, "timestamp", nil).(string)
		if !isStr {
			continue
		}
		ts, ok := mcParseAwareISO(strings.ReplaceAll(s, "Z", "+00:00"))
		if !ok {
			continue
		}
		events = append(events, mcEvent{ts, obj})
	}
	return events
}

// mcParseAwareISO is datetime.fromisoformat(s) for the aware spellings:
// "YYYY-MM-DD(T| )HH:MM[:SS[.f]]+HH:MM[:SS]". ok=false for anything else
// (a ValueError, or a naive value).
func mcParseAwareISO(s string) (time.Time, bool) {
	if len(s) > 10 && s[10] == ' ' {
		s = s[:10] + "T" + s[11:]
	}
	for _, layout := range []string{"2006-01-02T15:04:05.999999999-07:00", "2006-01-02T15:04-07:00",
		"2006-01-02T15:04:05.999999999-07:00:00", "2006-01-02T15:04-07:00:00"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func runCheckpointStats(args []string) int {
	days := 7
	asJSON := containsStr(args, "--json")
	for i := 0; i < len(args); i++ {
		if args[i] == "--days" && i+1 < len(args) {
			if n, err := strconv.Atoi(pyx.StripSpace(args[i+1])); err == nil {
				days = max(1, min(365, n))
			}
			i++
		}
	}
	return mcRun(func(e *platform.Env, out *strings.Builder) int {
		events := mcCheckpointEvents(quality.CheckpointEventLog(e))
		cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		total, placeholders, unmeasured, recent := 0, 0, 0, 0
		byTrigger := map[string]int{}
		var window []mcEvent
		for _, ev := range events {
			placeholder := pyx.PtQTruthy(pyx.PtQGet(ev.obj, "placeholder", nil))
			if !placeholder {
				total++
			}
			if ev.ts.Before(cutoff) {
				continue
			}
			window = append(window, ev)
			if placeholder {
				placeholders++
				continue
			}
			recent++
			trigger, isStr := pyx.PtQGet(ev.obj, "trigger", "unknown").(string)
			if !isStr {
				mcFail("checkpoint event log entry whose trigger is not a string")
			}
			byTrigger[trigger]++
			if pyx.PtQTruthy(pyx.PtQGet(ev.obj, "quality_unmeasured", nil)) {
				unmeasured++
			}
		}
		var last any
		var lastObj pyx.JsonObj
		if len(window) > 0 {
			sort.SliceStable(window, func(i, j int) bool { return window[i].ts.After(window[j].ts) })
			for _, k := range []string{"timestamp", "session_id", "trigger", "fill_pct", "quality_score"} {
				lastObj = append(lastObj, pyx.JsonKV{K: k, V: pyx.PtQGet(window[0].obj, k, nil)})
			}
			last = lastObj
		}
		triggers := make([]string, 0, len(byTrigger))
		for t := range byTrigger {
			triggers = append(triggers, t)
		}
		sort.Strings(triggers)
		raw, _ := e.Getenv("TOKEN_OPTIMIZER_CHECKPOINT_TELEMETRY")
		enabled := containsStr([]string{"1", "true", "yes", "on"}, strings.ToLower(raw))
		if asJSON {
			counts := pyx.JsonObj{}
			for _, t := range triggers {
				counts = append(counts, pyx.JsonKV{K: t, V: int64(byTrigger[t])})
			}
			out.WriteString(quality.JsonDumpsIndent(pyx.JsonObj{
				{K: "enabled", V: enabled},
				{K: "event_log", V: quality.CheckpointEventLog(e)},
				{K: "days", V: int64(days)},
				{K: "total_events", V: int64(total)},
				{K: "recent_events", V: int64(recent)},
				{K: "placeholder_events", V: int64(placeholders)},
				{K: "unmeasured_quality_events", V: int64(unmeasured)},
				{K: "by_trigger", V: counts},
				{K: "last_event", V: last},
			}, true) + "\n")
			return 0
		}
		line := func(s string) { out.WriteString(s + "\n") }
		line("\n  Checkpoint Telemetry (" + strconv.Itoa(days) + "d)")
		line("  " + strings.Repeat("=", 40))
		yes := "no"
		if enabled {
			yes = "yes"
		}
		line("  Enabled:       " + yes)
		line("  Event log:     " + quality.CheckpointEventLog(e))
		line("  Total events:  " + strconv.Itoa(total))
		line("  Recent events: " + strconv.Itoa(recent))
		if placeholders > 0 {
			line("  Placeholder captures (no transcript data, unrestorable): " + strconv.Itoa(placeholders))
		}
		if unmeasured > 0 {
			line("  Unmeasured-quality captures (no quality score recorded): " + strconv.Itoa(unmeasured))
		}
		if len(triggers) > 0 {
			line("  By trigger:")
			for _, t := range triggers {
				line("    " + mcPadRight(t, 28) + " " + strconv.Itoa(byTrigger[t]))
			}
		}
		if len(lastObj) > 0 {
			line("  Last event:")
			line("    " + upsFmtAny(pyx.PtQGet(lastObj, "timestamp", nil)) + "  " + upsFmtAny(pyx.PtQGet(lastObj, "trigger", nil)) +
				"  session=" + upsFmtAny(pyx.PtQGet(lastObj, "session_id", nil)))
		}
		return 0
	})
}

// ---- resume-lean -------------------------------------------------------------

type mcCandidate struct {
	sid, topic string
	date       any
	ageMin     int64
	hasCP      bool
	obj        pyx.JsonObj
}

var mcCheckpointSIDRe = pyx.LazyRe(`^([0-9a-fA-F-]{8,})-\d{8}-\d{6}-`)

// mcCandidateRows is the session_log query of resume_lean_candidates; nil
// (Python's rows = []) when the database does not open or the query fails.
func mcCandidateRows(path string, days, limit int) [][]any {
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
	if !ok {
		return nil
	}
	defer db.Close()
	rows, err := db.Query(
		"SELECT session_uuid, date, project, topic, slug, "+
			"       message_count, output_tokens, quality_grade, collected_at "+
			"FROM session_log "+
			"WHERE session_uuid IS NOT NULL AND session_uuid != '' "+
			"  AND COALESCE(NULLIF(last_activity_day, ''), NULLIF(date, '')) "+
			"      >= date('now', ?) "+
			"ORDER BY COALESCE(NULLIF(last_activity_day, ''), NULLIF(date, '')) DESC, "+
			"         COALESCE(collected_at, '') DESC, id DESC "+
			"LIMIT ?", "-"+strconv.Itoa(days)+" days", int64(limit*3))
	if err != nil {
		return nil
	}
	return rows
}

// mcCandidates is resume_lean_candidates(limit=20, days=days).
func mcCandidates(e *platform.Env, days int) []mcCandidate {
	const limit = 20
	var rows [][]any
	path, ok := e.TrendsDB()
	if !ok {
		pyx.PtQFail("snapshot dir this port cannot resolve")
	}
	// _init_trends_db() first (an old schema is migrated); any failure there or
	// in the query is Python's `except (sqlite3.Error, OSError, ValueError)`:
	// no rows.
	if quality.PtQExists(path) {
		ready, raised, class := store.TrendsInitClass(e)
		if !ready && (raised == store.TrendsUnsure || raised == store.TrendsOtherErr && class != "ValueError") {
			pyx.PtQFail("trends.db that _init_trends_db cannot ready natively")
		}
		if ready {
			rows = mcCandidateRows(path, days, limit)
		}
	}
	bySID := map[string][]quality.PtQCheckpoint{}
	for _, cp := range quality.ListCheckpoints(e) {
		if m := mcCheckpointSIDRe().FindStringSubmatch(cp.Filename); m != nil {
			bySID[m[1]] = append(bySID[m[1]], cp)
		}
	}
	text := func(v any) string {
		if !pyx.PtQTruthy(v) {
			return ""
		}
		s, isStr := v.(string)
		if !isStr {
			pyx.PtQFail("session_log text column that is not a str")
		}
		return s
	}
	or := func(v, def any) any {
		if !pyx.PtQTruthy(v) {
			return def
		}
		if _, isBytes := v.([]byte); isBytes {
			pyx.PtQFail("session_log column holding a blob")
		}
		return v
	}
	now := quality.LocalNaive(e, time.Now())
	seen := map[string]bool{}
	var out []mcCandidate
	for _, r := range rows {
		sid := text(r[0])
		if sid == "" || seen[sid] {
			continue
		}
		seen[sid] = true
		var cp *quality.PtQCheckpoint
		for _, c := range bySID[sid] {
			if quality.CheckpointRestorable(e, c.Path) {
				cc := c
				cp = &cc
				break
			}
		}
		topic := r[3]
		if !pyx.PtQTruthy(topic) {
			topic = r[4]
		}
		t := pyx.StripSpace(text(topic))
		if (t == "" || t == "-") && cp != nil {
			v := pyx.PtQGet(quality.ReadCheckpointSidecar(e, cp.Path), "active_task", nil)
			t = ""
			if pyx.PtQTruthy(v) {
				t = pyx.StripSpace(upsPyStr(v))
			}
		}
		t = pyx.RuneHead(strings.Join(pyx.SplitSpace(t), " "), 90)
		c := mcCandidate{sid: sid, topic: t, date: or(r[1], ""), hasCP: cp != nil}
		var cpPath, age any
		if cp != nil {
			c.ageMin = int64(now.Sub(cp.Created).Seconds() / 60)
			cpPath, age = cp.Path, c.ageMin
		}
		c.obj = pyx.JsonObj{
			{K: "session_id", V: sid},
			{K: "date", V: c.date},
			{K: "project", V: strings.ReplaceAll(strings.TrimLeft(text(r[2]), "-"), "-", "/")},
			{K: "topic", V: t},
			{K: "message_count", V: or(r[5], int64(0))},
			{K: "output_tokens", V: or(r[6], int64(0))},
			{K: "quality_grade", V: or(r[7], "")},
			{K: "has_checkpoint", V: c.hasCP},
			{K: "checkpoint_path", V: cpPath},
			{K: "checkpoint_age_min", V: age},
		}
		out = append(out, c)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func mcIsDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

func runResumeLean(args []string) int {
	asJSON := containsStr(args, "--json")
	target, days := "", 30
	hasTarget := false
	for i, a := range args {
		if !hasTarget && !strings.HasPrefix(a, "-") {
			target, hasTarget = a, true
		}
		if a == "--days" && i+1 < len(args) {
			if n, err := strconv.Atoi(pyx.StripSpace(args[i+1])); err == nil {
				days = n
			}
		}
	}
	return mcRun(func(e *platform.Env, out *strings.Builder) int {
		fail := func(jsonMsg, text string) int {
			if asJSON {
				out.WriteString(pyx.JsonDumps(pyx.JsonObj{{K: "error", V: jsonMsg}}, true, false) + "\n")
			} else {
				out.WriteString(text + "\n")
			}
			return 1
		}
		d := strconv.Itoa(days)
		if !hasTarget {
			cands := mcCandidates(e, days)
			if asJSON {
				list := []any{}
				for _, c := range cands {
					list = append(list, c.obj)
				}
				out.WriteString(pyx.JsonDumps(pyx.JsonObj{{K: "candidates", V: list}}, true, false) + "\n")
				return 0
			}
			if len(cands) == 0 {
				out.WriteString("[Token Optimizer] resume-lean: no recent sessions found in the last " + d + "d.\n")
				return 0
			}
			out.WriteString("[Token Optimizer] Cold sessions you can reopen lean (last " + d + "d, token-free):\n")
			for i, c := range cands {
				cp := "thin"
				if c.hasCP {
					h := c.ageMin / 60
					if c.ageMin%60 < 0 {
						h-- // floor division
					}
					cp = "cp " + strconv.FormatInt(h, 10) + "h ago"
				}
				topic := c.topic
				if topic == "" {
					topic = "(no topic)"
				}
				n := strconv.Itoa(i + 1)
				if len(n) < 2 {
					n = " " + n
				}
				out.WriteString("  " + n + ". [" + upsFmtAny(c.date) + "] " +
					mcPadRight(pyx.RuneHead(quality.PtQStripANSI(topic), 60), 60) + " (" + cp + ", " + pyx.RuneHead(c.sid, 8) + ")\n")
			}
			out.WriteString(mcCmdText(dbcore.ExFindPluginRoot(), "  Reopen:  measure.py resume-lean <#|session_id> --print\n"+
				"  Seed a fresh session:  claude \"$(measure.py resume-lean <#> --print)\"\n"))
			return 0
		}
		sid := target
		if mcIsDigits(target) {
			cands := mcCandidates(e, days)
			idx, err := strconv.Atoi(target)
			if err != nil || idx < 1 || idx > len(cands) {
				return fail("index out of range", "[Token Optimizer] resume-lean: index "+target+
					" out of range (1-"+strconv.Itoa(len(cands))+").")
			}
			sid = cands[idx-1].sid
		}
		block := upsBuildLean(e, sid, "", "", "confident")
		if block == "" {
			short := "?"
			if sid != "" {
				short = pyx.RuneHead(sid, 8)
			}
			return fail("session not found", "[Token Optimizer] resume-lean: no checkpoint or session_log data for "+short+".")
		}
		if asJSON {
			out.WriteString(pyx.JsonDumps(pyx.JsonObj{{K: "session_id", V: sid}, {K: "context", V: block}}, true, false) + "\n")
		} else {
			out.WriteString(block + "\n")
		}
		return 0
	})
}

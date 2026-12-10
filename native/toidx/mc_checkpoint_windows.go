//go:build windows

package main

// mc_checkpoint_windows.go: the checkpoint commands that skills and the desktop
// mod run by hand (cli.py "compact-capture", "resume-lean",
// "list-checkpoints"). The engines are the hook ports: compactCapture,
// upsBuildLean and listCheckpoints. Each command prints only at the end; what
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
	case ptQUnsure:
		return v.why
	case colHandoff:
		return v.why
	case mcBroken:
		return v.why
	case mcScExc:
		return "a Python " + v.class + " this port does not word"
	case dkModExc:
		return "a Python " + v.class + " this port does not word"
	case ssStructRaise:
		return "a Python exception (" + v.what + ") this port does not word"
	case colDBError:
		return "a trends.db error (" + v.err.Error() + ")"
	case error:
		return "an internal error (" + v.Error() + ")"
	}
	if avWhy != "" {
		return avWhy
	}
	return "an internal error"
}

// mcEnvWhy names why ptQualityEnvLive refused this process.
func mcEnvWhy() string {
	if !ptLocalHost() {
		return avWhyRemoteHost
	}
	return "a Claude home that does not resolve"
}

// mcRun runs fn with a live environment and flushes its output.
func mcRun(fn func(e *ptQEnv, out *strings.Builder) int) (code int) {
	var out strings.Builder
	defer func() {
		if r := recover(); r != nil {
			switch b := r.(type) {
			case ptQUnsure:
				code = avNoPort(b.why)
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
	ptPluginRoot = exFindPluginRoot()
	e, ok := ptQualityEnvLive(time.Now())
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
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		j := mcPlanCapture(e, in, trigger)
		if j == nil {
			return avNoPort(ptHandOffReason("a hook payload this port cannot judge"))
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
	if v, ok := ptParsePayload(raw); ok {
		return v, ""
	}
	v, err := jsonLoads(cmDecodeUTF8Replace(raw))
	switch {
	case err == errPyJSONUnsure:
		return nil, "a hook payload json.loads may read differently"
	case err != nil:
		return map[string]any{}, ""
	}
	obj, isObj := v.(jsonObj)
	if !isObj {
		_, _ = io.WriteString(os.Stderr, "[hook_io] stdin JSON is "+mcPyTypeName(v)+
			", not a dict; treating as empty (hook will no-op)\n")
		return map[string]any{}, ""
	}
	// Only the identity fields are read; containers keep their truth value.
	in := map[string]any{}
	for _, kv := range obj {
		switch t := kv.v.(type) {
		case jsonObj:
			if len(t) == 0 {
				in[kv.k] = map[string]any{}
			} else {
				in[kv.k] = []any{t}
			}
		default:
			in[kv.k] = t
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
	case jsonObj:
		return "dict"
	}
	return "object"
}

// mcPlanCapture is pcPlanCapture for cli.py's compact-capture: a transcript
// path that does not exist yet resolves as Path.resolve() does and takes the
// placeholder checkpoint; with no transcript path the session's own transcript
// is inferred, and with none at all the placeholder is written too.
func mcPlanCapture(e *ptQEnv, in map[string]any, trigger string) *pcCaptureJob {
	transcript, ok1 := pcCaptureText(in, "transcript_path")
	sid, ok2 := pcCaptureText(in, "session_id")
	if !ok1 || !ok2 {
		ptHandOff("a transcript_path or session_id that is not a str")
		return nil
	}
	var once sync.Once
	e.redactStatus = func() { once.Do(func() { writeRedactStatus(time.Now()) }) }
	j := &pcCaptureJob{e: e}
	if transcript == "" {
		j.args = e.inferredCaptureArgs(sid, trigger)
	} else {
		file, inside := e.confineTranscriptPathOpt(transcript, true)
		if !inside {
			j.noticeGuard()
			j.outside = true
			return j
		}
		var cache jsonObj
		if ptQExists(file) {
			cache = ptQReadQualityCache(e.cachePathFor(file))
		}
		j.args = ptQCaptureArgs{transcript: transcript, sessionID: sid, trigger: trigger, cache: cache,
			parseCold: true, resolveMissing: true}
	}
	if e.compactCapture(j.args, true) == "" {
		j.noticeGuard()
	}
	return j
}

// mcCapture is pcCaptureJob.run keeping the checkpoint path. Past the plan
// nothing is handed off: cli.py swallows every error and exits 0.
func mcCapture(j *pcCaptureJob, budget float64) (path string) {
	defer func() { _ = recover() }()
	rdCustomReset()
	var once sync.Once
	status := j.e.redactStatus
	if status != nil {
		j.e.redactStatus = func() { once.Do(status) }
	}
	dl := startPtDeadline(budget, io.Discard)
	defer dl.cancel()
	if j.outside {
		_ = os.MkdirAll(j.e.checkpointDir(), 0o777) // compact_capture makes it before confining
	} else {
		path = j.e.compactCapture(j.args, false)
	}
	if path == "" && j.e.redactStatus != nil {
		j.e.redactStatus()
	}
	return path
}

// ---- list-checkpoints --------------------------------------------------------

func mcPadRight(s string, width int) string {
	if n := width - runeLen(s); n > 0 {
		return s + strings.Repeat(" ", n)
	}
	return s
}

func runListCheckpoints(args []string) int {
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		cps := e.listCheckpoints()
		if len(cps) == 0 {
			out.WriteString("[Token Optimizer] No checkpoints found.\n")
			return 0
		}
		out.WriteString("\n  Session Checkpoints (" + strconv.Itoa(len(cps)) + " found)\n")
		out.WriteString("  " + strings.Repeat("=", 40) + "\n")
		now := e.localNaive(time.Now())
		for _, cp := range cps[:min(20, len(cps))] {
			s := now.Sub(cp.created).Seconds()
			age := strconv.Itoa(int(s/3600)) + "h ago"
			if s < 3600 {
				age = strconv.Itoa(int(s/60)) + "m ago"
			}
			out.WriteString("    " + mcPadRight(cp.filename, 50) + " " + age + "\n")
		}
		out.WriteString("\n")
		return 0
	})
}

// ---- checkpoint-stats --------------------------------------------------------

type mcEvent struct {
	ts  time.Time
	obj jsonObj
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
	for _, line := range strings.Split(ssDmnUniversalNewlines(cmDecodeUTF8Replace(raw)), "\n") {
		if line = stripSpace(line); line == "" {
			continue
		}
		v, err := jsonLoads(line)
		if err != nil {
			continue
		}
		obj, isObj := v.(jsonObj)
		if !isObj {
			continue
		}
		s, isStr := ptQGet(obj, "timestamp", nil).(string)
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
			if n, err := strconv.Atoi(stripSpace(args[i+1])); err == nil {
				days = max(1, min(365, n))
			}
			i++
		}
	}
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		events := mcCheckpointEvents(e.checkpointEventLog())
		cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		total, placeholders, unmeasured, recent := 0, 0, 0, 0
		byTrigger := map[string]int{}
		var window []mcEvent
		for _, ev := range events {
			placeholder := ptQTruthy(ptQGet(ev.obj, "placeholder", nil))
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
			trigger, isStr := ptQGet(ev.obj, "trigger", "unknown").(string)
			if !isStr {
				mcFail("checkpoint event log entry whose trigger is not a string")
			}
			byTrigger[trigger]++
			if ptQTruthy(ptQGet(ev.obj, "quality_unmeasured", nil)) {
				unmeasured++
			}
		}
		var last any
		var lastObj jsonObj
		if len(window) > 0 {
			sort.SliceStable(window, func(i, j int) bool { return window[i].ts.After(window[j].ts) })
			for _, k := range []string{"timestamp", "session_id", "trigger", "fill_pct", "quality_score"} {
				lastObj = append(lastObj, jsonKV{k, ptQGet(window[0].obj, k, nil)})
			}
			last = lastObj
		}
		triggers := make([]string, 0, len(byTrigger))
		for t := range byTrigger {
			triggers = append(triggers, t)
		}
		sort.Strings(triggers)
		raw, _ := e.env("TOKEN_OPTIMIZER_CHECKPOINT_TELEMETRY")
		enabled := containsStr([]string{"1", "true", "yes", "on"}, strings.ToLower(raw))
		if asJSON {
			counts := jsonObj{}
			for _, t := range triggers {
				counts = append(counts, jsonKV{t, int64(byTrigger[t])})
			}
			out.WriteString(jsonDumpsIndent(jsonObj{
				{"enabled", enabled},
				{"event_log", e.checkpointEventLog()},
				{"days", int64(days)},
				{"total_events", int64(total)},
				{"recent_events", int64(recent)},
				{"placeholder_events", int64(placeholders)},
				{"unmeasured_quality_events", int64(unmeasured)},
				{"by_trigger", counts},
				{"last_event", last},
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
		line("  Event log:     " + e.checkpointEventLog())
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
			line("    " + upsFmtAny(ptQGet(lastObj, "timestamp", nil)) + "  " + upsFmtAny(ptQGet(lastObj, "trigger", nil)) +
				"  session=" + upsFmtAny(ptQGet(lastObj, "session_id", nil)))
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
	obj        jsonObj
}

var mcCheckpointSIDRe = lazyRe(`^([0-9a-fA-F-]{8,})-\d{8}-\d{6}-`)

// mcCandidateRows is the session_log query of resume_lean_candidates; nil
// (Python's rows = []) when the database does not open or the query fails.
func mcCandidateRows(path string, days, limit int) [][]any {
	db, ok := sqlConnectRO(path, 5*time.Second)
	if !ok {
		return nil
	}
	defer db.close()
	rows, err := db.query(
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
func mcCandidates(e *ptQEnv, days int) []mcCandidate {
	const limit = 20
	var rows [][]any
	path, ok := e.trendsDB()
	if !ok {
		ptQFail("snapshot dir this port cannot resolve")
	}
	// _init_trends_db() first (an old schema is migrated); any failure there or
	// in the query is Python's `except (sqlite3.Error, OSError, ValueError)`:
	// no rows.
	if ptQExists(path) {
		ready, raised, class := e.trendsInitClass()
		if !ready && (raised == trendsUnsure || raised == trendsOtherErr && class != "ValueError") {
			ptQFail("trends.db that _init_trends_db cannot ready natively")
		}
		if ready {
			rows = mcCandidateRows(path, days, limit)
		}
	}
	bySID := map[string][]ptQCheckpoint{}
	for _, cp := range e.listCheckpoints() {
		if m := mcCheckpointSIDRe().FindStringSubmatch(cp.filename); m != nil {
			bySID[m[1]] = append(bySID[m[1]], cp)
		}
	}
	text := func(v any) string {
		if !ptQTruthy(v) {
			return ""
		}
		s, isStr := v.(string)
		if !isStr {
			ptQFail("session_log text column that is not a str")
		}
		return s
	}
	or := func(v, def any) any {
		if !ptQTruthy(v) {
			return def
		}
		if _, isBytes := v.([]byte); isBytes {
			ptQFail("session_log column holding a blob")
		}
		return v
	}
	now := e.localNaive(time.Now())
	seen := map[string]bool{}
	var out []mcCandidate
	for _, r := range rows {
		sid := text(r[0])
		if sid == "" || seen[sid] {
			continue
		}
		seen[sid] = true
		var cp *ptQCheckpoint
		for _, c := range bySID[sid] {
			if e.checkpointRestorable(c.path) {
				cc := c
				cp = &cc
				break
			}
		}
		topic := r[3]
		if !ptQTruthy(topic) {
			topic = r[4]
		}
		t := stripSpace(text(topic))
		if (t == "" || t == "-") && cp != nil {
			v := ptQGet(e.readCheckpointSidecar(cp.path), "active_task", nil)
			t = ""
			if ptQTruthy(v) {
				t = stripSpace(upsPyStr(v))
			}
		}
		t = runeHead(strings.Join(splitSpace(t), " "), 90)
		c := mcCandidate{sid: sid, topic: t, date: or(r[1], ""), hasCP: cp != nil}
		var cpPath, age any
		if cp != nil {
			c.ageMin = int64(now.Sub(cp.created).Seconds() / 60)
			cpPath, age = cp.path, c.ageMin
		}
		c.obj = jsonObj{
			{"session_id", sid},
			{"date", c.date},
			{"project", strings.ReplaceAll(strings.TrimLeft(text(r[2]), "-"), "-", "/")},
			{"topic", t},
			{"message_count", or(r[5], int64(0))},
			{"output_tokens", or(r[6], int64(0))},
			{"quality_grade", or(r[7], "")},
			{"has_checkpoint", c.hasCP},
			{"checkpoint_path", cpPath},
			{"checkpoint_age_min", age},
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
			if n, err := strconv.Atoi(stripSpace(args[i+1])); err == nil {
				days = n
			}
		}
	}
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		fail := func(jsonMsg, text string) int {
			if asJSON {
				out.WriteString(jsonDumps(jsonObj{{"error", jsonMsg}}, true, false) + "\n")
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
				out.WriteString(jsonDumps(jsonObj{{"candidates", list}}, true, false) + "\n")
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
					mcPadRight(runeHead(ptQStripANSI(topic), 60), 60) + " (" + cp + ", " + runeHead(c.sid, 8) + ")\n")
			}
			out.WriteString(mcCmdText(exFindPluginRoot(), "  Reopen:  measure.py resume-lean <#|session_id> --print\n"+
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
		block := e.upsBuildLean(sid, "", "", "confident")
		if block == "" {
			short := "?"
			if sid != "" {
				short = runeHead(sid, 8)
			}
			return fail("session not found", "[Token Optimizer] resume-lean: no checkpoint or session_log data for "+short+".")
		}
		if asJSON {
			out.WriteString(jsonDumps(jsonObj{{"session_id", sid}, {"context", block}}, true, false) + "\n")
		} else {
			out.WriteString(block + "\n")
		}
		return 0
	})
}

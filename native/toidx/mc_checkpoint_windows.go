//go:build windows

package main

// mc_checkpoint_windows.go: the checkpoint commands that skills and the desktop
// mod run by hand (cli.py "compact-capture", "resume-lean",
// "list-checkpoints"). The engines are the hook ports: compactCapture,
// upsBuildLean and listCheckpoints. Each command prints only at the end; what
// the port cannot judge exits 75 with nothing printed.

import (
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// mcRun runs fn with a live environment and flushes its output.
func mcRun(fn func(e *ptQEnv, out *strings.Builder) int) (code int) {
	var out strings.Builder
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			code = dmExitHandoff
			return
		}
		if out.Len() > 0 {
			_, _ = io.WriteString(ptTextStdout(os.Stdout), out.String())
		}
	}()
	ptPluginRoot = exFindPluginRoot()
	e, ok := ptQualityEnvLive(time.Now())
	if !ok {
		return dmExitHandoff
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
		if v, ok := ptParsePayload(raw.buf); ok {
			in = v
		} else if len(strings.TrimSpace(string(raw.buf))) > 0 {
			return dmExitHandoff
		}
	}
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		if p, ok := pcCaptureText(in, "transcript_path"); ok && p == "" {
			sid, ok := pcCaptureText(in, "session_id")
			if !ok {
				return dmExitHandoff
			}
			// compact_capture: identity before inference.
			found, has := pfCurrentTranscript(e, sid)
			if !has {
				return dmExitHandoff // the "No transcript data available" stub
			}
			in["transcript_path"] = found
		}
		j := pcPlanCapture(in, trigger, time.Now())
		if j == nil {
			return dmExitHandoff
		}
		path := mcCapture(j, mcCaptureBudget(args))
		if path != "" && !containsStr(args, "--quiet") {
			out.WriteString("[Token Optimizer] Checkpoint saved: " + path + "\n")
		}
		return 0
	})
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
	if !j.outside {
		path = j.e.compactCapture(j.args, false)
	}
	if path == "" && j.e.redactStatus != nil {
		j.e.redactStatus()
	}
	return path
}

// ---- list-checkpoints --------------------------------------------------------

func mcPadRight(s string, width int) string {
	if n := width - pyStrLen(s); n > 0 {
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
	obj pyObj
}

// mcCheckpointEvents reads the telemetry log, dropping what Python drops.
func mcCheckpointEvents(path string) []mcEvent {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if !utf8.Valid(raw) {
		ptQFail("checkpoint event log that is not UTF-8")
	}
	var events []mcEvent
	for _, line := range strings.Split(ssDmnUniversalNewlines(string(raw)), "\n") {
		if line = pyStrip(line); line == "" {
			continue
		}
		v, err := pyJSONLoads(line)
		if err == errPyJSONUnsure {
			ptQFail("checkpoint event this port cannot judge")
		}
		if err != nil {
			continue
		}
		obj, isObj := v.(pyObj)
		if !isObj {
			ptQFail("checkpoint event that is not an object")
		}
		s, isStr := ptQGet(obj, "timestamp", nil).(string)
		if !isStr {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, strings.ReplaceAll(s, "Z", "+00:00"))
		if err != nil {
			ptQFail("checkpoint event timestamp in a form this port does not read")
		}
		events = append(events, mcEvent{ts, obj})
	}
	return events
}

func runCheckpointStats(args []string) int {
	days := 7
	asJSON := containsStr(args, "--json")
	for i := 0; i < len(args); i++ {
		if args[i] == "--days" && i+1 < len(args) {
			if n, err := strconv.Atoi(pyStrip(args[i+1])); err == nil {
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
				ptQFail("checkpoint event trigger that is not a str")
			}
			byTrigger[trigger]++
			if ptQTruthy(ptQGet(ev.obj, "quality_unmeasured", nil)) {
				unmeasured++
			}
		}
		var last any
		var lastObj pyObj
		if len(window) > 0 {
			sort.SliceStable(window, func(i, j int) bool { return window[i].ts.After(window[j].ts) })
			for _, k := range []string{"timestamp", "session_id", "trigger", "fill_pct", "quality_score"} {
				lastObj = append(lastObj, pyKV{k, ptQGet(window[0].obj, k, nil)})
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
			counts := pyObj{}
			for _, t := range triggers {
				counts = append(counts, pyKV{t, int64(byTrigger[t])})
			}
			out.WriteString(pyDumpsIndent(pyObj{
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
	obj        pyObj
}

var mcCheckpointSIDRe = regexp.MustCompile(`^([0-9a-fA-F-]{8,})-\d{8}-\d{6}-`)

// mcCandidates is resume_lean_candidates(limit=20, days=days).
func mcCandidates(e *ptQEnv, days int) []mcCandidate {
	const limit = 20
	var rows [][]any
	path, ok := e.trendsDB()
	if !ok {
		ptQFail("snapshot dir this port cannot resolve")
	}
	if ptQExists(path) {
		db, ok := pyConnectRO(path, 5*time.Second)
		if !ok {
			ptQFail("trends.db this port cannot open")
		}
		defer db.close()
		var err error
		rows, err = db.query(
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
			ptQFail("session_log query failed: Python migrates the schema first")
		}
	}
	bySID := map[string][]ptQCheckpoint{}
	for _, cp := range e.listCheckpoints() {
		if m := mcCheckpointSIDRe.FindStringSubmatch(cp.filename); m != nil {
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
		t := pyStrip(text(topic))
		if (t == "" || t == "-") && cp != nil {
			v := ptQGet(e.readCheckpointSidecar(cp.path), "active_task", nil)
			t = ""
			if ptQTruthy(v) {
				t = pyStrip(upsPyStr(v))
			}
		}
		t = pyHead(strings.Join(pyFields(t), " "), 90)
		c := mcCandidate{sid: sid, topic: t, date: or(r[1], ""), hasCP: cp != nil}
		var cpPath, age any
		if cp != nil {
			c.ageMin = int64(now.Sub(cp.created).Seconds() / 60)
			cpPath, age = cp.path, c.ageMin
		}
		c.obj = pyObj{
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
			if n, err := strconv.Atoi(pyStrip(args[i+1])); err == nil {
				days = n
			}
		}
	}
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		fail := func(jsonMsg, text string) int {
			if asJSON {
				out.WriteString(pyDumps(pyObj{{"error", jsonMsg}}, true, false) + "\n")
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
				out.WriteString(pyDumps(pyObj{{"candidates", list}}, true, false) + "\n")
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
					mcPadRight(pyHead(ptQStripANSI(topic), 60), 60) + " (" + cp + ", " + pyHead(c.sid, 8) + ")\n")
			}
			out.WriteString("  Reopen:  measure.py resume-lean <#|session_id> --print\n")
			out.WriteString("  Seed a fresh session:  claude \"$(measure.py resume-lean <#> --print)\"\n")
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
				short = pyHead(sid, 8)
			}
			return fail("session not found", "[Token Optimizer] resume-lean: no checkpoint or session_log data for "+short+".")
		}
		if asJSON {
			out.WriteString(pyDumps(pyObj{{"session_id", sid}, {"context", block}}, true, false) + "\n")
		} else {
			out.WriteString(block + "\n")
		}
		return 0
	})
}

package main

// st_run.go: Stop and SessionEnd (hooks/stop_runner.py, hooks.json:
// `run.py hooks/stop_runner.py` on both events) in Go.
//
// The runner imports measure.py (the 0.7 s cold start this port removes) and
// does:
//
//	both     record which identity fields the host sent in
//	         <claude home>/token-optimizer/hook-status.json ("stop_payload")
//	Stop     continuity.compact_capture(trigger="stop") for the payload's
//	         transcript, then start the detached flush worker
//	         `measure.py session-end-flush-worker --trigger stop --quiet --defer
//	         --session-id S --transcript-path T` (natively: `toidx flush-worker`,
//	         fl_spawn_windows.go), then, when the session has no quality cache
//	         yet, the first-turn quality bootstrap (stQualityBoot; its
//	         systemMessage, if any, is the only stdout)
//	SessionEnd  keepwarm_safety.mark_ended (kw2-ended-<sha256 sid> under the
//	         snapshot dir, taken under the keep-warm state lock) and the same
//	         worker with `--trigger end --defer`
//
// and exits 0 (the HookDeadline of 13 s / 58 s ends the process earlier, with
// the same notice as PostToolUse). The checkpoint step reuses the quality
// tick's compact_capture engine (pt_quality_capture.go), planned in a dry run
// first: whatever it cannot judge (odd transcript, custom redaction, ...)
// skips the whole hook before anything is written (st_capture.go; a cold
// quality cache is scored from the transcript).
//
// Also skipped (reason in stop-handoffs-<day>.log): a payload that is not an
// object, an identity field that is not a string, a non-local host, a
// hook-status.json this port cannot parse exactly.

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	stScriptRel  = "hooks/stop_runner.py"
	stStdinCap   = 1_000_000 // measure._read_stdin_hook_input(max_bytes=1_000_000)
	stStopBudget = 13.0      // _RUNNER_TOTAL_BUDGET
	stEndBudget  = 58.0
)

func stEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == stScriptRel && len(scriptArgs) == 0
}

// runStop is the hook for stop_runner.py.
func runStop(plan hookPlan, _ []string) int {
	now := time.Now()
	if rgSwitchOff("STOP") {
		return rgSkip("stop", "switch_off", now)
	}
	in := rgNativeStdin(stStdinCap)
	if in == nil {
		return rgSkip("stop", "no_stdin", now)
	}
	ptPluginRoot = plan.root
	ptWhy = ""
	if !in.eof {
		return rgSkip("stop", "stdin", now)
	}
	if stNativeTo(in.buf, plan, now, ptTextStdout(os.Stdout), os.Stderr) {
		hookTrace("stop-native")
		return 0
	}
	return rgSkip("stop", ptHandOffReason("plan"), now)
}

// stNativeTo runs one payload; false = skip (nothing was written).
func stNativeTo(data []byte, plan hookPlan, now time.Time, stdout, stderr io.Writer) bool {
	in, ok := ptParsePayload(data)
	if !ok {
		ptHandOff("payload")
		return false
	}
	var j *stJob
	if !rgSafe(func() bool { j, ok = stPlanJob(in, plan, now); return ok }) {
		return false
	}
	func() {
		defer func() { _ = recover() }() // past the plan nothing can be handed off any more
		j.run(stdout, stderr)
	}()
	return true
}

// stJob is a decided native run.
type stJob struct {
	end        bool
	snap       string
	statusPath string
	statusText string         // the new hook-status.json (LF newlines)
	markSID    string         // SessionEnd: the session to mark ended ("" = none)
	capture    func()         // Stop: the checkpoint (nil = nothing to capture)
	quality    *stQualityBoot // Stop: the first-turn quality bootstrap (nil = none due)
	argv       []string
	env        []string
	cwd        string
}

// stIsSessionEnd is _is_session_end: str(...).strip().lower() == "sessionend".
func stIsSessionEnd(ev string) bool {
	ev = pyStrip(ev)
	if !ptASCII(ev) {
		return false // no non-ASCII character lower-cases into ASCII letters of "sessionend"
	}
	return strings.ToLower(ev) == "sessionend"
}

func stPlanJob(in map[string]any, plan hookPlan, now time.Time) (*stJob, bool) {
	if !ptLocalHost() {
		ptHandOff("not_local")
		return nil, false
	}
	evRaw, exact := pyStrOrEmpty(in, "hook_event_name")
	if !exact {
		ptHandOff("payload")
		return nil, false
	}
	j := &stJob{end: stIsSessionEnd(evRaw)}
	home, ok := ptClaudeHome()
	if !ok {
		ptHandOff("claude_home")
		return nil, false
	}
	if j.snap, ok = ptSnapshotDir(); !ok {
		ptHandOff("snap_dir")
		return nil, false
	}
	if j.statusPath, j.statusText, ok = stPlanStatus(home, in, now); !ok {
		return nil, false
	}
	var workerArgs []string
	if j.end {
		sid, exact := pyStrOrEmpty(in, "session_id")
		if !exact {
			ptHandOff("payload")
			return nil, false
		}
		j.markSID = sid
		workerArgs = []string{"--trigger", "end", "--defer"}
	} else {
		transcript, ok1 := pcCaptureText(in, "transcript_path")
		sid, ok2 := pcCaptureText(in, "session_id")
		if !ok1 || !ok2 {
			ptHandOff("stop_identity") // a truthy non-str
			return nil, false
		}
		var ok bool
		if j.capture, ok = stPlanCapture(transcript, sid, now); !ok {
			return nil, false
		}
		j.quality = stPlanQualityBoot(transcript, sid, now)
		workerArgs = []string{"--trigger", "stop", "--quiet", "--defer"}
		for _, kv := range [][2]string{{"--session-id", sid}, {"--transcript-path", transcript}} {
			if v := kv[1]; v != "" && utf8.RuneCountInString(v) <= 4096 && !strings.ContainsRune(v, 0) {
				workerArgs = append(workerArgs, kv[0], v)
			}
		}
	}
	j.argv = flWorkerArgv(plan.root, workerArgs) // fl_spawn_windows.go
	j.env = setEnv(append([]string(nil), plan.env...), "TOKEN_OPTIMIZER_RUNTIME", "claude")
	if cwd, err := os.Getwd(); err == nil {
		j.cwd = cwd
	}
	return j, true
}

// stPlanStatus is _record_hook_status("stop_payload", ...): the new content of
// hook-status.json. ok=false hands off.
func stPlanStatus(home string, in map[string]any, now time.Time) (string, string, bool) {
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	has := func(key string) string {
		if s, ok := in[key].(string); ok && s != "" {
			return "yes"
		}
		return "no"
	}
	result := "stdin fields: " + strconv.Itoa(len(in)) + "; session_id=" + has("session_id") + "; transcript_path=" + has("transcript_path")
	data := pyObj{}
	if raw, err := readFileShared(path); err == nil && utf8.Valid(raw) {
		text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
		v, err := pyJSONLoads(text)
		switch {
		case err == errPyJSONUnsure:
			ptHandOff("status_json")
			return "", "", false
		case err == nil:
			if o, isObj := v.(pyObj); isObj {
				data = o
			}
		}
	}
	data = pyObjSet(data, "stop_payload", pyObj{{"at", rdPyISOUTC(now.Truncate(time.Second))}, {"result", result}})
	return path, pyDumpsIndent(data, true), true
}

// run is main() after the plan: Python's order, with the runner deadline.
func (j *stJob) run(stdout, stderr io.Writer) {
	rdCustomReset()
	stWriteStatus(j.statusPath, j.statusText)
	budget := stStopBudget
	if j.end {
		budget = stEndBudget
	}
	dl := startPtDeadline(budget, stderr)
	defer dl.cancel()
	if j.end {
		stMarkEnded(j.snap, j.markSID)
	} else if j.capture != nil {
		j.capture()
	}
	if j.cwd != "" && len(j.argv) > 0 && !stSpawn(j.argv, j.env, j.cwd) {
		stLogSpawnFailure(j.snap, "session-end flush spawn failed")
	}
	// _sub_quality_cache_force skips a budget below 0.1 s: here, less than 0.1 s
	// of the deadline left (too little to parse a transcript and score it).
	if j.quality != nil && dl.remaining() >= 0.1 {
		j.quality.run(&ptRun{snap: j.snap, stdout: stdout, stderr: stderr, dl: dl})
	}
}

// stQualityBoot is stop_runner._sub_quality_cache_force (#377): on a fresh
// session UserPromptSubmit fires before the host has written the transcript,
// so nothing scores it and the bar stays on "--" until the second prompt. Stop
// runs one forced quality-cache bootstrap (quality_cache(force=True,
// quiet=True, warn=False)) when the session has no cache yet and its
// transcript now exists, at most once per session (the quality-cache-force
// marker, written only after a score).
type stQualityBoot struct {
	e         *ptQEnv
	sj        string // the payload's transcript_path
	cachePath string
	marker    string // the once-per-session marker ("" = none)
}

// stPlanQualityBoot is _quality_cache_needs_bootstrap plus the marker check:
// nil when the cache exists (one stat, no transcript parse), the transcript
// is not a file, or the bootstrap already scored this session. Like Python's
// `except Exception: return False`, any failure here is nil: the bootstrap is
// skipped and the rest of the Stop job (status, checkpoint, flush) still runs.
func stPlanQualityBoot(transcript, sid string, now time.Time) (b *stQualityBoot) {
	if transcript == "" {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			if u, is := r.(ptQUnsure); is {
				rgRecordHandOff("stop", "skip_quality:"+ptQWhyCode(u.why), now)
			}
			b = nil
		}
	}()
	e, live := ptQualityEnvLive(now)
	if !live {
		return nil
	}
	cachePath := e.cachePathFor(transcript)
	if ptQExists(cachePath) {
		return nil
	}
	if st, err := os.Stat(transcript); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	marker, _ := e.onceMarker("quality-cache-force", sid)
	if marker != "" && ptQExists(marker) {
		return nil
	}
	return &stQualityBoot{e: e, sj: transcript, cachePath: cachePath, marker: marker}
}

// run plans the forced run against the state the capture left and runs it
// (_run_safely: a failure never fails the hook). Its stdout follows the other
// subcommands' (none), its diagnostics go to stderr.
func (b *stQualityBoot) run(r *ptRun) {
	defer func() {
		if rec := recover(); rec != nil {
			if u, is := rec.(ptQUnsure); is {
				rgRecordHandOff("stop", "skip_quality:"+ptQWhyCode(u.why), time.Now())
			}
		}
	}()
	b.e.now = time.Now() // quality_cache stamps its own time.time()
	f := b.e.planForced(b.sj, b.cachePath)
	var out strings.Builder
	f.run(r, &out, r.stderr)
	// `score is not None`: this run wrote the cache (its timestamp is in it).
	if b.marker != "" && f.plan != nil && ptQExists(b.cachePath) {
		got := ptQGet(ptQReadQualityCache(b.cachePath), "timestamp", nil)
		if got != nil && got == ptQGet(f.plan.result, "timestamp", nil) {
			if os.MkdirAll(filepath.Dir(b.marker), 0o777) == nil {
				_ = os.WriteFile(b.marker, []byte(`{"ts": `+itoa64(time.Now().UnixMilli())+`}`), 0o666)
			}
		}
	}
	_, _ = io.WriteString(r.stdout, out.String())
}

// stSpawn starts the detached flush worker (tests replace it).
var stSpawn = stSpawnDetached

// stWriteStatus writes hook-status.json the way _record_hook_status does: a
// text-mode temp file next to it, then os.replace.
func stWriteStatus(path, text string) {
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return
	}
	tmp := path + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if os.WriteFile(tmp, []byte(strings.ReplaceAll(text, "\n", "\r\n")), 0o666) != nil {
		return
	}
	if os.Rename(tmp, path) != nil {
		_ = os.Remove(tmp)
	}
}

// stAtomicWrite is atomic_io.atomic_write(path, content, replace_symlink=True):
// a temp file in the same directory, then os.replace.
func stAtomicWrite(path, content string) bool {
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o777) != nil {
		return false
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return false
	}
	name := f.Name()
	_, werr := f.WriteString(content)
	cerr := f.Close()
	if werr != nil || cerr != nil || os.Chmod(name, 0o600) != nil || os.Rename(name, path) != nil {
		_ = os.Remove(name)
		return false
	}
	return true
}

// stMarkEnded is keepwarm_safety.mark_ended(directory, session_id): the stamp
// goes to kw2-ended-<sha256 sid> under the state lock, or, when the lock is
// busy or unusable, to an immutable kw2-ends/<name>.<random> event.
func stMarkEnded(dir, sid string) {
	if sid == "" {
		return
	}
	sum := sha256.Sum256([]byte(sid))
	path := filepath.Join(dir, "kw2-ended-"+hex.EncodeToString(sum[:]))
	stamp := pyFloatStr(float64(time.Now().UnixNano()) / 1e9)
	held, release := stStateLock(dir)
	if held {
		defer release()
		stAtomicWrite(path, stamp)
		return
	}
	stAtomicWrite(filepath.Join(dir, "kw2-ends", filepath.Base(path)+"."+ptQRandHex(8)), stamp)
}

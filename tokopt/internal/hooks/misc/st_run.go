package hookmisc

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
//	         --session-id S --transcript-path T` (natively: `tokopt flush-worker`,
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	stScriptRel  = "hooks/stop_runner.py"
	stStdinCap   = 1_000_000 // measure._read_stdin_hook_input(max_bytes=1_000_000)
	stStopBudget = 13.0      // _RUNNER_TOTAL_BUDGET
	stEndBudget  = 58.0
)

func StEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == stScriptRel && len(scriptArgs) == 0
}

// RunStop is the hook for stop_runner.py.
func RunStop(plan settings.HookPlan, _ []string) int {
	now := time.Now()
	in := platform.RgNativeStdin(stStdinCap)
	if in == nil {
		return codemap.RgSkip("stop", "no_stdin", now)
	}
	platform.PtWhy = ""
	if !in.Eof {
		return codemap.RgSkip("stop", "stdin", now)
	}
	if stNativeTo(in.Buf, plan, now, platform.PtTextStdout(os.Stdout), os.Stderr) {
		platform.HookTrace("stop-native")
		return 0
	}
	return codemap.RgSkip("stop", platform.PtHandOffReason("plan"), now)
}

// stNativeTo runs one payload; false = skip (nothing was written).
func stNativeTo(data []byte, plan settings.HookPlan, now time.Time, stdout, stderr io.Writer) bool {
	in, ok := platform.PtParsePayload(data)
	if !ok {
		platform.PtHandOff("payload")
		return false
	}
	var j *stJob
	if !platform.RgSafe(func() bool { j, ok = stPlanJob(in, plan, now); return ok }) {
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
	statusText string         // the new hook-status.json (LF newlines) as planned
	statusEnt  pyx.JsonObj    // its "stop_payload" entry, merged again under the lock
	markSID    string         // SessionEnd: the session to mark ended ("" = none)
	capture    func()         // Stop: the checkpoint (nil = nothing to capture)
	quality    *stQualityBoot // Stop: the first-turn quality bootstrap (nil = none due)
	argv       []string
	env        []string
	cwd        string
}

// stIsSessionEnd is _is_session_end: str(...).strip().lower() == "sessionend".
func stIsSessionEnd(ev string) bool {
	ev = pyx.StripSpace(ev)
	if !pyx.PtASCII(ev) {
		return false // no non-ASCII character lower-cases into ASCII letters of "sessionend"
	}
	return strings.ToLower(ev) == "sessionend"
}

func stPlanJob(in map[string]any, plan settings.HookPlan, now time.Time) (*stJob, bool) {
	if !platform.PtLocalHost() {
		platform.PtHandOff("not_local")
		return nil, false
	}
	evRaw, exact := pyx.StrOrEmpty(in, "hook_event_name")
	if !exact {
		platform.PtHandOff("payload")
		return nil, false
	}
	j := &stJob{end: stIsSessionEnd(evRaw)}
	home, ok := platform.ClaudeHome()
	if !ok {
		platform.PtHandOff("claude_home")
		return nil, false
	}
	if j.snap, ok = platform.PtSnapshotDir(); !ok {
		platform.PtHandOff("snap_dir")
		return nil, false
	}
	if j.statusPath, j.statusText, j.statusEnt, ok = stPlanStatus(home, in, now); !ok {
		return nil, false
	}
	var workerArgs []string
	if j.end {
		sid, exact := pyx.StrOrEmpty(in, "session_id")
		if !exact {
			platform.PtHandOff("payload")
			return nil, false
		}
		j.markSID = sid
		workerArgs = []string{"--trigger", "end", "--defer"}
	} else {
		transcript, ok1 := checkpoint.PcCaptureText(in, "transcript_path")
		sid, ok2 := checkpoint.PcCaptureText(in, "session_id")
		if !ok1 || !ok2 {
			platform.PtHandOff("stop_identity") // a truthy non-str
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
	j.argv = flWorkerArgv(plan.Root, workerArgs) // fl_spawn_windows.go
	j.env = platform.SetEnv(append([]string(nil), plan.Env...), "TOKEN_OPTIMIZER_RUNTIME", "claude")
	if cwd, err := os.Getwd(); err == nil {
		j.cwd = cwd
	}
	return j, true
}

// stPlanStatus is _record_hook_status("stop_payload", ...): the new content of
// hook-status.json and its entry. ok=false hands off.
func stPlanStatus(home string, in map[string]any, now time.Time) (string, string, pyx.JsonObj, bool) {
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	has := func(key string) string {
		if s, ok := in[key].(string); ok && s != "" {
			return "yes"
		}
		return "no"
	}
	result := "stdin fields: " + strconv.Itoa(len(in)) + "; session_id=" + has("session_id") + "; transcript_path=" + has("transcript_path")
	data, unsure := stStatusParse(platform.ReadFileShared(path))
	if unsure {
		platform.PtHandOff("status_json")
		return "", "", nil, false
	}
	entry := pyx.JsonObj{{K: "at", V: redact.RdPyISOUTC(now.Truncate(time.Second))}, {K: "result", V: result}}
	data = quality.JsonObjSet(data, "stop_payload", entry)
	return path, quality.JsonDumpsIndent(data, true), entry, true
}

// run is main() after the plan: Python's order, with the runner deadline.
func (j *stJob) run(stdout, stderr io.Writer) {
	redact.RdCustomReset()
	// Merged again under the lock so a concurrent writer's key survives; a file
	// that turned unjudgeable since the plan gets the planned content.
	stStatusUpdate(j.statusPath, "stop_payload", j.statusEnt, func() (pyx.JsonObj, bool) {
		stWriteStatus(j.statusPath, j.statusText)
		return nil, false
	})
	budget := stStopBudget
	if j.end {
		budget = stEndBudget
	}
	dl := checkpoint.StartPtDeadline(budget, stderr)
	defer checkpoint.Cancel(dl)
	if j.end {
		stMarkEnded(j.snap, j.markSID)
	} else if j.capture != nil {
		j.capture()
	}
	if j.cwd != "" && len(j.argv) > 0 && !stSpawn(j.argv, j.env, j.cwd) {
		analytics.StLogSpawnFailure(j.snap, "session-end flush spawn failed")
	}
	// _sub_quality_cache_force skips a budget below 0.1 s: here, less than 0.1 s
	// of the deadline left (too little to parse a transcript and score it).
	if j.quality != nil && dl.Remaining() >= 0.1 {
		j.quality.run(&quality.PtRun{Snap: j.snap, Stdout: stdout, Stderr: stderr, Dl: dl})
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
	e         *platform.Env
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
			if u, is := r.(pyx.PtQUnsure); is {
				platform.RgRecordHandOff("stop", "skip_quality:"+quality.PtQWhyCode(u.Why), now)
			}
			b = nil
		}
	}()
	e, live := quality.PtQualityEnvLive(now)
	if !live {
		return nil
	}
	cachePath := quality.CachePathFor(e, transcript)
	if quality.PtQExists(cachePath) {
		return nil
	}
	if st, err := os.Stat(transcript); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	marker, _ := quality.OnceMarker(e, "quality-cache-force", sid)
	if marker != "" && quality.PtQExists(marker) {
		return nil
	}
	return &stQualityBoot{e: e, sj: transcript, cachePath: cachePath, marker: marker}
}

// run plans the forced run against the state the capture left and runs it
// (_run_safely: a failure never fails the hook). Its stdout follows the other
// subcommands' (none), its diagnostics go to stderr.
func (b *stQualityBoot) run(r *quality.PtRun) {
	defer func() {
		if rec := recover(); rec != nil {
			if u, is := rec.(pyx.PtQUnsure); is {
				platform.RgRecordHandOff("stop", "skip_quality:"+quality.PtQWhyCode(u.Why), time.Now())
			}
		}
	}()
	b.e.Now = time.Now() // quality_cache stamps its own time.time()
	f := PlanForced(b.e, b.sj, b.cachePath)
	var out strings.Builder
	f.Run(r, &out, r.Stderr)
	// `score is not None`: this run wrote the cache (its timestamp is in it).
	if b.marker != "" && f.Plan != nil && quality.PtQExists(b.cachePath) {
		got := pyx.PtQGet(quality.PtQReadQualityCache(b.cachePath), "timestamp", nil)
		if got != nil && got == pyx.PtQGet(f.Plan.Result, "timestamp", nil) {
			if os.MkdirAll(filepath.Dir(b.marker), 0o777) == nil {
				_ = os.WriteFile(b.marker, []byte(`{"ts": `+pyx.Itoa64(time.Now().UnixMilli())+`}`), 0o666)
			}
		}
	}
	_, _ = io.WriteString(r.Stdout, out.String())
}

// stSpawn starts the detached flush worker (tests replace it).
var stSpawn = analytics.StSpawnDetached

// stWriteStatus writes hook-status.json the way _record_hook_status does: a
// text-mode temp file next to it, then os.replace.
func stWriteStatus(path, text string) {
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return
	}
	_ = platform.WriteStringAtomic(path, strings.ReplaceAll(text, "\n", "\r\n"), 0o666)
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
	stamp := pyx.FloatStr(float64(time.Now().UnixNano()) / 1e9)
	held, release := stStateLock(dir)
	if held {
		defer release()
		keepwarm.StAtomicWrite(path, stamp)
		return
	}
	keepwarm.StAtomicWrite(filepath.Join(dir, "kw2-ends", filepath.Base(path)+"."+quality.PtQRandHex(8)), stamp)
}

package main

// pc_capture.go: `measure.py compact-capture --trigger auto|stop-failure --quiet`
// (PreCompact and StopFailure). cli.py reads the hook payload (64 KB cap) and
// calls continuity.compact_capture(transcript_path, session_id, trigger), which
// the Stop/PostToolUse ports already carry as quality.CompactCapture. What this file
// adds around it:
//
//   - the identity: `hook_input.get("transcript_path") or None` and
//     `session_id or None`;
//   - the 14 s wall-clock backstop (_COMPACT_CAPTURE_BUDGET_DEFAULT_S);
//   - a cold quality cache is scored from the transcript (parseCold), the same
//     as the pre-fanout checkpoint does;
//   - a capture that returns None goes through _redaction_skip_notice, whose
//     custom_patterns_status() writes the redaction status file. A skip notice
//     itself (custom redaction inactive) is only printed when a broken pattern
//     file is in play, which the engine already hands off.
//
// Without a transcript_path the session's file is picked as
// _current_jsonl_for_hook does (quality.InferredCaptureArgs).
//
// Hand-offs, each a branch of compact_capture or _redaction_skip_notice this
// port does not carry: a transcript path that does not resolve yet
// (Path.resolve of a missing file), custom redaction in play.

import (
	"io"
	"os"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// pcCaptureJob is a decided capture.
type pcCaptureJob struct {
	e       *platform.Env
	args    quality.PtQCaptureArgs
	outside bool // the transcript is outside ~/.claude/projects: compact_capture returns None
}

func pcCaptureNativeTo(in map[string]any, trigger string, now time.Time, stderr io.Writer) bool {
	j := pcPlanCapture(in, trigger, now)
	if j == nil {
		return false
	}
	func() {
		defer func() { _ = recover() }() // past the plan nothing can be handed off any more
		j.run(stderr)
	}()
	return true
}

// pcCaptureText is the payload's `x or None` for a str field: ok=false for a
// truthy value that is not a str.
func pcCaptureText(in map[string]any, key string) (string, bool) {
	v := in[key]
	if s, isStr := v.(string); isStr {
		return s, true
	}
	return "", !pyx.PyTruthy(v)
}

func pcPlanCapture(in map[string]any, trigger string, now time.Time) *pcCaptureJob {
	if !platform.PtLocalHost() {
		platform.PtHandOff("not_local")
		return nil
	}
	transcript, ok1 := pcCaptureText(in, "transcript_path")
	sid, ok2 := pcCaptureText(in, "session_id")
	if !ok1 || !ok2 {
		platform.PtHandOff("identity_type")
		return nil
	}
	e, live := quality.PtQualityEnvLive(now)
	if !live {
		platform.PtHandOff("env")
		return nil
	}
	var once sync.Once
	e.RedactStatus = func() { once.Do(func() { redact.WriteRedactStatus(time.Now()) }) }
	j := &pcCaptureJob{e: e}
	if transcript == "" {
		j.args = quality.InferredCaptureArgs(e, sid, trigger)
	} else {
		// A transcript that does not exist yet takes the placeholder checkpoint.
		file, inside := quality.ConfineTranscriptPathOpt(e, transcript, true)
		if !inside {
			// compact_capture returns None before touching any redaction state;
			// the notice then reads it (and writes the status file).
			j.noticeGuard()
			j.outside = true
			return j
		}
		var cache pyx.JsonObj
		if quality.PtQExists(file) {
			cache = quality.PtQReadQualityCache(quality.CachePathFor(e, file))
		}
		j.args = quality.PtQCaptureArgs{Transcript: transcript, SessionID: sid, Trigger: trigger, Cache: cache, ParseCold: true, ResolveMissing: true}
	}
	if quality.CompactCapture(e, j.args, true) == "" {
		j.noticeGuard()
	}
	return j
}

// noticeGuard: _redaction_skip_notice runs after a capture that wrote nothing.
// It prints only when a custom pattern file is broken, and every such state is
// handed off here.
func (j *pcCaptureJob) noticeGuard() {
	if redact.CustomRedactionInPlay() || !quality.PtRedactStatusSure() {
		pyx.PtQFail("redaction skip notice: " + quality.PtRedactStatusWhy())
	}
}

func (j *pcCaptureJob) run(stderr io.Writer) {
	redact.RdCustomReset() // one process = one run in Python
	dl := startPtDeadline(pcCaptureBudgetS, stderr)
	defer cancel(dl)
	if j.outside {
		_ = os.MkdirAll(quality.CheckpointDir(j.e), 0o777) // compact_capture makes it before confining
		j.e.RedactStatus()                                 // only the notice's status read remains
		return
	}
	if quality.CompactCapture(j.e, j.args, false) == "" {
		j.e.RedactStatus()
	}
}

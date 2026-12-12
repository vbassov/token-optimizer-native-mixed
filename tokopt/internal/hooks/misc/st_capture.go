package hookmisc

// st_capture.go: the checkpoint step of the Stop hook, stop_runner's
// _sub_compact_capture_stop: continuity.compact_capture(transcript_path=...,
// session_id=..., trigger="stop") for a payload that carries both identity
// fields. The capture engine is the quality tick's quality.CompactCapture
// (pt_quality_capture.go), planned in a dry run first: whatever it cannot judge
// hands the whole hook to Python before anything is written.
//
// A cold quality cache (no quality-cache-<stem>.json, or one without a score:
// a session whose first call was an Agent, a cache wiped by retention) is
// scored from the transcript, exactly as the PreCompact capture does
// (parseCold, pf_cold.go): _parse_jsonl_for_quality + compute_quality_score. A
// transcript the parser refuses (ParseFailure: empty, unreadable, too large) is
// falsy in Python and the checkpoint renders without a quality block.
//
// Unlike cli.py's compact-capture, stop_runner calls compact_capture directly:
// there is no _redaction_skip_notice and no hook payload read (the runner
// already holds it), so a capture that returns None leaves no trace beyond what
// the engine itself writes.

import (
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// stPlanCapture plans compact_capture(trigger="stop") for a Stop payload: the
// live capture to run later, or nil when Python
// would return None without writing (a transcript outside the projects dir).
func stPlanCapture(transcript, sid string, now time.Time) (run func(), ok bool) {
	if err := platform.CatchSkip(func() { run, ok = stPlanCaptureRaw(transcript, sid, now) }); err != nil {
		platform.HandOff("capture_" + quality.PtQWhyCode(platform.SkipWhy(err)))
		return nil, false
	}
	return run, ok
}

func stPlanCaptureRaw(transcript, sid string, now time.Time) (run func(), ok bool) {
	e, live := quality.PtQualityEnvLive(now)
	if !live {
		platform.HandOff("capture_env")
		return nil, false
	}
	var args quality.PtQCaptureArgs
	if transcript == "" {
		args = quality.InferredCaptureArgs(e, sid, "stop")
	} else {
		file, inside := quality.ConfineTranscriptPathOpt(e, transcript, true)
		if !inside {
			return nil, true
		}
		var cache pyx.Dict
		if quality.PtQExists(file) {
			cache = quality.PtQReadQualityCache(quality.CachePathFor(e, file))
		}
		args = quality.PtQCaptureArgs{Transcript: transcript, SessionID: sid, Trigger: "stop", Cache: cache, ParseCold: true, ResolveMissing: true,
			Confined: file}
	}
	args.Git = quality.NewPtQGitPrefetch() // git runs from the end of the dry run on
	quality.CompactCapture(e, args, true)
	var once sync.Once
	e.RedactStatus = func() { once.Do(func() { redact.WriteStatus(time.Now()) }) }
	return func() {
		defer func() { _ = recover() }() // _run_safely: a failing capture never stops the flush
		quality.CompactCapture(e, args, false)
	}, true
}

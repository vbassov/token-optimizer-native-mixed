package quality

// pt_quality_tick.go: the due quality tick inside the PostToolUse runner:
// quality_cache_gate.main on its
// expired path, in Python's order:
//
//  1. the dashboard-daemon pulse (pt_quality_daemon_windows.go),
//  2. the settings self-heal (a no-op, or a hand-off),
//  3. quality_cache (pt_quality_cache.go, pt_quality_messages.go,
//     pt_quality_ckticks.go): lease, cache write, loop events, second write,
//     the systemMessage on stdout, the checkpoints, lease release,
//  4. the cohort tripwire (pt_quality_tripwire.go).
//
// PtPlanQualityTick is read-only and decides everything that can hand off;
// run does the writes. Nothing here runs unless the throttle marker is at
// least 120 s old: younger is the "not due" fast path, and a marker inside the
// margin (the Python hook would check a little later) is decided at the
// quality handler's turn (pt_quality_margin.go).

import (
	"io"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type PtQTickRun struct {
	e        *platform.Env
	pulse    *PtQPulse
	plan     *PtQCachePlan // nil: quality_cache returns before writing anything
	msgs     PtQTickMessages
	snap     string
	tripwire bool
	late     func() *PtQTickRun // margin band: decides at its turn (nil result: not due or dropped)
}

// PtPlanQualityTick plans a tick whose marker is not idle. nil: hand off. A
// marker inside the margin band becomes a late-deciding tick (pt_quality_margin.go).
func PtPlanQualityTick(in map[string]any, now time.Time) *PtQTickRun {
	switch kind, marker, why := ptQualityMarkerState(in, now); kind {
	case ptQMarkerMargin:
		return ptQMarginTick(in, marker)
	case ptQMarkerOther:
		platform.HandOff("quality_due_" + why)
		return nil
	}
	return ptPlanDueTick(in, now)
}

// ptPlanDueTick plans a tick whose marker is at least 120 s old at now.
func ptPlanDueTick(in map[string]any, now time.Time) *PtQTickRun {
	run, err := platform.SkipValue(func() *PtQTickRun { return ptPlanDueTickRaw(in, now) })
	if err != nil {
		platform.HandOff("quality_due_" + PtQWhyCode(platform.SkipWhy(err)))
		return nil
	}
	return run
}

func ptPlanDueTickRaw(in map[string]any, now time.Time) (run *PtQTickRun) {
	e, ok := PtQualityEnvLive(now)
	if !ok {
		platform.HandOff("quality_due_env")
		return nil
	}
	t := &PtQTickRun{e: e}
	t.pulse = PlanDaemonPulse(e, platform.PluginRoot)
	selfHealIsNoop(e, platform.PluginRoot)

	var transcript any
	if s, isStr := in["transcript_path"].(string); isStr {
		transcript = s
	}
	plan, write, ok := planQualityCache(e, transcript)
	if !ok {
		platform.HandOff("quality_due_plan")
		return nil
	}
	if write {
		t.plan = plan
		t.msgs = PlanTickMessages(e, plan)
	}
	snap, ok := platform.SnapshotDir()
	if !ok {
		pyx.Fail("snapshot dir this port cannot resolve")
	}
	t.snap = snap
	tw, ok := ptQPlanCohortTripwire(snap, platform.Now())
	if !ok {
		pyx.Fail("cohort tripwire sidecar this port cannot judge")
	}
	t.tripwire = tw
	return t
}

// PtQWhyCode turns a hand-off reason into a short log token.
func PtQWhyCode(why string) string {
	var b strings.Builder
	for _, r := range why {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "_"):
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.TrimRight(b.String(), "_")
}

// run is the handler body: it returns the stdout of quality_cache.
func (t *PtQTickRun) Run(r *PtRun) string {
	if t.late != nil {
		if t = t.late(); t == nil {
			return ""
		}
	}
	e := t.e
	e.RedactStatus = r.RedactStatus
	remaining := r.Dl.Remaining
	if t.pulse != nil {
		RunDaemonPulse(e, t.pulse, remaining)
	}
	out := ""
	if t.plan != nil {
		out = t.runQualityCache(r, remaining)
	}
	if t.tripwire {
		ptQRunCohortTripwire(t.snap, remaining)
	}
	return out
}

func (t *PtQTickRun) runQualityCache(r *PtRun, remaining func() float64) string {
	e, p := t.e, t.plan
	lease := p.Lock(e, remaining, func(s string) { _, _ = io.WriteString(r.Stderr, s) })
	if lease == nil {
		return ""
	}
	defer lease.Release()
	// One write, of the tick's final state: with messages, the result plus
	// their bookkeeping (msgs.Result), which earlier was a second write of the
	// whole cache (each ~30 ms and 7 MB of garbage for a 900 KB cache).
	// Markers, events, nudge rows and the print still run after it.
	if !PtQWriteQualityCache(e.CacheDir, p.CachePath, p.MarkerPath, t.msgs.Written(p)) {
		return ""
	}
	for _, m := range t.msgs.Markers {
		m.Run()
	}
	if len(t.msgs.Events) > 0 {
		r.RedactStatus() // _log_compression_event's first redaction writes the status file
	}
	for _, ev := range t.msgs.Events {
		RunCompressionEvent(e, ev)
	}
	RecordNudges(e, p.SessionID, t.msgs.Nudges)
	if t.msgs.Stderr != "" {
		_, _ = io.WriteString(r.Stderr, t.msgs.Stderr)
	}
	if t.msgs.checkpoints != nil {
		defer t.msgs.checkpoints() // after the print, before the lease is released
	}
	return t.msgs.Stdout
}

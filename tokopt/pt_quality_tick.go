package main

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
// ptPlanQualityTick is read-only and decides everything that can hand off;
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

type ptQTickRun struct {
	e        *platform.Env
	pulse    *ptQPulse
	plan     *ptQCachePlan // nil: quality_cache returns before writing anything
	msgs     ptQTickMessages
	snap     string
	tripwire bool
	late     func() *ptQTickRun // margin band: decides at its turn (nil result: not due or dropped)
}

// ptPlanQualityTick plans a tick whose marker is not idle. nil: hand off. A
// marker inside the margin band becomes a late-deciding tick (pt_quality_margin.go).
func ptPlanQualityTick(in map[string]any, now time.Time) *ptQTickRun {
	switch kind, marker, why := ptQualityMarkerState(in, now); kind {
	case ptQMarkerMargin:
		return ptQMarginTick(in, marker)
	case ptQMarkerOther:
		platform.PtHandOff("quality_due_" + why)
		return nil
	}
	return ptPlanDueTick(in, now)
}

// ptPlanDueTick plans a tick whose marker is at least 120 s old at now.
func ptPlanDueTick(in map[string]any, now time.Time) *ptQTickRun {
	run, err := platform.SkipValue(func() *ptQTickRun { return ptPlanDueTickRaw(in, now) })
	if err != nil {
		platform.PtHandOff("quality_due_" + ptQWhyCode(platform.SkipWhy(err)))
		return nil
	}
	return run
}

func ptPlanDueTickRaw(in map[string]any, now time.Time) (run *ptQTickRun) {
	e, ok := ptQualityEnvLive(now)
	if !ok {
		platform.PtHandOff("quality_due_env")
		return nil
	}
	t := &ptQTickRun{e: e}
	t.pulse = planDaemonPulse(e, platform.PtPluginRoot)
	selfHealIsNoop(e, platform.PtPluginRoot)

	var transcript any
	if s, isStr := in["transcript_path"].(string); isStr {
		transcript = s
	}
	plan, write, ok := planQualityCache(e, transcript)
	if !ok {
		platform.PtHandOff("quality_due_plan")
		return nil
	}
	if write {
		t.plan = plan
		t.msgs = planTickMessages(e, plan)
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		pyx.PtQFail("snapshot dir this port cannot resolve")
	}
	t.snap = snap
	tw, ok := ptQPlanCohortTripwire(snap, platform.PtNow())
	if !ok {
		pyx.PtQFail("cohort tripwire sidecar this port cannot judge")
	}
	t.tripwire = tw
	return t
}

// ptQWhyCode turns a hand-off reason into a short log token.
func ptQWhyCode(why string) string {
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
func (t *ptQTickRun) run(r *ptRun) string {
	if t.late != nil {
		if t = t.late(); t == nil {
			return ""
		}
	}
	e := t.e
	e.RedactStatus = r.redactStatus
	remaining := r.dl.remaining
	if t.pulse != nil {
		runDaemonPulse(e, t.pulse, remaining)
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

func (t *ptQTickRun) runQualityCache(r *ptRun, remaining func() float64) string {
	e, p := t.e, t.plan
	lease := p.lock(e, remaining, func(s string) { _, _ = io.WriteString(r.stderr, s) })
	if lease == nil {
		return ""
	}
	defer lease.Release()
	if !ptQWriteQualityCache(e.CacheDir, p.cachePath, p.markerPath, p.result) {
		return ""
	}
	for _, m := range t.msgs.markers {
		m.run()
	}
	if len(t.msgs.events) > 0 {
		r.redactStatus() // _log_compression_event's first redaction writes the status file
	}
	for _, ev := range t.msgs.events {
		runCompressionEvent(e, ev)
	}
	if t.msgs.secondWrite {
		ptQWriteQualityCache(e.CacheDir, p.cachePath, p.markerPath, t.msgs.result)
	}
	recordNudges(e, p.sessionID, t.msgs.nudges)
	if t.msgs.stderr != "" {
		_, _ = io.WriteString(r.stderr, t.msgs.stderr)
	}
	if t.msgs.checkpoints != nil {
		defer t.msgs.checkpoints() // after the print, before the lease is released
	}
	return t.msgs.stdout
}

package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// upsBoot is the planned recovery run.
type upsBoot struct {
	run    *checkpoint.PcPost // nil with sj: planned at run time
	marker string             // the quality-cache-force once-per-session marker ("" = none)
	sj     string             // the transcript found by identity ("" = the payload named it)
}

// bootMarker is the recovery run's once-per-session marker; done means it
// exists, so the run returns at its check.
func (t *upsTick) bootMarker(in map[string]any) (marker string, done bool) {
	switch v := in["session_id"].(type) {
	case string:
		if m, ok := quality.OnceMarker(t.e, "quality-cache-force", v); ok {
			marker = m
		}
	case nil:
	default:
		if pyx.PyTruthy(v) {
			pyx.PtQFail("session_id of an unusual type")
		}
	}
	return marker, marker != "" && quality.PtQExists(marker)
}

// planBootRetry plans `_sub_quality_cache_force` for the case that the first
// attempt left the cache missing. The run reuses the first attempt's plan: a
// bootstrap has no previous cache, so both attempts compute the same result.
func (t *upsTick) planBootRetry(in map[string]any) {
	marker, done := t.bootMarker(in)
	if done {
		return
	}
	f := &checkpoint.PcPost{E: t.e, Plan: t.plan, Bootstrap: true, Msgs: t.msgs}
	f.PlanFollow()
	quality.TickCheckpoints(t.e, t.plan, f.FinalResult, f.FinalWrite, true) // a capture this port cannot build hands off now
	t.retry = &upsBoot{run: f, marker: marker}
}

// planBootByIdentity records the recovery run of a prompt without
// transcript_path. The plan made here is only the hand-off check.
func (t *upsTick) planBootByIdentity(in map[string]any, sj, cachePath string) {
	marker, done := t.bootMarker(in)
	if done {
		return
	}
	hookmisc.PlanForced(t.e, sj, cachePath)
	t.retry = &upsBoot{marker: marker, sj: sj}
}

// lockLease takes the lease of the --warn call: the 2 s bootstrap lease when
// the cache is missing, the short refresh lease otherwise.
func (t *upsTick) lockLease(remaining func() float64, stderr *strings.Builder) *platform.PtLease {
	if !t.bootstrap {
		return t.plan.Lock(t.e, remaining, func(s string) { stderr.WriteString(s) })
	}
	return (&checkpoint.PcPost{E: t.e, Plan: t.plan, Bootstrap: true}).Lock(remaining, stderr)
}

// cacheWrittenByOther is quality_cache's double-checked read: a bootstrap that
// waited for the lease finds the cache another process just wrote.
func (t *upsTick) cacheWrittenByOther() bool {
	p := t.plan
	return quality.PtQExists(p.CachePath) && len(quality.PtQReadQualityCache(p.CachePath)) > 0
}

// runBootRetry is the runner's recovery branch: only when the cache it looks at
// is still missing after the --warn call.
func (t *upsTick) runBootRetry(r *quality.PtRun, stderr *strings.Builder) string {
	b := t.retry
	if b == nil {
		return ""
	}
	run := b.run
	switch {
	case b.sj != "":
		func() {
			defer func() { _ = recover() }() // past the plan nothing can be handed off
			t.e.Now = time.Now()             // the second call stamps its own timestamp
			run = hookmisc.PlanForced(t.e, b.sj, quality.CachePathFor(t.e, b.sj))
		}()
	case t.plan == nil || quality.PtQExists(t.plan.CachePath):
		return ""
	}
	if run == nil {
		return ""
	}
	p := run.Plan
	var out, diag strings.Builder
	run.Run(r, &out, &diag)
	if diag.Len() > 0 {
		stderr.WriteString("--- quality-cache --force (bootstrap) ---\n" + diag.String())
	}
	// `score is not None`: this run wrote the cache (its timestamp is in it).
	if b.marker != "" && quality.PtQExists(p.CachePath) {
		got := pyx.PtQGet(quality.PtQReadQualityCache(p.CachePath), "timestamp", nil)
		if got != nil && got == pyx.PtQGet(p.Result, "timestamp", nil) {
			if os.MkdirAll(filepath.Dir(b.marker), 0o777) == nil {
				_ = os.WriteFile(b.marker, []byte(`{"ts": `+pyx.Itoa64(time.Now().UnixMilli())+`}`), 0o666)
			}
		}
	}
	return out.String()
}

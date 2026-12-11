package quality

// pt_quality_ckticks.go: the checkpoint decisions at the end of
// quality_cache (quality_archive.py 5576-5590): _maybe_progressive_checkpoint,
// _maybe_checkpoint_on_quality_or_milestone, _checkpoint_cooldown_remaining and
// _record_checkpoint_metadata.
//
// TickCheckpoints is one function for both phases. Dry (the plan) simulates
// the cache file in memory and builds each checkpoint without writing, so
// whatever hands off does so before the tick writes anything; exec (the run)
// takes the same decisions and does the writes.
//
// Dry assumes every checkpoint write works; exec takes each decision from the
// live result, as Python does, so a failed write behaves as it does there.

import (
	"slices"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ptQProgressiveBands = []int64{20, 35, 50, 65, 80}
var ptQQualityCheckpointThresholds = []int64{80, 70, 50, 40}

// progressiveEnabled is _PROGRESSIVE_ENABLED.
func progressiveEnabled(e *platform.Env) bool {
	v, set := e.Getenv("TOKEN_OPTIMIZER_PROGRESSIVE_CHECKPOINTS")
	return !set || (v != "0" && v != "false" && v != "no" && v != "off")
}

func PtQEpoch(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// CooldownRemaining is _checkpoint_cooldown_remaining(result).
func CooldownRemaining(e *platform.Env, result pyx.Dict, now time.Time) int64 {
	cd := IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_COOLDOWN_SECONDS", 90)
	last := pyx.DictGetOr(result, "last_checkpoint_epoch", nil)
	if !pyx.PtQTruthy(last) {
		return 0
	}
	n, ok := pyx.NumOf(last)
	if !ok {
		return 0 // TypeError
	}
	v := pyx.SubN(pyx.AddN(n, pyx.I(cd)), pyx.Fl(PtQEpoch(now)))
	f := v.Float()
	if f != f {
		return 0 // ValueError
	}
	if f-f != 0 {
		pyx.Fail("int() of an infinite cooldown (OverflowError is not caught)")
	}
	r := PtQIntTrunc(v)
	return max(0, r)
}

// TickCheckpoints is the tail of quality_cache for result (the dict as the
// last statement before the progressive checkpoint left it) and written (the
// quality cache file's content at that point).
func TickCheckpoints(e *platform.Env, p *PtQCachePlan, result, written pyx.Dict, dry bool) {
	result = PtQDeepCopy(result).(pyx.Dict)
	cur := PtQDeepCopy(written).(pyx.Dict)
	now := func() time.Time {
		if dry {
			return e.Now
		}
		return time.Now()
	}
	set := func(k string, v any) { result = JsonObjSet(result, k, v) }
	write := func() {
		if dry {
			cur = PtQDeepCopy(result).(pyx.Dict)
			return
		}
		PtQWriteQualityCache(e.CacheDir, p.CachePath, p.MarkerPath, result)
	}
	record := func(trigger, cpPath string, fill, score any) {
		set("last_checkpoint_epoch", int64(PtQEpoch(now())))
		set("last_checkpoint_trigger", trigger)
		set("last_checkpoint_path", cpPath)
		if fill != nil {
			set("last_checkpoint_fill_pct", pyx.RoundN(pyx.MustNum(fill), 1).Value())
		}
		if score != nil {
			set("last_checkpoint_quality_score", pyx.RoundN(pyx.MustNum(score), 1).Value())
		}
		write()
	}
	sid := PtQStemOf(p.Filepath)
	capture := func(trigger string, fill, score any) string {
		return CompactCapture(e, PtQCaptureArgs{Transcript: p.Filepath, SessionID: sid, Trigger: trigger,
			FillPct: fill, QualityScore: score, Cache: cur}, dry)
	}
	listOf := func(key string) []any {
		v := pyx.DictGetOr(result, key, []any{})
		l, ok := v.([]any)
		if !ok {
			pyx.Fail(key + " that is not a list")
		}
		return l
	}

	// Progressive checkpoints (v3.0)
	if progressiveEnabled(e) && pyx.GT(pyx.MustNum(pyx.DictGetOr(result, "fill_pct", int64(0))), pyx.I(0)) {
		fill := pyx.DictGetOr(result, "fill_pct", nil)
		fillN := pyx.MustNum(fill)
		if p.Filepath != "" && !pyx.LE(fillN, pyx.I(0)) {
			captured := listOf("progressive_bands_captured")
			if CooldownRemaining(e, result, now()) <= 0 {
				target := int64(-1)
				for i := len(ptQProgressiveBands) - 1; i >= 0; i-- {
					band := ptQProgressiveBands[i]
					if pyx.GE(fillN, pyx.I(band)) && !ptQListHasInt(captured, band) {
						target = band
						break
					}
				}
				if target >= 0 {
					t0 := now()
					trigger := "progressive-" + strconv.FormatInt(target, 10)
					cp := capture(trigger, fill, nil)
					elapsed := int64(0)
					if !dry {
						elapsed = int64(now().Sub(t0).Seconds() * 1000)
					}
					if cp != "" {
						bands := append([]any(nil), captured...)
						for _, band := range ptQProgressiveBands {
							if band <= target && !ptQListHasInt(bands, band) {
								bands = append(bands, band)
							}
						}
						slices.SortStableFunc(bands, func(a, b any) int {
							x, y := pyx.MustNum(a), pyx.MustNum(b)
							switch {
							case pyx.LT(x, y):
								return -1
							case pyx.LT(y, x):
								return 1
							}
							return 0
						})
						set("progressive_bands_captured", bands)
						set("progressive_last_checkpoint", cp)
						set("progressive_capture_ms", elapsed)
						record(trigger, cp, fill, pyx.DictGetOr(result, "score", nil))
					}
				}
			}
		}
	}

	// Quality thresholds and edit-batch milestones.
	if p.Filepath == "" {
		return
	}
	score := pyx.DictGetOr(result, "score", nil)
	fill := pyx.DictGetOr(result, "fill_pct", nil)
	cooldown := CooldownRemaining(e, result, now())
	qualityCaptured := listOf("quality_thresholds_captured")
	if score != nil && cooldown <= 0 {
		sn := pyx.MustNum(score)
		for _, th := range ptQQualityCheckpointThresholds {
			if pyx.LT(sn, pyx.I(th)) && !ptQListHasInt(qualityCaptured, th) {
				trigger := "quality-" + strconv.FormatInt(th, 10)
				cp := capture(trigger, fill, score)
				if cp != "" {
					qc := append(append([]any(nil), qualityCaptured...), th)
					slices.SortStableFunc(qc, func(a, b any) int {
						x, y := pyx.MustNum(a), pyx.MustNum(b)
						switch {
						case pyx.LT(y, x):
							return -1
						case pyx.LT(x, y):
							return 1
						}
						return 0
					})
					set("quality_thresholds_captured", qc)
					record(trigger, cp, fill, score)
					return
				}
				break
			}
		}
	}

	writes := int64(len(p.Qd.Writes))
	files := map[string]bool{}
	for _, w := range p.Qd.Writes {
		if w.Path != "" {
			files[w.Path] = true
		}
	}
	unique := int64(len(files))
	marker, ok := pyx.DictGetOr(result, "edit_batch_marker", pyx.Dict{}).(pyx.Dict)
	if !ok {
		pyx.Fail("edit_batch_marker that is not a dict")
	}
	markerWrites, ok1 := ptQIntOrZero(pyx.DictGetOr(marker, "write_count", int64(0)))
	markerFiles, ok2 := ptQIntOrZero(pyx.DictGetOr(marker, "unique_file_count", int64(0)))
	if !ok1 || !ok2 {
		pyx.Fail("edit_batch_marker with a non-integer count")
	}
	writeDelta, fileDelta := writes-markerWrites, unique-markerFiles
	if cooldown <= 0 && (writeDelta >= IntEnv(e, "TOKEN_OPTIMIZER_EDIT_BATCH_WRITE_THRESHOLD", 4) ||
		fileDelta >= IntEnv(e, "TOKEN_OPTIMIZER_EDIT_BATCH_FILE_THRESHOLD", 3)) {
		trigger := "milestone-edit-batch"
		cp := capture(trigger, fill, score)
		if cp != "" {
			stats := pyx.Dict{{K: "write_count", V: writes}, {K: "unique_file_count", V: unique}}
			set("edit_batch_marker", stats)
			log := append([]any(nil), listOf("milestone_history")...)
			log = append(log, pyx.Dict{{K: "trigger", V: trigger}, {K: "write_count", V: writes}, {K: "unique_file_count", V: unique},
				{K: "timestamp", V: PtQUTCISO(now())}})
			if len(log) > 10 {
				log = log[len(log)-10:]
			}
			set("milestone_history", log)
			record(trigger, cp, fill, score)
		}
	}
}

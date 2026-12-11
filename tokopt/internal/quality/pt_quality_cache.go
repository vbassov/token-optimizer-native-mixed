package main

// pt_quality_cache.go: the cache, throttle and lease part of the due quality
// tick, ported from
// skills/token-optimizer/scripts/_measure/quality_archive.py quality_cache
// (5188-5409) for the PostToolUse call quality_cache_gate makes
// (throttle_seconds=120, quiet=True, pure_time_throttle=True, force=False,
// warn=False, post_compact=False), _quality_cache_path_for /
// _quality_cache_throttle_marker (3608-3632), _read_quality_cache (4091),
// _write_quality_cache (3970-4005), _acquire_quality_lock /
// _release_quality_lock (5148-5185), _settled_compactions /
// _quality_scores_comparable (4467-4490) and _CARRY_KEYS.
//
// planQualityCache is read-only: it decides whether Python would write
// anything and builds the exact result dict. The writes (lease, cache file,
// throttle marker) happen in (*ptQCachePlan).write. Python computes under the
// lease; the port computes first and writes under it, which only changes
// which of two concurrent ticks wins (each write is a complete result).

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ptQThrottleSeconds    = 120
	ptQCompactBumpWindowS = 60
)

var ptQCarryKeys = []string{"_nudge_fill_pct_at_fire", "_nudge_fire_epoch", "_nudge_count", "_nudge_last_epoch",
	"_nudge_previous_score", "_fresh_nudge_fired", "_loop_warning_count", "progressive_bands_captured",
	"_last_fill_warn_level", "_last_tool_call_warn_level", "_warn_count", "_warn_last_epoch", "_warn_last_band",
	"_context_advisory_fired"}

// ptQCachePlan is a tick that writes: the result to store and where.
type ptQCachePlan struct {
	cachePath  string
	markerPath string
	leasePath  string
	filepath   string         // the transcript (Path(session_jsonl))
	sessionID  string         // Path(cache_path).stem without "quality-cache-"
	prev       pyx.JsonObj    // prev_result
	qd         *ptQualityData // quality_data after the score
	result     pyx.JsonObj
}

// ptQStemOf is Path(p).stem for the paths this port resolves (refused when
// pathlib could split the suffix differently).
func ptQStemOf(p string) string {
	if strings.HasSuffix(p, ".") || strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`) {
		pyx.PtQFail("path whose stem pathlib may split differently")
	}
	for _, part := range platform.PathParts(p) {
		if part == "." || part == ".." {
			pyx.PtQFail("path with . or .. parts")
		}
	}
	return platform.PathStem(p)
}

func cachePathFor(e *platform.Env, transcript string) string {
	return filepath.Join(e.CacheDir, "quality-cache-"+ptQStemOf(transcript)+".json")
}

// throttleMarkerFor is _quality_cache_throttle_marker(cache_path=cache_path).
func throttleMarkerFor(e *platform.Env, cachePath string) string {
	identity := strings.TrimPrefix(platform.PathStem(cachePath), "quality-cache-")
	if identity == "" {
		return filepath.Join(e.CacheDir, ".quality-cache-throttle")
	}
	var b strings.Builder
	n := 0
	for _, r := range identity {
		if n == 128 {
			break
		}
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		n++
	}
	return filepath.Join(e.CacheDir, ".quality-cache-throttle-"+b.String())
}

// ptQExists is Path.exists().
func ptQExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// readQualityCache is _read_quality_cache: the decoded JSON, or {} (the
// caller requires a dict, as quality_cache's .get calls do).
func ptQReadQualityCache(path string) pyx.JsonObj {
	f := platform.PtQReadJSON(path, false)
	switch f.State {
	case platform.JsonFileMissing, platform.JsonFileNotRegular, platform.JsonFileReadError, platform.JsonFileBadJSON:
		return pyx.JsonObj{}
	case platform.JsonFileBadUTF8:
		pyx.PtQFail("quality cache that is not UTF-8") // a ValueError quality_cache does not catch
	}
	o, ok := f.V.(pyx.JsonObj)
	if !ok {
		if !pyx.PtQTruthy(f.V) {
			return pyx.JsonObj{} // `x or {}`
		}
		pyx.PtQFail("quality cache that is not a dict")
	}
	return o
}

// ptQIntOrZero is int(v or 0) where a TypeError/ValueError/OverflowError
// means "unknown" (ok=false).
func ptQIntOrZero(v any) (int64, bool) {
	if !pyx.PtQTruthy(v) {
		return 0, true
	}
	switch x := v.(type) {
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.PtQFail("int() of an unusual str")
		}
		return n, valid
	case []any, pyx.JsonObj:
		return 0, false
	}
	n := pyx.PtQMustNum(v)
	if n.IsF {
		if n.F != n.F || n.F-n.F != 0 {
			return 0, false
		}
		if math.Abs(n.F) >= 9.2e18 {
			pyx.PtQFail("int() beyond int64")
		}
		return pyx.TruncInt(n.F), true
	}
	return n.I, true
}

// ptQFloatOrZero is float(v or 0); ok=false where Python raises.
func ptQFloatOrZero(v any) (float64, bool) {
	if !pyx.PtQTruthy(v) {
		return 0, true
	}
	f, st := pyx.FloatAny(v)
	return f, st == pyx.FloatOK
}

// settledCompactions is _settled_compactions(parsed, prev_result, post_compact).
func settledCompactions(e *platform.Env, parsed int64, prev pyx.JsonObj, postCompact bool) int64 {
	pc, ok1 := ptQIntOrZero(pyx.PtQGet(prev, "compactions", int64(0)))
	last, ok2 := ptQFloatOrZero(pyx.PtQGet(prev, "_compact_bumped_at", nil))
	if !ok1 || !ok2 {
		return 0
	}
	pc, parsed = max(0, pc), max(0, parsed)
	now := float64(e.Now.UnixNano()) / 1e9
	if pc > parsed && 0 <= now-last && now-last < ptQCompactBumpWindowS {
		return pc
	}
	if postCompact {
		return parsed + 1
	}
	return parsed
}

// ptQScoresComparable is _quality_scores_comparable(prev_result, result).
func ptQScoresComparable(prev, result pyx.JsonObj) bool {
	pv, ok := pyx.JsonObjGet(prev, "score_version")
	if !ok || pv == nil {
		return false
	}
	rv := pyx.PtQGet(result, "score_version", int64(3))
	if s, isStr := pv.(string); isStr {
		r, rIsStr := rv.(string)
		return rIsStr && r == s
	}
	a, okA := pyx.PtQNumOf(pv)
	b, okB := pyx.PtQNumOf(rv)
	if !okA || !okB {
		pyx.PtQFail("score_version of an unusual type")
	}
	return !pyx.LT(a, b) && !pyx.LT(b, a)
}

// ptQUTCISO is datetime.now(timezone.utc).isoformat().
func ptQUTCISO(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += "." + strconv.Itoa(1_000_000 + us)[1:]
	}
	return s + "+00:00"
}

// ptQPathName is Path(p).name on Windows.
func ptQPathName(p string) string {
	p = strings.TrimRight(p, `\/`)
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		p = p[i+1:]
	}
	if len(p) == 2 && p[1] == ':' {
		return ""
	}
	return p
}

// ptQTranscriptHash names one exact transcript without storing its path, so a
// reader that finds a cache under the transcript's file name can tell it from a
// same-named transcript in another project. The status line (statusline.js
// transcriptHash) and status-bar's lookup for the desktop band (dbSbarQuality)
// hash the path the host hands them the same way: separators as "/", ASCII letters in
// lower case (Windows paths compare without case), SHA-256, first 32 hex digits.
func ptQTranscriptHash(p string) string {
	b := []byte(p)
	for i, c := range b {
		switch {
		case c == '\\':
			b[i] = '/'
		case 'A' <= c && c <= 'Z':
			b[i] = c + ('a' - 'A')
		}
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:32]
}

// planQualityCache is quality_cache(...) up to and including the result it
// would write. write=false: Python returns before writing anything. ok=false:
// hand the tick to Python.
func planQualityCache(e *platform.Env, transcriptPath any) (plan *ptQCachePlan, write, ok bool) {
	if platform.CatchSkip(func() { plan, write = planQualityCacheRaw(e, transcriptPath) }) != nil {
		return nil, false, false
	}
	return plan, write, true
}

func planQualityCacheRaw(e *platform.Env, transcriptPath any) (*ptQCachePlan, bool) {
	sj, isStr := transcriptPath.(string)
	if !isStr || sj == "" {
		pyx.PtQFail("no transcript_path: quality_cache would search the session jsonl by id")
	}
	if !ptQExists(sj) {
		return nil, false // filepath None: the global cache is never written by a throttle-only tick
	}
	cachePath := cachePathFor(e, sj)
	cst, err := os.Stat(cachePath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			pyx.PtQFail("quality cache stat error")
		}
		return nil, false // a throttle-only tick never bootstraps the cache
	}
	if e.Now.Sub(cst.ModTime()).Seconds() < ptQThrottleSeconds {
		return nil, false
	}
	return planQualityCacheBody(e, sj, cachePath), true
}

// planQualityCacheBody is the recompute of quality_cache once its gate has let
// the call through (the transcript sj exists and cachePath is its cache file):
// the result it would write. The PostToolUse tick gates on the cache's age
// alone (planQualityCacheRaw); UserPromptSubmit gates on age OR a newer
// transcript and calls this directly.
func planQualityCacheBody(e *platform.Env, sj, cachePath string) *ptQCachePlan {
	return planQualityCacheBodyOpts(e, sj, cachePath, false)
}

// planQualityCacheBodyOpts is planQualityCacheBody for quality_cache(post_compact=...):
// the PostCompact hook counts the compaction it reports (pc_post.go).
func planQualityCacheBodyOpts(e *platform.Env, sj, cachePath string, postCompact bool) *ptQCachePlan {
	now := e.Now
	prev := ptQReadQualityCache(cachePath)
	cp, _ := pyx.JsonObjGet(prev, "_quality_checkpoint")
	var checkpoint any
	if pyx.PtQTruthy(cp) {
		checkpoint = cp
	}
	qd, reason := parseJSONLForQualityRaw(e, sj, checkpoint)
	var parsedCompactions int64
	if qd == nil {
		count, ok1 := ptQIntOrZero(pyx.PtQGet(prev, "compactions", int64(0)))
		bumpedAt, ok2 := ptQFloatOrZero(pyx.PtQGet(prev, "_compact_bumped_at", int64(0)))
		if !ok1 || !ok2 {
			count, bumpedAt = 0, 0
		}
		count = max(0, count)
		if postCompact && ptQEpoch(now)-bumpedAt > ptQCompactBumpWindowS {
			count++
		}
		if reason == "" {
			reason = "unreadable"
		}
		lms, has := pyx.JsonObjGet(prev, "last_measured_score")
		if !has {
			lms = pyx.PtQGet(prev, "score", int64(100))
		}
		qd = &ptQualityData{Compactions: count, Unmeasured: true, LastMeasuredScore: lms,
			HasLastMeasuredScore: true, ParseReason: &reason}
	} else {
		parsedCompactions = qd.Compactions
		bump := postCompact && !recentCompactBoundary(e, sj)
		qd.Compactions = settledCompactions(e, qd.Compactions, prev, bump)
	}
	sessionID := strings.Replace(platform.PathStem(cachePath), "quality-cache-", "", 1)
	result := computeQualityScoreRaw(e, qd, sessionID)

	set := func(k string, v any) { result = jsonObjSet(result, k, v) }
	set("_quality_checkpoint", qd.QualityCheckpoint)
	if qd.ParseReason != nil {
		set("parse_reason", *qd.ParseReason)
	} else {
		set("parse_reason", nil)
	}
	measured, _ := pyx.JsonObjGet(result, "measured")
	if measured == true {
		score, _ := pyx.JsonObjGet(result, "score")
		set("last_measured_score", score)
	} else {
		set("last_measured_score", qd.LastMeasuredScore)
	}
	for _, k := range ptQCarryKeys {
		if v, inPrev := pyx.JsonObjGet(prev, k); inPrev {
			if _, inRes := pyx.JsonObjGet(result, k); !inRes {
				set(k, v)
			}
		}
	}
	set("total_messages", int64(len(qd.Messages)))
	set("decisions_found", int64(len(qd.Decisions)))
	bumped := false
	if postCompact {
		// post_compact and result["compactions"] > max(int(parsed or 0), _prev_compactions)
		prevCompactions, ok := ptQIntOrZero(pyx.PtQGet(prev, "compactions", int64(0)))
		if !ok {
			prevCompactions = 0
		}
		if pyx.GT(pyx.PtQMustNum(pyx.PtQGet(result, "compactions", nil)), pyx.I(max(parsedCompactions, prevCompactions))) {
			set("_compact_bumped_at", ptQEpoch(now))
			bumped = true
		}
	}
	if v := pyx.PtQGet(prev, "_compact_bumped_at", nil); !bumped && pyx.PtQTruthy(v) {
		set("_compact_bumped_at", v)
	}
	var turns int64
	for _, m := range qd.Messages {
		if m.Role == "user" {
			turns++
		}
	}
	set("turns", turns)
	set("timestamp", ptQUTCISO(now))
	set("session_file", ptQPathName(sj))
	set("transcript_hash", ptQTranscriptHash(sj))
	if qd.Model != nil {
		set("model", *qd.Model)
	} else {
		set("model", nil)
	}
	set("topic", nil)
	breakdown, _ := pyx.PtQGet(result, "breakdown", pyx.JsonObj{}).(pyx.JsonObj)
	cfd, _ := pyx.PtQGet(breakdown, "context_fill_degradation", pyx.JsonObj{}).(pyx.JsonObj)
	set("degradation_band", pyx.PtQGet(cfd, "band", ""))
	set("fill_pct", pyx.PtQGet(cfd, "fill_pct", int64(0)))
	mcw := pyx.PtQGet(cfd, "model_context_window", nil)
	if !pyx.PtQTruthy(mcw) {
		w, _ := detectContextWindow(e)
		mcw = w
	}
	set("model_context_window", mcw)
	src := pyx.PtQGet(cfd, "model_context_window_source", nil)
	if !pyx.PtQTruthy(src) {
		_, s := detectContextWindow(e)
		src = s
	}
	set("model_context_window_source", src)
	set("context_window_contradicted", pyx.PtQTruthy(pyx.PtQGet(cfd, "window_contradicted", nil)))
	if !ptQScoresComparable(prev, result) {
		result = ptQPyObjDel(result, "_nudge_previous_score")
	}
	tel := statusTelemetryRaw(e, sj, pyx.PtQGet(prev, "_status_telemetry", nil))
	set("_status_telemetry", tel)
	set("session_start_ts", pyx.PtQGet(tel, "started", nil))
	set("active_agents", pyx.PtQGet(tel, "agents", []any{}))
	total := pyx.PtQMustNum(pyx.PtQGet(tel, "total_input", int64(0)))
	if total.Truthy() {
		set("cache_hit_rate", pyx.RoundN(pyx.DivN(pyx.PtQMustNum(pyx.PtQGet(tel, "cache_read", int64(0))), total), 3).Value())
	} else {
		set("cache_hit_rate", int64(0))
	}
	return &ptQCachePlan{cachePath: cachePath, markerPath: throttleMarkerFor(e, cachePath),
		leasePath: strings.TrimSuffix(cachePath, filepath.Ext(cachePath)) + ".qlease", filepath: sj,
		sessionID: sessionID, prev: prev, qd: qd, result: result}
}

// ptQPyObjDel is d.pop(key, None).
func ptQPyObjDel(o pyx.JsonObj, key string) pyx.JsonObj {
	for i, kv := range o {
		if kv.K == key {
			return append(append(pyx.JsonObj(nil), o[:i]...), o[i+1:]...)
		}
	}
	return o
}

// lock is _acquire_quality_lock(cache_path, acquire_timeout) for a refresh
// (the cache exists): the lease, or nil with Python's stderr breadcrumb.
func (p *ptQCachePlan) lock(e *platform.Env, remaining func() float64, stderr func(string)) *platform.PtLease {
	timeout := 0.15
	if raw, set := e.Getenv("TOKEN_OPTIMIZER_QUALITY_LOCK_TIMEOUT"); set && pyx.StripSpace(raw) != "" {
		if f, valid, sure := pyx.ParseFloatStr(pyx.StripSpace(raw)); sure && valid {
			timeout = f
		} else {
			stderr("[Token Optimizer] Warning: invalid TOKEN_OPTIMIZER_QUALITY_LOCK_TIMEOUT, using default 0.15\n")
		}
	}
	l := platform.NewPtLeaseOS(p.leasePath, max(0, timeout), true)
	l.Deadline = platform.PtLeaseDeadline(remaining)
	if l.Acquire() {
		return l
	}
	stem := platform.PathStem(p.cachePath)
	if n := pyx.RuneLen(stem); n > 8 {
		stem = pyx.RuneSliceFrom(stem, n-8)
	}
	var b strings.Builder
	for _, r := range stem {
		if r < 0x80 && (r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '-') {
			b.WriteRune(r)
		}
	}
	stderr("[Token Optimizer] quality-cache: lease busy, served stale score for session ..." + b.String() + "\n")
	return nil
}

// writeQualityCache is _write_quality_cache(cache_path, result).
func ptQWriteQualityCache(cacheDir, cachePath, markerPath string, result pyx.JsonObj) bool {
	if err := os.MkdirAll(cacheDir, 0o777); err != nil {
		return false
	}
	if platform.WriteStringAtomic(cachePath, pyx.JsonDumps(result, true, false), 0o600) != nil {
		return false
	}
	ptQTouch(markerPath)
	return true
}

// ptQTouch is Path.touch() (errors ignored, as the caller does).
func ptQTouch(p string) {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o666)
	if err != nil {
		return
	}
	_ = f.Close()
	now := time.Now()
	_ = os.Chtimes(p, now, now)
}

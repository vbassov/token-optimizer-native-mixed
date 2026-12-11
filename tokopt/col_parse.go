package main

// col_parse.go (P2): sessions._parse_session_jsonl(path) for `tokopt collect`,
// in process: the native "session" projection + transcript.ComputeSession
// (compute.go / session.go) with the context of col_ctx.go, the
// need_models rounds of native_compute._prepare_specs (_MODEL_ROUNDS_MAX),
// and the topic step of native_compute.session (native_compute.py:415-435)
// done natively: sessions._extract_topic (286-331), quality_archive.
// _task_user_text / _command_task_text (146-220), runtime._strip_ansi
// (566-574) and credential_patterns.redact_credentials (redact.go).
//
// Also the request-usage helpers P3 merges with: _empty_model_buckets (455),
// _net_request_is_empty (461), _request_local_day (444),
// _aggregate_request_usage (469-531), _daily_usage_from_merged (1786-1803)
// and trends._compute_call_gap_stats (as session.go's gapStats).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
	"github.com/valyala/fastjson"
)

const colModelRoundsMax = 3 // native_compute._MODEL_ROUNDS_MAX

type colParseKey struct {
	path, ws, we string
	size, mtime  int64
}

// colParseMemo is _parse_session_jsonl_cache (per process).
var colParseMemo = map[colParseKey]pyx.JsonObj{}

// colPathKey is native_index._key(path): normcase(abspath(path)).
func colPathKey(path string) string {
	if a, err := filepath.Abs(path); err == nil {
		path = a
	}
	return strings.ToLower(strings.ReplaceAll(path, "/", `\`))
}

// colParseSession is _parse_session_jsonl(path) (no window). nil is Python's
// None. The result is the caller's own copy.
func colParseSession(e *store.ColEnv, path string) pyx.JsonObj {
	return colParseSessionWindow(e, path, "", "")
}

// colParseSessionWindow is _parse_session_jsonl(path, window_start, window_end)
// with the bounds as their isoformat() ("" = None), as native_compute passes them.
func colParseSessionWindow(e *store.ColEnv, path, ws, we string) pyx.JsonObj {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil // opening raises OSError / PermissionError: None
	}
	if st.Size() > transcript.LargeBytes {
		return colParseLarge(e, path, ws, we)
	}
	mk := colParseKey{path, ws, we, st.Size(), st.ModTime().UnixNano()}
	if v, ok := colParseMemo[mk]; ok {
		return colDeepCopy(v).(pyx.JsonObj)
	}
	key := colPathKey(path)
	job := transcript.ComputeJob{Kind: "session", Src: key, Reason: colSidechainPathReason(path), Ws: ws, We: we}
	if e.CacheRoot == "" {
		return colParseSnapshot(e, path, job) // no projection cache: Python parses the file itself
	}
	transcript.ColComputeCacheOnce.Do(func() { transcript.InitComputeCache(e.CacheRoot) })
	var p fastjson.Parser
	var body []byte
	var size, mtime int64
	changed, runs := 0, 0
	for body == nil {
		runs++
		ctx := colBuildComputeCtx(e, nil)
		line := transcript.ComputeOne(ctx, job, &p)
		head, rest, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Reason string   `json:"reason"`
			Models []string `json:"models"`
			Size   int64    `json:"size"`
			Mtime  int64    `json:"mtime_ns"`
		}
		if json.Unmarshal(head, &h) != nil {
			store.ColFail("parse_bad_header")
		}
		switch h.Status {
		case "ok":
			body, size, mtime = append([]byte(nil), rest...), h.Size, h.Mtime
		case "need_models":
			if runs-changed >= colModelRoundsMax {
				store.ColFail("parse_need_models") // Python: no result after 3 runs, it parses itself
			}
			colBuildComputeCtx(e, h.Models)
		default:
			// The file changed under the projection (a live transcript): parse again.
			if h.Reason == "projection" || h.Reason == "stat" {
				if _, err := os.Stat(path); err != nil {
					return nil
				}
				if changed < 2 {
					changed++
					continue
				}
				// Still changing (another session keeps appending): Python just
				// reads what is there. Project the bytes the stat saw instead.
				return colParseSnapshot(e, path, job)
			}
			store.ColFail("parse_fallback_" + dbcore.ColReasonSlug(h.Reason))
		}
	}
	var sm pyx.SurMasker // the topic candidates carry lone surrogate escapes as the transcript did
	v, err := sm.Loads(string(body))
	if err != nil {
		store.ColFail("parse_result_json")
	}
	var out pyx.JsonObj
	if v != nil {
		o, ok := v.(pyx.JsonObj)
		if !ok {
			store.ColFail("parse_result_shape")
		}
		out = colApplyTopic(e, o, &sm, func() (string, bool) { return colTopicFromProjection(e, key, size, mtime) })
	}
	if len(colParseMemo) >= 4096 { // measure._PARSE_CACHE_MAX-like bound
		clear(colParseMemo)
	}
	colParseMemo[colParseKey{path, ws, we, size, mtime}] = out
	if out == nil {
		return nil
	}
	return colDeepCopy(out).(pyx.JsonObj)
}

// colParseLarge is _parse_session_jsonl(path) for a transcript over
// LARGE_BYTES. Python reads it through transcript_stream.open_transcript (one
// pass of the transcript index; the result is never memoized), so the
// indexed lines are projected with the "session" profile into a temporary
// file and transcript.ComputeSession runs over that projection.
func colParseLarge(e *store.ColEnv, path, ws, we string) pyx.JsonObj {
	r, err := quality.ColTSOpenIndexed(path)
	if err != nil {
		return nil // open_transcript raises OSError: None
	}
	proj := colProjectTemp(r, transcript.ProjectSession)
	defer os.Remove(proj)
	job := transcript.ComputeJob{Kind: "session", Src: colPathKey(path), Reason: colSidechainPathReason(path), Ws: ws, We: we}
	return colParseProjected(e, job, proj)
}

// colParseSnapshot is _parse_session_jsonl(path) for a transcript that kept
// changing while the engine projected it (a running session appends after
// every turn). Python reads whatever is in the file at that moment, so the
// first size bytes the stat saw are projected into a temporary file and
// transcript.ComputeSession runs over that. Everything else comes from the real path, as
// for the cached projection: job.src (the path key), the sidechain reason
// (subagent detection) and the window. Nothing is cached: the result cache is
// keyed by a size and mtime that no longer describe the file, and the
// per-process memo stays keyed by real stats.
func colParseSnapshot(e *store.ColEnv, path string, job transcript.ComputeJob) pyx.JsonObj {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil
	}
	if st.Size() > transcript.LargeBytes {
		return colParseLarge(e, path, job.Ws, job.We)
	}
	proj, ok := colSnapshotProject(path, st.Size(), transcript.ProjectSession)
	if !ok {
		return nil // opening raises OSError: None
	}
	defer os.Remove(proj)
	return colParseProjected(e, job, proj)
}

// colTurns is parse_session_turns(path) as a JSON value: dmTurns, except that
// a transcript still changing after the third projection is read as a
// snapshot (colTurnsSnapshot) instead of handing off, as Python reads what is
// there. ok=false is a transcript the native compute cannot answer.
func colTurns(e *store.ColEnv, path string) (any, bool) {
	job := transcript.ComputeJob{Kind: "turns", Src: colPathKey(path)}
	if e.CacheRoot == "" {
		return colTurnsSnapshot(e, path, job) // no projection cache: Python parses the file itself
	}
	transcript.ColComputeCacheOnce.Do(func() { transcript.InitComputeCache(e.CacheRoot) })
	if st, err := os.Stat(path); err == nil && st.Size() > transcript.LargeBytes {
		return dmTurnsLarge(e, path)
	}
	var p fastjson.Parser
	changed := 0
	for rounds := 0; rounds < colModelRoundsMax+3; rounds++ {
		line := transcript.ComputeOne(colBuildComputeCtx(e, nil), job, &p)
		head, body, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Reason string   `json:"reason"`
			Models []string `json:"models"`
		}
		if json.Unmarshal(head, &h) != nil {
			return nil, false
		}
		switch {
		case h.Status == "ok":
			v, err := pyx.JsonLoads(string(body))
			return v, err == nil
		case h.Status == "need_models":
			colBuildComputeCtx(e, h.Models)
		case h.Reason == "projection" || h.Reason == "stat":
			if changed < 2 {
				changed++ // a live transcript changed under the projection
				continue
			}
			return colTurnsSnapshot(e, path, job)
		default:
			return nil, false
		}
	}
	return nil, false
}

// colTurnsSnapshot is colParseSnapshot for the "turns" kind: the first size
// bytes the stat saw, projected with transcript.ProjectTurns into a temporary file. A
// file that cannot be stat'ed or opened has no turns (parse_session_turns
// catches OSError and returns the empty list).
func colTurnsSnapshot(e *store.ColEnv, path string, job transcript.ComputeJob) (v any, ok bool) {
	if _, handed := platform.CatchAs[store.ColHandoff](func() { v, ok = colTurnsSnapshotRaw(e, path, job) }); handed {
		return nil, false
	}
	return v, ok
}

func colTurnsSnapshotRaw(e *store.ColEnv, path string, job transcript.ComputeJob) (v any, ok bool) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return []any{}, true
	}
	if st.Size() > transcript.LargeBytes {
		return dmTurnsLarge(e, path)
	}
	proj, opened := colSnapshotProject(path, st.Size(), transcript.ProjectTurns)
	if !opened {
		return []any{}, true
	}
	defer os.Remove(proj)
	var p fastjson.Parser
	for rounds := 0; rounds < colModelRoundsMax; rounds++ {
		line := colComputeProjFile(colBuildComputeCtx(e, nil), job, proj, &p)
		head, body, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Models []string `json:"models"`
		}
		if json.Unmarshal(head, &h) != nil {
			return nil, false
		}
		switch h.Status {
		case "ok":
			v, err := pyx.JsonLoads(string(body))
			return v, err == nil
		case "need_models":
			colBuildComputeCtx(e, h.Models)
		default:
			return nil, false
		}
	}
	return nil, false
}

// colSnapshotProject writes the projection (a binary-reader profile:
// transcript.ProjectSession, transcript.ProjectTurns) of the first size bytes of path to a
// temporary file, the way projectReader reads the real file: split on "\n" only,
// a line over transcript.LineBytes (newline included) skipped. The last line may be cut
// by a writer that is still appending: one without its newline that json.loads
// surely rejects is dropped, as Python's parsers skip it. ok=false: path
// cannot be opened. The caller removes the file; a hand-off leaves none.
func colSnapshotProject(path string, size int64, project func([]byte) ([]byte, bool)) (name string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	tmp, err := os.CreateTemp("", "tokopt-snapshot-*.jsonl")
	if err != nil {
		store.ColFail("parse_snapshot_projection")
	}
	name = tmp.Name()
	done := false
	defer func() {
		if !done {
			tmp.Close()
			os.Remove(name)
		}
	}()
	w := bufio.NewWriterSize(tmp, 1<<20)
	r := bufio.NewReaderSize(io.LimitReader(f, size), 4<<20)
	var acc []byte
	total := 0 // physical line length in bytes, newline included
	for {
		chunk, rerr := r.ReadSlice('\n')
		total += len(chunk)
		if total <= transcript.LineBytes {
			acc = append(acc, chunk...)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr != nil && rerr != io.EOF {
			store.ColFail("parse_snapshot_read")
		}
		if total > 0 && total <= transcript.LineBytes && !(rerr == io.EOF && colSnapshotCutLine(acc)) {
			if out, keep := project(acc); keep {
				w.Write(out)
				w.WriteByte('\n')
			}
		}
		acc, total = acc[:0], 0
		if rerr == io.EOF {
			break
		}
	}
	if w.Flush() != nil || tmp.Close() != nil {
		store.ColFail("parse_snapshot_projection")
	}
	done = true
	return name, true
}

// colSnapshotCutLine: the last line of a snapshot has no newline and is
// surely not JSON once an incomplete trailing UTF-8 sequence (the cut) is set
// aside: a record the writer had not finished.
func colSnapshotCutLine(line []byte) bool {
	if len(line) == 0 || line[len(line)-1] == '\n' {
		return false
	}
	for i := 1; i <= utf8.UTFMax && i <= len(line); i++ {
		if c := line[len(line)-i]; c < 0x80 {
			break
		} else if utf8.RuneStart(c) {
			if !utf8.FullRune(line[len(line)-i:]) {
				line = line[:len(line)-i]
			}
			break
		}
	}
	return transcript.SurelyNotJSON(line)
}

// colParseProjected runs transcript.ComputeSession over an uncached session projection
// (the need_models rounds included) and applies the topic step from it.
func colParseProjected(e *store.ColEnv, job transcript.ComputeJob, proj string) pyx.JsonObj {
	var p fastjson.Parser
	var body []byte
	for runs := 1; body == nil; runs++ {
		line := colComputeProjFile(colBuildComputeCtx(e, nil), job, proj, &p)
		head, rest, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Reason string   `json:"reason"`
			Models []string `json:"models"`
		}
		if json.Unmarshal(head, &h) != nil {
			store.ColFail("parse_bad_header")
		}
		switch h.Status {
		case "ok":
			body = append([]byte(nil), rest...)
		case "need_models":
			if runs >= colModelRoundsMax {
				store.ColFail("parse_need_models")
			}
			colBuildComputeCtx(e, h.Models)
		default:
			store.ColFail("parse_fallback_" + dbcore.ColReasonSlug(h.Reason))
		}
	}
	var sm pyx.SurMasker
	v, err := sm.Loads(string(body))
	if err != nil {
		store.ColFail("parse_result_json")
	}
	if v == nil {
		return nil
	}
	o, ok := v.(pyx.JsonObj)
	if !ok {
		store.ColFail("parse_result_shape")
	}
	return colApplyTopic(e, o, &sm, func() (string, bool) {
		f, err := os.Open(proj)
		if err != nil {
			store.ColFail("parse_topic_projection")
		}
		defer f.Close()
		return colTopicFromReader(e, f)
	})
}

// colProjectTemp writes the projection (transcript.ProjectSession, transcript.ProjectTurns) of every
// line of r (closed here) to a temporary file and returns its path.
func colProjectTemp(r io.ReadCloser, project func(line []byte) ([]byte, bool)) string {
	defer r.Close()
	tmp, err := os.CreateTemp("", "tokopt-session-*.jsonl")
	if err != nil {
		store.ColFail("parse_large_projection")
	}
	name := tmp.Name()
	done := false
	defer func() {
		if !done { // a hand-off while reading
			tmp.Close()
			os.Remove(name)
		}
	}()
	w := bufio.NewWriterSize(tmp, 1<<20)
	colTSEachLine(r, func(line []byte) {
		if out, keep := project(line); keep {
			w.Write(out)
			w.WriteByte('\n')
		}
	})
	if w.Flush() != nil || tmp.Close() != nil {
		store.ColFail("parse_large_projection")
	}
	done = true
	return name
}

// colComputeProjFile is transcript.ComputeOne's "session" or "turns" step over a
// projection that is not cached (no result cache either: the index may still
// be catching up).
func colComputeProjFile(ctx *transcript.ComputeCtx, j transcript.ComputeJob, proj string, p *fastjson.Parser) (line []byte) {
	f, err := os.Open(proj)
	if err != nil {
		return transcript.Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr("projection open")}})
	}
	defer f.Close()
	js := &transcript.JobState{Ctx: ctx, Missing: map[string]bool{}}
	defer func() {
		if r := recover(); r != nil {
			reason := fmt.Sprint(r)
			if fe, ok := r.(pyx.FallbackErr); ok {
				reason = fe.Reason
			}
			line = transcript.Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JsonStr(reason)}})
		}
	}()
	var result []byte
	if j.Kind == "turns" {
		result = transcript.ComputeTurns(js, transcript.ProjectionLines(f, p, &js.Sm))
		if js.Sm.LeakedBytes(result) {
			pyx.Fb("surrogate escape") // as transcript.ComputeOne
		}
	} else {
		result = transcript.ComputeSession(js, transcript.SessionProjectionLines(f, p, &js.Sm), j)
	}
	if len(js.Missing) > 0 {
		names := make([]string, 0, len(js.Missing))
		for m := range js.Missing {
			names = append(names, m)
		}
		sort.Strings(names)
		items := make([][]byte, len(names))
		for i, n := range names {
			items[i] = pyx.JsonStr(n)
		}
		return transcript.Header(j, "need_models", pyx.Obj{{K: "models", V: pyx.EncodeArr(items)}})
	}
	return append(append(transcript.Header(j, "ok", nil), '\t'), result...)
}

// colApplyTopic is the topic step of native_compute.session: pop the
// candidates, then topic = first non-None _extract_topic(_task_user_text(r)).
// When none of the kept candidates yields one and Go kept no more, Python
// parses the whole file itself; here the projection is read again for the
// remaining user records (the same lines Python's parser would read). A topic
// holding a lone surrogate (sm: the stand-ins of the decoded result) hands
// off: Python stores that str as it is.
func colApplyTopic(e *store.ColEnv, o pyx.JsonObj, sm *pyx.SurMasker, more func() (string, bool)) pyx.JsonObj {
	cands, _ := pyx.PtQGet(o, "__topic_candidates", nil).([]any)
	haveMore, _ := pyx.PtQGet(o, "__topic_more", nil).(bool)
	out := make(pyx.JsonObj, 0, len(o))
	for _, kv := range o {
		if kv.K != "__topic_candidates" && kv.K != "__topic_more" {
			out = append(out, kv)
		}
	}
	var topic any
	found := false
	for _, c := range cands {
		rec, ok := c.(pyx.JsonObj)
		if !ok {
			store.ColFail("parse_topic_candidate")
		}
		if t, ok := colExtractTopic(e, colTaskUserText(e, rec)); ok {
			if sm.Leaked(t) {
				store.ColFail("topic_lone_surrogate")
			}
			topic, found = t, true
			break
		}
	}
	if !found && haveMore {
		if t, ok := more(); ok {
			topic = t
		}
	}
	return jsonObjSetKey(out, "topic", topic)
}

func jsonObjSetKey(o pyx.JsonObj, k string, v any) pyx.JsonObj {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, pyx.JsonKV{K: k, V: v})
}

// colTopicFromProjection walks every user record of the session projection
// the result was computed from (the file at size and mtime).
func colTopicFromProjection(e *store.ColEnv, key string, size, mtime int64) (string, bool) {
	if f, ok := colCachedProjection(key, size, mtime); ok {
		return colTopicFromReader(e, f)
	}
	// No cached projection of that file state: the transcript grew since (a
	// running session), or the cache cannot be used. Its first size bytes, the
	// ones the result was computed from, are projected into a temporary file.
	proj, ok := colSnapshotProject(key, size, transcript.ProjectSession)
	if !ok {
		store.ColFail("parse_topic_projection")
	}
	defer os.Remove(proj)
	f, err := os.Open(proj)
	if err != nil {
		store.ColFail("parse_topic_projection")
	}
	defer f.Close()
	return colTopicFromReader(e, f)
}

// colCachedProjection opens the cached session projection of key at size and
// mtime, building it when the file still has that state.
func colCachedProjection(key string, size, mtime int64) (io.Reader, bool) {
	b, changed, err := transcript.ProjectionOf(transcript.Profiles["session"], key, size, mtime)
	if err != nil || changed {
		return nil, false
	}
	return bytes.NewReader(b), true
}

// colTopicFromReader is colTopicFromProjection over an open projection.
func colTopicFromReader(e *store.ColEnv, f io.Reader) (string, bool) {
	r := bufio.NewReaderSize(f, 1<<20)
	var sm pyx.SurMasker
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && !transcript.SurelyNotJSON(line) {
			v, jerr := sm.Loads(string(line))
			rec, ok := v.(pyx.JsonObj)
			if jerr != nil || !ok {
				store.ColFail("parse_topic_projection_line")
			}
			if pyx.PtQGet(rec, "type", nil) == "user" {
				if t, ok := colExtractTopic(e, colTaskUserText(e, rec)); ok {
					if sm.Leaked(t) {
						store.ColFail("topic_lone_surrogate")
					}
					return t, true
				}
			}
		}
		if err != nil {
			return "", false
		}
	}
}

// ---- topic ---------------------------------------------------------------------------

var (
	colANSIEscapeRe = pyx.LazyPy(`\x1b\[[0-9;:<=>?]*[ -/]*[@-~]`+
		`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`+
		`|\x1b[()][0-2A-Z]`+
		`|\x1b[@-Z\\-_]`+
		`|\x1b\]`+
		`|\x1b\[[\x00-\x1f]*[ -/]*[@-~]`+
		`|\x1b\[`, 0)

	colTopicPrefixes = []string{
		"Implement the following plan:",
		"Implement the following plan\n",
		"Please implement the following plan:",
		"Execute the following plan:",
	}

	colRedactStatusOnce  sync.Once
	colRedactProblemOnce sync.Once
)

// colStripANSI is runtime._strip_ansi(text).
func colStripANSI(s string) string {
	s = pyx.ReSub(colANSIEscapeRe(), s, func(*regexp2.Match) string { return "" }, 0)
	return strings.ReplaceAll(s, "\x07", "")
}

// colHasPrefixFold is text.lower().startswith(prefix.lower()) for an ASCII
// prefix without "k": only ASCII characters can lower onto it.
func colHasPrefixFold(text, prefix string) bool {
	if len(text) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		a, b := text[i], prefix[i]
		if a >= 0x80 {
			return false
		}
		if a >= 'A' && a <= 'Z' {
			a += 32
		}
		if b >= 'A' && b <= 'Z' {
			b += 32
		}
		if a != b {
			return false
		}
	}
	return true
}

// colExtractTopic is sessions._extract_topic(text); ok=false is None.
func colExtractTopic(e *store.ColEnv, text string) (string, bool) {
	if text == "" {
		return "", false
	}
	text = colStripANSI(pyx.StripSpace(text))
	for _, p := range colTopicPrefixes {
		if colHasPrefixFold(text, p) {
			text = pyx.StripSpace(text[len(p):])
			break
		}
	}
	for _, line := range strings.Split(text, "\n") {
		line = pyx.StripSpace(line)
		if strings.HasPrefix(line, "#") {
			text = pyx.StripSpace(strings.TrimLeft(line, "# "))
			break
		}
		if line != "" {
			text = line
			break
		}
	}
	text, ok := colRedact(e, text)
	if !ok {
		return "", false // redact_credentials raised: `except Exception: return None`
	}
	if pyx.RuneLen(text) > 120 {
		text = pyx.RuneHead(text, 117) + "..."
	}
	return text, text != ""
}

// colRedact is credential_patterns.redact_credentials(text). Its first call
// in a process writes redact-patterns-status.json (_custom_state).
//
// ok=false when the custom patterns cannot be applied: a file that failed to
// load (Python raises RedactionConfigError, and _extract_topic returns None)
// or a custom setup this port cannot run exactly. Both give no topic, so no
// text is ever stored that the user's patterns were not applied to; the
// reason goes to stderr once (redact.RdCustomProblem), and a failed load is recorded
// in the status file as Python does.
func colRedact(e *store.ColEnv, text string) (string, bool) {
	if redact.CustomRedactionInPlay() || !quality.PtRedactStatusSure() {
		colRedactProblemOnce.Do(func() {
			redact.WriteRedactStatus(time.Now())
			if msg, blocked := redact.RdCustomProblem(); blocked {
				e.Warning(msg + "\n")
			}
		})
		return "", false
	}
	colRedactStatusOnce.Do(func() { redact.WriteRedactStatus(time.Now()) })
	out, ok := redact.RedactCredentials(text, false)
	if !ok {
		return "", false // text redaction cannot judge is withheld
	}
	return out, true
}

// colCommandTaskText is quality_archive._command_task_text(text).
func colCommandTaskText(e *store.ColEnv, text string) string {
	fields := map[string]string{}
	pos := 0
	for pos < len(text) {
		if pyx.StripSpace(text[pos:]) == "" {
			break
		}
		name, tagEnd, ok := quality.PtQCommandTag(text, pos)
		if !ok {
			return ""
		}
		if _, dup := fields[name]; dup {
			return ""
		}
		closeTag := "</command-" + name + ">"
		rel := strings.Index(text[tagEnd:], closeTag)
		if rel < 0 {
			return ""
		}
		fields[name] = text[tagEnd : tagEnd+rel]
		pos = tagEnd + rel + len(closeTag)
	}
	m := pyx.ReFullmatch(quality.PtQSlashCommandRe(), "<command-name>"+fields["name"]+"</command-name>")
	if m == nil {
		return ""
	}
	name, _, _, _ := pyx.PyreGroup(m, 1)
	lower := strings.ToLower(name) // [A-Za-z0-9:_+.-] only
	if lower == "compact" || lower == "clear" {
		return ""
	}
	args := pyx.StripSpace(fields["args"])
	if args == "" && quality.PtQLocalSlashCommands[lower] {
		if _, installed := colBuildComputeCtx(e, nil).ResolveSkill(name); !installed {
			return ""
		}
	}
	if args != "" {
		return "/" + name + " " + args
	}
	return "/" + name
}

// colTaskUserText is quality_archive._task_user_text(record).
func colTaskUserText(e *store.ColEnv, rec pyx.JsonObj) string {
	if pyx.PtQTruthy(pyx.PtQGet(rec, "isMeta", nil)) || pyx.PtQTruthy(pyx.PtQGet(rec, "isCompactSummary", nil)) {
		return ""
	}
	message := pyx.PtQGet(rec, "message", pyx.JsonObj{})
	content := message
	if m, ok := message.(pyx.JsonObj); ok {
		content = pyx.PtQGet(m, "content", nil)
	}
	var parts []any
	switch c := content.(type) {
	case string:
		parts = []any{c}
	case []any:
		for _, b := range c {
			switch blk := b.(type) {
			case string:
				parts = append(parts, blk)
			case pyx.JsonObj:
				if pyx.PtQGet(blk, "type", nil) == "text" {
					parts = append(parts, pyx.PtQGet(blk, "text", ""))
				}
			}
		}
	default:
		return ""
	}
	var texts []string
	for _, p := range parts {
		part, ok := p.(string)
		if !ok {
			continue
		}
		text := pyx.StripSpace(part)
		for strings.HasPrefix(text, "<system-reminder>") {
			end := strings.Index(text, "</system-reminder>")
			if end < 0 {
				text = ""
			} else {
				text = pyx.StripSpace(text[end+len("</system-reminder>"):])
			}
		}
		if text == "" {
			continue
		}
		harness := false
		for _, pre := range quality.PtQHarnessTaskPrefixes {
			if strings.HasPrefix(text, pre) {
				harness = true
				break
			}
		}
		if harness {
			continue
		}
		if strings.HasPrefix(text, "<command-name>") || strings.HasPrefix(text, "<command-message>") ||
			strings.HasPrefix(text, "<command-args>") {
			if text = colCommandTaskText(e, text); text == "" {
				continue
			}
		}
		texts = append(texts, text)
	}
	return strings.Join(texts, "\n")
}

// ---- request usage -----------------------------------------------------------------

var colBucketFields = []string{"inp", "out", "cr", "cc", "cc_1h", "cc_5m"}

// colEmptyModelBuckets is _empty_model_buckets().
func colEmptyModelBuckets() pyx.JsonObj {
	return pyx.JsonObj{{K: "fresh_input", V: int64(0)}, {K: "cache_read", V: int64(0)}, {K: "cache_create", V: int64(0)},
		{K: "cache_create_1h", V: int64(0)}, {K: "cache_create_5m", V: int64(0)}, {K: "output", V: int64(0)}}
}

// colPyInt is int(v or 0) for a decoded or Go-built number.
func colPyInt(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) >= 1<<63 {
			store.ColFail("usage_int_of_float")
		}
		return int64(x)
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				store.ColFail("usage_int_overflow")
			}
			return n
		}
		return colPyInt(pyx.FloatOf(x))
	}
	store.ColFail("usage_int_of_type")
	return 0
}

// colNetRequestIsEmpty is _net_request_is_empty(u).
func colNetRequestIsEmpty(u pyx.JsonObj) bool {
	if pyx.PtQTruthy(pyx.PtQGet(u, "n", int64(1))) {
		return false
	}
	for _, f := range colBucketFields {
		if colPyInt(pyx.PtQGet(u, f, nil)) != 0 {
			return false
		}
	}
	return true
}

// colAddBuckets adds a request's usage to a model bucket (ordered dict).
func colAddBuckets(b pyx.JsonObj, inp, cr, cc, cc1h, cc5m, out int64) {
	for i, d := range []int64{inp, cr, cc, cc1h, cc5m, out} {
		b[i].V = b[i].V.(int64) + d
	}
}

// colGetOrAdd is d.setdefault(k, make()).
func colGetOrAdd(d *pyx.JsonObj, k string, mk func() any) any {
	for _, kv := range *d {
		if kv.K == k {
			return kv.V
		}
	}
	v := mk()
	*d = append(*d, pyx.JsonKV{K: k, V: v})
	return v
}

// colPyObjRef is a pyx.JsonObj that can grow in place inside another pyx.JsonObj.
type colPyObjRef struct{ o pyx.JsonObj }

// colDailyUsageFromMerged is _daily_usage_from_merged(merged).
func colDailyUsageFromMerged(merged pyx.JsonObj) pyx.JsonObj {
	combined := pyx.JsonObj{}
	refs := map[string]*colPyObjRef{}
	for _, kv := range merged {
		u, ok := kv.V.(pyx.JsonObj)
		if !ok {
			store.ColFail("request_usage_not_dict")
		}
		if colNetRequestIsEmpty(u) {
			continue
		}
		day := "undated" // UNDATED_USAGE_KEY
		if dv := pyx.PtQGet(u, "day", nil); pyx.PtQTruthy(dv) {
			s, isStr := dv.(string)
			if !isStr {
				store.ColFail("request_day_not_str")
			}
			day = s
		}
		model := "unknown"
		if mv := pyx.PtQGet(u, "model", nil); pyx.PtQTruthy(mv) {
			s, isStr := mv.(string)
			if !isStr {
				store.ColFail("request_model_not_str")
			}
			model = s
		}
		ref, ok := refs[day]
		if !ok {
			ref = &colPyObjRef{}
			refs[day] = ref
			combined = append(combined, pyx.JsonKV{K: day, V: nil})
		}
		b := colGetOrAdd(&ref.o, model, func() any { return colEmptyModelBuckets() }).(pyx.JsonObj)
		colAddBuckets(b, colPyInt(pyx.PtQGet(u, "inp", nil)), colPyInt(pyx.PtQGet(u, "cr", nil)), colPyInt(pyx.PtQGet(u, "cc", nil)),
			colPyInt(pyx.PtQGet(u, "cc_1h", nil)), colPyInt(pyx.PtQGet(u, "cc_5m", nil)), colPyInt(pyx.PtQGet(u, "out", nil)))
	}
	for i := range combined {
		combined[i].V = refs[combined[i].K].o
	}
	return combined
}

// colDeepCopy is copy.deepcopy for decoded values.
func colDeepCopy(v any) any {
	switch x := v.(type) {
	case pyx.JsonObj:
		if x == nil {
			return pyx.JsonObj(nil)
		}
		out := make(pyx.JsonObj, len(x))
		for i, kv := range x {
			out[i] = pyx.JsonKV{K: kv.K, V: colDeepCopy(kv.V)}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = colDeepCopy(e)
		}
		return out
	}
	return v
}

package main

// col_parse.go (P2): sessions._parse_session_jsonl(path) for `toidx collect`,
// in process: the native "session" projection + computeSession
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

	"github.com/dlclark/regexp2"
	"github.com/valyala/fastjson"
)

const colModelRoundsMax = 3 // native_compute._MODEL_ROUNDS_MAX

type colParseKey struct {
	path, ws, we string
	size, mtime  int64
}

// colParseMemo is _parse_session_jsonl_cache (per process).
var colParseMemo = map[colParseKey]pyObj{}

var colComputeCacheOnce sync.Once

// colPathKey is native_index._key(path): normcase(abspath(path)).
func colPathKey(path string) string {
	if a, err := filepath.Abs(path); err == nil {
		path = a
	}
	return strings.ToLower(strings.ReplaceAll(path, "/", `\`))
}

// colParseSession is _parse_session_jsonl(path) (no window). nil is Python's
// None. The result is the caller's own copy.
func colParseSession(e *colEnv, path string) pyObj { return colParseSessionWindow(e, path, "", "") }

// colParseSessionWindow is _parse_session_jsonl(path, window_start, window_end)
// with the bounds as their isoformat() ("" = None), as native_compute passes them.
func colParseSessionWindow(e *colEnv, path, ws, we string) pyObj {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil // opening raises OSError / PermissionError: None
	}
	if st.Size() > largeBytes {
		return colParseLarge(e, path, ws, we)
	}
	mk := colParseKey{path, ws, we, st.Size(), st.ModTime().UnixNano()}
	if v, ok := colParseMemo[mk]; ok {
		return colDeepCopy(v).(pyObj)
	}
	key := colPathKey(path)
	job := computeJob{kind: "session", src: key, reason: colSidechainPathReason(path), ws: ws, we: we}
	if e.CacheRoot == "" {
		return colParseSnapshot(e, path, job) // no projection cache: Python parses the file itself
	}
	colComputeCacheOnce.Do(func() { initComputeCache(e.CacheRoot) })
	var p fastjson.Parser
	var body []byte
	var size, mtime int64
	changed, runs := 0, 0
	for body == nil {
		runs++
		ctx := colBuildComputeCtx(e, nil)
		line := computeOne(ctx, e.CacheRoot, job, &p)
		head, rest, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Reason string   `json:"reason"`
			Models []string `json:"models"`
			Size   int64    `json:"size"`
			Mtime  int64    `json:"mtime_ns"`
		}
		if json.Unmarshal(head, &h) != nil {
			colFail("parse_bad_header")
		}
		switch h.Status {
		case "ok":
			body, size, mtime = append([]byte(nil), rest...), h.Size, h.Mtime
		case "need_models":
			if runs-changed >= colModelRoundsMax {
				colFail("parse_need_models") // Python: no result after 3 runs, it parses itself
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
			if colCacheUnusable(h.Reason) {
				return colParseSnapshot(e, path, job)
			}
			colFail("parse_fallback_" + colReasonSlug(h.Reason))
		}
	}
	var sm surMasker // the topic candidates carry lone surrogate escapes as the transcript did
	v, err := sm.loads(string(body))
	if err != nil {
		colFail("parse_result_json")
	}
	var out pyObj
	if v != nil {
		o, ok := v.(pyObj)
		if !ok {
			colFail("parse_result_shape")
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
	return colDeepCopy(out).(pyObj)
}

// colParseLarge is _parse_session_jsonl(path) for a transcript over
// LARGE_BYTES. Python reads it through transcript_stream.open_transcript (one
// pass of the transcript index; the result is never memoized), so the
// indexed lines are projected with the "session" profile into a temporary
// file and computeSession runs over that projection.
func colParseLarge(e *colEnv, path, ws, we string) pyObj {
	r, err := colTSOpenIndexed(path)
	if err != nil {
		return nil // open_transcript raises OSError: None
	}
	proj := colProjectTemp(r, projectSession)
	defer os.Remove(proj)
	job := computeJob{kind: "session", src: colPathKey(path), reason: colSidechainPathReason(path), ws: ws, we: we}
	return colParseProjected(e, job, proj)
}

// colParseSnapshot is _parse_session_jsonl(path) for a transcript that kept
// changing while the engine projected it (a running session appends after
// every turn). Python reads whatever is in the file at that moment, so the
// first size bytes the stat saw are projected into a temporary file and
// computeSession runs over that. Everything else comes from the real path, as
// for the cached projection: job.src (the path key), the sidechain reason
// (subagent detection) and the window. Nothing is cached: the result cache is
// keyed by a size and mtime that no longer describe the file, and the
// per-process memo stays keyed by real stats.
func colParseSnapshot(e *colEnv, path string, job computeJob) pyObj {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil
	}
	if st.Size() > largeBytes {
		return colParseLarge(e, path, job.ws, job.we)
	}
	proj, ok := colSnapshotProject(path, st.Size(), projectSession)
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
func colTurns(e *colEnv, path string) (any, bool) {
	job := computeJob{kind: "turns", src: colPathKey(path)}
	if e.CacheRoot == "" {
		return colTurnsSnapshot(e, path, job) // no projection cache: Python parses the file itself
	}
	colComputeCacheOnce.Do(func() { initComputeCache(e.CacheRoot) })
	if st, err := os.Stat(path); err == nil && st.Size() > largeBytes {
		return dmTurnsLarge(e, path)
	}
	var p fastjson.Parser
	changed := 0
	for rounds := 0; rounds < colModelRoundsMax+3; rounds++ {
		line := computeOne(colBuildComputeCtx(e, nil), e.CacheRoot, job, &p)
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
			v, err := pyJSONLoads(string(body))
			return v, err == nil
		case h.Status == "need_models":
			colBuildComputeCtx(e, h.Models)
		case h.Reason == "projection" || h.Reason == "stat":
			if changed < 2 {
				changed++ // a live transcript changed under the projection
				continue
			}
			return colTurnsSnapshot(e, path, job)
		case colCacheUnusable(h.Reason):
			return colTurnsSnapshot(e, path, job)
		default:
			return nil, false
		}
	}
	return nil, false
}

// colCacheUnusable: computeOne gave up because the projection cache cannot be
// used (its directory cannot be created, or the projection it just wrote
// cannot be opened: a read-only cache, antivirus). Python parses the file
// itself then, so the same bytes are projected into a temporary file instead.
func colCacheUnusable(reason string) bool {
	return reason == "cache dir" || reason == "projection open"
}

// colTurnsSnapshot is colParseSnapshot for the "turns" kind: the first size
// bytes the stat saw, projected with projectTurns into a temporary file. A
// file that cannot be stat'ed or opened has no turns (parse_session_turns
// catches OSError and returns the empty list).
func colTurnsSnapshot(e *colEnv, path string, job computeJob) (v any, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(colHandoff); !is {
				panic(r)
			}
			v, ok = nil, false
		}
	}()
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return []any{}, true
	}
	if st.Size() > largeBytes {
		return dmTurnsLarge(e, path)
	}
	proj, opened := colSnapshotProject(path, st.Size(), projectTurns)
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
			v, err := pyJSONLoads(string(body))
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
// projectSession, projectTurns) of the first size bytes of path to a
// temporary file, the way buildOne reads the real file: split on "\n" only,
// a line over lineBytes (newline included) skipped. The last line may be cut
// by a writer that is still appending: one without its newline that json.loads
// surely rejects is dropped, as Python's parsers skip it. ok=false: path
// cannot be opened. The caller removes the file; a hand-off leaves none.
func colSnapshotProject(path string, size int64, project func([]byte) ([]byte, bool)) (name string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	tmp, err := os.CreateTemp("", "toidx-snapshot-*.jsonl")
	if err != nil {
		colFail("parse_snapshot_projection")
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
		if total <= lineBytes {
			acc = append(acc, chunk...)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr != nil && rerr != io.EOF {
			colFail("parse_snapshot_read")
		}
		if total > 0 && total <= lineBytes && !(rerr == io.EOF && colSnapshotCutLine(acc)) {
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
		colFail("parse_snapshot_projection")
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
	return pySurelyNotJSON(line)
}

// colParseProjected runs computeSession over an uncached session projection
// (the need_models rounds included) and applies the topic step from it.
func colParseProjected(e *colEnv, job computeJob, proj string) pyObj {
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
			colFail("parse_bad_header")
		}
		switch h.Status {
		case "ok":
			body = append([]byte(nil), rest...)
		case "need_models":
			if runs >= colModelRoundsMax {
				colFail("parse_need_models")
			}
			colBuildComputeCtx(e, h.Models)
		default:
			colFail("parse_fallback_" + colReasonSlug(h.Reason))
		}
	}
	var sm surMasker
	v, err := sm.loads(string(body))
	if err != nil {
		colFail("parse_result_json")
	}
	if v == nil {
		return nil
	}
	o, ok := v.(pyObj)
	if !ok {
		colFail("parse_result_shape")
	}
	return colApplyTopic(e, o, &sm, func() (string, bool) {
		f, err := os.Open(proj)
		if err != nil {
			colFail("parse_topic_projection")
		}
		defer f.Close()
		return colTopicFromReader(e, f)
	})
}

// colProjectTemp writes the projection (projectSession, projectTurns) of every
// line of r (closed here) to a temporary file and returns its path.
func colProjectTemp(r io.ReadCloser, project func(line []byte) ([]byte, bool)) string {
	defer r.Close()
	tmp, err := os.CreateTemp("", "toidx-session-*.jsonl")
	if err != nil {
		colFail("parse_large_projection")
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
		colFail("parse_large_projection")
	}
	done = true
	return name
}

// colComputeProjFile is computeOne's "session" or "turns" step over a
// projection that is not cached (no result cache either: the index may still
// be catching up).
func colComputeProjFile(ctx *computeCtx, j computeJob, proj string, p *fastjson.Parser) (line []byte) {
	f, err := os.Open(proj)
	if err != nil {
		return header(j, "fallback", obj{{"reason", jsonStr("projection open")}})
	}
	defer f.Close()
	js := &jobState{ctx: ctx, missing: map[string]bool{}}
	defer func() {
		if r := recover(); r != nil {
			reason := fmt.Sprint(r)
			if fe, ok := r.(fallbackErr); ok {
				reason = fe.reason
			}
			line = header(j, "fallback", obj{{"reason", jsonStr(reason)}})
		}
	}()
	var result []byte
	if j.kind == "turns" {
		result = computeTurns(js, projectionLines(f, p, &js.sm))
		if js.sm.leakedBytes(result) {
			fb("surrogate escape") // as computeOne
		}
	} else {
		result = computeSession(js, sessionProjectionLines(f, p, &js.sm), j)
	}
	if len(js.missing) > 0 {
		names := make([]string, 0, len(js.missing))
		for m := range js.missing {
			names = append(names, m)
		}
		sort.Strings(names)
		items := make([][]byte, len(names))
		for i, n := range names {
			items[i] = jsonStr(n)
		}
		return header(j, "need_models", obj{{"models", encodeArr(items)}})
	}
	return append(append(header(j, "ok", nil), '\t'), result...)
}

// colApplyTopic is the topic step of native_compute.session: pop the
// candidates, then topic = first non-None _extract_topic(_task_user_text(r)).
// When none of the kept candidates yields one and Go kept no more, Python
// parses the whole file itself; here the projection is read again for the
// remaining user records (the same lines Python's parser would read). A topic
// holding a lone surrogate (sm: the stand-ins of the decoded result) hands
// off: Python stores that str as it is.
func colApplyTopic(e *colEnv, o pyObj, sm *surMasker, more func() (string, bool)) pyObj {
	cands, _ := ptQGet(o, "__topic_candidates", nil).([]any)
	haveMore, _ := ptQGet(o, "__topic_more", nil).(bool)
	out := make(pyObj, 0, len(o))
	for _, kv := range o {
		if kv.k != "__topic_candidates" && kv.k != "__topic_more" {
			out = append(out, kv)
		}
	}
	var topic any
	found := false
	for _, c := range cands {
		rec, ok := c.(pyObj)
		if !ok {
			colFail("parse_topic_candidate")
		}
		if t, ok := colExtractTopic(e, colTaskUserText(e, rec)); ok {
			if sm.leaked(t) {
				colFail("topic_lone_surrogate")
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
	return pyObjSetKey(out, "topic", topic)
}

func pyObjSetKey(o pyObj, k string, v any) pyObj {
	for i := range o {
		if o[i].k == k {
			o[i].v = v
			return o
		}
	}
	return append(o, pyKV{k, v})
}

// colTopicFromProjection walks every user record of the session projection
// the result was computed from (the file at size and mtime).
func colTopicFromProjection(e *colEnv, key string, size, mtime int64) (string, bool) {
	if f, ok := colCachedProjection(e, key, size, mtime); ok {
		defer f.Close()
		return colTopicFromReader(e, f)
	}
	// No cached projection of that file state: the transcript grew since (a
	// running session), or the cache cannot be used. Its first size bytes, the
	// ones the result was computed from, are projected into a temporary file.
	proj, ok := colSnapshotProject(key, size, projectSession)
	if !ok {
		colFail("parse_topic_projection")
	}
	defer os.Remove(proj)
	f, err := os.Open(proj)
	if err != nil {
		colFail("parse_topic_projection")
	}
	defer f.Close()
	return colTopicFromReader(e, f)
}

// colCachedProjection opens the cached session projection of key at size and
// mtime, building it when the file still has that state.
func colCachedProjection(e *colEnv, key string, size, mtime int64) (*os.File, bool) {
	dir := filepath.Join(e.CacheRoot, "session", fmt.Sprintf("v%d", formatVersion))
	if os.MkdirAll(dir, 0o700) != nil {
		return nil, false
	}
	if status, err := buildOne(profiles["session"], key, dir); err != nil || status == "changed" {
		return nil, false
	}
	f, err := os.Open(filepath.Join(dir, cacheName("session", key, size, mtime)))
	return f, err == nil
}

// colTopicFromReader is colTopicFromProjection over an open projection.
func colTopicFromReader(e *colEnv, f io.Reader) (string, bool) {
	r := bufio.NewReaderSize(f, 1<<20)
	var sm surMasker
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && !pySurelyNotJSON(line) {
			v, jerr := sm.loads(string(line))
			rec, ok := v.(pyObj)
			if jerr != nil || !ok {
				colFail("parse_topic_projection_line")
			}
			if ptQGet(rec, "type", nil) == "user" {
				if t, ok := colExtractTopic(e, colTaskUserText(e, rec)); ok {
					if sm.leaked(t) {
						colFail("topic_lone_surrogate")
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
	colANSIEscapeRe = mustPy(`\x1b\[[0-9;:<=>?]*[ -/]*[@-~]`+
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
	s = pySub(colANSIEscapeRe, s, func(*regexp2.Match) string { return "" }, 0)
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
func colExtractTopic(e *colEnv, text string) (string, bool) {
	if text == "" {
		return "", false
	}
	text = colStripANSI(pyStrip(text))
	for _, p := range colTopicPrefixes {
		if colHasPrefixFold(text, p) {
			text = pyStrip(text[len(p):])
			break
		}
	}
	for _, line := range strings.Split(text, "\n") {
		line = pyStrip(line)
		if strings.HasPrefix(line, "#") {
			text = pyStrip(strings.TrimLeft(line, "# "))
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
	if pyStrLen(text) > 120 {
		text = pyHead(text, 117) + "..."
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
// reason goes to stderr once (rdCustomProblem), and a failed load is recorded
// in the status file as Python does.
func colRedact(e *colEnv, text string) (string, bool) {
	if customRedactionInPlay() || !ptRedactStatusSure() {
		colRedactProblemOnce.Do(func() {
			writeRedactStatus(time.Now())
			if msg, blocked := rdCustomProblem(); blocked {
				e.warn(msg + "\n")
			}
		})
		return "", false
	}
	colRedactStatusOnce.Do(func() { writeRedactStatus(time.Now()) })
	out, ok := redactCredentials(text, false)
	if !ok {
		// Python judges this text while measure.py ships; afterwards the
		// topic is withheld, as for patterns that cannot be applied.
		if rpScriptGone(ptPluginRoot, "measure.py") {
			return "", false
		}
		colFail("topic_redaction_unsure")
	}
	return out, true
}

// colCommandTaskText is quality_archive._command_task_text(text).
func colCommandTaskText(e *colEnv, text string) string {
	fields := map[string]string{}
	pos := 0
	for pos < len(text) {
		if pyStrip(text[pos:]) == "" {
			break
		}
		name, tagEnd, ok := ptQCommandTag(text, pos)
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
	m := pyFullmatch(ptQSlashCommandRe(), "<command-name>"+fields["name"]+"</command-name>")
	if m == nil {
		return ""
	}
	name, _, _, _ := pyreGroup(m, 1)
	lower := strings.ToLower(name) // [A-Za-z0-9:_+.-] only
	if lower == "compact" || lower == "clear" {
		return ""
	}
	args := pyStrip(fields["args"])
	if args == "" && ptQLocalSlashCommands[lower] {
		if _, installed := colBuildComputeCtx(e, nil).resolveSkill(name); !installed {
			return ""
		}
	}
	if args != "" {
		return "/" + name + " " + args
	}
	return "/" + name
}

// colTaskUserText is quality_archive._task_user_text(record).
func colTaskUserText(e *colEnv, rec pyObj) string {
	if ptQTruthy(ptQGet(rec, "isMeta", nil)) || ptQTruthy(ptQGet(rec, "isCompactSummary", nil)) {
		return ""
	}
	message := ptQGet(rec, "message", pyObj{})
	content := message
	if m, ok := message.(pyObj); ok {
		content = ptQGet(m, "content", nil)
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
			case pyObj:
				if ptQGet(blk, "type", nil) == "text" {
					parts = append(parts, ptQGet(blk, "text", ""))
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
		text := pyStrip(part)
		for strings.HasPrefix(text, "<system-reminder>") {
			end := strings.Index(text, "</system-reminder>")
			if end < 0 {
				text = ""
			} else {
				text = pyStrip(text[end+len("</system-reminder>"):])
			}
		}
		if text == "" {
			continue
		}
		harness := false
		for _, pre := range ptQHarnessTaskPrefixes {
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
func colEmptyModelBuckets() pyObj {
	return pyObj{{"fresh_input", int64(0)}, {"cache_read", int64(0)}, {"cache_create", int64(0)},
		{"cache_create_1h", int64(0)}, {"cache_create_5m", int64(0)}, {"output", int64(0)}}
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
			colFail("usage_int_of_float")
		}
		return int64(x)
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				colFail("usage_int_overflow")
			}
			return n
		}
		return colPyInt(pyFloatOf(x))
	}
	colFail("usage_int_of_type")
	return 0
}

// colStrictInt is a usage count Python adds without int(): an int, or a hand-off.
func colStrictInt(v any) int64 {
	switch x := v.(type) {
	case int64, int:
		return colPyInt(x)
	case json.Number:
		if pyNumberIsInt(x) {
			return colPyInt(x)
		}
	}
	colFail("usage_value_not_int")
	return 0
}

// colNetRequestIsEmpty is _net_request_is_empty(u).
func colNetRequestIsEmpty(u pyObj) bool {
	if ptQTruthy(ptQGet(u, "n", int64(1))) {
		return false
	}
	for _, f := range colBucketFields {
		if colPyInt(ptQGet(u, f, nil)) != 0 {
			return false
		}
	}
	return true
}

// colAddBuckets adds a request's usage to a model bucket (ordered dict).
func colAddBuckets(b pyObj, inp, cr, cc, cc1h, cc5m, out int64) {
	for i, d := range []int64{inp, cr, cc, cc1h, cc5m, out} {
		b[i].v = b[i].v.(int64) + d
	}
}

// colGetOrAdd is d.setdefault(k, make()).
func colGetOrAdd(d *pyObj, k string, mk func() any) any {
	for _, kv := range *d {
		if kv.k == k {
			return kv.v
		}
	}
	v := mk()
	*d = append(*d, pyKV{k, v})
	return v
}

// colPyObjRef is a pyObj that can grow in place inside another pyObj.
type colPyObjRef struct{ o pyObj }

// colRequestLocalDay is _request_local_day(ts) ("" = None).
func colRequestLocalDay(ts any) string {
	s, ok := ts.(string)
	if !ok || s == "" {
		return ""
	}
	t, ok := parseISO(s)
	if !ok {
		colFail("request_ts_shape") // fromisoformat accepts more shapes than parseISO
	}
	c := colTZDefault()
	defer colRecoverFB()
	return c.localDay(t)
}

// colAggregateRequestUsage is _aggregate_request_usage(requests):
// (totals, request_days). totals["api_call_timestamps"] holds pyDT values
// (feed them to colCallGapStats); request_days maps key -> day or nil.
func colAggregateRequestUsage(requests pyObj) (agg pyObj, days pyObj) {
	var tIn, tOut, tCR, tCC, tCC1h, tCC5m, calls int64
	var stamps []any
	modelUsage := pyObj{}
	bd := map[string]pyObj{}
	var bdKeys []string
	du := map[string]*colPyObjRef{}
	var duKeys []string
	days = pyObj{}
	for _, kv := range requests {
		u, ok := kv.v.(pyObj)
		if !ok {
			colFail("request_usage_not_dict")
		}
		if colNetRequestIsEmpty(u) {
			continue
		}
		inp, out := colStrictInt(ptQGet(u, "inp", nil)), colStrictInt(ptQGet(u, "out", nil))
		cr, cc := colStrictInt(ptQGet(u, "cr", nil)), colStrictInt(ptQGet(u, "cc", nil))
		cc1h, cc5m := colStrictInt(ptQGet(u, "cc_1h", nil)), colStrictInt(ptQGet(u, "cc_5m", nil))
		tIn += inp
		tOut += out
		tCR += cr
		tCC += cc
		tCC1h += cc1h
		tCC5m += cc5m
		ts := ptQGet(u, "ts", nil)
		if !ptQTruthy(ptQGet(u, "advisor", nil)) && ptQTruthy(ptQGet(u, "n", int64(1))) {
			calls++
			if s, isStr := ts.(string); isStr && s != "" {
				if t, ok := parseISO(s); ok {
					stamps = append(stamps, t)
				} else {
					colFail("request_ts_shape")
				}
			}
		}
		model, ok := ptQGet(u, "model", nil).(string)
		if !ok {
			colFail("request_model_not_str")
		}
		billable := inp + cc + out
		found := false
		for i := range modelUsage {
			if modelUsage[i].k == model {
				modelUsage[i].v = modelUsage[i].v.(int64) + billable
				found = true
				break
			}
		}
		if !found {
			modelUsage = append(modelUsage, pyKV{model, billable})
		}
		b, ok := bd[model]
		if !ok {
			b = colEmptyModelBuckets()
			bd[model] = b
			bdKeys = append(bdKeys, model)
		}
		colAddBuckets(b, inp, cr, cc, cc1h, cc5m, out)
		var day any
		if dv, has := pyObjGet(u, "day"); has {
			day = dv
		} else if d := colRequestLocalDay(ts); d != "" {
			day = d
		}
		days = append(days, pyKV{kv.k, day})
		if ptQTruthy(day) {
			ds, isStr := day.(string)
			if !isStr {
				colFail("request_day_not_str")
			}
			ref, ok := du[ds]
			if !ok {
				ref = &colPyObjRef{}
				du[ds] = ref
				duKeys = append(duKeys, ds)
			}
			mb := colGetOrAdd(&ref.o, model, func() any { return colEmptyModelBuckets() }).(pyObj)
			colAddBuckets(mb, inp, cr, cc, cc1h, cc5m, out)
		}
	}
	breakdownObj := make(pyObj, len(bdKeys))
	for i, k := range bdKeys {
		breakdownObj[i] = pyKV{k, bd[k]}
	}
	dailyObj := make(pyObj, len(duKeys))
	for i, k := range duKeys {
		dailyObj[i] = pyKV{k, du[k].o}
	}
	if stamps == nil {
		stamps = []any{}
	}
	agg = pyObj{
		{"total_input", tIn}, {"total_output", tOut}, {"total_cache_read", tCR},
		{"total_cache_create", tCC}, {"total_cache_create_1h", tCC1h}, {"total_cache_create_5m", tCC5m},
		{"api_calls", calls}, {"api_call_timestamps", stamps},
		{"model_usage", modelUsage}, {"model_usage_breakdown", breakdownObj}, {"daily_usage", dailyObj},
	}
	return agg, days
}

// colDailyUsageFromMerged is _daily_usage_from_merged(merged).
func colDailyUsageFromMerged(merged pyObj) pyObj {
	combined := pyObj{}
	refs := map[string]*colPyObjRef{}
	for _, kv := range merged {
		u, ok := kv.v.(pyObj)
		if !ok {
			colFail("request_usage_not_dict")
		}
		if colNetRequestIsEmpty(u) {
			continue
		}
		day := "undated" // UNDATED_USAGE_KEY
		if dv := ptQGet(u, "day", nil); ptQTruthy(dv) {
			s, isStr := dv.(string)
			if !isStr {
				colFail("request_day_not_str")
			}
			day = s
		}
		model := "unknown"
		if mv := ptQGet(u, "model", nil); ptQTruthy(mv) {
			s, isStr := mv.(string)
			if !isStr {
				colFail("request_model_not_str")
			}
			model = s
		}
		ref, ok := refs[day]
		if !ok {
			ref = &colPyObjRef{}
			refs[day] = ref
			combined = append(combined, pyKV{day, nil})
		}
		b := colGetOrAdd(&ref.o, model, func() any { return colEmptyModelBuckets() }).(pyObj)
		colAddBuckets(b, colPyInt(ptQGet(u, "inp", nil)), colPyInt(ptQGet(u, "cr", nil)), colPyInt(ptQGet(u, "cc", nil)),
			colPyInt(ptQGet(u, "cc_1h", nil)), colPyInt(ptQGet(u, "cc_5m", nil)), colPyInt(ptQGet(u, "out", nil)))
	}
	for i := range combined {
		combined[i].v = refs[combined[i].k].o
	}
	return combined
}

// colCallGapStats is trends._compute_call_gap_stats(timestamps): avg, max,
// p95 (nil = None; floats otherwise).
func colCallGapStats(stamps []any) (avg, mx, p95 any) {
	if len(stamps) < 2 {
		return nil, nil, nil
	}
	ts := make([]pyDT, len(stamps))
	for i, s := range stamps {
		t, ok := s.(pyDT)
		if !ok {
			colFail("gap_stats_not_datetime")
		}
		ts[i] = t
	}
	var gaps []float64
	for i := 1; i < len(ts); i++ {
		if d := secondsBetween(ts[i], ts[i-1]); d >= 0 {
			gaps = append(gaps, d)
		}
	}
	if len(gaps) == 0 {
		return nil, nil, nil
	}
	sorted := append([]float64(nil), gaps...)
	sort.Float64s(sorted)
	n := len(sorted)
	idx := max(0, min(n-1, int(math.Ceil(float64(float64(n)*0.95)))-1))
	m := gaps[0]
	for _, g := range gaps[1:] {
		if g > m {
			m = g
		}
	}
	return float64(pySum(gaps) / float64(len(gaps))), m, sorted[idx]
}

// colDeepCopy is copy.deepcopy for decoded values.
func colDeepCopy(v any) any {
	switch x := v.(type) {
	case pyObj:
		if x == nil {
			return pyObj(nil)
		}
		out := make(pyObj, len(x))
		for i, kv := range x {
			out[i] = pyKV{kv.k, colDeepCopy(kv.v)}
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

package ledger

// col_parse.go (P2): sessions._parse_session_jsonl(path) for `tokopt collect`,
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
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/valyala/fastjson"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

type colParseKey struct {
	path, ws, we string
	size, mtime  int64
}

// colParseMemo is _parse_session_jsonl_cache (per process). Prefetch
// goroutines (col_prefetch.go) fill it too, so it is used under colParseMu;
// colParseFlight holds the keys being computed, each with a channel closed
// when its computation ends (whether or not it stored a result).
var (
	colParseMu     sync.Mutex
	colParseMemo   = map[colParseKey]pyx.Dict{}
	colParseFlight = map[colParseKey]chan struct{}{}
)

// ColParseSession is _parse_session_jsonl(path) (no window). nil is Python's
// None. The result is the caller's own copy.
func ColParseSession(e *store.ColEnv, path string) pyx.Dict {
	return ColParseSessionWindow(e, path, "", "")
}

// ColParseSessionWindow is _parse_session_jsonl(path, window_start, window_end)
// with the bounds as their isoformat() ("" = None), as native_compute passes them.
func ColParseSessionWindow(e *store.ColEnv, path, ws, we string) pyx.Dict {
	return colParseSessionWindow(e, path, ws, we, colParseOwn)
}

// ColParseSessionShared is ColParseSession without the copy: the memoized
// result itself, shared with every later caller. The caller must change
// nothing in it (copy what it modifies, as ColDeepCopy does).
func ColParseSessionShared(e *store.ColEnv, path string) pyx.Dict {
	return colParseSessionWindow(e, path, "", "", colParseShared)
}

// colParseMode is what colParseSessionWindow returns.
type colParseMode int

const (
	colParseOwn      colParseMode = iota // the caller's own copy
	colParseShared                       // the memoized value itself (read only)
	colParsePrefetch                     // a warm-up (col_prefetch.go): the memoized value (read only), or nil
)

// colParseSessionWindow is ColParseSessionWindow. A prefetch computes only
// what the memo would keep and never waits for a computation already running.
func colParseSessionWindow(e *store.ColEnv, path, ws, we string, mode colParseMode) pyx.Dict {
	prefetch := mode == colParsePrefetch
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil // opening raises OSError / PermissionError: None
	}
	if st.Size() > transcript.LargeBytes {
		if prefetch {
			return nil // read through the transcript index, which it may write: never memoized
		}
		return colParseLarge(e, path, ws, we)
	}
	mk := colParseKey{path, ws, we, st.Size(), st.ModTime().UnixNano()}
	for {
		colParseMu.Lock()
		if v, ok := colParseMemo[mk]; ok {
			colParseMu.Unlock()
			if mode != colParseOwn {
				return v
			}
			return ColDeepCopy(v).(pyx.Dict)
		}
		done, running := colParseFlight[mk]
		if !running {
			colParseFlight[mk] = make(chan struct{})
			colParseMu.Unlock()
			break
		}
		colParseMu.Unlock()
		if prefetch {
			return nil
		}
		// Another goroutine computes it: its result lands in the memo, or (it
		// failed) this call computes it as it always did.
		<-done
	}
	defer func() {
		colParseMu.Lock()
		close(colParseFlight[mk])
		delete(colParseFlight, mk)
		colParseMu.Unlock()
	}()
	if prefetch && e.CacheRoot == "" {
		return nil // a snapshot parse: not memoized
	}
	key := keepwarm.ColPathKey(path)
	job := transcript.ComputeJob{Kind: "session", Src: key, Reason: ColSidechainPathReason(path), Ws: ws, We: we}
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
		ctx := keepwarm.ColBuildComputeCtx(e, nil)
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
			if runs-changed >= keepwarm.ColModelRoundsMax {
				store.ColFail("parse_need_models") // Python: no result after 3 runs, it parses itself
			}
			keepwarm.ColBuildComputeCtx(e, h.Models)
		default:
			// The file changed under the projection (a live transcript): parse again.
			if h.Reason == "projection" || h.Reason == "stat" {
				if prefetch {
					return nil // a live transcript: left to the caller, when it gets there
				}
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
	var out pyx.Dict
	if v != nil {
		o, ok := v.(pyx.Dict)
		if !ok {
			store.ColFail("parse_result_shape")
		}
		out = colApplyTopic(e, o, &sm, func() (string, bool) { return colTopicFromProjection(e, key, size, mtime) })
	}
	colParseMu.Lock()
	if len(colParseMemo) >= 4096 { // measure._PARSE_CACHE_MAX-like bound
		clear(colParseMemo)
	}
	colParseMemo[colParseKey{path, ws, we, size, mtime}] = out
	colParseMu.Unlock()
	if out == nil || mode != colParseOwn {
		return out
	}
	return ColDeepCopy(out).(pyx.Dict)
}

// colParseLarge is _parse_session_jsonl(path) for a transcript over
// LARGE_BYTES. Python reads it through transcript_stream.open_transcript (one
// pass of the transcript index; the result is never memoized), so the
// indexed lines are projected with the "session" profile into a temporary
// file and transcript.ComputeSession runs over that projection.
func colParseLarge(e *store.ColEnv, path, ws, we string) pyx.Dict {
	r, err := quality.ColTSOpenIndexed(path)
	if err != nil {
		return nil // open_transcript raises OSError: None
	}
	proj := keepwarm.ColProjectTemp(r, transcript.ProjectSession)
	defer os.Remove(proj)
	job := transcript.ComputeJob{Kind: "session", Src: keepwarm.ColPathKey(path), Reason: ColSidechainPathReason(path), Ws: ws, We: we}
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
func colParseSnapshot(e *store.ColEnv, path string, job transcript.ComputeJob) pyx.Dict {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil
	}
	if st.Size() > transcript.LargeBytes {
		return colParseLarge(e, path, job.Ws, job.We)
	}
	proj, ok := keepwarm.ColSnapshotProject(path, st.Size(), transcript.ProjectSession)
	if !ok {
		return nil // opening raises OSError: None
	}
	defer os.Remove(proj)
	return colParseProjected(e, job, proj)
}

// colParseProjected runs transcript.ComputeSession over an uncached session projection
// (the need_models rounds included) and applies the topic step from it.
func colParseProjected(e *store.ColEnv, job transcript.ComputeJob, proj string) pyx.Dict {
	var p fastjson.Parser
	var body []byte
	for runs := 1; body == nil; runs++ {
		line := keepwarm.ColComputeProjFile(keepwarm.ColBuildComputeCtx(e, nil), job, proj, &p)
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
			if runs >= keepwarm.ColModelRoundsMax {
				store.ColFail("parse_need_models")
			}
			keepwarm.ColBuildComputeCtx(e, h.Models)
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
	o, ok := v.(pyx.Dict)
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

// colApplyTopic is the topic step of native_compute.session: pop the
// candidates, then topic = first non-None _extract_topic(_task_user_text(r)).
// When none of the kept candidates yields one and Go kept no more, Python
// parses the whole file itself; here the projection is read again for the
// remaining user records (the same lines Python's parser would read). A topic
// holding a lone surrogate (sm: the stand-ins of the decoded result) hands
// off: Python stores that str as it is.
func colApplyTopic(e *store.ColEnv, o pyx.Dict, sm *pyx.SurMasker, more func() (string, bool)) pyx.Dict {
	cands, _ := pyx.DictGetOr(o, "__topic_candidates", nil).([]any)
	haveMore, _ := pyx.DictGetOr(o, "__topic_more", nil).(bool)
	out := make(pyx.Dict, 0, len(o))
	for _, kv := range o {
		if kv.K != "__topic_candidates" && kv.K != "__topic_more" {
			out = append(out, kv)
		}
	}
	var topic any
	found := false
	for _, c := range cands {
		rec, ok := c.(pyx.Dict)
		if !ok {
			store.ColFail("parse_topic_candidate")
		}
		if t, ok := ColExtractTopic(e, ColTaskUserText(e, rec)); ok {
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

func jsonObjSetKey(o pyx.Dict, k string, v any) pyx.Dict {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, pyx.DictItem{K: k, V: v})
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
	proj, ok := keepwarm.ColSnapshotProject(key, size, transcript.ProjectSession)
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
	// The topic is in the first user lines; ReadBytes joins a longer line.
	r := bufio.NewReaderSize(f, 64<<10)
	var sm pyx.SurMasker
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && !transcript.SurelyNotJSON(line) {
			v, jerr := sm.Loads(string(line))
			rec, ok := v.(pyx.Dict)
			if jerr != nil || !ok {
				store.ColFail("parse_topic_projection_line")
			}
			if pyx.DictGetOr(rec, "type", nil) == "user" {
				if t, ok := ColExtractTopic(e, ColTaskUserText(e, rec)); ok {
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

	ColRedactStatusOnce  sync.Once
	ColRedactProblemOnce sync.Once
)

// ColStripANSI is runtime._strip_ansi(text).
func ColStripANSI(s string) string {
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

// ColExtractTopic is sessions._extract_topic(text); ok=false is None.
func ColExtractTopic(e *store.ColEnv, text string) (string, bool) {
	if text == "" {
		return "", false
	}
	text = ColStripANSI(pyx.StripSpace(text))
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
// reason goes to stderr once (redact.CustomProblem), and a failed load is recorded
// in the status file as Python does.
func colRedact(e *store.ColEnv, text string) (string, bool) {
	if !colRedactFirst(e) {
		return "", false
	}
	out, ok := redact.Credentials(text, false)
	if !ok {
		return "", false // text redaction cannot judge is withheld
	}
	return out, true
}

// colRedactFirst runs the side effects of the process's first redaction (the
// status file, its stderr lines, a warning), once, and says whether text may
// be redacted natively. ColPrefetchOK runs it on the caller's goroutine before
// any warm-up can, so those lines keep their place and no warm-up writes
// redact.WarnOut while a caller has it redirected.
func colRedactFirst(e *store.ColEnv) bool {
	if redact.CustomInPlay() || !redact.StatusSure() {
		ColRedactProblemOnce.Do(func() {
			redact.WriteStatus(time.Now())
			if msg, blocked := redact.CustomProblem(); blocked {
				e.Warning(msg + "\n")
			}
		})
		return false
	}
	ColRedactStatusOnce.Do(func() { redact.WriteStatus(time.Now()) })
	return true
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
		if _, installed := keepwarm.ColBuildComputeCtx(e, nil).ResolveSkill(name); !installed {
			return ""
		}
	}
	if args != "" {
		return "/" + name + " " + args
	}
	return "/" + name
}

// ColTaskUserText is quality_archive._task_user_text(record).
func ColTaskUserText(e *store.ColEnv, rec pyx.Dict) string {
	if pyx.PtQTruthy(pyx.DictGetOr(rec, "isMeta", nil)) || pyx.PtQTruthy(pyx.DictGetOr(rec, "isCompactSummary", nil)) {
		return ""
	}
	message := pyx.DictGetOr(rec, "message", pyx.Dict{})
	content := message
	if m, ok := message.(pyx.Dict); ok {
		content = pyx.DictGetOr(m, "content", nil)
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
			case pyx.Dict:
				if pyx.DictGetOr(blk, "type", nil) == "text" {
					parts = append(parts, pyx.DictGetOr(blk, "text", ""))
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

// ColDeepCopy is copy.deepcopy for decoded values.
func ColDeepCopy(v any) any {
	switch x := v.(type) {
	case pyx.Dict:
		if x == nil {
			return pyx.Dict(nil)
		}
		out := make(pyx.Dict, len(x))
		for i, kv := range x {
			out[i] = pyx.DictItem{K: kv.K, V: ColDeepCopy(kv.V)}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = ColDeepCopy(e)
		}
		return out
	}
	return v
}

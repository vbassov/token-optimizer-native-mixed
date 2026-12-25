package quality

// pt_quality_parse.go: the transcript parser of the due quality tick, ported
// from
// skills/token-optimizer/scripts/_measure/quality_archive.py:
// _parse_jsonl_for_quality (465-793) with its recovery tracker
// (_rec_track_tool_use / _rec_track_tool_result / _finalize_compaction_boundary
// / _recovery_window_metrics, 290-462), _hook_payload_text (275),
// _extract_user_text (128), _extract_tool_result_text and
// _tool_result_looks_failed (1942-1968), runtime._context_usage /
// _valid_context_usage / _context_token_count / _safe_int, and
// quality_checkpoint.save / restore / lines / ParseFailure.
//
// Read-only. It fills PtQualityData (pt_quality_score.go) and builds the
// "_quality_checkpoint" dict exactly as Python stores it in the quality cache.
// Whatever Python would crash on (a TypeError the parser does not catch,
// aborting the tick) or decode differently (invalid UTF-8 under
// errors="replace", JSON pyx.Loads cannot judge, non-str ids and paths)
// panics with pyx.Unsure: the whole tick goes to Python.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ptQLineBytes       = 16 * 1024 * 1024 // transcript_stream.LINE_BYTES
	ptQLargeBytes      = 96 * 1024 * 1024 // transcript_stream.LARGE_BYTES
	ptQRecWindowCalls  = 20               // _RECOVERY_WINDOW_CALLS
	ptQRecMinMatched   = 10               // _RECOVERY_MIN_MATCHED_CALLS
	ptQRecPendingMax   = 100_000          // _RECOVERY_PENDING_MAX
	ptQRecEventsKept   = 40               // _RECOVERY_EVENTS_KEPT
	ptQCompletedMaxLen = 25
	ptQRecentSigsLen   = 50
)

var (
	ptQDecisionRe = pyx.LazyPy(`\b(chose|decided|because|instead of|went with|going with|switched to|`+
		`prefer|better to|should use|will use|picking|opting for|let's use|`+
		`using .+ over|settled on|sticking with)\b`, pyx.ReI)
	ptQLoopNoticeRe    = pyx.LazyPy(`\[Token Optimizer\] (?:Retry loop:|Loop:)`, 0)
	ptQRestoreNoticeRe = pyx.LazyPy(`\[Token Optimizer\] Post-compact recovery \(`, 0)
	ptQCaptureNoticeRe = pyx.LazyPy(`Captured .{0,70}checkpoint`, pyx.ReI)
	ptQExitCodeRe      = pyx.LazyPy(`(?:Exit code|exited with (?:code|status)|Process exited with code)\s*:?\s*([1-9]\d*)`, pyx.ReI)
	ptQExpandRe        = pyx.LazyPy(`(?:measure\.py|token.optimizer)[\s\S]{0,150}\bexpand\b|\bexpand\s+(?:toolu_|exec-|[a-f0-9]{12,})`, 0)
	ptQTestRunnerRe    = pyx.LazyPy(`(?:\bpytest\b|\bunittest\b|\b(?:npm|pnpm|yarn|bun|cargo|go)\s+(?:run\s+)?test\b|\bnode\s+[^\n]*--test\b)`, 0)
	ptQToolFailureRe   = pyx.LazyPy(`(`+
		`\btraceback\b|\bexception\b|\bfailed\b|\bfailure\b|\bfatal:|\berror:|`+
		`\bpermission denied\b|\bno such file or directory\b|\bcommand not found\b|`+
		`\bexit (?:code|status) [2-9]\d*\b|\bexited with code [2-9]\d*\b|\breturned non-zero\b|`+
		`\breturncode [2-9]\d*\b|\btimed out\b|\bsyntaxerror\b|\btypeerror\b|\bvalueerror\b|`+
		`\bassertionerror\b|\bnpm err!|\btests? failed\b`+
		`)`, pyx.ReI)
	ptQToolSuccessCountRe = pyx.LazyPy(`\b(?:0 failed|0 failures|0 errors|no failures|no errors)\b`, pyx.ReI)
	ptQToolNonzeroFailRe  = pyx.LazyPy(`\b[1-9]\d*\s+(?:failed|failures|errors)\b`, pyx.ReI)
)

var ptQHookTextKeys = []string{"text", "content", "stdout", "systemMessage",
	"additionalContext", "hookSpecificOutput", "attachment", "message", "payload"}

// ---- small Python helpers ----------------------------------------------------------

// ptQOMap is a dict with str keys in insertion order (pop then re-insert
// moves a key to the end, as in Python).
type ptQOMap[V any] struct {
	keys []string
	vals []V
	live []bool
	pos  map[string]int
	n    int
}

func newPtQOMap[V any]() *ptQOMap[V] { return &ptQOMap[V]{pos: map[string]int{}} }

func (m *ptQOMap[V]) get(k string) (V, bool) {
	if i, ok := m.pos[k]; ok {
		return m.vals[i], true
	}
	var z V
	return z, false
}

func (m *ptQOMap[V]) set(k string, v V) {
	if i, ok := m.pos[k]; ok {
		m.vals[i] = v
		return
	}
	m.pos[k] = len(m.keys)
	m.keys = append(m.keys, k)
	m.vals = append(m.vals, v)
	m.live = append(m.live, true)
	m.n++
}

func (m *ptQOMap[V]) pop(k string) (V, bool) {
	i, ok := m.pos[k]
	if !ok {
		var z V
		return z, false
	}
	delete(m.pos, k)
	m.live[i] = false
	m.n--
	v := m.vals[i]
	var z V
	m.vals[i] = z
	return v, true
}

func (m *ptQOMap[V]) each(fn func(k string, v V)) {
	for i, k := range m.keys {
		if m.live[i] {
			fn(k, m.vals[i])
		}
	}
}

// PtQPyStr is str(v) for a decoded JSON value (repr for containers).
func PtQPyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ptQPyRepr(v)
}

// ptQPyRepr is repr(v) for a decoded JSON value.
func ptQPyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		return pyx.ReprStr(x)
	case float64:
		return pyx.FloatStr(x)
	case json.Number:
		if pyx.NumberIsInt(x) {
			return pyx.IntRepr(x)
		}
		return pyx.FloatStr(pyx.FloatOf(x))
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = ptQPyRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case pyx.Dict:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = pyx.ReprStr(kv.K) + ": " + ptQPyRepr(kv.V)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	pyx.Fail("repr of an unexpected type")
	return ""
}

// ptQGetStr is d.get(key, def) required to be a str (anything else makes
// Python's str operations raise).
func ptQGetStr(o pyx.Dict, key, def string) string {
	v, ok := pyx.DictGet(o, key)
	if !ok {
		return def
	}
	s, isStr := v.(string)
	if !isStr {
		pyx.Fail("non-str " + key)
	}
	return s
}

// ptQLen is len(v) for a str, list or dict (anything else raises TypeError).
func ptQLen(v any) int64 {
	switch x := v.(type) {
	case string:
		return int64(pyx.RuneLen(x))
	case []any:
		return int64(len(x))
	case pyx.Dict:
		return int64(len(x))
	}
	pyx.Fail("len() of a non-sized value")
	return 0
}

// ptQWordCount is len(s.split()).
func ptQWordCount(s string) int { return len(strings.FieldsFunc(s, pyx.IsPySpace)) }

// ptQDumpsCompactSorted is json.dumps(v, sort_keys=True, ensure_ascii=False,
// separators=(",", ":")).
func ptQDumpsCompactSorted(v any) string {
	var b strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			b.WriteByte('[')
			for i, e := range x {
				if i > 0 {
					b.WriteByte(',')
				}
				walk(e)
			}
			b.WriteByte(']')
		case pyx.Dict:
			kvs := append(pyx.Dict(nil), x...)
			sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].K < kvs[j].K })
			b.WriteByte('{')
			for i, kv := range kvs {
				if i > 0 {
					b.WriteByte(',')
				}
				pyx.DumpStr(&b, kv.K, false)
				b.WriteByte(':')
				walk(kv.V)
			}
			b.WriteByte('}')
		default:
			pyx.DumpTo(&b, v, false, true)
		}
	}
	walk(v)
	return b.String()
}

// ---- usage (runtime.py) ----------------------------------------------------------------

// ptQValidContextUsage is runtime._valid_context_usage.
func ptQValidContextUsage(u pyx.Dict) bool {
	var values []any
	for _, k := range []string{"input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		if v, ok := pyx.DictGet(u, k); ok {
			values = append(values, v)
		}
	}
	if pyx.PtQSafeInt(pyx.DictGetOr(u, "cache_creation_input_tokens", nil)) == 0 {
		nestedV := pyx.DictGetOr(u, "cache_creation", pyx.Dict{})
		nested, ok := nestedV.(pyx.Dict)
		if !ok {
			return false
		}
		for _, k := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
			if v, ok := pyx.DictGet(nested, k); ok {
				values = append(values, v)
			}
			if _, ok := pyx.DictGet(u, k); !pyx.PtQTruthy(pyx.DictGetOr(nested, k, nil)) && ok {
				values = append(values, pyx.DictGetOr(u, k, nil))
			}
		}
	}
	for _, v := range values {
		if s, ok := v.(string); ok {
			f, valid, sure := pyx.ParseFloatStr(s)
			if !sure {
				pyx.Fail("float() of an unusual str")
			}
			if !valid {
				return false
			}
			if !(f-f == 0) || f < 0 {
				return false
			}
			continue
		}
		switch x := v.(type) {
		case nil, []any, pyx.Dict:
			return false
		case json.Number:
			if pyx.NumberIsInt(x) {
				var z big.Int
				z.SetString(string(x), 10)
				if z.Sign() < 0 {
					return false
				}
				if z.BitLen() > 1023 {
					return false // OverflowError
				}
				continue
			}
		}
		f, st := pyx.FloatAny(v)
		if st != pyx.FloatOK || !(f-f == 0) || f < 0 {
			return false
		}
	}
	return true
}

// PtQContextTokenCount is runtime._context_token_count.
func PtQContextTokenCount(v any) int64 {
	u, ok := v.(pyx.Dict)
	if !ok {
		return 0
	}
	creation := pyx.PtQSafeInt(pyx.DictGetOr(u, "cache_creation_input_tokens", nil))
	if creation == 0 {
		nested, ok := pyx.DictGetOr(u, "cache_creation", nil).(pyx.Dict)
		if !ok {
			nested = pyx.Dict{}
		}
		for _, k := range []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"} {
			x := pyx.DictGetOr(nested, k, nil)
			if !pyx.PtQTruthy(x) {
				x = pyx.DictGetOr(u, k, nil)
			}
			creation = PtQAddInt(creation, pyx.PtQSafeInt(x))
		}
	}
	return PtQAddInt(PtQAddInt(pyx.PtQSafeInt(pyx.DictGetOr(u, "input_tokens", nil)), pyx.PtQSafeInt(pyx.DictGetOr(u, "cache_read_input_tokens", nil))), creation)
}

func PtQAddInt(a, b int64) int64 {
	s := a + b
	if (b > 0 && s < a) || (b < 0 && s > a) {
		pyx.Fail("int overflow")
	}
	return s
}

// PtQContextUsage is runtime._context_usage.
func PtQContextUsage(u pyx.Dict) any {
	if its, ok := pyx.DictGetOr(u, "iterations", nil).([]any); ok {
		for i := len(its) - 1; i >= 0; i-- {
			it, ok := its[i].(pyx.Dict)
			if !ok || pyx.DictGetOr(it, "type", nil) != "message" {
				continue
			}
			if ptQValidContextUsage(it) && PtQContextTokenCount(it) > 0 {
				return it
			}
			break
		}
	}
	return u
}

// ---- record text ---------------------------------------------------------------------

// ptQExtractUserText is _extract_user_text.
func ptQExtractUserText(rec pyx.Dict) string {
	msg := pyx.DictGetOr(rec, "message", pyx.Dict{})
	switch m := msg.(type) {
	case pyx.Dict:
		switch c := pyx.DictGetOr(m, "content", "").(type) {
		case string:
			return c
		case []any:
			return ptQJoinBlockTexts(c)
		}
	case string:
		return m
	}
	return ""
}

// ptQJoinBlockTexts is " ".join(b.get("text", "") if isinstance(b, dict)
// else str(b) for b in blocks).
func ptQJoinBlockTexts(blocks []any) string {
	parts := make([]string, len(blocks))
	for i, b := range blocks {
		if d, ok := b.(pyx.Dict); ok {
			parts[i] = ptQGetStr(d, "text", "")
		} else {
			parts[i] = PtQPyStr(b)
		}
	}
	return strings.Join(parts, " ")
}

// ptQToolResultText is _extract_tool_result_text.
func ptQToolResultText(block pyx.Dict) string {
	rc := pyx.DictGetOr(block, "content", "")
	if l, ok := rc.([]any); ok {
		return ptQJoinBlockTexts(l)
	}
	return PtQPyStr(rc)
}

// ptQToolResultLooksFailed is _tool_result_looks_failed.
func ptQToolResultLooksFailed(block pyx.Dict, text string) bool {
	if v, _ := pyx.DictGet(block, "is_error"); v == true {
		return true
	}
	t := pyx.StripSpace(text)
	if t == "" {
		return false
	}
	head := pyx.RuneHead(t, 2000)
	if !ptQFailureLiteralFound(head) {
		return false // the failure search cannot match: False either way
	}
	if ptQSuccessCountFound(t) && pyx.ReSearch(ptQToolNonzeroFailRe(), t) == nil {
		return false
	}
	return pyx.ReSearch(ptQToolFailureRe(), head) != nil
}

// ptQSuccessCountFound is re.search(ptQToolSuccessCountRe, t) is not None,
// tried only where a match can start. Every alternative starts with "0 " or
// "no " under re.I, and the translated pattern lets only n/N, o/O, "0" and " "
// match those characters (pyx.pyreCaseSet), so an anchored match at each such
// start finds a match exactly when the search does. The lookbehind of the
// leading \b sees the whole subject, since the match runs on all of it.
func ptQSuccessCountFound(t string) bool {
	var rs []rune // []rune(t), built at the first candidate
	ri := 0       // rune index of t[bi], as []rune(t) and regexp2 count
	for bi := 0; bi < len(t); {
		c := t[bi]
		if c < utf8.RuneSelf {
			if (c == '0' && bi+1 < len(t) && t[bi+1] == ' ') ||
				((c == 'n' || c == 'N') && bi+2 < len(t) && (t[bi+1] == 'o' || t[bi+1] == 'O') && t[bi+2] == ' ') {
				if rs == nil {
					rs = []rune(t)
				}
				if m, _ := pyx.PyreMatchAt(ptQToolSuccessCountRe(), rs, ri); m != nil {
					return true
				}
			}
			bi++
		} else {
			// an invalid byte is one rune (U+FFFD) here and in []rune(t)
			_, n := utf8.DecodeRuneInString(t[bi:])
			bi += n
		}
		ri++
	}
	return false
}

// ptQFailureLiterals: every alternative of ptQToolFailureRe holds one of
// these as consecutive literal characters, so a match needs one of them in
// the subject under the pattern's case-insensitive matching.
var ptQFailureLiterals = []string{"traceback", "exception", "failed", "failure", "fatal:", "error:",
	"permission denied", "no such file or directory", "command not found", "exit code", "exit status",
	"exited with code", "returned non-zero", "returncode", "timed out", "syntaxerror", "typeerror",
	"valueerror", "assertionerror", "npm err!"}

var ptQFailureLiteralBytes = func() [][]byte {
	out := make([][]byte, len(ptQFailureLiterals))
	for i, s := range ptQFailureLiterals {
		out[i] = []byte(s)
	}
	return out
}()

// ptQFailureFold maps a rune to the literal character the translated pattern
// lets it match under re.I (pyx.pyreCaseSet: ASCII case pairs plus U+0130 and
// U+0131 ~ i, U+017F ~ s, U+212A ~ k), or to 0, which is in no literal.
// TestPtQFailureFoldMatchesEngine checks it against the engine for every rune.
func ptQFailureFold(r rune) byte {
	switch {
	case r >= 'a' && r <= 'z', r == ' ', r == ':', r == '!', r == '-':
		return byte(r)
	case r >= 'A' && r <= 'Z':
		return byte(r + ('a' - 'A'))
	case r == 0x130, r == 0x131:
		return 'i'
	case r == 0x17F:
		return 's'
	case r == 0x212A:
		return 'k'
	}
	return 0
}

// ptQFailureLiteralFound is false only when ptQToolFailureRe cannot match
// head (at most 2000 runes): none of ptQFailureLiterals occurs in it once
// every rune is folded to the character it matches.
func ptQFailureLiteralFound(head string) bool {
	var buf [2048]byte
	folded := buf[:0]
	for _, r := range head { // an invalid byte is U+FFFD, as in []rune(head)
		folded = append(folded, ptQFailureFold(r))
	}
	for _, lit := range ptQFailureLiteralBytes {
		if bytes.Contains(folded, lit) {
			return true
		}
	}
	return false
}

// ptQHookPayloadText is _hook_payload_text(node, depth).
func ptQHookPayloadText(node any, depth int) string {
	if depth > 6 {
		return ""
	}
	switch x := node.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, len(x))
		for i, v := range x {
			parts[i] = ptQHookPayloadText(v, depth+1)
		}
		return strings.Join(parts, "\n")
	case pyx.Dict:
		var parts []string
		for _, k := range ptQHookTextKeys {
			if v, ok := pyx.DictGet(x, k); ok {
				parts = append(parts, ptQHookPayloadText(v, depth+1))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// ---- recovery tracker -------------------------------------------------------------------

// ptQCall is one tracked tool call (a dict shared by several tracker
// collections in Python; one pointer here).
type ptQCall struct {
	id               string
	line, seg        int64
	ts               any
	name, sig        string
	editVersion      int64
	testRunner       bool
	read, reread     int64
	rereadUnchanged  int64
	repeat           int64
	repeatAfterError int64
	expand           int64
	resultLine       any // None or int
	resultTS         any // None or the result record's timestamp
	errorN           int64
	shellNonzero     int64
	testErrorEdited  bool // the key exists (always True when set)
}

func (c *ptQCall) py() pyx.Dict {
	o := pyx.Dict{{K: "id", V: c.id}, {K: "line", V: c.line}, {K: "seg", V: c.seg}, {K: "ts", V: c.ts}, {K: "name", V: c.name},
		{K: "sig", V: c.sig}, {K: "edit_version", V: c.editVersion}, {K: "test_runner", V: c.testRunner},
		{K: "read", V: c.read}, {K: "reread", V: c.reread}, {K: "reread_unchanged", V: c.rereadUnchanged},
		{K: "repeat", V: c.repeat}, {K: "repeat_after_error", V: c.repeatAfterError}, {K: "expand", V: c.expand},
		{K: "result_line", V: c.resultLine}, {K: "result_ts", V: c.resultTS},
		{K: "error", V: c.errorN}, {K: "shell_nonzero", V: c.shellNonzero}}
	if c.testErrorEdited {
		o = append(o, pyx.DictItem{K: "test_error_edited", V: true})
	}
	return o
}

// ptQOpen is the open boundary dict (before _finalize_compaction_boundary).
type ptQOpen struct {
	boundaryID        string
	ordinal, line     int64
	ts                any
	trigger           any
	preTokens         any
	postTokens        any
	hostVersion       any
	model             any // None or str
	preSeg            int64
	preSegCalls       int64
	preTail           []*ptQCall
	postSegCalls      int64
	postCalls         []*ptQCall
	restoreTranscript bool
	restoreLine       any // None or int
	captureNotice     bool
	windowData        bool
}

func ptQCallList(cs []*ptQCall) []any {
	out := make([]any, len(cs))
	for i, c := range cs {
		out[i] = c.py()
	}
	return out
}

func (b *ptQOpen) py() pyx.Dict {
	return pyx.Dict{{K: "boundary_id", V: b.boundaryID}, {K: "ordinal", V: b.ordinal}, {K: "line", V: b.line}, {K: "ts", V: b.ts},
		{K: "trigger", V: b.trigger}, {K: "pre_tokens", V: b.preTokens}, {K: "post_tokens", V: b.postTokens},
		{K: "host_version", V: b.hostVersion}, {K: "model", V: b.model}, {K: "pre_seg", V: b.preSeg},
		{K: "pre_seg_calls", V: b.preSegCalls}, {K: "pre_tail", V: ptQCallList(b.preTail)},
		{K: "post_seg_calls", V: b.postSegCalls}, {K: "post_calls", V: ptQCallList(b.postCalls)},
		{K: "restore_transcript", V: b.restoreTranscript}, {K: "restore_line", V: b.restoreLine},
		{K: "capture_notice", V: b.captureNotice}, {K: "window_data", V: b.windowData}}
}

type ptQNotice struct {
	seg  int64
	kind string
	line int64
}

// ptQRec is the parser's _rec dict.
type ptQRec struct {
	pending      *ptQOMap[*ptQCall]
	completed    []*ptQCall // deque(maxlen=25)
	seg          int64
	segCompleted int64
	segIssued    int64
	recentSigs   []string // deque(maxlen=50)
	latestSig    *ptQOMap[*ptQCall]
	readVersions *ptQOMap[int64]
	versions     *ptQOMap[int64] // Counter
	boundaries   []pyx.Dict
	open         *ptQOpen
	notices      []ptQNotice
	hookseen     []string // set of tuples, in insertion order (Python's order is hash-random)
	hookKeys     map[string][]any
	sm           *pyx.SurMasker // lenient parse only: lone surrogates read as stand-ins
}

// ptQRaised is the panic value of an exception the lenient parse reproduces
// (its caller catches every exception): the UnicodeEncodeError of encoding
// a str that holds a lone surrogate.
type ptQRaised struct{ name string }

func newPtQRec() *ptQRec {
	return &ptQRec{pending: newPtQOMap[*ptQCall](), latestSig: newPtQOMap[*ptQCall](),
		readVersions: newPtQOMap[int64](), versions: newPtQOMap[int64](), hookKeys: map[string][]any{}}
}

func (r *ptQRec) hookAdd(key []any) bool {
	k := ptQDumpsCompactSorted(key)
	if _, seen := r.hookKeys[k]; seen {
		return false
	}
	r.hookKeys[k] = key
	r.hookseen = append(r.hookseen, k)
	return true
}

// py is json.loads(json.dumps(rec)) (the checkpoint snapshot).
func (r *ptQRec) py() pyx.Dict {
	pending := pyx.Dict{}
	r.pending.each(func(k string, c *ptQCall) { pending = append(pending, pyx.DictItem{K: k, V: c.py()}) })
	latest := pyx.Dict{}
	r.latestSig.each(func(k string, c *ptQCall) { latest = append(latest, pyx.DictItem{K: k, V: c.py()}) })
	ints := func(m *ptQOMap[int64]) pyx.Dict {
		o := pyx.Dict{}
		m.each(func(k string, v int64) { o = append(o, pyx.DictItem{K: k, V: v}) })
		return o
	}
	sigs := make([]any, len(r.recentSigs))
	for i, s := range r.recentSigs {
		sigs[i] = s
	}
	bs := make([]any, len(r.boundaries))
	for i, b := range r.boundaries {
		bs[i] = PtQDeepCopy(b)
	}
	var open any
	if r.open != nil {
		open = r.open.py()
	}
	notices := make([]any, len(r.notices))
	for i, n := range r.notices {
		notices[i] = pyx.Dict{{K: "seg", V: n.seg}, {K: "kind", V: n.kind}, {K: "line", V: n.line}}
	}
	hs := make([]any, len(r.hookseen))
	for i, k := range r.hookseen {
		hs[i] = append([]any(nil), r.hookKeys[k]...)
	}
	return pyx.Dict{{K: "pending", V: pending}, {K: "completed", V: ptQCallList(r.completed)}, {K: "seg", V: r.seg},
		{K: "seg_completed", V: r.segCompleted}, {K: "seg_issued", V: r.segIssued}, {K: "recent_sigs", V: sigs},
		{K: "latest_sig", V: latest}, {K: "read_versions", V: ints(r.readVersions)}, {K: "versions", V: ints(r.versions)},
		{K: "boundaries", V: bs}, {K: "open", V: open}, {K: "notices", V: notices}, {K: "hookseen", V: hs}}
}

// PtQDeepCopy copies the containers of a JSON value (a json round trip).
func PtQDeepCopy(v any) any {
	switch x := v.(type) {
	case pyx.Dict:
		out := make(pyx.Dict, len(x))
		for i, kv := range x {
			out[i] = pyx.DictItem{K: kv.K, V: PtQDeepCopy(kv.V)}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = PtQDeepCopy(e)
		}
		return out
	}
	return v
}

func (r *ptQRec) versionOf(fp string) int64 {
	v, _ := r.versions.get(fp)
	return v
}

// ptQNormFilePath is os.path.normpath(fp if isabs(fp) else join(cwd or "",
// fp)) as ntpath does it: UNC, rooted and drive-relative shapes included.
func ptQNormFilePath(fp, cwd string) string {
	vol := filepath.VolumeName(fp)
	rest := fp[len(vol):]
	rooted := rest != "" && (rest[0] == '\\' || rest[0] == '/')
	if rooted || cwd == "" || (vol != "" && !strings.EqualFold(vol, filepath.VolumeName(cwd))) {
		return filepath.Clean(fp) // absolute, nothing to join, or another drive
	}
	return filepath.Clean(cwd + `\` + rest)
}

// trackToolUse is _rec_track_tool_use(rec, block, idx, ts, cwd).
func (r *ptQRec) trackToolUse(block pyx.Dict, idx int64, ts any, cwd string) {
	tidV := pyx.DictGetOr(block, "id", nil)
	if !pyx.PtQTruthy(tidV) || int64(r.pending.n) >= ptQRecPendingMax {
		return
	}
	tid, ok := tidV.(string)
	if !ok {
		pyx.Fail("non-str tool_use id")
	}
	nameV := pyx.DictGetOr(block, "name", nil)
	name := ""
	if pyx.PtQTruthy(nameV) {
		s, ok := nameV.(string)
		if !ok {
			pyx.Fail("non-str tool name")
		}
		name = s
	}
	inp, _ := pyx.DictGetOr(block, "input", nil).(pyx.Dict)
	if inp == nil {
		inp = pyx.Dict{}
	}
	if r.sm.Leaked(name) || r.sm.LeakedValue(inp) {
		panic(ptQRaised{"UnicodeEncodeError"}) // (name + json.dumps(inp, ensure_ascii=False)).encode()
	}
	sum := sha256.Sum256([]byte(name + ptQDumpsCompactSorted(inp)))
	sig := hex.EncodeToString(sum[:])
	prev, _ := r.latestSig.get(sig)
	repeat := false
	for _, s := range r.recentSigs {
		if s == sig {
			repeat = true
			break
		}
	}
	fp := ""
	if name == "Read" || name == "Edit" || name == "Write" || name == "MultiEdit" {
		v, ok := pyx.DictGet(inp, "file_path")
		if !ok {
			v = pyx.DictGetOr(inp, "path", "")
		}
		if pyx.PtQTruthy(v) {
			s, isStr := v.(string)
			if !isStr {
				pyx.Fail("non-str file_path")
			}
			fp = s
		}
	}
	if fp != "" {
		fp = ptQNormFilePath(fp, cwd)
	}
	isread := name == "Read" && fp != ""
	_, seen := r.readVersions.get(fp)
	reread := isread && seen
	unchanged := false
	if reread {
		rv, _ := r.readVersions.get(fp)
		unchanged = rv == r.versionOf(fp)
	}
	if isread {
		r.readVersions.set(fp, r.versionOf(fp))
	}
	if (name == "Edit" || name == "Write" || name == "MultiEdit") && fp != "" {
		r.versions.set(fp, r.versionOf(fp)+1)
		for _, p := range r.completed {
			if p.testRunner && p.errorN != 0 {
				p.testErrorEdited = true
			}
		}
	}
	var editVersion int64
	r.versions.each(func(_ string, v int64) { editVersion += v })
	cmd := ""
	if name == "Bash" || name == "bash" || name == "exec_command" {
		v := pyx.DictGetOr(inp, "command", "")
		s, ok := v.(string)
		if !ok {
			pyx.Fail("non-str command")
		}
		cmd = s
	}
	b2i := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}
	call := &ptQCall{id: tid, line: idx, seg: r.seg, ts: ts, name: name, sig: sig, editVersion: editVersion,
		testRunner: pyx.ReSearch(ptQTestRunnerRe(), cmd) != nil,
		read:       b2i(isread), reread: b2i(reread), rereadUnchanged: b2i(unchanged), repeat: b2i(repeat),
		repeatAfterError: b2i(repeat && prev != nil && prev.errorN != 0 && prev.editVersion == editVersion),
		expand:           b2i(pyx.ReSearch(ptQExpandRe(), cmd) != nil)}
	r.pending.set(tid, call)
	r.segIssued++
	r.recentSigs = append(r.recentSigs, sig)
	if len(r.recentSigs) > ptQRecentSigsLen {
		r.recentSigs = r.recentSigs[1:]
	}
	r.latestSig.set(sig, call)
}

// trackToolResult is _rec_track_tool_result(rec, block, idx, ts).
func (r *ptQRec) trackToolResult(block pyx.Dict, text string, idx int64, ts any) {
	tidV := pyx.DictGetOr(block, "tool_use_id", nil)
	if !pyx.PtQTruthy(tidV) {
		return
	}
	tid, ok := tidV.(string)
	if !ok {
		pyx.Fail("non-str tool_use_id")
	}
	call, ok := r.pending.pop(tid)
	if !ok || call.seg != r.seg {
		return
	}
	call.resultLine = idx
	call.resultTS = ts
	call.errorN = 0
	if pyx.PtQTruthy(pyx.DictGetOr(block, "is_error", nil)) {
		call.errorN = 1
	}
	call.shellNonzero = 0
	if pyx.ReSearch(ptQExitCodeRe(), pyx.RuneHead(text, 4000)) != nil {
		call.shellNonzero = 1
	}
	r.completed = append(r.completed, call)
	if len(r.completed) > ptQCompletedMaxLen {
		r.completed = r.completed[1:]
	}
	r.segCompleted++
	if b := r.open; b != nil && call.seg == b.ordinal {
		b.postSegCalls++
		if len(b.postCalls) < 25 {
			b.postCalls = append(b.postCalls, call)
		}
	}
}

// windowMetrics is _recovery_window_metrics(calls, notices, seg, lo, hi).
func (r *ptQRec) windowMetrics(calls []*ptQCall, seg, lo, hi int64) pyx.Dict {
	var loops, errs, testErr, shell, repeats, rae, reads, rereads, unch, exp int64
	for _, n := range r.notices {
		if n.kind == "loop" && n.seg == seg && lo <= n.line && n.line <= hi {
			loops++
		}
	}
	for _, c := range calls {
		errs += c.errorN
		if c.errorN != 0 && c.testErrorEdited {
			testErr++
		}
		shell += c.shellNonzero
		repeats += c.repeat
		rae += c.repeatAfterError
		reads += c.read
		rereads += c.reread
		unch += c.rereadUnchanged
		exp += c.expand
	}
	first, last := any(lo), any(hi)
	if len(calls) > 0 {
		first, last = calls[0].line, calls[len(calls)-1].line
	}
	return pyx.Dict{{K: "calls", V: int64(len(calls))}, {K: "errors", V: errs}, {K: "test_errors_with_edits", V: testErr},
		{K: "shell_nonzero", V: shell}, {K: "repeats", V: repeats}, {K: "repeat_after_error", V: rae}, {K: "reads", V: reads},
		{K: "rereads", V: rereads}, {K: "rereads_unchanged", V: unch}, {K: "expansions", V: exp}, {K: "loop_notices", V: loops},
		{K: "first_line", V: first}, {K: "last_line", V: last}}
}

// finalize is _finalize_compaction_boundary(boundary, notices): the dict
// with pre_tail/post_calls popped and the window keys added.
func finalizeBoundary(e *platform.Env, r *ptQRec, b *ptQOpen) pyx.Dict {
	m := min(int64(ptQRecWindowCalls), b.preSegCalls, b.postSegCalls)
	o := b.py()
	var pre, post, endEpoch any
	if m != 0 {
		pc := b.preTail
		if int64(len(pc)) > m {
			pc = pc[int64(len(pc))-m:]
		}
		if m < 0 {
			pyx.Fail("negative matched window")
		}
		qc := b.postCalls
		if int64(len(qc)) > m {
			qc = qc[:m]
		}
		if len(pc) == 0 || len(qc) == 0 {
			pyx.Fail("an empty matched window") // IndexError / max() of an empty sequence
		}
		pre = r.windowMetrics(pc, b.preSeg, pc[0].line, b.line-1)
		var postHi int64
		for i, c := range qc {
			v := c.line
			if rl, ok := c.resultLine.(int64); ok && rl != 0 {
				v = rl
			}
			if i == 0 || v > postHi {
				postHi = v
			}
		}
		post = r.windowMetrics(qc, b.ordinal, b.line+1, postHi)
		var best *float64
		for _, c := range qc {
			if ep := KeepwarmEpoch(e, c.resultTS); ep != nil && (best == nil || *ep > *best) {
				best = ep
			}
		}
		if best != nil {
			endEpoch = *best
		}
	}
	var out pyx.Dict
	for _, kv := range o {
		if kv.K != "pre_tail" && kv.K != "post_calls" {
			out = append(out, kv)
		}
	}
	out = append(out, pyx.DictItem{K: "matched_calls", V: m}, pyx.DictItem{K: "eligible", V: m >= ptQRecMinMatched},
		pyx.DictItem{K: "pre", V: pre}, pyx.DictItem{K: "post", V: post}, pyx.DictItem{K: "end_epoch", V: endEpoch})
	var tsEpoch any
	if ep := KeepwarmEpoch(e, b.ts); ep != nil {
		tsEpoch = *ep
	}
	return append(out, pyx.DictItem{K: "ts_epoch", V: tsEpoch})
}

// KeepwarmEpoch is cache_policy._keepwarm_iso_to_epoch(ts) (nil: None).
func KeepwarmEpoch(e *platform.Env, ts any) *float64 {
	switch ts.(type) {
	case nil:
		return nil
	case bool, []any, pyx.Dict:
		return nil // "True"/"False", or a repr starting with [ or {: never ISO
	}
	s := PtQPyStr(ts)
	v, st := IsoEpoch(e, strings.ReplaceAll(s, "Z", "+00:00"), false)
	switch st {
	case PtQISOOK:
		return &v
	case PtQISOInvalid:
		return nil
	}
	if !strings.ContainsAny(s, "0123456789") {
		return nil // fromisoformat needs digits
	}
	pyx.Fail("timestamp shape this port does not judge")
	return nil
}

// ---- checkpoint (quality_checkpoint.py) ---------------------------------------------

type ptQTranscript struct {
	data     []byte
	dev, ino *big.Int
	size     int64
}

func (t *ptQTranscript) anchor(offset int64) string {
	from := max(0, offset-4096)
	n := min(offset, 4096)
	end := min(from+n, int64(len(t.data)))
	if from > end {
		from = end
	}
	sum := sha256.Sum256(t.data[from:end])
	return hex.EncodeToString(sum[:])
}

// save is quality_checkpoint.save(f, offset, rec, **values).
func (t *ptQTranscript) save(offset int64, r *ptQRec, idx, compactions, toolCalls int64, model, firstTS, lastTS any, cwd string) pyx.Dict {
	return pyx.Dict{{K: "idx", V: idx}, {K: "compactions", V: compactions}, {K: "tool_calls", V: toolCalls}, {K: "model", V: model},
		{K: "first_ts", V: firstTS}, {K: "last_ts", V: lastTS}, {K: "cwd", V: cwd}, {K: "offset", V: offset},
		{K: "device", V: json.Number(t.dev.String())}, {K: "inode", V: json.Number(t.ino.String())},
		{K: "anchor", V: t.anchor(offset)}, {K: "rec", V: r.py()}}
}

func ptQBigOf(v any) (*big.Int, bool) {
	n, ok := v.(json.Number)
	if !ok || !pyx.NumberIsInt(n) {
		return nil, false
	}
	var z big.Int
	if _, ok := z.SetString(string(n), 10); !ok {
		return nil, false
	}
	return &z, true
}

func ptQInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err == nil {
				return n
			}
		}
	}
	pyx.Fail("checkpoint value that is not an int")
	return 0
}

// restore and the tracker rebuild are in pt_quality_ckpt_restore.go.

// ---- the parser ------------------------------------------------------------------------

// parseJSONLForQuality is _parse_jsonl_for_quality(path, checkpoint). It
// returns the quality data, or reason != "" for a ParseFailure ("too_large",
// "unreadable"); ok=false hands the tick to Python.
func parseJSONLForQuality(e *platform.Env, path string, checkpoint any) (qd *PtQualityData, reason string, ok bool) {
	if platform.CatchSkip(func() { qd, reason = ParseJSONLForQualityRaw(e, path, checkpoint) }) != nil {
		return nil, "", false
	}
	return qd, reason, true
}

// ptQScanStopped is the reason of a parse that Env.ScanUntil ended: there is no
// result, and nothing may be written for it.
const ptQScanStopped = "stopped"

// ptQReadTranscript reads the whole file. ok=false: unreadable, or
// Env.ScanUntil passed on the way.
func ptQReadTranscript(e *platform.Env, path string) (*ptQTranscript, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	dev, ino, size, ok := PtQFstat(f)
	if !ok {
		return nil, false
	}
	const chunk = 8 << 20
	data := make([]byte, 0, size+1)
	for {
		if e.ScanStopped() {
			return nil, false
		}
		data = slices.Grow(data, 1)
		n, err := f.Read(data[len(data):min(cap(data), len(data)+chunk)])
		data = data[:len(data)+n]
		if err == io.EOF {
			return &ptQTranscript{data: data, dev: dev, ino: ino, size: size}, true
		}
		if err != nil {
			return nil, false
		}
	}
}

// ParseJSONLForQualityLenient is the parse of quality_archive.
// _session_stale_waste_tokens, which catches every exception: lone surrogate
// escapes are read as stand-ins (json_surrogate.go), and raised=true where
// Python raises on such a str (Python's caller then returns 0). ok=false
// hands off.
func ParseJSONLForQualityLenient(e *platform.Env, path string) (qd *PtQualityData, reason string, raised, ok bool) {
	var exc bool
	err := platform.CatchSkip(func() {
		_, exc = platform.CatchAs[ptQRaised](func() { qd, reason = parseJSONLForQualityWith(e, path, nil, &pyx.SurMasker{}) })
	})
	switch {
	case err != nil:
		return nil, "", false, false
	case exc:
		return nil, "", true, true
	}
	return qd, reason, false, true
}

func ParseJSONLForQualityRaw(e *platform.Env, path string, checkpoint any) (*PtQualityData, string) {
	return parseJSONLForQualityWith(e, path, checkpoint, nil)
}

// parseJSONLForQualityWith is the parser; sm != nil reads lone surrogate
// escapes (the lenient parse), nil hands them off as before.
func parseJSONLForQualityWith(e *platform.Env, path string, checkpoint any, sm *pyx.SurMasker) (*PtQualityData, string) {
	t, ok := ptQReadTranscript(e, path)
	if !ok {
		if e.ScanStopped() {
			return nil, ptQScanStopped
		}
		return nil, "unreadable"
	}
	// A full parse (no checkpoint, strict decoding) is memoized per process
	// (pt_quality_parse_memo.go); a checkpointed parse is incremental anyway.
	// Long-running processes turn the memo off (DisableParseMemo).
	if sm == nil && !ptQParseMemoOff.Load() && !pyx.PtQTruthy(checkpoint) {
		if sig, ok := ptQParseEnvSig(e); ok {
			if qd, reason, hit := ptQParseMemoGet(path, t, sig); hit {
				return qd, reason
			}
			qd, reason := parseTranscriptForQuality(e, t, nil, nil)
			if reason != ptQScanStopped {
				ptQParseMemoPut(path, t, sig, qd, reason)
			}
			return qd, reason
		}
	}
	return parseTranscriptForQuality(e, t, checkpoint, sm)
}

// parseTranscriptForQuality is the parse of the transcript t has read.
func parseTranscriptForQuality(e *platform.Env, t *ptQTranscript, checkpoint any, sm *pyx.SurMasker) (*PtQualityData, string) {
	qd := &PtQualityData{}
	var contextTokens *pyx.Num
	var currentModel any // None or str
	rec := newPtQRec()
	var firstTS, lastTS any // None or str
	cwd := ""
	var idx, compactions, toolCalls int64
	var saved any
	var parsedOffset, windowOffset int64
	safePause := false
	toolNameByID := map[string]any{}
	pos := int64(0)

	if pyx.PtQTruthy(checkpoint) {
		if r, off, ok := t.restore(checkpoint); ok {
			if v, ok := ptQCkValuesOf(checkpoint.(pyx.Dict)); ok { // otherwise: parse from the start
				rec = r
				idx, compactions, toolCalls = v.idx, v.compactions, v.toolCalls
				currentModel, firstTS, lastTS, cwd = v.model, v.firstTS, v.lastTS, v.cwd
				parsedOffset, windowOffset, pos = off, off, off
			}
		}
	}

	// What follows the last compaction is too much to score: known before the
	// scan when the last ptQLargeBytes hold no compaction record.
	if tail := int64(len(t.data)) - ptQLargeBytes; tail > pos && sm == nil &&
		!bytes.Contains(t.data[tail:], []byte("compact_boundary")) && !bytes.Contains(t.data[tail:], []byte("compactMetadata")) {
		return nil, "too_large"
	}

	// A full strict parse decodes every line PtQDominantModel reads, the same
	// way (pt_quality_dominant.go): it counts the models on the way, as long
	// as the file has no "\r" (universal newlines would split lines the parse
	// keeps whole) and no line is skipped as overlong. A line strict decoding
	// cannot judge hands the parse off, so none is counted differently.
	var dm *ptQDominantCounter
	if pos == 0 && sm == nil && !ptQParseMemoOff.Load() && bytes.IndexByte(t.data, '\r') < 0 {
		dm = &ptQDominantCounter{}
	}
	// The lines of the last 8 MiB go to the line memo (pt_quality_linememo.go)
	// for the checkpoint readers: where strict decoding answers, the lenient
	// decode answers the same (lone surrogates only change a line strict
	// decoding cannot judge, which hands the parse off). The memo gets its
	// own copy: the parse's values end up in its result.
	memoFrom := int64(math.MaxInt64)
	if sm == nil && !ptQParseMemoOff.Load() {
		memoFrom = int64(len(t.data)) - ptQDirWindowBytes
	}

	rec.sm = sm
	resetLists := func() {
		qd.Reads, qd.Writes, qd.ToolResults, qd.ToolResultMeta = nil, nil, nil, nil
		toolNameByID = map[string]any{}
		qd.SystemReminders, qd.Messages, qd.AgentDispatches, qd.Decisions = nil, nil, nil, nil
	}

	data := t.data
	for pos < int64(len(data)) {
		if e.ScanStopped() {
			return nil, ptQScanStopped
		}
		lineStart := pos
		nl := bytes.IndexByte(data[pos:], '\n')
		end := int64(len(data))
		if nl >= 0 {
			end = pos + int64(nl) + 1
		}
		pos = end
		raw := data[lineStart:end]
		if int64(len(raw)) > ptQLineBytes {
			dm = nil
			continue // readline(max + 1) overflow: the rest of the line is skipped
		}
		line := pyx.CmDecodeUTF8Replace(raw) // errors="replace"
		var v any
		var err error
		if sm != nil {
			v, err = sm.Loads(line)
		} else {
			v, err = pyx.Loads(line)
		}
		if err != nil {
			if err == pyx.ErrPyJSONUnsure {
				pyx.Fail("transcript JSON this port cannot judge")
			}
			if lineStart >= memoFrom {
				ptQLineMemoPut(strings.TrimSuffix(line, "\n"), ptQLineDecoded{})
			}
			continue
		}
		if lineStart >= memoFrom {
			ptQLineMemoPut(strings.TrimSuffix(line, "\n"), ptQLineDecoded{ptQCopyJSON(v), true})
		}
		if dm != nil {
			dm.addRecord(v)
		}
		record, isDict := v.(pyx.Dict)
		if !isDict {
			continue
		}
		recType := pyx.DictGetOr(record, "type", nil)
		ts := pyx.DictGetOr(record, "timestamp", "")
		isSide := pyx.PtQTruthy(pyx.DictGetOr(record, "isSidechain", nil))
		if recType == "tool_result" && !isSide {
			safePause = false
		}
		if pyx.PtQTruthy(ts) {
			s, isStr := ts.(string)
			if !isStr {
				pyx.Fail("non-str timestamp")
			}
			if firstTS == nil || s < firstTS.(string) {
				firstTS = s
			}
			if lastTS == nil || s > lastTS.(string) {
				lastTS = s
			}
		}
		if !isSide && cwd == "" {
			if s, ok := pyx.DictGetOr(record, "cwd", nil).(string); ok && s != "" {
				cwd = s
			}
		}

		_, hasMD := pyx.DictGet(record, "compactMetadata")
		isCompact := recType == "system" && (pyx.DictGetOr(record, "subtype", nil) == "compact_boundary" || hasMD)
		if isCompact && !isSide {
			windowOffset = lineStart
			saved = t.save(lineStart, rec, idx, compactions, toolCalls, currentModel, firstTS, lastTS, cwd)
			safePause = false
			compactions++
			if rec.open != nil {
				rec.boundaries = append(rec.boundaries, finalizeBoundary(e, rec, rec.open))
				if len(rec.boundaries) > ptQRecEventsKept {
					rec.boundaries = rec.boundaries[len(rec.boundaries)-ptQRecEventsKept:]
				}
			}
			md, _ := pyx.DictGetOr(record, "compactMetadata", nil).(pyx.Dict)
			if md == nil {
				md = pyx.Dict{}
			}
			preSeg := rec.seg
			var preTail []*ptQCall
			for _, c := range rec.completed {
				if c.seg == preSeg {
					preTail = append(preTail, c)
				}
			}
			bid := pyx.DictGetOr(record, "uuid", nil)
			boundaryID := "line-" + strconv.FormatInt(idx, 10)
			if pyx.PtQTruthy(bid) {
				boundaryID = pyx.Str(bid)
			}
			rec.open = &ptQOpen{boundaryID: boundaryID, ordinal: compactions, line: idx, ts: ts,
				trigger: pyx.DictGetOr(md, "trigger", nil), preTokens: pyx.DictGetOr(md, "preTokens", nil),
				postTokens: pyx.DictGetOr(md, "postTokens", nil), hostVersion: pyx.DictGetOr(record, "version", nil),
				model: currentModel, preSeg: preSeg, preSegCalls: rec.segCompleted, preTail: preTail,
				windowData: true}
			rec.seg++
			rec.segCompleted = 0
			rec.segIssued = 0
			resetLists()
			contextTokens = nil
			switch pt := pyx.DictGetOr(md, "postTokens", nil).(type) {
			case bool, json.Number, float64:
				n, _ := pyx.NumOf(pt)
				contextTokens = &n
			}
			idx++
			continue
		}

		if !isSide && (recType == "attachment" || recType == "system" || recType == "progress") &&
			strings.Contains(line, "[Token Optimizer]") {
			if text := ptQHookPayloadText(record, 0); text != "" {
				if pyx.ReSearch(ptQLoopNoticeRe(), text) != nil && rec.hookAdd([]any{"loop", rec.seg, idx}) {
					rec.notices = append(rec.notices, ptQNotice{rec.seg, "loop", idx})
				}
				if pyx.ReSearch(ptQRestoreNoticeRe(), text) != nil {
					if rec.hookAdd([]any{"restore", rec.seg}) {
						rec.notices = append(rec.notices, ptQNotice{rec.seg, "restore", idx})
					}
					if rec.open != nil && rec.seg == rec.open.ordinal && rec.segIssued <= ptQRecWindowCalls {
						rec.open.restoreTranscript = true
						rec.open.restoreLine = idx
					}
				}
				if rec.open != nil && rec.seg == rec.open.ordinal && pyx.ReSearch(ptQCaptureNoticeRe(), text) != nil {
					rec.open.captureNotice = true
				}
			}
		}

		if recType == "system" {
			msg := PtQPyStr(pyx.DictGetOr(record, "message", ""))
			if strings.Contains(msg, "system-reminder") {
				if sm.Leaked(msg) {
					panic(ptQRaised{"UnicodeEncodeError"}) // msg_content.encode()
				}
				sum := sha256.Sum256([]byte(msg))
				qd.SystemReminders = append(qd.SystemReminders,
					ptQReminder{idx, hex.EncodeToString(sum[:])[:16], int64(pyx.RuneLen(msg))})
			}
		}

		if recType == "user" {
			text := ptQExtractUserText(record)
			if !isSide {
				safePause = pyx.StripSpace(text) != "" && !pyx.PtQTruthy(pyx.DictGetOr(record, "isMeta", nil))
			}
			qd.Messages = append(qd.Messages, ptQMessage{idx, "user", int64(pyx.RuneLen(text)), ptQWordCount(text) > 10})
		}

		if recType == "assistant" {
			msg, _ := pyx.DictGetOr(record, "message", pyx.Dict{}).(pyx.Dict)
			if msg == nil {
				msg = pyx.Dict{}
			}
			if !isSide {
				sr := pyx.DictGetOr(msg, "stop_reason", nil)
				safePause = sr == "end_turn" || sr == "stop_sequence"
			}
			var textLen int64
			substantive := false
			if usage, ok := pyx.DictGetOr(msg, "usage", nil).(pyx.Dict); ok {
				if tok := PtQContextTokenCount(PtQContextUsage(usage)); tok > 0 {
					n := pyx.I(tok)
					contextTokens = &n
				}
			}
			if m, ok := pyx.DictGetOr(msg, "model", nil).(string); ok && m != "" {
				currentModel = m
			}
			if content, ok := pyx.DictGetOr(msg, "content", []any{}).([]any); ok {
				for _, bv := range content {
					block, ok := bv.(pyx.Dict)
					if !ok {
						continue
					}
					switch pyx.DictGetOr(block, "type", nil) {
					case "text":
						txt := ptQGetStr(block, "text", "")
						textLen += int64(pyx.RuneLen(txt))
						if ptQWordCount(txt) > 20 {
							substantive = true
						}
						if pyx.ReSearch(ptQDecisionRe(), txt) != nil {
							qd.Decisions = append(qd.Decisions, ptQDecision{idx, pyx.StripSpace(pyx.RuneHead(txt, 200))})
						}
					case "tool_use":
						substantive = true
						toolCalls++
						toolName := pyx.DictGetOr(block, "name", "")
						if tid := pyx.DictGetOr(block, "id", ""); pyx.PtQTruthy(tid) {
							s, ok := tid.(string)
							if !ok {
								pyx.Fail("non-str tool_use id")
							}
							toolNameByID[s] = toolName
						}
						if !isSide {
							rec.trackToolUse(block, idx, ts, cwd)
						}
						switch toolName {
						case "Read", "Edit", "Write", "Task", "Agent":
							inp, ok := pyx.DictGetOr(block, "input", pyx.Dict{}).(pyx.Dict)
							if !ok {
								pyx.Fail("tool input that is not a dict")
							}
							switch toolName {
							case "Task", "Agent":
								qd.AgentDispatches = append(qd.AgentDispatches,
									ptQDispatch{idx, ptQLen(pyx.DictGetOr(inp, "prompt", "")), 0})
							default:
								p := pyx.DictGetOr(inp, "file_path", "")
								if pyx.PtQTruthy(p) {
									s, ok := p.(string)
									if !ok {
										pyx.Fail("non-str file_path")
									}
									op := ptQFileOp{idx, s, ts}
									if toolName == "Read" {
										qd.Reads = append(qd.Reads, op)
									} else {
										qd.Writes = append(qd.Writes, op)
									}
								}
							}
						}
					}
				}
			}
			qd.Messages = append(qd.Messages, ptQMessage{idx, "assistant", textLen, substantive})
		}

		msgV, hasMsg := pyx.DictGet(record, "message")
		if !hasMsg {
			msgV = pyx.Dict{}
		}
		isToolResults := recType == "tool_result"
		if !isToolResults && recType == "user" {
			if m, ok := msgV.(pyx.Dict); ok {
				_, isList := pyx.DictGetOr(m, "content", []any{}).([]any)
				isToolResults = isList
			}
		}
		if isToolResults {
			if m, ok := msgV.(pyx.Dict); ok {
				if content, ok := pyx.DictGetOr(m, "content", []any{}).([]any); ok {
					for _, bv := range content {
						block, ok := bv.(pyx.Dict)
						if !ok || pyx.DictGetOr(block, "type", nil) != "tool_result" {
							continue
						}
						text := ptQToolResultText(block)
						toolID := pyx.DictGetOr(block, "tool_use_id", "")
						size := int64(pyx.RuneLen(text))
						qd.ToolResults = append(qd.ToolResults, ptQToolResult{idx, toolID, size})
						if !isSide {
							rec.trackToolResult(block, text, idx, ts)
						}
						var toolName any = ""
						switch id := toolID.(type) {
						case string:
							if n, ok := toolNameByID[id]; ok {
								toolName = n
							}
						case []any, pyx.Dict:
							pyx.Fail("unhashable tool_use_id")
						}
						qd.ToolResultMeta = append(qd.ToolResultMeta, pyx.Dict{{K: "index", V: idx}, {K: "tool_id", V: toolID},
							{K: "tool_name", V: toolName}, {K: "size", V: size}, {K: "is_failure", V: ptQToolResultLooksFailed(block, text)}})
						if n := len(qd.AgentDispatches); n > 0 && qd.AgentDispatches[n-1].ResultSize == 0 {
							qd.AgentDispatches[n-1].ResultSize = size
						}
					}
				}
			}
		}
		idx++
	}
	if dm != nil {
		ptQDominantMemoPut(t.data, dm.best())
	}
	if pos-windowOffset > ptQLargeBytes {
		return nil, "too_large"
	}
	if rec.open != nil {
		rec.boundaries = append(rec.boundaries, finalizeBoundary(e, rec, rec.open))
	}

	if len(qd.Messages) == 0 {
		r := "no_messages"
		qd.ParseReason = &r
	}
	qd.QualityCheckpoint = saved
	qd.ParsedFromOffset = parsedOffset
	qd.Compactions = compactions
	qd.ToolCalls = toolCalls
	qd.SafePause = safePause
	qd.TotalEntries = idx
	qd.ContextTokens = contextTokens
	if s, ok := currentModel.(string); ok {
		qd.Model = &s
	}
	qd.CompactionEvents = rec.boundaries
	if sm.LeakedValue(firstTS) || sm.LeakedValue(lastTS) || sm.LeakedValue(currentModel) {
		pyx.Fail("lone surrogate in a timestamp or model") // ordered and parsed as text
	}
	if s, ok := firstTS.(string); ok && s != "" {
		qd.FirstTS = KeepwarmEpoch(e, s)
	}
	if s, ok := lastTS.(string); ok && s != "" {
		qd.LastTS = KeepwarmEpoch(e, s)
	}
	qd.ModelContextWindow = ContextWindowForModelStr(e, qd.Model)
	return qd, ""
}

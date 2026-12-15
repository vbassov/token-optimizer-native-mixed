package analytics

// db_detect_transcript.go: the five transcript detectors (detectors/retry_churn.py,
// tool_cascade.py, looping.py, bad_decomposition.py, wasteful_thinking.py) and the run state of
// detectors/__init__.py (jsonl_records, the findings cache, begin/end_transcript_run).
//
// Python reads the transcript in text mode (universal newlines, json.loads per line, lines that
// are not JSON skipped), once for all five, or each detector on its own, or their native "detect"
// projection: the records are the same in every case. Here one streaming pass feeds all five:
// every physical line goes through detect.go's transcript.ProjectDetect (which keeps exactly the records and
// fields the five read, raw), and the result is decoded with pyx.Loads (json.loads' rules). A
// line Python would split at a lone "\r" is split the same way first; a line that is not valid
// UTF-8 (errors="replace" is not reproduced) hands off.
//
// Exceptions: a record that is not a dict makes every detector still reading raise
// AttributeError; each detector's own TypeError / AttributeError cases are reproduced where they
// are plain, and hand off where Python's result would depend on mixed-type arithmetic. An OSError
// while reading makes every detector that has not raised return [] (each catches OSError).
//
// Findings cache (TOKEN_OPTIMIZER_NATIVE_INDEX / TOKEN_OPTIMIZER_DETECT_CACHE): the same files
// under <cache root>/detect/findings (sha1(normcase(abspath(path)))[:24].json, compact
// json.dump of {"key", "results"}, mkstemp + os.replace, the same pruning). The key's "code"
// digest is Python's sha256 over the format, its interpreter version and the detector sources;
// this port puts its own binary there instead (dbDetectCodeDigest), so Python and Go never serve
// each other's entries: one entry file per transcript, rewritten by whichever ran last.

import (
	"bufio"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

const (
	dbDetectCacheFormat   = 1
	dbDetectCacheMaxAge   = 30 * 86400
	dbDetectCacheMaxFiles = 2000
)

// ---- the findings cache ---------------------------------------------------------------------

type dbDetectRun struct {
	cached map[string][]any // detector name -> results served from the findings cache
	key    pyx.Dict         // the cache key when this run may be stored (nil: never)
	path   string
	size   int64
	mtime  int64
}

// dbDetectCacheEnabled is detectors._cache_enabled().
func dbDetectCacheEnabled(c *dbcore.Ctx) bool {
	return c.Getenv("TOKEN_OPTIMIZER_NATIVE_INDEX") != "0" && c.Getenv("TOKEN_OPTIMIZER_DETECT_CACHE") != "0"
}

var (
	dbDetectDigestOnce sync.Once
	dbDetectDigest     string
)

// dbDetectCodeDigest stands in for detectors._code_digest(): sha256 of the cache format, "go" in
// place of the interpreter version, and this binary ("" when the binary cannot be read: no cache).
func dbDetectCodeDigest() string {
	dbDetectDigestOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			return
		}
		bin, err := os.ReadFile(exe)
		if err != nil {
			return
		}
		h := sha256.New()
		h.Write([]byte(strconv.Itoa(dbDetectCacheFormat) + "\x00go\x00"))
		h.Write(bin)
		dbDetectDigest = hex.EncodeToString(h.Sum(nil))
	})
	return dbDetectDigest
}

func dbDetectFindingsDir(c *dbcore.Ctx) string {
	return filepath.Join(transcript.CacheRoot(c.SnapshotDir), "detect", "findings")
}

// dbDetectEntryFile is detectors._entry_file(key).
func dbDetectEntryFile(c *dbcore.Ctx, normPath string) string {
	sum := sha1.Sum([]byte(normPath))
	return filepath.Join(dbDetectFindingsDir(c), hex.EncodeToString(sum[:])[:24]+".json")
}

// dbDetectEntryKey is detectors._entry_key(path, st).
func dbDetectEntryKey(path string, size, mtime int64, code string) pyx.Dict {
	return pyx.Dict{{K: "v", V: int64(dbDetectCacheFormat)}, {K: "path", V: keepwarm.ColPathKey(path)}, {K: "size", V: size},
		{K: "mtime_ns", V: mtime}, {K: "code", V: code}}
}

// dbDetectKeyEqual is `data.get("key") == key` for the exact JSON forms this port writes (any
// other spelling is a miss, which only costs a recomputation).
func dbDetectKeyEqual(got any, key pyx.Dict) bool {
	g, ok := got.(pyx.Dict)
	if !ok || len(g) != len(key) {
		return false
	}
	for _, kv := range key {
		v, present := pyx.DictGet(g, kv.K)
		if !present {
			return false
		}
		switch want := kv.V.(type) {
		case string:
			if s, ok := v.(string); !ok || s != want {
				return false
			}
		case int64:
			n, ok := v.(json.Number)
			if !ok || string(n) != strconv.FormatInt(want, 10) {
				return false
			}
		}
	}
	return true
}

// dbDetectLookup is detectors._lookup(key): the five detectors' cached results, or nil.
func dbDetectLookup(c *dbcore.Ctx, key pyx.Dict) map[string][]any {
	norm, _ := pyx.DictGetOr(key, "path", "").(string)
	data, err := os.ReadFile(dbDetectEntryFile(c, norm))
	if err != nil || !utf8.Valid(data) {
		return nil
	}
	v, err := pyx.Loads(string(data))
	d, ok := v.(pyx.Dict)
	if err != nil || !ok || !dbDetectKeyEqual(pyx.DictGetOr(d, "key", nil), key) {
		return nil
	}
	results, ok := pyx.DictGetOr(d, "results", nil).(pyx.Dict)
	if !ok || len(results) != len(dbDetectTranscriptNames) {
		return nil
	}
	out := map[string][]any{}
	for _, kv := range results {
		l, isList := kv.V.([]any)
		if !isList || !dbcore.InList(dbDetectTranscriptNames, kv.K) {
			return nil
		}
		out[kv.K] = l
	}
	if len(out) != len(dbDetectTranscriptNames) {
		return nil
	}
	return out
}

// dbDetectPlain is detectors._plain(v): json round-trips it exactly (no NaN / inf floats).
func dbDetectPlain(v any) bool {
	switch x := v.(type) {
	case nil, string, bool, int64, json.Number:
		return true
	case float64:
		return x == x && x-x == 0
	case []any:
		for _, e := range x {
			if !dbDetectPlain(e) {
				return false
			}
		}
		return true
	case pyx.Dict:
		for _, kv := range x {
			if !dbDetectPlain(kv.V) {
				return false
			}
		}
		return true
	}
	return false
}

// dbDetectDumpCompact is json.dumps(v, separators=(",", ":")) (ensure_ascii, insertion order).
func dbDetectDumpCompact(b *strings.Builder, v any) {
	switch x := v.(type) {
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			dbDetectDumpCompact(b, e)
		}
		b.WriteByte(']')
	case pyx.Dict:
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pyx.DumpStr(b, kv.K, true)
			b.WriteByte(':')
			dbDetectDumpCompact(b, kv.V)
		}
		b.WriteByte('}')
	default:
		pyx.DumpTo(b, v, true, false)
	}
}

// dbDetectStore is detectors._store(key, results).
func dbDetectStore(c *dbcore.Ctx, key pyx.Dict, fresh pyx.Dict) {
	if !dbDetectPlain(fresh) {
		return
	}
	norm, _ := pyx.DictGetOr(key, "path", "").(string)
	target := dbDetectEntryFile(c, norm)
	dir := filepath.Dir(target)
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	var b strings.Builder
	dbDetectDumpCompact(&b, pyx.Dict{{K: "key", V: key}, {K: "results", V: fresh}})
	if platform.WriteStringAtomic(target, b.String(), 0o600) != nil {
		return
	}
	c.Memo("db_detect.pruned", func() any { dbDetectPrune(c, dir); return true })
}

// dbDetectPrune is detectors._prune(folder) (once per build, as once per Python process).
func dbDetectPrune(c *dbcore.Ctx, dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := dbcore.Epoch(c.Now())
	type aged struct {
		age  float64
		name string
	}
	var entries []aged
	for _, de := range ents {
		p := filepath.Join(dir, de.Name())
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		age := float64(now - keepwarm.ColStatMtime(st))
		ext := ledger.ColPathSuffix(de.Name())
		switch {
		case ext == ".tmp" && age > 3600 || ext == ".json" && age > dbDetectCacheMaxAge:
			_ = os.Remove(p)
		case ext == ".json":
			entries = append(entries, aged{age, de.Name()})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].age != entries[j].age {
			return entries[i].age < entries[j].age
		}
		return strings.ToLower(entries[i].name) < strings.ToLower(entries[j].name)
	})
	for _, e := range entries[min(len(entries), dbDetectCacheMaxFiles):] {
		_ = os.Remove(filepath.Join(dir, e.name))
	}
}

// dbDetectBeginTranscript is detectors.begin_transcript_run(session_data): the cached results, or
// the state needed to store fresh ones.
func dbDetectBeginTranscript(c *dbcore.Ctx, session pyx.Dict) *dbDetectRun {
	run := &dbDetectRun{}
	path, _ := pyx.DictGetOr(session, "jsonl_path", "").(string)
	if path == "" {
		return run
	}
	st, err := os.Stat(path)
	if err != nil {
		return run
	}
	run.path, run.size, run.mtime = path, st.Size(), st.ModTime().UnixNano()
	if !dbDetectCacheEnabled(c) {
		return run
	}
	code := dbDetectCodeDigest()
	if code == "" {
		return run
	}
	run.key = dbDetectEntryKey(path, run.size, run.mtime, code)
	run.cached = dbDetectLookup(c, run.key)
	return run
}

// dbDetectEndTranscript is detectors.end_transcript_run: store the fresh results when all five ran
// to completion over one unchanged transcript.
func dbDetectEndTranscript(c *dbcore.Ctx, session pyx.Dict, run *dbDetectRun, pass *dbDetectPassResult) {
	if run.key == nil || run.cached != nil || pass.readErr {
		return
	}
	fresh := pyx.Dict{}
	for _, name := range dbDetectTranscriptNames {
		res, exc := pass.results(name)
		if exc != "" {
			return
		}
		fresh = append(fresh, pyx.DictItem{K: name, V: res})
	}
	st, err := os.Stat(run.path)
	if err != nil || st.Size() != run.size || st.ModTime().UnixNano() != run.mtime {
		return
	}
	dbDetectStore(c, run.key, fresh)
}

// ---- the transcript pass ---------------------------------------------------------------------------

const (
	dbDetRetry = iota
	dbDetCascade
	dbDetLooping
	dbDetDecomp
	dbDetThinking
	dbDetCount
)

type dbDetectRetryKey struct {
	name string
	none bool // tool name None
	inp  string
}

// dbDetectPassResult is every transcript detector's state after one pass.
type dbDetectPassResult struct {
	exc     [dbDetCount]string
	readErr bool

	rcKeys    []dbDetectRetryKey
	rcCount   map[dbDetectRetryKey]int64
	rcLast    dbDetectRetryKey
	rcHasLast bool
	rcLastErr bool

	tcRun     int64
	tcStreaks []int64

	lpMsgs []any // str, or a non-str value that len() accepted

	bdCount int64

	wtTurns  int64
	wtWasted pyx.Num
}

func (p *dbDetectPassResult) alive(i int) bool { return p.exc[i] == "" }

func (p *dbDetectPassResult) raise(i int, exc string) {
	if p.exc[i] == "" {
		p.exc[i] = exc
	}
}

// dbDetectTranscriptPass reads session["jsonl_path"] once for the five detectors.
func dbDetectTranscriptPass(c *dbcore.Ctx, session pyx.Dict) *dbDetectPassResult {
	p := &dbDetectPassResult{rcCount: map[dbDetectRetryKey]int64{}, wtWasted: pyx.I(0)}
	path, _ := pyx.DictGetOr(session, "jsonl_path", "").(string)
	if path == "" {
		return p // each detector returns [] without reading
	}
	f, err := os.Open(path)
	if err != nil {
		p.readErr = true
		return p
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			p.line(line)
		}
		if err == io.EOF {
			return p
		}
		if err != nil {
			p.readErr = true
			return p
		}
	}
}

// line feeds one physical ("\n"-terminated) line.
func (p *dbDetectPassResult) line(line []byte) {
	if transcript.TextLineUnsafe(line) {
		if !utf8.Valid(line) {
			pyx.Fail("db_detect_transcript_not_utf8")
		}
		for _, l := range quality.PtQUniversalLines(line) {
			p.decode(l)
		}
		return
	}
	out, keep := transcript.ProjectDetect(line)
	if keep {
		p.decode(out)
	}
}

func (p *dbDetectPassResult) decode(b []byte) {
	v, err := pyx.Loads(string(b))
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("db_detect_transcript_json_unsure")
	}
	if err != nil {
		return // json.JSONDecodeError: skipped
	}
	p.record(v)
}

func (p *dbDetectPassResult) record(v any) {
	rec, ok := v.(pyx.Dict)
	if !ok {
		for i := range dbDetCount {
			p.raise(i, "AttributeError: record has no attribute 'get'")
		}
		return
	}
	typ, _ := pyx.DictGetOr(rec, "type", nil).(string)
	switch typ {
	case "tool_result":
		p.toolResult(rec)
	case "assistant":
		p.assistant(rec)
	case "user":
		p.user(rec)
	}
}

func (p *dbDetectPassResult) toolResult(rec pyx.Dict) {
	if !p.alive(dbDetRetry) && !p.alive(dbDetCascade) {
		return
	}
	content := pyx.DictGetOr(rec, "content", "")
	text, isStr := content.(string)
	if !isStr {
		text = pyx.RuneHead(DbDetectRepr(content), 500)
	}
	hasError := dbDetectFoldContains(text, "error")
	if p.alive(dbDetRetry) && (hasError || dbDetectFoldContains(text, "failed")) {
		p.rcLastErr = true
	}
	if p.alive(dbDetCascade) {
		if pyx.PtQTruthy(pyx.DictGetOr(rec, "is_error", false)) || hasError {
			p.tcRun++
		} else {
			if p.tcRun >= 4 {
				p.tcStreaks = append(p.tcStreaks, p.tcRun)
			}
			p.tcRun = 0
		}
	}
}

func (p *dbDetectPassResult) assistant(rec pyx.Dict) {
	if !p.alive(dbDetRetry) && !p.alive(dbDetThinking) {
		return
	}
	msg, ok := pyx.DictGetOr(rec, "message", pyx.Dict{}).(pyx.Dict)
	if !ok {
		p.raise(dbDetRetry, "AttributeError: message has no attribute 'get'")
		p.raise(dbDetThinking, "AttributeError: message has no attribute 'get'")
		return
	}
	if p.alive(dbDetRetry) {
		p.retryBlocks(msg)
	}
	if p.alive(dbDetThinking) {
		p.thinking(msg)
	}
}

// retryBlocks is retry_churn's tool_use loop over one assistant message.
func (p *dbDetectPassResult) retryBlocks(msg pyx.Dict) {
	content, ok := pyx.DictGetOr(msg, "content", []any{}).([]any)
	if !ok {
		return
	}
	for _, b := range content {
		blk, ok := b.(pyx.Dict)
		if !ok || pyx.DictGetOr(blk, "type", nil) != "tool_use" {
			continue
		}
		name := pyx.DictGetOr(blk, "name", "")
		inpKey := pyx.RuneHead(dbDetectStr(pyx.DictGetOr(blk, "input", pyx.Dict{})), 200)
		key := dbDetectRetryKey{inp: inpKey}
		switch x := name.(type) {
		case string:
			key.name = x
		case nil:
			key.none = true
		case []any, pyx.Dict:
			p.raise(dbDetRetry, "TypeError: unhashable tool name")
			return
		default:
			pyx.Fail("db_detect_retry_tool_name_type") // 1 == 1.0 == True as dict keys: not reproduced
		}
		if _, seen := p.rcCount[key]; !seen {
			p.rcKeys = append(p.rcKeys, key)
			p.rcCount[key] = 1
			if p.rcHasLast && key == p.rcLast && p.rcLastErr {
				p.rcCount[key] = 2 // tool_attempts.get(key, 1) + 1
			}
		} else if p.rcHasLast && key == p.rcLast && p.rcLastErr {
			p.rcCount[key]++
		}
		p.rcLast, p.rcHasLast, p.rcLastErr = key, true, false
	}
}

// thinking is wasteful_thinking's step for one assistant message.
func (p *dbDetectPassResult) thinking(msg pyx.Dict) {
	usage := pyx.DictGetOr(msg, "usage", pyx.Dict{})
	if !pyx.PtQTruthy(usage) {
		return
	}
	u, ok := usage.(pyx.Dict)
	if !ok {
		p.raise(dbDetThinking, "AttributeError: usage has no attribute 'get'")
		return
	}
	thinking := pyx.DictGetOr(u, "thinking_tokens", int64(0))
	if !pyx.PtQTruthy(thinking) {
		thinking = pyx.DictGetOr(u, "internal_reasoning_tokens", int64(0))
		if !pyx.PtQTruthy(thinking) {
			thinking = int64(0)
		}
	}
	output := pyx.DictGetOr(u, "output_tokens", int64(0))
	if dbDetectIsZero(thinking) || dbDetectIsZero(output) {
		return
	}
	tn, ok1 := pyx.NumOf(thinking)
	on, ok2 := pyx.NumOf(output)
	if !ok1 || !ok2 {
		pyx.Fail("db_detect_thinking_tokens_not_number") // str/list arithmetic: not reproduced
	}
	if pyx.LE(tn, pyx.MulN(pyx.I(4), on)) {
		return
	}
	p.wtTurns++
	p.wtWasted = pyx.AddN(p.wtWasted, pyx.SubN(tn, on))
}

func (p *dbDetectPassResult) user(rec pyx.Dict) {
	if !p.alive(dbDetLooping) && !p.alive(dbDetDecomp) {
		return
	}
	msg := pyx.DictGetOr(rec, "message", pyx.Dict{})
	content := msg
	if m, ok := msg.(pyx.Dict); ok {
		content = pyx.DictGetOr(m, "content", nil)
	}
	if p.alive(dbDetLooping) {
		p.looping(content)
	}
	if p.alive(dbDetDecomp) {
		p.decomposition(content)
	}
}

// looping is looping.py's per-record step.
func (p *dbDetectPassResult) looping(content any) {
	switch c := content.(type) {
	case string:
		if pyx.RuneLen(c) > 10 {
			p.lpMsgs = append(p.lpMsgs, pyx.RuneHead(c, 500))
		}
	case []any:
		for _, b := range c {
			blk, ok := b.(pyx.Dict)
			if !ok || pyx.DictGetOr(blk, "type", nil) != "text" {
				continue
			}
			switch t := pyx.DictGetOr(blk, "text", "").(type) {
			case string:
				if pyx.RuneLen(t) > 10 {
					p.lpMsgs = append(p.lpMsgs, pyx.RuneHead(t, 500))
					return
				}
			case []any:
				if len(t) > 10 {
					p.lpMsgs = append(p.lpMsgs, false) // a list: .lower() raises later
					return
				}
			case pyx.Dict:
				if len(t) > 10 {
					p.raise(dbDetLooping, "TypeError: dict slice")
					return
				}
			default:
				p.raise(dbDetLooping, "TypeError: object has no len()")
				return
			}
		}
	}
}

var (
	dbDetectImperativeOnce sync.Once
	dbDetectImperativeRe   *regexp2.Regexp
)

func dbDetectImperative() *regexp2.Regexp {
	dbDetectImperativeOnce.Do(func() {
		dbDetectImperativeRe, _ = pyx.ReCompile(`\b(add|create|update|fix|remove|delete|change|modify|implement|refactor|`+
			`write|build|set up|configure|migrate|deploy|test|check|verify|ensure|`+
			`move|rename|replace|install|run|convert|merge|split|extract)\b`, pyx.ReI)
	})
	if dbDetectImperativeRe == nil {
		pyx.Fail("db_detect_imperative_regex")
	}
	return dbDetectImperativeRe
}

// decomposition is bad_decomposition.py's per-record step.
func (p *dbDetectPassResult) decomposition(content any) {
	var text any = ""
	switch c := content.(type) {
	case string:
		text = c
	case []any:
		for _, b := range c {
			blk, ok := b.(pyx.Dict)
			if ok && pyx.DictGetOr(blk, "type", nil) == "text" {
				text = pyx.DictGetOr(blk, "text", "")
				break
			}
		}
	}
	if !pyx.PtQTruthy(text) {
		return
	}
	s, ok := text.(string)
	if !ok {
		p.raise(dbDetDecomp, "AttributeError: text has no attribute 'split'")
		return
	}
	if len(pyx.SplitSpace(s)) < 800 {
		return
	}
	// Go's \b is ASCII-only where Python's follows the Unicode tables, so a
	// prompt with letters outside ASCII may count an imperative verb more or
	// less than Python did. That used to stop the whole dashboard build (a
	// long Spanish prompt was enough); a verb count off by one is not worth it.
	verbs := map[string]bool{}
	for _, m := range pyx.ReFindAll(dbDetectImperative(), s) {
		if g, _, _, ok := pyx.PyreGroup(m, 1); ok {
			verbs[g] = true
		}
	}
	if len(verbs) >= 5 {
		p.bdCount++
	}
}

// results is one transcript detector's return value (or its exception).
func (p *dbDetectPassResult) results(name string) ([]any, string) {
	i := map[string]int{"retry_churn": dbDetRetry, "tool_cascade": dbDetCascade, "looping": dbDetLooping,
		"bad_decomposition": dbDetDecomp, "wasteful_thinking": dbDetThinking}[name]
	if p.exc[i] != "" {
		return nil, p.exc[i]
	}
	if p.readErr {
		return []any{}, "" // except (OSError, PermissionError): return []
	}
	switch i {
	case dbDetRetry:
		return p.retryFindings(), ""
	case dbDetCascade:
		return p.cascadeFindings(), ""
	case dbDetLooping:
		return p.loopingFindings()
	case dbDetDecomp:
		return p.decompFindings(), ""
	}
	return p.thinkingFindings(), ""
}

func (p *dbDetectPassResult) retryFindings() []any {
	out := []any{}
	for _, k := range p.rcKeys {
		n := p.rcCount[k]
		if n < 3 {
			continue
		}
		name := k.name
		if k.none {
			name = "None"
		}
		est := n * 3000
		cnt := strconv.FormatInt(n, 10)
		out = append(out, dbDetectFinding("retry_churn", 0.8, name+" retried "+cnt+" times with errors", est,
			"Stop and diagnose after 2 failures instead of retrying. "+cnt+" retries of "+name+
				" wasted ~"+ledger.DbDetectComma(est)+" tokens.", n))
	}
	return out
}

func (p *dbDetectPassResult) cascadeFindings() []any {
	streaks := p.tcStreaks
	if p.tcRun >= 4 {
		streaks = append(append([]int64(nil), streaks...), p.tcRun)
	}
	out := []any{}
	for _, s := range streaks {
		est := s * 2500
		n := strconv.FormatInt(s, 10)
		out = append(out, dbDetectFinding("tool_cascade", 0.7, n+" consecutive tool errors in a row", est,
			"A cascade of "+n+" tool errors burned ~"+ledger.DbDetectComma(est)+" tokens. "+
				"Break error chains early: diagnose the root cause after 2 failures.", int64(len(streaks))))
	}
	return out
}

func (p *dbDetectPassResult) loopingFindings() ([]any, string) {
	if len(p.lpMsgs) < 4 {
		return []any{}, ""
	}
	sets := make([]map[string]bool, len(p.lpMsgs))
	for i, m := range p.lpMsgs {
		s, ok := m.(string)
		if !ok {
			return nil, "AttributeError: 'list' object has no attribute 'lower'"
		}
		sets[i] = dbDetectWordSet(s)
	}
	streak, maxStreak := int64(1), int64(1)
	for i := 1; i < len(sets); i++ {
		if dbDetectJaccard(sets[i], sets[i-1]) > 0.75 {
			streak++
			maxStreak = max(maxStreak, streak)
		} else {
			streak = 1
		}
	}
	if maxStreak < 4 {
		return []any{}, ""
	}
	est := maxStreak * 5000
	n := strconv.FormatInt(maxStreak, 10)
	return []any{dbDetectFinding("looping", 0.6, n+" similar consecutive user messages detected", est,
		"You sent "+n+" similar messages in a row, suggesting the model was stuck. "+
			"Try: restate the problem differently, provide a concrete example, or /clear and start fresh.", maxStreak)}, ""
}

func (p *dbDetectPassResult) decompFindings() []any {
	if p.bdCount <= 0 {
		return []any{}
	}
	est := p.bdCount * 8000
	n := strconv.FormatInt(p.bdCount, 10)
	return []any{dbDetectFinding("bad_decomposition", 0.6, n+" prompts with 800+ words and 5+ task verbs", est,
		"Found "+n+" monolithic prompts. Break large requests into "+
			"sequential steps: one task per message improves accuracy and reduces retries.", p.bdCount)}
}

func (p *dbDetectPassResult) thinkingFindings() []any {
	if p.wtTurns < 4 {
		return []any{}
	}
	n := strconv.FormatInt(p.wtTurns, 10)
	return []any{dbDetectFinding("wasteful_thinking", 0.7,
		n+" turns with thinking >4x output, ~"+DbDetectCommaN(p.wtWasted)+" excess thinking tokens",
		p.wtWasted.Value(),
		n+" turns used extended thinking heavily for small output. "+
			"For simple changes, disable extended thinking or use a lighter model.", p.wtTurns)}
}

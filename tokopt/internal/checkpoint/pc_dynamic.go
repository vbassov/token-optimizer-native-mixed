package checkpoint

// pc_dynamic.go: `measure.py dynamic-compact-instructions --quiet` (PreCompact).
// cli.py reads the payload (64 KB cap) and calls
// continuity.dynamic_compact_instructions(session_id), which prints the
// compaction guidance the hook hands to Claude Code:
//
//   - the session id is `hook_input.get("session_id") or $CLAUDE_SESSION_ID`;
//     none (or a truthy non-str, whose SessionStore raises TypeError) prints
//     the static fallback;
//   - the session's store is read (files read twice or more, large tool
//     outputs, intel events); a store that cannot be read, or one with no data,
//     prints the static fallback;
//   - the anchor (compact_anchor in session_meta) is merged with the new
//     errors and decisions and written back;
//   - the text is built from the mode hint, the anchor, the latest checkpoint's
//     open-work signals (_open_work_signals) and the store's file entries,
//     and cut to 2500 characters.
//
// Any Python exception past the first store read ends in the static fallback
// (the anchor write, which comes first, stays); those paths are modelled with
// errPcFallback. Hand-offs, each a branch this port does not carry: a session id the
// store would sanitize into another name, a host that is not local, and the
// shapes pyx.PtQFail names (non-ASCII special casing in str.lower, unusual path
// forms, JSON of unexpected types in the anchor or the checkpoint sidecar).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	pcDynamicCap     = 2500 // measure._DYNAMIC_COMPACT_CAP
	pcDynamicBudgetS = 2.0  // hook_runtime.BUDGET_POSTTOOL_MEASURE

	pcStaticFallback = "COMPACTION GUIDANCE: Preserve code changes, key decisions, " +
		"and file paths. Discard intermediate attempts, explanations, " +
		"and verbose tool output."
)

// pcModeHints is measure._MODE_PRESERVE_HINTS.
var pcModeHints = map[string]string{
	"code":    "Focus: preserve edited files, their test files, and build output. Drop exploration reads.",
	"debug":   "Focus: preserve error messages, stack traces, and the investigated file. Drop unrelated reads.",
	"review":  "Focus: preserve file list, findings, and decisions. Drop full file contents (summaries suffice).",
	"infra":   "Focus: preserve command outputs and config changes. Drop source code reads.",
	"general": "",
}

// errPcFallback stands for a Python exception that dynamic_compact_instructions'
// outer `except Exception` turns into the static fallback.
var errPcFallback = errors.New("dynamic compact instructions: static fallback")

type pcDynamicJob struct {
	store  *store.PtStore
	e      *platform.Env
	sid    string
	text   string
	anchor string // compact_anchor JSON to persist ("" = none)

	protected map[string]bool // paths tied to the open work
	protNorm  map[string]bool
}

func (j *pcDynamicJob) close() {
	if j.store != nil {
		j.store.Close()
	}
}

func PcDynamicNativeTo(in map[string]any, now time.Time, stdout, stderr io.Writer) bool {
	dl := StartPtDeadline(pcDynamicBudgetS, stderr)
	defer Cancel(dl)
	j := &pcDynamicJob{}
	defer j.close()
	if !j.plan(in, now) {
		return false
	}
	func() {
		defer func() { _ = recover() }() // past the plan nothing can be handed off any more
		j.run(stdout)
	}()
	return true
}

// run writes the anchor (inside _build_anchor_state, so before the print) and
// prints the guidance.
func (j *pcDynamicJob) run(stdout io.Writer) {
	if j.anchor != "" {
		j.writeAnchor()
	}
	_, _ = io.WriteString(stdout, j.text+"\n")
}

// writeAnchor is store.set_meta("compact_anchor", ...) inside try/except: a
// failure is swallowed.
func (j *pcDynamicJob) writeAnchor() {
	db, err := j.store.Connect()
	if err != nil {
		return
	}
	if _, err = db.Exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", "compact_anchor", j.anchor); err == nil {
		err = db.Commit()
	}
	if err != nil {
		_ = db.Rollback()
	}
}

func (j *pcDynamicJob) plan(in map[string]any, now time.Time) bool {
	var sid string
	if v := in["session_id"]; pyx.PyTruthy(v) {
		s, isStr := v.(string)
		if !isStr {
			j.text = pcStaticFallback // re.match(pattern, 5) raises TypeError in SessionStore()
			return true
		}
		sid = s
	} else {
		sid = os.Getenv("CLAUDE_SESSION_ID")
	}
	if sid == "" {
		j.text = pcStaticFallback
		return true
	}
	if !store.PtSessionIDOK(sid) {
		platform.PtHandOff("session_id") // SessionStore would sanitize it into another name
		return false
	}
	if !platform.PtLocalHost() {
		platform.PtHandOff("not_local")
		return false
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		platform.PtHandOff("snap_dir")
		return false
	}
	e, live := quality.PtQualityEnvLive(now)
	if !live {
		platform.PtHandOff("env")
		return false
	}
	j.e, j.sid = e, sid
	j.store = store.NewPtStore(snap, sid)
	db, err := j.store.Connect()
	if err != nil {
		j.text = pcStaticFallback
		return true
	}
	drainForRead(j.store, db, ptStoreReadDrainBudget) // publish queued decisions first
	if err := j.build(db); err != nil {
		j.text = pcStaticFallback
	}
	return true
}

// ---- store reads -----------------------------------------------------------------------

func (j *pcDynamicJob) rows(db *platform.SqlDB, sql string, args ...any) ([][]any, error) {
	rows, err := db.Query(sql, args...)
	if err != nil {
		return nil, errPcFallback
	}
	return rows, nil
}

// metaErr is store.get_meta(key): the error is the caller's to swallow or not.
func (j *pcDynamicJob) metaErr(key string) (string, bool, error) {
	v, has, err := j.store.GetMeta(key)
	if err != nil || !has {
		return "", false, err
	}
	s, isStr := v.(string)
	if !isStr {
		pyx.PtQFail("session_meta value that is not text")
	}
	return s, true, nil
}

// meta is store.get_meta(key) where an error ends the run in the fallback.
func (j *pcDynamicJob) meta(key string) (string, bool, error) {
	s, has, err := j.metaErr(key)
	if err != nil {
		return "", false, errPcFallback
	}
	return s, has, nil
}

func (j *pcDynamicJob) wasFileEdited(fp string) (bool, error) {
	sum := sha256.Sum256([]byte(fp))
	v, has, err := j.meta("checkpoint_edit:" + hex.EncodeToString(sum[:]))
	return has && v == "1", err
}

// ---- value helpers -----------------------------------------------------------------------

func pcText(v any) string {
	s, ok := v.(string)
	if !ok {
		pyx.PtQFail("column value that is not text")
	}
	return s
}

// pcPyStr is the f-string rendering of a column value.
func pcPyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return pyx.FloatStr(x)
	}
	pyx.PtQFail("column value of an unexpected type")
	return ""
}

// pcIntOr is int(v or def): an exception ends the run in the fallback.
func pcIntOr(v any, def int64) (int64, error) {
	switch x := v.(type) {
	case nil:
		return def, nil
	case int64:
		if x == 0 {
			return def, nil
		}
		return x, nil
	case float64:
		if x == 0 {
			return def, nil
		}
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, errPcFallback
		}
		if x > 9.2e18 || x < -9.2e18 {
			pyx.PtQFail("int() of a huge float")
		}
		return int64(x), nil
	case string:
		if x == "" {
			return def, nil
		}
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.PtQFail("int() of an unusual string")
		}
		if !valid {
			return 0, errPcFallback
		}
		return n, nil
	}
	pyx.PtQFail("int() of an unexpected type")
	return 0, nil
}

func pcGet(o pyx.JsonObj, k string) any {
	v, _ := pyx.JsonObjGet(o, k)
	return v
}

// pcList is `v or []` iterated: a truthy value that is not a list is refused.
func pcList(v any) []any {
	if !pyx.PtQTruthy(v) {
		return nil
	}
	l, ok := v.([]any)
	if !ok {
		pyx.PtQFail("iterating a JSON value that is not a list")
	}
	return l
}

// pcStrOr is str(v or "").
func pcStrOr(v any) string {
	if !pyx.PtQTruthy(v) {
		return ""
	}
	return pyx.PtQStr(v)
}

// pcStrList is a JSON list of str (absent = empty).
func pcStrList(v any, present bool) []string {
	if !present {
		return nil
	}
	l, ok := v.([]any)
	if !ok {
		pyx.PtQFail("anchor field that is not a list")
	}
	out := make([]string, len(l))
	for i, x := range l {
		s, isStr := x.(string)
		if !isStr {
			pyx.PtQFail("anchor entry that is not text")
		}
		out[i] = s
	}
	return out
}

func pcHas(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func pcLast(l []string, n int) []string {
	if len(l) > n {
		return l[len(l)-n:]
	}
	return l
}

func pcAnys(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}

// pcLower is str.lower() (hook_text.go).
func pcLower(s string) string { return pyx.HookLower(s) }

// pcNormpath is os.path.normpath on Windows. Its results are only compared
// with each other, so UNC and drive-relative paths need no exact ntpath form.
func pcNormpath(p string) string {
	if strings.ContainsRune(p, 0) {
		pyx.PtQFail("unusual path")
	}
	return filepath.Clean(p)
}

// ---- the anchor ---------------------------------------------------------------------------

// buildAnchor is _build_anchor_state(store, intel_events, active_files); it
// records the JSON to persist and returns the decisions and errors.
func (j *pcDynamicJob) buildAnchor(intel []string) (decisions, errs []string, err error) {
	anchor := pyx.JsonObj{}
	raw, has, err := j.meta("compact_anchor")
	if err != nil {
		return nil, nil, err
	}
	if has && raw != "" {
		v, err := pyx.JsonLoads(raw)
		switch {
		case err == nil:
			o, isObj := v.(pyx.JsonObj)
			if !isObj {
				return nil, nil, errPcFallback // AttributeError: .get on a non-dict
			}
			anchor = o
		case errors.Is(err, pyx.ErrPyJSONDecode):
		default:
			pyx.PtQFail("compact_anchor JSON this port cannot judge")
		}
	}
	ev, evHas := pyx.JsonObjGet(anchor, "errors")
	errs = pcStrList(ev, evHas)
	for _, summary := range intel {
		for _, line := range strings.Split(summary, "\n") {
			if strings.HasPrefix(line, "ERR:") {
				if e := pyx.RuneHead(line, 100); !pcHas(errs, e) {
					errs = append(errs, e)
				}
			}
		}
	}
	errs = append([]string(nil), pcLast(errs, 5)...)
	anchor = quality.JsonObjSet(anchor, "errors", pcAnys(errs))

	dv, dHas := pyx.JsonObjGet(anchor, "decisions")
	decisions = pcStrList(dv, dHas)
	decisions = append(decisions, j.sessionDecisions(decisions, true)...)
	decisions = append([]string(nil), pcLast(decisions, 5)...)
	anchor = quality.JsonObjSet(anchor, "decisions", pcAnys(decisions))
	j.anchor = pyx.JsonDumps(anchor, false, false)
	return decisions, errs, nil
}

// sessionDecisions reads session_decisions inside try/except: every entry, or
// with dedup only those not already in existing (nor earlier in the list).
func (j *pcDynamicJob) sessionDecisions(existing []string, dedup bool) []string {
	raw, has, err := j.metaErr("session_decisions")
	if err != nil || !has || raw == "" {
		return nil
	}
	v, err := pyx.JsonLoads(raw)
	if err != nil {
		if !errors.Is(err, pyx.ErrPyJSONDecode) {
			pyx.PtQFail("session_decisions JSON this port cannot judge")
		}
		return nil
	}
	switch x := v.(type) {
	case []any:
		var out []string
		for _, d := range x {
			s := pyx.PtQStr(d)
			if !dedup || !pcHas(existing, s) && !pcHas(out, s) {
				out = append(out, s)
			}
		}
		return out
	case nil, bool, json.Number, float64:
		return nil // not iterable: TypeError, swallowed
	}
	pyx.PtQFail("session_decisions that is a string or an object")
	return nil
}

// ---- open work -----------------------------------------------------------------------------

// bestCheckpoint is _best_checkpoint_for_session(sid, within_retention=True).
func bestCheckpoint(e *platform.Env, sid string) *quality.PtQCheckpoint {
	safe := sid
	if pyx.RuneLen(safe) < 6 {
		safe = "unknown"
	}
	days := quality.IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_DAYS", 7)
	cutoff := quality.LocalNaive(e, e.Now).AddDate(0, 0, -int(max(-700000, min(700000, days))))
	for _, cp := range quality.ListCheckpoints(e) {
		if quality.PtQCheckpointSession(cp.Filename) != safe || cp.Created.Before(cutoff) {
			continue
		}
		if quality.CheckpointRestorable(e, cp.Path) {
			c := cp
			return &c
		}
	}
	return nil
}

// openWork is _open_work_signals(session_id).
func (j *pcDynamicJob) openWork() (texts []string, protected map[string]bool, closed []string) {
	protected = map[string]bool{}
	var side pyx.JsonObj
	if cp := bestCheckpoint(j.e, j.sid); cp != nil {
		side = quality.ReadCheckpointSidecar(j.e, cp.Path)
	}
	ts2, _ := pcGet(side, "task_state").(pyx.JsonObj)
	if len(ts2) > 0 {
		if obj, ok := pcGet(ts2, "objective").(pyx.JsonObj); ok && pyx.PtQTruthy(pcGet(obj, "text")) {
			texts = append(texts, pyx.PtQStr(pcGet(obj, "text")))
		}
		for _, c := range pcList(pcGet(ts2, "user_constraints")) {
			if o, ok := c.(pyx.JsonObj); ok && pyx.PtQTruthy(pcGet(o, "text")) {
				texts = append(texts, pyx.PtQStr(pcGet(o, "text")))
			}
		}
		for _, r := range pcList(pcGet(ts2, "requirements")) {
			o, ok := r.(pyx.JsonObj)
			if !ok {
				continue
			}
			switch pcLower(pcStrOr(pcGet(o, "status"))) {
			case "completed", "done", "complete", "cancelled":
				closed = append(closed, pcStrOr(pcGet(o, "text")))
			default:
				texts = append(texts, pcStrOr(pcGet(o, "text")))
			}
		}
		for _, d := range pcList(pcGet(ts2, "dead_ends")) {
			if o, ok := d.(pyx.JsonObj); ok {
				t := pcGet(o, "target")
				if !pyx.PtQTruthy(t) {
					t = pcGet(o, "text")
				}
				closed = append(closed, pcStrOr(t))
			}
		}
		if na, ok := pcGet(ts2, "next_action").(pyx.JsonObj); ok && pyx.PtQTruthy(pcGet(na, "text")) {
			texts = append(texts, pyx.PtQStr(pcGet(na, "text")))
		}
	} else {
		for _, k := range []string{"active_task", "continuation"} {
			if v := pcGet(side, k); pyx.PtQTruthy(v) {
				texts = append(texts, pyx.PtQStr(v))
			}
		}
	}
	for _, q := range pcList(pcGet(side, "open_questions")) {
		texts = append(texts, pyx.PtQStr(q))
	}
	for _, d := range pcList(pcGet(side, "decisions")) {
		texts = append(texts, pyx.PtQStr(d))
	}
	for _, mf := range pcList(pcGet(side, "modified_files")) {
		p := mf
		if o, ok := mf.(pyx.JsonObj); ok {
			p = pcGet(o, "path")
		}
		if pyx.PtQTruthy(p) {
			protected[pyx.PtQStr(p)] = true
		}
	}
	if v := pcGet(side, "active_plan"); pyx.PtQTruthy(v) {
		protected[pyx.PtQStr(v)] = true
	}
	return texts, protected, closed
}

// pcWordChar is a character of `[\w.-]`.
func pcWordChar(r rune) bool {
	return r == '_' || r == '.' || r == '-' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// pcFindWord is re.search(r"(?<![\w.-])" + re.escape(base) + r"(?![\w.-])", text).
func pcFindWord(text, base string) bool {
	for from := 0; from <= len(text); {
		i := strings.Index(text[from:], base)
		if i < 0 {
			return false
		}
		pos := from + i
		before, after := true, true
		if pos > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:pos])
			before = !pcWordChar(r)
		}
		if end := pos + len(base); end < len(text) {
			r, _ := utf8.DecodeRuneInString(text[end:])
			after = !pcWordChar(r)
		}
		if before && after {
			return true
		}
		_, sz := utf8.DecodeRuneInString(text[pos:])
		from = pos + sz
	}
	return false
}

// pcMentions is _mentions_file(fp, text).
func pcMentions(fp, text string) bool {
	norm := pcLower(strings.ReplaceAll(fp, `\`, "/"))
	base := norm[strings.LastIndexByte(norm, '/')+1:]
	if norm != "" && strings.Contains(text, norm) {
		return true
	}
	return pyx.RuneLen(base) >= 4 && pcFindWord(text, base)
}

// isProtected is _file_is_protected(fp, entry) for an entry with this read_count.
func (j *pcDynamicJob) isProtected(fp string, readCount any, corpus, closedCorpus string) (bool, error) {
	edited, err := j.wasFileEdited(fp)
	if err != nil {
		return false, err
	}
	if edited || j.protected[fp] || j.protNorm[pcNormpath(fp)] {
		return true, nil
	}
	if pcMentions(fp, corpus) {
		return true, nil
	}
	if pcMentions(fp, closedCorpus) {
		return false, nil
	}
	n, err := pcIntOr(readCount, 1)
	return n >= 2, err
}

var pcFloatRe = pyx.LazyRe(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

// pcPyFloat is float(s): valid=false where Python raises ValueError.
func pcPyFloat(s string) (f float64, valid bool) {
	// float() takes any Unicode decimal digit, and "_" only between digits.
	rs := []rune(pyx.StripSpace(s))
	plain := make([]rune, 0, len(rs))
	for i, r := range rs {
		switch {
		case r == '_':
			if i == 0 || i == len(rs)-1 || !unicode.IsDigit(rs[i-1]) || !unicode.IsDigit(rs[i+1]) {
				return 0, false
			}
		case unicode.IsDigit(r):
			plain = append(plain, '0'+rune(pyx.RpDigitValue(r)))
		case r < 0x80:
			plain = append(plain, r)
		default:
			return 0, false
		}
	}
	s = string(plain)
	if pcFloatRe().MatchString(s) {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0, false
		}
		return f, true
	}
	sign, body := 1.0, strings.ToLower(s)
	if strings.HasPrefix(body, "-") {
		sign, body = -1, body[1:]
	} else if strings.HasPrefix(body, "+") {
		body = body[1:]
	}
	switch body {
	case "nan":
		return math.NaN(), true
	case "inf", "infinity":
		return math.Inf(int(sign)), true
	}
	return 0, false
}

func pcFmtQuality(q float64) string {
	if math.IsInf(q, -1) {
		return "-inf"
	}
	return strconv.FormatFloat(q, 'f', 0, 64)
}

// ---- the guidance ---------------------------------------------------------------------------

type pcActive struct {
	path      string
	readCount any
}

// build composes the guidance into j.text; an error is the static fallback
// (the anchor buildAnchor recorded stays).
func (j *pcDynamicJob) build(db *platform.SqlDB) error {
	var active []pcActive
	reads, err := j.rows(db, "SELECT file_path, read_count, last_access FROM file_reads WHERE read_count >= ? ORDER BY last_access DESC LIMIT ?", int64(2), int64(8))
	if err != nil {
		return err
	}
	for _, r := range reads {
		active = append(active, pcActive{pcText(r[0]), r[1]})
	}
	high, err := j.rows(db, "SELECT tool_name, command_or_path, output_tokens_est FROM tool_outputs WHERE output_tokens_est >= ? ORDER BY output_tokens_est DESC LIMIT ?", int64(500), int64(5))
	if err != nil {
		return err
	}
	var intel []string
	events, err := j.rows(db, "SELECT tool_name, summary, output_chars, timestamp FROM context_intel_events ORDER BY timestamp DESC LIMIT ?", int64(10))
	if err != nil {
		return err
	}
	for _, r := range events {
		// get_intel_events: path_privacy.shown_rows(rows, "summary"), the stored row untouched
		intel = append(intel, redact.RdSafePath(pcPyStr(r[1])))
	}
	if len(active) == 0 && len(intel) == 0 && len(high) == 0 {
		j.text = pcStaticFallback
		return nil
	}

	decisions, errs, err := j.buildAnchor(intel)
	if err != nil {
		return err
	}
	mode, has, err := j.meta("current_mode")
	if err != nil {
		return err
	}
	if !has || mode == "" {
		mode = "general"
	}
	parts := []string{"COMPACTION GUIDANCE (session-specific, mode=" + mode + "):"}
	if hint := pcModeHints[mode]; hint != "" {
		parts = append(parts, hint)
	}
	if len(decisions) > 0 {
		parts = append(parts, "", "CRITICAL DECISIONS (preserve verbatim, never summarize away):")
		for _, d := range decisions {
			parts = append(parts, "  - "+pyx.RuneHead(d, 120))
		}
	}
	if len(errs) > 0 {
		parts = append(parts, "", "ACTIVE ERRORS (preserve for debugging continuity):")
		for _, e := range errs {
			parts = append(parts, "  - "+e)
		}
	}

	reqTexts, protected, closedTexts := j.openWork()
	j.protected = protected
	reqTexts = append(reqTexts, decisions...)
	reqTexts = append(reqTexts, j.sessionDecisions(nil, false)...)
	var nonEmpty []string
	for _, t := range reqTexts {
		if t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	corpus := pcLower(strings.Join(nonEmpty, "\n"))
	closedCorpus := pcLower(strings.Join(closedTexts, "\n"))
	j.protNorm = map[string]bool{}
	for p := range protected {
		j.protNorm[pcNormpath(p)] = true
	}
	home := func() string {
		h, ok := platform.UserHome()
		if !ok {
			pyx.PtQFail("Path.home()")
		}
		return h
	}

	if len(active) > 0 {
		var preserved []pcActive
		for _, f := range active {
			prot, err := j.isProtected(f.path, f.readCount, corpus, closedCorpus)
			if err != nil {
				return err
			}
			if prot {
				preserved = append(preserved, f)
			}
		}
		if len(preserved) > 0 {
			parts = append(parts, "", "PRESERVE - Open work and repeatedly-read files:")
			for _, f := range preserved {
				parts = append(parts, "  - "+strings.ReplaceAll(f.path, home(), "~")+" (read "+pcPyStr(f.readCount)+"x)")
			}
		}
	}
	if len(intel) > 0 {
		parts = append(parts, "", "PRESERVE - Key findings from tool outputs:")
		for i, s := range intel {
			if i == 5 {
				break
			}
			first, _, _ := strings.Cut(s, "\n")
			parts = append(parts, "  - "+pyx.RuneHead(first, 100))
		}
	}
	if len(high) > 0 {
		parts = append(parts, "", "PRESERVE - High-value tool outputs:")
		for _, h := range high {
			cmd := pcPyStr(h[1])
			if s, isStr := h[1].(string); isStr && s != "" && pyx.RuneLen(s) > 60 {
				cmd = pyx.RuneHead(s, 57) + "..."
			}
			parts = append(parts, "  - "+cmd+" ("+pcPyStr(h[2])+" tokens)")
		}
	}

	type dropCand struct {
		neg  int64
		line string
	}
	var drops []dropCand
	if all, err := db.Query("SELECT file_path, tokens_est, read_count FROM file_reads"); err == nil { // swallowed on error
		for _, r := range all {
			fp := pcText(r[0])
			tok, err := pcIntOr(r[1], 0)
			if err != nil {
				return err
			}
			if tok <= 200 {
				continue
			}
			prot, err := j.isProtected(fp, r[2], corpus, closedCorpus)
			if err != nil {
				return err
			}
			if prot || !pcMentions(fp, closedCorpus) {
				continue
			}
			rc, err := pcIntOr(r[2], 1)
			if err != nil {
				return err
			}
			short := strings.ReplaceAll(fp, home(), "~")
			drops = append(drops, dropCand{-tok, "  - " + short + " (read " + strconv.FormatInt(rc, 10) + "x, ~" +
				strconv.FormatInt(tok, 10) + " tokens) — safe to drop; re-read " + short + " if it turns out to matter"})
		}
	}
	sort.Slice(drops, func(a, b int) bool {
		if drops[a].neg != drops[b].neg {
			return drops[a].neg < drops[b].neg
		}
		return drops[a].line < drops[b].line
	})
	if len(drops) > 0 {
		parts = append(parts, "", "DROP - Safe to discard (referenced only by closed work; re-read the path if needed):")
		for i, d := range drops {
			if i == 5 {
				break
			}
			parts = append(parts, d.line)
		}
	}

	parts = append(parts, "", "Always preserve the specific next step with enough detail to continue without asking.")
	if raw, has, err := j.metaErr("quality_score"); err == nil && has && raw != "" {
		if q, valid := pcPyFloat(raw); valid && q < 60 {
			parts = append(parts, "", "WARNING: Context quality has degraded ("+pcFmtQuality(q)+"/100). "+
				"Consider starting a new session or compacting with focused "+
				"instructions for your current task.")
		}
	}
	// path_privacy.redacted(...) or _STATIC_COMPACT_FALLBACK
	text, ok := redact.RdRedacted(strings.Join(parts, "\n"))
	if !ok || text == "" {
		text = pcStaticFallback
	}
	if pyx.RuneLen(text) > pcDynamicCap {
		text = pyx.RuneHead(text, pcDynamicCap-3) + "..."
	}
	j.text = text
	return nil
}

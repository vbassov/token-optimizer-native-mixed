//go:build windows

package advice

// av_detc_scan_windows.go: deterministic_candidates.py data model (Call, Turn,
// Trace) and the Claude Code transcript reader (extract_claude, _iter_lines,
// _human_user_text), lines read as transcript_stream._raw_lines does.
//
// Lone surrogate escapes: json.loads keeps "\udXXX" as a lone surrogate, which
// a Go string cannot hold. A line pyx.JsonLoads refuses is parsed again with each
// lone surrogate mapped to its own private-use character (U+F0000 + offset).
// Every use this reader makes of such a string is then exact (identity,
// length, truthiness, strip), except where the text itself reaches a key,
// price or example: a masked assistant record whose model, usage or tool_use
// name/input holds a masked character hands off.

import (
	"bufio"
	"bytes"
	"io"
	"math"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	detcMaxCallsPerSession = 5000  // MAX_CALLS_PER_SESSION
	detcBigLineChars       = 20000 // _BIG_LINE_CHARS
	detcMaskLo             = 0xF0000
	detcMaskHi             = 0xF0000 + 0x7FF
)

// Python's \s (str.isspace) as a Go regexp class.
const detcPySpaceClass = `[\t-\r\x1c- \x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]`

var (
	detcToolUseIDRe   = pyx.LazyRe(`"tool_use_id"` + detcPySpaceClass + `*:` + detcPySpaceClass + `*"([^"]+)"`)
	detcIsErrorTrueRe = pyx.LazyRe(`"is_error"` + detcPySpaceClass + `*:` + detcPySpaceClass + `*true`)
)

// detcCall is Call.
type detcCall struct {
	key, shape, kind string
	turn, ut         int
	ok               int8 // 0 None, 1 True, -1 False
	promptKey        string
	chk              bool
	lit              string
}

// detcTurn is Turn.
type detcTurn struct {
	fresh, cr, cc, cc1h, cc5m, out int64
	model                          string
	usage                          pyx.JsonObj // kept only when it carries advisor iterations
	reply                          int64
	ut                             int
}

type detcUTurn struct{ turns, calls []int }

// detcTrace is Trace.
type detcTrace struct {
	calls  []*detcCall
	turns  []*detcTurn
	uturns []*detcUTurn
}

func (t *detcTrace) newUTurn() int {
	t.uturns = append(t.uturns, &detcUTurn{})
	return len(t.uturns) - 1
}

func (t *detcTrace) currentUTurn() int {
	if len(t.uturns) > 0 {
		return len(t.uturns) - 1
	}
	return t.newUTurn()
}

func (t *detcTrace) newTurn() int {
	ut := t.currentUTurn()
	t.turns = append(t.turns, &detcTurn{model: "unknown", ut: ut})
	idx := len(t.turns) - 1
	t.uturns[ut].turns = append(t.uturns[ut].turns, idx)
	return idx
}

func (t *detcTrace) addCall(c *detcCall) {
	t.calls = append(t.calls, c)
	t.uturns[c.ut].calls = append(t.uturns[c.ut].calls, len(t.calls)-1)
}

// Outcomes of one extract call.
const (
	detcExtractOK     = iota
	detcExtractBudget // BudgetExceeded
	detcExtractOSErr  // OSError: the file is skipped
)

// detcHasAdvisorIterations is _has_advisor_iterations(usage).
func detcHasAdvisorIterations(usage pyx.JsonObj) bool {
	its, ok := pyx.PtQGet(usage, "iterations", nil).([]any)
	if !ok {
		return false
	}
	for _, it := range its {
		if d, ok := it.(pyx.JsonObj); ok && pyx.PtQGet(d, "type", nil) == "advisor_message" {
			return true
		}
	}
	return false
}

// detcHumanUserText is _human_user_text(rec).
func detcHumanUserText(rec pyx.JsonObj) bool {
	if pyx.PtQTruthy(pyx.PtQGet(rec, "isMeta", nil)) || pyx.PtQTruthy(pyx.PtQGet(rec, "isCompactSummary", nil)) {
		return false
	}
	content := pyx.PtQGet(rec, "message", nil)
	if m, ok := content.(pyx.JsonObj); ok {
		content = pyx.PtQGet(m, "content", nil)
	}
	switch c := content.(type) {
	case string:
		return pyx.StripSpace(c) != ""
	case []any:
		hasText := false
		for _, b := range c {
			switch x := b.(type) {
			case pyx.JsonObj:
				t := pyx.PtQGet(x, "type", nil)
				if t == "tool_result" {
					return false
				}
				if t == "text" && pyx.StripSpace(detcStrOr(pyx.PtQGet(x, "text", nil))) != "" {
					hasText = true
				}
			case string:
				if pyx.StripSpace(x) != "" {
					hasText = true
				}
			}
		}
		return hasText
	}
	return false
}

// detcHex4 reads 4 hex digits of s at i.
func detcHex4(s string, i int) (int, bool) {
	if i+4 > len(s) {
		return 0, false
	}
	v := 0
	for k := 0; k < 4; k++ {
		h := pyx.HexVal(rune(s[i+k]))
		if h < 0 {
			return 0, false
		}
		v = v<<4 | h
	}
	return v, true
}

// detcMaskSurrogates rewrites each lone surrogate escape of a JSON text as its
// private-use stand-in. ok=false when the text already holds a stand-in
// character (raw or as an escaped pair): the mapping would not be one to one.
func detcMaskSurrogates(s string) (out string, changed, ok bool) {
	for _, r := range s {
		if r >= detcMaskLo && r <= detcMaskHi {
			return "", false, false
		}
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c != '\\' {
			b.WriteByte(c)
			i++
			continue
		}
		if i+1 >= len(s) {
			b.WriteString(s[i:])
			break
		}
		if s[i+1] != 'u' {
			b.WriteString(s[i : i+2])
			i += 2
			continue
		}
		u, isHex := detcHex4(s, i+2)
		if !isHex {
			b.WriteString(s[i : i+2])
			i += 2
			continue
		}
		if u >= 0xD800 && u <= 0xDBFF && i+12 <= len(s) && s[i+6] == '\\' && s[i+7] == 'u' {
			if lo, isHex := detcHex4(s, i+8); isHex && lo >= 0xDC00 && lo <= 0xDFFF {
				if r := 0x10000 + (u-0xD800)<<10 + (lo - 0xDC00); r >= detcMaskLo && r <= detcMaskHi {
					return "", false, false
				}
				b.WriteString(s[i : i+12])
				i += 12
				continue
			}
		}
		if u >= 0xD800 && u <= 0xDFFF {
			b.WriteRune(rune(detcMaskLo + u - 0xD800))
			changed = true
		} else {
			b.WriteString(s[i : i+6])
		}
		i += 6
	}
	return b.String(), changed, true
}

// detcLoads is json.loads(line) for the reader: ok=false where Python raises
// JSONDecodeError / ValueError (the line is skipped); masked reports that lone
// surrogates were replaced by their stand-ins.
func detcLoads(text string) (v any, ok, masked bool) {
	v, err := pyx.JsonLoads(text)
	switch err {
	case nil:
		return v, true, false
	case pyx.ErrPyJSONUnsure:
	default:
		return nil, false, false
	}
	t2, changed, okMask := detcMaskSurrogates(text)
	if !okMask || !changed {
		pyx.PtQFail("deterministic_candidates: transcript line json.loads cannot be reproduced")
	}
	v, err = pyx.JsonLoads(t2)
	switch err {
	case nil:
		return v, true, true
	case pyx.ErrPyJSONUnsure:
		pyx.PtQFail("deterministic_candidates: transcript line json.loads cannot be reproduced")
	}
	return nil, false, false
}

// detcTainted reports a decoded value holding a lone-surrogate stand-in.
func detcTainted(v any) bool {
	switch x := v.(type) {
	case string:
		for _, r := range x {
			if r >= detcMaskLo && r <= detcMaskHi {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if detcTainted(e) {
				return true
			}
		}
	case pyx.JsonObj:
		for _, kv := range x {
			if detcTainted(kv.K) || detcTainted(kv.V) {
				return true
			}
		}
	}
	return false
}

// detcOpen is open_transcript(path) and the longest line it yields: the file
// itself with lines over LINE_BYTES skipped (_raw_lines), or past LARGE_BYTES
// every record transcript-index.db holds after one pass.
func detcOpen(path string, size int64) (io.ReadCloser, int, error) {
	if size > transcript.LargeBytes {
		r, err := quality.ColTSOpenIndexed(path)
		return r, math.MaxInt, err
	}
	f, err := os.Open(path)
	return f, transcript.LineBytes, err
}

// detcEachLine is _iter_lines(path, deadline) over those lines: split on "\n",
// a line longer than maxLine skipped, every 1024th line (from the first) checks
// the deadline. It returns false when the budget ran out.
func detcEachLine(r io.Reader, maxLine int, deadline float64, fn func(line []byte)) (inBudget bool, err error) {
	br := bufio.NewReaderSize(r, 1<<20)
	n := 0
	for {
		line, rerr := br.ReadSlice('\n')
		if rerr == bufio.ErrBufferFull {
			big := append([]byte(nil), line...)
			for rerr == bufio.ErrBufferFull {
				line, rerr = br.ReadSlice('\n')
				big = append(big, line...)
			}
			line = big
		}
		if len(line) > 0 && len(line) <= maxLine {
			if n&1023 == 0 && detcMono() >= deadline {
				return false, nil
			}
			n++
			fn(line)
		}
		if rerr == io.EOF {
			return true, nil
		}
		if rerr != nil {
			return true, rerr
		}
	}
}

var (
	detcAssistantLit = []byte(`"assistant"`)
	detcUserLit      = []byte(`"user"`)
)

// extract is extract_claude(path, keys, seen_ids, deadline).
func (s *detcScan) extract(path string, deadline float64) (*detcTrace, int) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, detcExtractOSErr
	}
	f, maxLine, err := detcOpen(path, st.Size())
	if err != nil {
		return nil, detcExtractOSErr
	}
	defer f.Close()
	tr := &detcTrace{}
	turnByReq := map[string]int{}
	callByID := map[string]*detcCall{}
	local := map[string]bool{}
	inBudget, rerr := detcEachLine(f, maxLine, deadline, func(raw []byte) {
		if !bytes.Contains(raw, detcAssistantLit) && !bytes.Contains(raw, detcUserLit) {
			return
		}
		line := pyx.CmDecodeUTF8Replace(raw)
		if len(line) > detcBigLineChars && utf8.RuneCountInString(line) > detcBigLineChars &&
			strings.Contains(pyx.RuneHead(line, 2000), `"type":"user"`) && strings.Contains(line, `"tool_result"`) {
			ids := detcToolUseIDRe().FindAllStringSubmatch(line, -1)
			if len(ids) == 1 {
				if call := callByID[ids[0][1]]; call != nil {
					call.ok = 1
					if detcIsErrorTrueRe().MatchString(line) {
						call.ok = -1
					}
				}
				return
			}
		}
		v, ok, masked := detcLoads(line)
		if !ok {
			return
		}
		rec, ok := v.(pyx.JsonObj)
		if !ok || pyx.PtQGet(rec, "isSidechain", nil) == true {
			return
		}
		switch pyx.PtQGet(rec, "type", nil) {
		case "assistant":
			s.assistant(tr, rec, masked, turnByReq, callByID, local)
		case "user":
			s.user(tr, rec, callByID)
		}
	})
	if !inBudget {
		return nil, detcExtractBudget
	}
	if rerr != nil {
		return nil, detcExtractOSErr
	}
	if len(tr.turns) == 0 {
		return nil, detcExtractOK
	}
	for id := range local {
		s.seen[id] = true
	}
	return tr, detcExtractOK
}

// assistant is extract_claude's rtype == "assistant" branch.
func (s *detcScan) assistant(tr *detcTrace, rec pyx.JsonObj, masked bool, turnByReq map[string]int,
	callByID map[string]*detcCall, local map[string]bool) {
	msg, ok := pyx.PtQGet(rec, "message", nil).(pyx.JsonObj)
	if !ok {
		return
	}
	ridV := detcOr(pyx.PtQGet(rec, "requestId", nil), pyx.PtQGet(msg, "id", nil))
	rid, ridStr := ridV.(string)
	if ridStr && s.seen[rid] {
		return
	}
	tidx := -1
	if ridStr {
		if t, has := turnByReq[rid]; has {
			tidx = t
		}
	}
	if tidx < 0 {
		tidx = tr.newTurn()
		if ridStr {
			turnByReq[rid] = tidx
			local[rid] = true
		}
	}
	turn := tr.turns[tidx]
	if usage, ok := pyx.PtQGet(msg, "usage", nil).(pyx.JsonObj); ok {
		ccObj, ok := pyx.PtQGet(usage, "cache_creation", nil).(pyx.JsonObj)
		if !ok {
			ccObj = pyx.JsonObj{}
		}
		cc1 := pyx.PtQSafeInt(detcOr(pyx.PtQGet(ccObj, "ephemeral_1h_input_tokens", nil), pyx.PtQGet(usage, "ephemeral_1h_input_tokens", nil)))
		cc5 := pyx.PtQSafeInt(detcOr(pyx.PtQGet(ccObj, "ephemeral_5m_input_tokens", nil), pyx.PtQGet(usage, "ephemeral_5m_input_tokens", nil)))
		cc := pyx.PtQSafeInt(pyx.PtQGet(usage, "cache_creation_input_tokens", nil))
		if cc == 0 {
			cc = cc1 + cc5
		}
		turn.fresh = max(turn.fresh, pyx.PtQSafeInt(pyx.PtQGet(usage, "input_tokens", nil)))
		turn.out = max(turn.out, pyx.PtQSafeInt(pyx.PtQGet(usage, "output_tokens", nil)))
		turn.cr = max(turn.cr, pyx.PtQSafeInt(pyx.PtQGet(usage, "cache_read_input_tokens", nil)))
		turn.cc = max(turn.cc, cc)
		turn.cc1h = max(turn.cc1h, cc1)
		turn.cc5m = max(turn.cc5m, cc5)
		if detcHasAdvisorIterations(usage) {
			if masked && detcTainted(usage) {
				pyx.PtQFail("deterministic_candidates: lone surrogate in advisor usage")
			}
			turn.usage = usage
		}
	}
	if model, ok := pyx.PtQGet(msg, "model", nil).(string); ok && model != "" && model != "<synthetic>" {
		if masked && detcTainted(model) {
			pyx.PtQFail("deterministic_candidates: lone surrogate in a model name")
		}
		turn.model = model
	}
	switch content := pyx.PtQGet(msg, "content", nil).(type) {
	case string:
		turn.reply += int64(pyx.RuneLen(content))
	case []any:
		for _, b := range content {
			block, ok := b.(pyx.JsonObj)
			if !ok {
				continue
			}
			switch pyx.PtQGet(block, "type", nil) {
			case "text":
				turn.reply += int64(pyx.RuneLen(detcStrOr(pyx.PtQGet(block, "text", nil))))
			case "tool_use":
				name, isStr := pyx.PtQGet(block, "name", nil).(string)
				if !isStr || detcBookkeeping[name] {
					continue
				}
				cid, cidStr := pyx.PtQGet(block, "id", nil).(string)
				if cidStr {
					if _, dup := callByID[cid]; dup || s.seen[cid] {
						continue
					}
				}
				if len(tr.calls) >= detcMaxCallsPerSession {
					continue
				}
				inp, ok := pyx.PtQGet(block, "input", nil).(pyx.JsonObj)
				if !ok {
					inp = pyx.JsonObj{}
				}
				if masked && (detcTainted(name) || detcTainted(inp)) {
					pyx.PtQFail("deterministic_candidates: lone surrogate in a tool call")
				}
				bt := s.keys.build(name, inp)
				call := &detcCall{key: bt.key, shape: bt.shape, kind: bt.kind, turn: tidx, ut: turn.ut,
					promptKey: bt.promptKey, chk: bt.chk, lit: bt.lit}
				tr.addCall(call)
				if cidStr {
					callByID[cid] = call
					local[cid] = true
				}
			}
		}
	}
}

// user is extract_claude's rtype == "user" branch.
func (s *detcScan) user(tr *detcTrace, rec pyx.JsonObj, callByID map[string]*detcCall) {
	if m, ok := pyx.PtQGet(rec, "message", nil).(pyx.JsonObj); ok {
		if content, ok := pyx.PtQGet(m, "content", nil).([]any); ok {
			for _, b := range content {
				block, ok := b.(pyx.JsonObj)
				if !ok || pyx.PtQGet(block, "type", nil) != "tool_result" {
					continue
				}
				switch id := pyx.PtQGet(block, "tool_use_id", nil).(type) {
				case string:
					if call := callByID[id]; call != nil {
						call.ok = 1
						if pyx.PtQTruthy(pyx.PtQGet(block, "is_error", nil)) {
							call.ok = -1
						}
					}
				case []any, pyx.JsonObj:
					pyx.PtQFail("deterministic_candidates: unhashable tool_use_id") // TypeError -> status "error"
				}
			}
		}
	}
	if detcHumanUserText(rec) {
		if n := len(tr.uturns); n == 0 || len(tr.uturns[n-1].turns) > 0 || len(tr.uturns[n-1].calls) > 0 {
			tr.newUTurn()
		}
	}
}

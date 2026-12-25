package quality

// pt_quality_telemetry.go: quality_checkpoint.status_telemetry(path,
// previous) (skills/token-optimizer/scripts/_measure/quality_checkpoint.py
// 86-157), the statusline usage and running-agent counters the due quality
// tick stores in the cache under "_status_telemetry". Read-only.
//
// Python keeps "_completed" in a set and stores list(set): its order is
// hash-random per process. This port keeps first-seen order (ledger).

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const ptQTelemetryLine = 16 * 1024 * 1024

// statusTelemetry is status_telemetry(path, previous); ok=false hands off.
func statusTelemetry(e *platform.Env, path string, previous any) (pyx.Dict, bool) {
	res, err := platform.SkipValue(func() pyx.Dict { return statusTelemetryRaw(e, path, previous) })
	return res, err == nil
}

func statusTelemetryRaw(e *platform.Env, path string, previous any) pyx.Dict {
	state := pyx.Dict{{K: "offset", V: int64(0)}, {K: "total_input", V: int64(0)}, {K: "cache_read", V: int64(0)},
		{K: "started", V: nil}, {K: "_pending", V: pyx.Dict{}}, {K: "_completed", V: []any{}}}
	t, ok := ptQReadTranscript(e, path)
	if !ok {
		if prev, isDict := previous.(pyx.Dict); isDict && e.ScanStopped() {
			return prev
		}
		state = append(state, pyx.DictItem{K: "agents", V: []any{}}, pyx.DictItem{K: "read_from", V: int64(0)})
		return state
	}
	if prev, isDict := previous.(pyx.Dict); isDict {
		if valid := t.telemetryPreviousValid(prev); valid {
			pending, ok1 := ptQMust(prev, "_pending").(pyx.Dict)
			completed, ok2 := ptQMust(prev, "_completed").([]any)
			if !ok1 || !ok2 {
				pyx.Fail("previous telemetry of an unexpected shape")
			}
			state = append(pyx.Dict(nil), prev...)
			state = JsonObjSet(state, "_pending", append(pyx.Dict(nil), pending...))
			state = JsonObjSet(state, "_completed", append([]any(nil), completed...))
		}
	}
	offset := ptQInt64(ptQMust(state, "offset"))
	state = JsonObjSet(state, "read_from", offset)
	if offset < 0 || offset > int64(len(t.data)) {
		pyx.Fail("telemetry offset outside the file")
	}

	pending := ptQMust(state, "_pending").(pyx.Dict)
	var completed []string
	seen := map[string]bool{}
	for _, c := range ptQMust(state, "_completed").([]any) {
		s, ok := c.(string)
		if !ok {
			pyx.Fail("non-str completed id")
		}
		if !seen[s] {
			seen[s] = true
			completed = append(completed, s)
		}
	}
	totalInput := pyx.MustNum(ptQMust(state, "total_input"))
	cacheRead := pyx.MustNum(ptQMust(state, "cache_read"))
	started := ptQMust(state, "started")
	calls := ptQCallRingOf(pyx.DictGetOr(state, "_calls", nil))
	postCompact := ptQNumOrZero(pyx.DictGetOr(state, "post_compact_ctx", nil))

	data := t.data
	pos := offset
	for pos < int64(len(data)) && !e.ScanStopped() { // a stopped scan goes on from here next time
		lineStart := pos
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			pos = lineStart // a partial last line: read again next time
			break
		}
		pos += int64(nl) + 1
		line := data[lineStart:pos]
		if int64(len(line)) > ptQTelemetryLine {
			continue // overlong, and it ends with a newline
		}
		// ValueError / UnicodeError: the line is skipped. The value may be
		// shared (line memo): what the state keeps is copied.
		v, isJSON := ptQLineRecord(line, false)
		if !isJSON {
			continue // not JSON, or a line this port cannot judge
		}
		row, isDict := v.(pyx.Dict)
		if !isDict {
			continue
		}
		timestamp := pyx.DictGetOr(row, "timestamp", nil)
		if pyx.PtQTruthy(timestamp) && started == nil {
			s, isStr := timestamp.(string)
			if !isStr {
				continue // AttributeError on .replace: the row is skipped
			}
			ep, st := IsoEpoch(e, strings.ReplaceAll(s, "Z", "+00:00"), false)
			switch st {
			case PtQISOOK:
				started = pyx.TruncInt(ep)
			case PtQISOUnsure:
				if strings.ContainsAny(s, "0123456789") {
					pyx.Fail("telemetry timestamp shape")
				}
			}
		}
		message, _ := pyx.DictGetOr(row, "message", nil).(pyx.Dict)
		if message == nil {
			message = pyx.Dict{}
		}
		rowType := pyx.DictGetOr(row, "type", nil)
		if rowType == "assistant" {
			if usage, ok := pyx.DictGetOr(message, "usage", nil).(pyx.Dict); ok {
				n := func(key string) pyx.Num {
					val := pyx.DictGetOr(usage, key, int64(0))
					num, isNum := pyx.NumOf(val)
					if !isNum {
						return pyx.I(0)
					}
					if num.IsF && !(num.F >= 0) {
						return pyx.I(0)
					}
					if !num.IsF && num.I < 0 {
						return pyx.I(0)
					}
					return num
				}
				totalInput = pyx.AddN(totalInput, pyx.AddN(pyx.AddN(n("input_tokens"), n("cache_read_input_tokens")), n("cache_creation_input_tokens")))
				cacheRead = pyx.AddN(cacheRead, n("cache_read_input_tokens"))
				calls, postCompact = ptQCallRingAdd(e, calls, postCompact, message, timestamp,
					ptQNumOrZero(n("input_tokens").Value())+ptQNumOrZero(n("cache_read_input_tokens").Value())+
						ptQNumOrZero(n("cache_creation_input_tokens").Value()),
					ptQNumOrZero(n("output_tokens").Value()))
			}
		}
		content, _ := pyx.DictGetOr(message, "content", []any{}).([]any)
	blocks:
		for _, bv := range content {
			block, ok := bv.(pyx.Dict)
			if !ok {
				continue
			}
			btype := pyx.DictGetOr(block, "type", nil)
			name := pyx.DictGetOr(block, "name", nil)
			if rowType == "assistant" && btype == "tool_use" && (name == "Task" || name == "Agent") {
				inp, _ := pyx.DictGetOr(block, "input", nil).(pyx.Dict)
				if inp == nil {
					inp = pyx.Dict{}
				}
				id, isStr := pyx.DictGetOr(block, "id", "").(string)
				if !isStr {
					pyx.Fail("non-str agent id")
				}
				desc := pyx.DictGetOr(inp, "description", nil)
				if !pyx.PtQTruthy(desc) {
					desc = pyx.DictGetOr(inp, "prompt", nil)
				}
				if !pyx.PtQTruthy(desc) {
					desc = ""
				}
				pending = JsonObjSet(pending, id, pyx.Dict{{K: "model", V: ptQCopyJSON(pyx.DictGetOr(inp, "model", ""))},
					{K: "description", V: pyx.RuneHead(PtQPyStr(desc), 20)}, {K: "start_time", V: ptQCopyJSON(timestamp)}, {K: "status", V: "running"}})
			}
			if btype == "tool_result" {
				switch id := pyx.DictGetOr(block, "tool_use_id", nil).(type) {
				case []any, pyx.Dict:
					break blocks // TypeError (unhashable): the rest of the row is skipped
				case string:
					if _, ok := pyx.DictGet(pending, id); ok && !seen[id] {
						seen[id] = true
						completed = append(completed, id)
					}
				}
			}
		}
	}

	compl := make([]any, len(completed))
	for i, c := range completed {
		compl[i] = c
	}
	var agents []any
	for _, kv := range pending {
		if !seen[kv.K] {
			agents = append(agents, kv.V)
		}
	}
	if len(agents) > 5 {
		agents = agents[len(agents)-5:]
	}
	if agents == nil {
		agents = []any{}
	}
	state = JsonObjSet(state, "total_input", totalInput.Value())
	state = JsonObjSet(state, "cache_read", cacheRead.Value())
	state = JsonObjSet(state, "started", started)
	state = JsonObjSet(state, "_pending", pending)
	state = JsonObjSet(state, "_completed", compl)
	state = JsonObjSet(state, "agents", agents)
	state = JsonObjSet(state, "_calls", calls.value())
	state = JsonObjSet(state, "post_compact_ctx", postCompact)
	state = JsonObjSet(state, "offset", pos)
	state = JsonObjSet(state, "device", json.Number(t.dev.String()))
	state = JsonObjSet(state, "inode", json.Number(t.ino.String()))
	return JsonObjSet(state, "anchor", t.anchor(pos))
}

// telemetryPreviousValid is status_telemetry's check of `previous` (a
// KeyError/TypeError/ValueError means "not valid").
func (t *ptQTranscript) telemetryPreviousValid(prev pyx.Dict) bool {
	offV, ok := pyx.DictGet(prev, "offset")
	if !ok {
		return false
	}
	var offset int64
	switch x := offV.(type) {
	case nil, []any, pyx.Dict:
		return false // TypeError
	case json.Number:
		if !pyx.NumberIsInt(x) {
			pyx.Fail("int() of a float offset")
		}
		offset = ptQInt64(x)
	default:
		pyx.Fail("int() of an unusual offset")
	}
	if offset < 0 || offset > t.size {
		return false
	}
	devV, ok := pyx.DictGet(prev, "device")
	if !ok {
		return false
	}
	dev, isInt := ptQBigOf(devV)
	if !isInt || dev.Cmp(t.dev) != 0 {
		if _, isFloat := devV.(json.Number); isFloat && !isInt {
			pyx.Fail("float device")
		}
		return false
	}
	inoV, ok := pyx.DictGet(prev, "inode")
	if !ok {
		return false
	}
	ino, isInt := ptQBigOf(inoV)
	if !isInt || ino.Cmp(t.ino) != 0 {
		if _, isFloat := inoV.(json.Number); isFloat && !isInt {
			pyx.Fail("float inode")
		}
		return false
	}
	a, ok := pyx.DictGet(prev, "anchor")
	if !ok {
		return false
	}
	s, isStr := a.(string)
	return isStr && s == t.anchor(offset)
}

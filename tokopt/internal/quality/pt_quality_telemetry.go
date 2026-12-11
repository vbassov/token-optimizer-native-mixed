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
func statusTelemetry(e *platform.Env, path string, previous any) (pyx.JsonObj, bool) {
	res, err := platform.SkipValue(func() pyx.JsonObj { return statusTelemetryRaw(e, path, previous) })
	return res, err == nil
}

func statusTelemetryRaw(e *platform.Env, path string, previous any) pyx.JsonObj {
	state := pyx.JsonObj{{K: "offset", V: int64(0)}, {K: "total_input", V: int64(0)}, {K: "cache_read", V: int64(0)},
		{K: "started", V: nil}, {K: "_pending", V: pyx.JsonObj{}}, {K: "_completed", V: []any{}}}
	t, ok := ptQReadTranscript(path)
	if !ok {
		state = append(state, pyx.JsonKV{K: "agents", V: []any{}}, pyx.JsonKV{K: "read_from", V: int64(0)})
		return state
	}
	if prev, isDict := previous.(pyx.JsonObj); isDict {
		if valid := t.telemetryPreviousValid(prev); valid {
			pending, ok1 := ptQMust(prev, "_pending").(pyx.JsonObj)
			completed, ok2 := ptQMust(prev, "_completed").([]any)
			if !ok1 || !ok2 {
				pyx.PtQFail("previous telemetry of an unexpected shape")
			}
			state = append(pyx.JsonObj(nil), prev...)
			state = JsonObjSet(state, "_pending", append(pyx.JsonObj(nil), pending...))
			state = JsonObjSet(state, "_completed", append([]any(nil), completed...))
		}
	}
	offset := ptQInt64(ptQMust(state, "offset"))
	state = JsonObjSet(state, "read_from", offset)
	if offset < 0 || offset > int64(len(t.data)) {
		pyx.PtQFail("telemetry offset outside the file")
	}

	pending := ptQMust(state, "_pending").(pyx.JsonObj)
	var completed []string
	seen := map[string]bool{}
	for _, c := range ptQMust(state, "_completed").([]any) {
		s, ok := c.(string)
		if !ok {
			pyx.PtQFail("non-str completed id")
		}
		if !seen[s] {
			seen[s] = true
			completed = append(completed, s)
		}
	}
	totalInput := pyx.PtQMustNum(ptQMust(state, "total_input"))
	cacheRead := pyx.PtQMustNum(ptQMust(state, "cache_read"))
	started := ptQMust(state, "started")

	data := t.data
	pos := offset
	for pos < int64(len(data)) {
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
		v, isJSON := ptQLineRecord(line) // ValueError / UnicodeError: the line is skipped
		if !isJSON {
			continue // not JSON, or a line this port cannot judge
		}
		row, isDict := v.(pyx.JsonObj)
		if !isDict {
			continue
		}
		timestamp := pyx.PtQGet(row, "timestamp", nil)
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
					pyx.PtQFail("telemetry timestamp shape")
				}
			}
		}
		message, _ := pyx.PtQGet(row, "message", nil).(pyx.JsonObj)
		if message == nil {
			message = pyx.JsonObj{}
		}
		rowType := pyx.PtQGet(row, "type", nil)
		if rowType == "assistant" {
			if usage, ok := pyx.PtQGet(message, "usage", nil).(pyx.JsonObj); ok {
				n := func(key string) pyx.Num {
					val := pyx.PtQGet(usage, key, int64(0))
					num, isNum := pyx.PtQNumOf(val)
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
			}
		}
		content, _ := pyx.PtQGet(message, "content", []any{}).([]any)
	blocks:
		for _, bv := range content {
			block, ok := bv.(pyx.JsonObj)
			if !ok {
				continue
			}
			btype := pyx.PtQGet(block, "type", nil)
			name := pyx.PtQGet(block, "name", nil)
			if rowType == "assistant" && btype == "tool_use" && (name == "Task" || name == "Agent") {
				inp, _ := pyx.PtQGet(block, "input", nil).(pyx.JsonObj)
				if inp == nil {
					inp = pyx.JsonObj{}
				}
				id, isStr := pyx.PtQGet(block, "id", "").(string)
				if !isStr {
					pyx.PtQFail("non-str agent id")
				}
				desc := pyx.PtQGet(inp, "description", nil)
				if !pyx.PtQTruthy(desc) {
					desc = pyx.PtQGet(inp, "prompt", nil)
				}
				if !pyx.PtQTruthy(desc) {
					desc = ""
				}
				pending = JsonObjSet(pending, id, pyx.JsonObj{{K: "model", V: pyx.PtQGet(inp, "model", "")},
					{K: "description", V: pyx.RuneHead(PtQPyStr(desc), 20)}, {K: "start_time", V: timestamp}, {K: "status", V: "running"}})
			}
			if btype == "tool_result" {
				switch id := pyx.PtQGet(block, "tool_use_id", nil).(type) {
				case []any, pyx.JsonObj:
					break blocks // TypeError (unhashable): the rest of the row is skipped
				case string:
					if _, ok := pyx.JsonObjGet(pending, id); ok && !seen[id] {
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
	state = JsonObjSet(state, "offset", pos)
	state = JsonObjSet(state, "device", json.Number(t.dev.String()))
	state = JsonObjSet(state, "inode", json.Number(t.ino.String()))
	return JsonObjSet(state, "anchor", t.anchor(pos))
}

// telemetryPreviousValid is status_telemetry's check of `previous` (a
// KeyError/TypeError/ValueError means "not valid").
func (t *ptQTranscript) telemetryPreviousValid(prev pyx.JsonObj) bool {
	offV, ok := pyx.JsonObjGet(prev, "offset")
	if !ok {
		return false
	}
	var offset int64
	switch x := offV.(type) {
	case nil, []any, pyx.JsonObj:
		return false // TypeError
	case json.Number:
		if !pyx.NumberIsInt(x) {
			pyx.PtQFail("int() of a float offset")
		}
		offset = ptQInt64(x)
	default:
		pyx.PtQFail("int() of an unusual offset")
	}
	if offset < 0 || offset > t.size {
		return false
	}
	devV, ok := pyx.JsonObjGet(prev, "device")
	if !ok {
		return false
	}
	dev, isInt := ptQBigOf(devV)
	if !isInt || dev.Cmp(t.dev) != 0 {
		if _, isFloat := devV.(json.Number); isFloat && !isInt {
			pyx.PtQFail("float device")
		}
		return false
	}
	inoV, ok := pyx.JsonObjGet(prev, "inode")
	if !ok {
		return false
	}
	ino, isInt := ptQBigOf(inoV)
	if !isInt || ino.Cmp(t.ino) != 0 {
		if _, isFloat := inoV.(json.Number); isFloat && !isInt {
			pyx.PtQFail("float inode")
		}
		return false
	}
	a, ok := pyx.JsonObjGet(prev, "anchor")
	if !ok {
		return false
	}
	s, isStr := a.(string)
	return isStr && s == t.anchor(offset)
}

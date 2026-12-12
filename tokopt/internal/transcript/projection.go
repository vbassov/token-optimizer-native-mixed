// Package transcript reads Claude Code transcripts natively.
//
//  1. Projections (this file). Several readers look at only a few fields of a
//     few record kinds. A projection is written once per (reader profile,
//     path, size, mtime) and keeps exactly what that reader looks at.
//
//     Exactness rule: a line is dropped or reduced only when the reader would
//     certainly treat the projected line (or its absence) the same way.
//     Anything uncertain (invalid UTF-8, a stray "\r", JSON that Go rejects
//     but Python may accept, such as NaN) is copied verbatim. Raw JSON values
//     are copied byte for byte and never re-escaped, so a projected line is
//     never longer than its source line.
//
//     Cache: the projections table of <cache>/compute-cache.db, one row per
//     (profile, path) with the size and mtime_ns it was built from
//     (compute_cache.go).
//
//  2. The compute ports of parse_session_turns and _parse_session_jsonl over
//     the projections (compute.go, turns.go, session.go), with their scan
//     versions (scan_versions.go).
package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"unicode/utf8"

	gojson "github.com/goccy/go-json"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// unmarshal decodes for the projections. goccy/go-json is about 1.9 times
// faster than encoding/json here, and it accepts and rejects the same inputs
// and decodes the same values for the targets used (string, map[string]raw,
// []raw, interface{}): the projections of 4.3 GB of real transcripts were
// byte-identical for every profile, and so were crafted edge cases (trailing
// data, bad numbers and escapes, control characters, lone surrogates,
// whitespace, nesting depth). raw stays encoding/json's RawMessage, whose
// UnmarshalJSON copies, so no value aliases a decoder buffer. A test may swap
// it for json.Unmarshal to compare.
var unmarshal = func(data []byte, v any) error { return gojson.Unmarshal(data, v) }

const (
	// v2: projections written without HTML escaping (v1 could grow a line).
	FormatVersion = 2
	// transcript_stream.LINE_BYTES: the binary-mode raw reader skips lines
	// longer than this, newline included.
	LineBytes = 16 * 1024 * 1024
	// _measure/transcript_stream.MAX_JSONL_LINE_CHARS: parse_session_turns and
	// _parse_session_jsonl skip decoded lines with more characters than this
	// (newline included).
	MaxLineChars = 8 * 1024 * 1024
)

type profile struct {
	name string
	// binaryReader: Python reads with transcript_stream._raw_lines (split on
	// "\n" only, oversized lines skipped). Otherwise Python iterates a text
	// file (universal newlines, no size limit).
	binaryReader bool
	project      func(line []byte) ([]byte, bool)
}

var Profiles = map[string]profile{
	"turns":   {"turns", true, ProjectTurns},
	"product": {"product", false, projectProduct},
	"nudge":   {"nudge", false, projectNudge},
	"session": {"session", true, ProjectSession},
	"detect":  {"detect", false, ProjectDetect}, // detect.go
}

type raw = json.RawMessage

func verbatim(line []byte) ([]byte, bool) {
	return append([]byte(nil), bytes.TrimRight(line, "\n")...), true
}

func str(r raw) (string, bool) {
	var s string
	if r == nil || unmarshal(r, &s) != nil {
		return "", false
	}
	return s, true
}

func object(r raw) (map[string]raw, bool) {
	var m map[string]raw
	if r == nil || unmarshal(r, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// pick keeps the listed keys that are present, in the listed order.
func pick(src map[string]raw, keys ...string) pyx.Obj {
	var o pyx.Obj
	for _, k := range keys {
		if v, ok := src[k]; ok {
			o = append(o, pyx.Kv{K: k, V: v})
		}
	}
	return o
}

func hasKey(o pyx.Obj, k string) bool {
	for _, p := range o {
		if p.K == k {
			return true
		}
	}
	return false
}

// TextLineUnsafe reports whether Python's text-mode iteration could split or
// decode this physical line differently from a "\n" split: invalid UTF-8 or
// a "\r" that is not part of the final "\r\n".
func TextLineUnsafe(line []byte) bool {
	body := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	return bytes.IndexByte(body, '\r') >= 0 || !utf8.Valid(line)
}

// toolUseItems keeps the content items with type "tool_use", reduced to keys.
func toolUseItems(content raw, keys ...string) (raw, bool) {
	var items []raw
	if unmarshal(content, &items) != nil {
		return nil, false
	}
	kept := [][]byte{}
	for _, it := range items {
		block, ok := object(it)
		if !ok {
			continue
		}
		if t, ok := str(block["type"]); !ok || t != "tool_use" {
			continue
		}
		kept = append(kept, pick(block, keys...).Encode())
	}
	return pyx.EncodeArr(kept), true
}

// parseLine decodes one physical line for a binary-reader profile. keep=false
// with out=nil drops the line; a non-nil out is a verbatim copy.
func parseBinaryLine(line []byte) (rec map[string]raw, out []byte, keep bool) {
	body := bytes.TrimRight(line, "\n")
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil, false // json.loads fails on blank lines
	}
	if !utf8.Valid(line) {
		out, _ = verbatim(line)
		return nil, out, true
	}
	if utf8.RuneCount(line) > MaxLineChars {
		return nil, nil, false
	}
	rec, ok := object(body)
	if !ok {
		var any interface{}
		if unmarshal(body, &any) == nil {
			return nil, nil, false // valid JSON, not an object: skipped
		}
		out, _ = verbatim(line) // Go rejects it, Python might not (NaN...)
		return nil, out, true
	}
	return rec, nil, true
}

var (
	tagAssistant = []byte("assistant")
	tagEscape    = []byte(`\u`)
)

func ProjectTurns(line []byte) ([]byte, bool) {
	// type == "assistant" must be spelled out, possibly with \u escapes.
	if !bytes.Contains(line, tagAssistant) && !bytes.Contains(line, tagEscape) {
		return nil, false
	}
	rec, out, keep := parseBinaryLine(line)
	if rec == nil {
		return out, keep
	}
	if t, ok := str(rec["type"]); !ok || t != "assistant" {
		return nil, false
	}
	msg, ok := object(rec["message"])
	if !ok {
		return nil, false
	}
	if usage, ok := object(msg["usage"]); !ok || len(usage) == 0 {
		return nil, false // not a dict, or empty (falsy)
	}
	o := pick(rec, "type", "timestamp", "requestId")
	slim := pick(msg, "id", "model", "usage")
	if c, ok := msg["content"]; ok {
		if items, ok := toolUseItems(c, "type", "name"); ok {
			slim = append(slim, pyx.Kv{K: "content", V: items})
		} // non-list content is ignored by Python: omitting it is equivalent
	}
	return append(o, pyx.Kv{K: "message", V: slim.Encode()}).Encode(), true
}

var productTags = [][]byte{[]byte(`"tool_use"`), []byte(`"skill_listing"`),
	[]byte(`"deferred_tools_delta"`), []byte(`"mcp_instructions_delta"`)}

func hasProductTag(b []byte) bool {
	for _, t := range productTags {
		if bytes.Contains(b, t) {
			return true
		}
	}
	return false
}

func projectProduct(line []byte) ([]byte, bool) {
	if !hasProductTag(line) {
		return nil, false // Python skips the line before parsing it
	}
	if TextLineUnsafe(line) {
		return verbatim(line)
	}
	body := bytes.TrimRight(line, "\r\n")
	rec, ok := object(body)
	if !ok {
		var any interface{}
		if unmarshal(body, &any) == nil {
			return nil, false // not a dict: skipped
		}
		return verbatim(line) // parse error: Python marks the scan incomplete
	}
	o := pick(rec, "type", "timestamp", "attachment")
	if msg, ok := object(rec["message"]); ok {
		var slim pyx.Obj
		if c, ok := msg["content"]; ok {
			if items, ok := toolUseItems(c, "type", "name", "id"); ok {
				slim = append(slim, pyx.Kv{K: "content", V: items})
			}
		}
		o = append(o, pyx.Kv{K: "message", V: slim.Encode()})
	}
	// A non-dict message (or none) yields no content in Python either.
	b := o.Encode()
	if !hasProductTag(b) {
		return verbatim(line) // keep it visible to Python's tag filter
	}
	return b, true
}

func projectNudge(line []byte) ([]byte, bool) {
	if TextLineUnsafe(line) {
		return verbatim(line)
	}
	body := bytes.TrimRight(line, "\r\n")
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, false
	}
	rec, ok := object(body)
	if !ok {
		var any interface{}
		if unmarshal(body, &any) == nil {
			return nil, false
		}
		return verbatim(line)
	}
	o := pick(rec, "type", "subtype", "timestamp", "uuid", "isSidechain")
	if msg, ok := object(rec["message"]); ok {
		slim := pick(msg, "id", "model", "usage")
		if c, ok := msg["content"]; ok {
			// Only `isinstance(content, str) and content.strip() == "/clear"`
			// is read. Keep any string that mentions /clear verbatim, replace
			// other strings with "" (still a str, never "/clear").
			if s, ok := str(c); ok {
				if strings.Contains(s, "/clear") {
					slim = append(slim, pyx.Kv{K: "content", V: c})
				} else {
					slim = append(slim, pyx.Kv{K: "content", V: raw(`""`)})
				}
			}
		}
		o = append(o, pyx.Kv{K: "message", V: slim.Encode()})
	}
	return o.Encode(), true
}

var sessionBaseKeys = []string{"type", "timestamp", "version", "slug", "isSidechain"}

func ProjectSession(line []byte) ([]byte, bool) {
	rec, out, keep := parseBinaryLine(line)
	if rec == nil {
		return out, keep
	}
	typ, _ := str(rec["type"])
	var o pyx.Obj
	switch typ {
	case "user":
		o = pick(rec, append(append([]string(nil), sessionBaseKeys...), "isMeta", "isCompactSummary")...)
		m, present := rec["message"]
		if !present {
			break
		}
		msg, isObj := object(m)
		if !isObj {
			o = append(o, pyx.Kv{K: "message", V: m}) // a non-dict message is read as the content itself
			break
		}
		var slim pyx.Obj
		if c, ok := msg["content"]; ok {
			var blocks []raw
			if unmarshal(c, &blocks) == nil {
				kept := make([][]byte, 0, len(blocks))
				for _, b := range blocks {
					block, ok := object(b)
					if !ok {
						kept = append(kept, b) // strings and scalars as they are
						continue
					}
					if t, ok := str(block["type"]); ok && t == "text" {
						kept = append(kept, b)
					} else {
						kept = append(kept, pick(block, "type").Encode())
					}
				}
				slim = append(slim, pyx.Kv{K: "content", V: pyx.EncodeArr(kept)})
			} else {
				slim = append(slim, pyx.Kv{K: "content", V: c}) // strings (prompts) verbatim
			}
		}
		o = append(o, pyx.Kv{K: "message", V: slim.Encode()})
	case "assistant":
		o = pick(rec, append(append([]string(nil), sessionBaseKeys...), "requestId")...)
		msg, isObj := object(rec["message"])
		if !isObj {
			break // non-dict assistant messages are read as {}
		}
		slim := pick(msg, "id", "model", "usage")
		if c, ok := msg["content"]; ok {
			var blocks []raw
			if unmarshal(c, &blocks) == nil {
				kept := [][]byte{}
				for _, b := range blocks {
					block, ok := object(b)
					if !ok {
						continue
					}
					if t, ok := str(block["type"]); !ok || t != "tool_use" {
						continue
					}
					s := pick(block, "type", "name")
					if in, ok := object(block["input"]); ok {
						s = append(s, pyx.Kv{K: "input", V: pick(in, "skill", "subagent_type").Encode()})
					}
					kept = append(kept, s.Encode())
				}
				slim = append(slim, pyx.Kv{K: "content", V: pyx.EncodeArr(kept)})
			}
		}
		o = append(o, pyx.Kv{K: "message", V: slim.Encode()})
	default:
		o = pick(rec, sessionBaseKeys...)
	}
	return o.Encode(), true
}

// projectReaders holds the 4 MiB readers of projectReader: a cold collect or
// dashboard build projects over a thousand transcripts.
var projectReaders = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, 4<<20) }}

// projectReader is the p projection of the first size bytes of f.
func projectReader(p profile, f io.Reader, size int64) ([]byte, error) {
	// A projection is a few percent of its transcript (2.5 to 5.5% over the
	// bench transcripts, at most 21% for one over 1 MiB): reserve size/16 and
	// let the buffer grow past it.
	w := bytes.NewBuffer(make([]byte, 0, min(size/16+4096, 4<<20)))
	r := projectReaders.Get().(*bufio.Reader)
	r.Reset(io.LimitReader(f, size))
	defer func() {
		r.Reset(nil)
		projectReaders.Put(r)
	}()
	var acc []byte
	total := 0 // physical line length in bytes, newline included
	for {
		chunk, rerr := r.ReadSlice('\n')
		total += len(chunk)
		line := chunk // the whole line when it fits the reader's buffer
		if len(acc) > 0 || rerr == bufio.ErrBufferFull {
			if !p.binaryReader || total <= LineBytes {
				acc = append(acc, chunk...)
			}
			line = acc
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr != nil && rerr != io.EOF {
			return nil, rerr
		}
		if total > 0 && (!p.binaryReader || total <= LineBytes) {
			if out, keep := p.project(line); keep {
				w.Write(out)
				w.WriteByte('\n')
			}
		}
		acc, total = acc[:0], 0
		if rerr == io.EOF {
			break
		}
	}
	return w.Bytes(), nil
}

var _ = hasKey

package quality

import (
	"bytes"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// pt_quality_linememo.go: a per-process memo of the lenient decode of one
// transcript line.
//
// The checkpoint readers decode the same lines of one transcript again and
// again in one hook: the tail records (whose window doubles and is decoded
// whole each time), the user directions of the last 8 MiB, the first task
// message, a second and third compact_capture (Stop plans a dry capture and
// runs the live one), and the dominant model's pass over every assistant
// line. They all decode with a fresh SurMasker per line (lone surrogates as
// stand-ins), which makes the result a function of the line text alone, so
// the memo keys on the text. A trailing "\n" is not part of the key: JSON
// whitespace after the value changes neither the value nor whether it
// decodes. The strict decoder (pyx.Loads, the quality parse) and the lenient
// parse (one SurMasker for the whole file) are other functions and never
// read or fill it.
//
// Values are shared between callers: a caller must not change a decoded
// value, and copies (ptQCopyJSON) what it puts into its own result. Only the
// tail readers store (store=true); the whole-file readers (the dominant
// model, the status telemetry) only look up, so the memo holds the end of
// the transcript. It stops storing past ptQLineMemoBudget bytes (line text
// plus an estimate of the decoded value), and DisableParseMemo turns it off.

const ptQLineMemoBudget = 24 << 20

type ptQLineDecoded struct {
	v  any
	ok bool
}

var ptQLineMemo struct {
	mu   sync.Mutex
	m    map[string]ptQLineDecoded
	size int
}

// ptQLenientLoads is json.loads(s) with lone surrogates as stand-ins
// ((&pyx.SurMasker{}).Loads): ok=false for a line that is not JSON or that
// this port cannot judge.
func ptQLenientLoads(s string, store bool) (any, bool) {
	key := strings.TrimSuffix(s, "\n")
	if d, hit := ptQLineMemoGet(key); hit {
		return d.v, d.ok
	}
	return ptQLenientDecode(s, key, store)
}

// ptQLenientDecode decodes s (a memo miss) and stores it under key.
func ptQLenientDecode(s, key string, store bool) (any, bool) {
	v, err := (&pyx.SurMasker{}).Loads(s)
	d := ptQLineDecoded{v, err == nil}
	if !d.ok {
		d.v = nil
	}
	if store {
		ptQLineMemoPut(key, d)
	}
	return d.v, d.ok
}

// ptQLenientLoadsBytes is ptQLenientLoads(string(b), store), with no copy of
// b on a memo hit. b must be valid UTF-8 (string(b) is then the text Python
// decodes).
func ptQLenientLoadsBytes(b []byte, store bool) (any, bool) {
	if d, hit := ptQLineMemoGet(string(bytes.TrimSuffix(b, []byte{'\n'}))); hit {
		return d.v, d.ok
	}
	s := string(b)
	return ptQLenientDecode(s, strings.TrimSuffix(s, "\n"), store)
}

func ptQLineMemoGet(key string) (ptQLineDecoded, bool) {
	if ptQParseMemoOff.Load() {
		return ptQLineDecoded{}, false
	}
	ptQLineMemo.mu.Lock()
	d, hit := ptQLineMemo.m[key]
	ptQLineMemo.mu.Unlock()
	return d, hit
}

func ptQLineMemoPut(key string, d ptQLineDecoded) {
	if ptQParseMemoOff.Load() {
		return
	}
	ptQLineMemo.mu.Lock()
	defer ptQLineMemo.mu.Unlock()
	// The decoded value holds about as much text again as the line (keys and
	// strings copied out): charge both, so the budget bounds the whole memo.
	cost := 2 * len(key)
	if ptQLineMemo.size+cost > ptQLineMemoBudget {
		return
	}
	if ptQLineMemo.m == nil {
		ptQLineMemo.m = map[string]ptQLineDecoded{}
	}
	if _, dup := ptQLineMemo.m[key]; !dup {
		ptQLineMemo.m[key] = d
		ptQLineMemo.size += cost
	}
}

// ptQLineMemoReset drops every entry.
func ptQLineMemoReset() {
	ptQLineMemo.mu.Lock()
	ptQLineMemo.m, ptQLineMemo.size = nil, 0
	ptQLineMemo.mu.Unlock()
}

package main

import (
	"reflect"
	"strings"
	"testing"
)

// The fast path of pyJSONLoads must give exactly what the exact parser gives, or
// step aside. pyJSONLoads also reads the redaction config, so a silent difference
// could change what gets hidden.
func TestPyJSONLoadsFastMatchesExact(t *testing.T) {
	cases := []string{
		`{"a":1,"b":[true,false,null],"c":"x"}`,
		`{"a":1,"a":2,"b":3}`,
		`  {"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"mcp__x__y"}]}}` + "\n",
		`{"s":"café \"q\" \\ \/ \n\t"}`,
		`{"n":-0.5e+10,"i":12345678901234567890123,"z":0}`,
		`[]`, `{}`, `"str"`, `123`, `null`,
		`{"emoji":"😀 ñ"}`,
		`{"kA":"v"}`,
		// Left to the exact parser (fast must step aside).
		`{"a":NaN}`, `{"a":Infinity}`, `{"a":-Infinity}`,
		`{"a":01}`, `{"a":1.}`, `{"a":.5}`, `{"a":1e}`,
		`{"a":"😀"}`, `{"a":"\ud83d"}`,
		`{"a":"tab	inside"}`, `{"a":"\x"}`,
		`{"a":1,}`, `[1,]`, `{"a":1} x`, ``, "\xef\xbb\xbf{}",
		"{\"a\":\"\xff\"}",
		`{"big":` + strings.Repeat("9", 4301) + `}`,
		strings.Repeat("[", 201) + strings.Repeat("]", 201),
	}
	for _, s := range cases {
		want, werr := pyJSONLoadsExact(s)
		got, ok := pyJSONLoadsFast(s)
		if !ok {
			continue // the exact parser decides
		}
		if werr != nil {
			t.Errorf("%q: fast path accepted text the exact parser rejects (%v)", s, werr)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: fast %#v, exact %#v", s, got, want)
		}
	}
	// The common transcript shapes must actually take the fast path.
	for _, s := range cases[:12] {
		if _, ok := pyJSONLoadsFast(s); !ok {
			t.Errorf("%q: plain JSON did not take the fast path", s)
		}
	}
}

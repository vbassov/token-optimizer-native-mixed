package pyx

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// The fast path of Loads must give exactly what the exact parser gives, or
// step aside. Loads also reads the redaction config, so a silent difference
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
		want, werr := jsonLoadsExact(s)
		got, ok := jsonLoadsFast(s)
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
		if _, ok := jsonLoadsFast(s); !ok {
			t.Errorf("%q: plain JSON did not take the fast path", s)
		}
	}
}

// jsonFastSafeRef is JSONFastSafe byte by byte, as first written.
func jsonFastSafeRef(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	in := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !in {
			switch {
			case c == '"':
				in = true
			case c < 0x20 && c != ' ' && c != '\t' && c != '\n' && c != '\r':
				return false
			}
			continue
		}
		switch {
		case c == '"':
			in = false
		case c < 0x20:
			return false
		case c == '\\':
			if i+1 >= len(s) {
				return false
			}
			switch s[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				u, ok := SurHex4(s, i+2)
				if !ok || (u >= 0xD800 && u <= 0xDFFF) {
					return false
				}
				i += 5
			default:
				return false
			}
		}
	}
	return true
}

// The run-skipping JSONFastSafe answers as the byte-by-byte scan.
func TestJSONFastSafeMatchesRef(t *testing.T) {
	alphabet := []string{`"`, `\`, "u", "d", "8", "0", "0", "6", "a", "n", " ", "\n", "\t", "\x01", "{", ":", "ñ", "\xff", "x", "/"}
	r := rand.New(rand.NewPCG(1, 2))
	for range 200000 {
		var b strings.Builder
		for range r.IntN(24) {
			b.WriteString(alphabet[r.IntN(len(alphabet))])
		}
		s := b.String()
		if got, want := JSONFastSafe(s), jsonFastSafeRef(s); got != want {
			t.Fatalf("%q: %v, byte scan %v", s, got, want)
		}
	}
}

// JSONFastStrAt answers what Loads holds at a key path, or steps aside.
func TestJSONFastStrAtMatchesLoads(t *testing.T) {
	const bs = `\`
	deep := strings.Repeat(`{"a":`, 200) + `1` + strings.Repeat(`}`, 200)
	cases := []string{
		`{"message":{"model":"claude-opus-4"}}`,
		`{"message":{"model":"claude-opus-4"},"message":{"model":"claude-haiku-4"}}`,
		`{"message":{"model":"a","model":"b"}}`,
		`{"message":{"model":""}}`, `{"message":{"model":5}}`, `{"message":{"model":null}}`,
		`{"message":{"model":["x"]}}`, `{"message":"str"}`, `{"message":[{"model":"x"}]}`,
		`{"other":1}`, `[{"message":{"model":"x"}}]`, `"message"`, `{}`,
		`{"message":{"mod` + bs + `u0065l":"esc` + bs + `u0061ped"}}`,
		`{"message":{"model":"x","n":1.5e3,"z":-0,"big":123456789012345678901234567890}}`,
		// Loads reads these another way, or fails: no answer.
		`{"message":{"model":"x","n":NaN}}`, `{"message":{"model":"x","n":01}}`,
		`{"message":{"model":"x","s":"` + bs + `ud83d"}}`, `{"message":{"model":"x"}`,
		`{"message":{"model":"x","big":` + strings.Repeat("9", 4301) + `}}`,
		`{"message":{"model":"x"},"d":` + deep + `}`, ``, `{"message":{"model":"tab	x"}}`,
	}
	for _, s := range cases {
		str, found, decided := JSONFastStrAt(s, "message", "model")
		v, err := Loads(s)
		if !decided {
			continue
		}
		if err != nil {
			t.Errorf("%q: answered for text Loads rejects (%v)", s, err)
			continue
		}
		var at any = v
		ok := true
		for _, k := range []string{"message", "model"} {
			d, isDict := at.(Dict)
			if !isDict {
				ok = false
				break
			}
			if at, ok = DictGet(d, k); !ok {
				break
			}
		}
		want, isStr := at.(string)
		if found != (ok && isStr) || (found && str != want) {
			t.Errorf("%q: got %q found=%v, Loads holds %#v", s, str, found, at)
		}
	}
	// Plain transcript lines take the fast answer.
	for _, s := range cases[:15] {
		if _, _, decided := JSONFastStrAt(s, "message", "model"); !decided {
			t.Errorf("%q: plain JSON not answered", s)
		}
	}
}

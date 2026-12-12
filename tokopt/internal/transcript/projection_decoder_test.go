package transcript

// The projections decode with goccy/go-json (unmarshal); encoding/json is the
// reference. Both must give byte-identical projections.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

var decoderProfiles = []string{"turns", "product", "nudge", "session", "detect"}

// projectWith projects data with the profile pn, decoding with un.
func projectWith(t *testing.T, un func([]byte, any) error, pn string, data []byte) []byte {
	t.Helper()
	saved := unmarshal
	unmarshal = un
	defer func() { unmarshal = saved }()
	out, err := projectReader(Profiles[pn], bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("%s: %v", pn, err)
	}
	return out
}

// Lines where decoders commonly disagree: trailing data, bad numbers and
// escapes, control characters, lone surrogates, whitespace, nesting.
var decoderEdgeValues = []string{
	`1`, `"tool_use"`, `"assistant"`, `"/clear"`, `null`, `true`, `[]`, `{}`, `1e999`, `-0`, `01`, `1.`, `-`, `1e`, `+1`, `.5`,
	`0x10`, `tru`, `nul`, `NaN`, `Infinity`, `"\x"`, "\"tab\there\"", "\"c\x01\"", `"\u12"`, `"\u12zz"`, `"\ud800"`,
	`"x\udc00\ud800y"`, `"😀"`, `"a\u0000b"`, `"\/"`, `[1,]`, `[,1]`, `[1 2]`, `[01]`, `["\q"]`, `{"b":1,}`,
	`{,}`, `{"b"}`, `{"b":}`, `{"b"::1}`, `[ 1 , "a" ]`, `{ "b" : [ 1 ] }`, `[[[[]]]]`, `{"b":{"c":[nul]}}`,
}

func decoderEdgeLines() []string {
	var lines []string
	for _, v := range decoderEdgeValues {
		lines = append(lines,
			v,
			`{"type":"assistant","message":{"usage":{"input_tokens":1},"content":[{"type":"tool_use","name":"Bash","input":`+v+`}]}}`,
			`{"type":"assistant","message":{"id":"m","usage":`+v+`,"content":`+v+`}}`,
			`{"type":"user","message":{"content":[{"type":"text","text":`+v+`},`+v+`]}}`,
			`{"type":"user","message":{"content":`+v+`}}`,
			`{"type":`+v+`,"message":{"content":[{"type":"tool_use","name":"x","id":`+v+`}]}}`,
			`{"type":"tool_result","content":`+v+`,"is_error":`+v+`}`,
			`{"type":"user","message":`+v+`}`,
			`{"type":"attachment","attachment":{"type":"skill_listing","x":`+v+`}}`,
			`{"type":"assistant","message":{"usage":{"a":1},"content":[{"type":"tool_use"} {"type":"x"}]}}`+v,
			`{"type":"user","message":{"content":"/clear"}}`+v,
			`{ "type" : "assistant" , "message" : { "usage" : { "a" : 1 } , "content" : [ { "type" : "tool_use" , "name" : `+v+` } ] } }`,
		)
	}
	deep := strings.Repeat(`[`, 10001) + strings.Repeat(`]`, 10001)
	lines = append(lines, `{"type":"assistant","message":{"usage":{"a":1},"content":`+deep+`}}`,
		`{"type":"user","message":{"content":`+deep+`}}`)
	return lines
}

func TestProjectionDecoderEdgeCases(t *testing.T) {
	data := []byte(strings.Join(decoderEdgeLines(), "\n") + "\n")
	for _, pn := range decoderProfiles {
		want := projectWith(t, json.Unmarshal, pn, data)
		got := projectWith(t, unmarshal, pn, data)
		if !bytes.Equal(got, want) {
			wl, gl := strings.Split(string(want), "\n"), strings.Split(string(got), "\n")
			for i := range min(len(wl), len(gl)) {
				if wl[i] != gl[i] {
					t.Fatalf("%s: line %d differs\n std: %.300s\n new: %.300s", pn, i, wl[i], gl[i])
				}
			}
			t.Fatalf("%s: %d lines, std %d", pn, len(gl), len(wl))
		}
	}
}

// TestProjectionDecoderRealTranscripts compares every profile over real
// transcripts (EXP_TRANSCRIPTS: a folder of .jsonl files; EXP_MAX_BYTES caps
// the bytes read). Skipped by default: it takes minutes.
func TestProjectionDecoderRealTranscripts(t *testing.T) {
	root := os.Getenv("EXP_TRANSCRIPTS")
	if root == "" {
		t.Skip("EXP_TRANSCRIPTS not set")
	}
	var maxBytes int64 = 1 << 62
	if s := os.Getenv("EXP_MAX_BYTES"); s != "" {
		var n int64
		for _, c := range s {
			n = n*10 + int64(c-'0')
		}
		maxBytes = n
	}
	var files []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".jsonl" {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	spent := map[string]time.Duration{}
	diffs := map[string]int{}
	var total, lines int64
	nfiles := 0
	for fi, f := range files {
		if total >= maxBytes {
			break
		}
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		nfiles++
		total += int64(len(data))
		lines += int64(bytes.Count(data, []byte{'\n'}))
		for _, pn := range decoderProfiles {
			// alternate the order so neither decoder always runs on a cold cache
			order := []string{"std", "new"}
			if fi%2 == 1 {
				order = []string{"new", "std"}
			}
			outs := map[string][]byte{}
			for _, v := range order {
				un := unmarshal
				if v == "std" {
					un = json.Unmarshal
				}
				t0 := time.Now()
				outs[v] = projectWith(t, un, pn, data)
				spent[v+"/"+pn] += time.Since(t0)
				spent[v] += time.Since(t0)
			}
			if !bytes.Equal(outs["std"], outs["new"]) {
				diffs[pn]++
				if diffs[pn] <= 3 {
					t.Errorf("%s differs on %s", pn, f)
				}
			}
		}
	}
	t.Logf("files=%d lines=%d bytes=%d diffs=%v", nfiles, lines, total, diffs)
	for _, v := range []string{"std", "new"} {
		line := v + ": total=" + spent[v].Round(time.Millisecond).String()
		for _, pn := range decoderProfiles {
			line += " " + pn + "=" + spent[v+"/"+pn].Round(time.Millisecond).String()
		}
		t.Log(line)
	}
}

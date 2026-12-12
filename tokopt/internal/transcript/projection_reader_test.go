package transcript

import (
	"bytes"
	"testing"
)

// projectReader projects every physical line as one slice, whether it fits
// the pooled reader's buffer or spans several reads, and skips a
// binary-reader line over LineBytes.
func TestProjectReaderLinesAcrossReads(t *testing.T) {
	var in []byte
	for _, l := range [][]byte{
		[]byte(`{"type":"user","message":{"content":"a"}}`),
		append(append([]byte(`{"type":"user","message":{"content":"`), bytes.Repeat([]byte("x"), 5<<20)...), `"}}`...),
		append(append([]byte(`{"type":"assistant","x":"`), bytes.Repeat([]byte("y"), LineBytes)...), `"}`...),
		[]byte(`{"type":"assistant","message":{"model":"m","usage":{"input_tokens":1}}}`),
	} {
		in = append(append(in, l...), '\n')
	}
	in = append(in, `{"type":"user","timestamp":"t"}`...) // no final newline
	for name, p := range Profiles {
		var want []byte
		for rest := in; len(rest) > 0; {
			line := rest
			if i := bytes.IndexByte(rest, '\n'); i >= 0 {
				line, rest = rest[:i+1], rest[i+1:]
			} else {
				rest = nil
			}
			if p.binaryReader && len(line) > LineBytes {
				continue
			}
			if out, keep := p.project(line); keep {
				want = append(append(want, out...), '\n')
			}
		}
		for range 2 { // the second run takes the reader back from the pool
			got, err := projectReader(p, bytes.NewReader(in), int64(len(in)))
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%s: %d bytes, want %d (%v)", name, len(got), len(want), err)
			}
		}
	}
}

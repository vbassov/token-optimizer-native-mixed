package platform

// A host that keeps stdin open after its message: a complete JSON object is
// used without waiting for the end of the stream, a cut-off one never is.

import (
	"os"
	"strings"
	"testing"
	"time"
)

// openStdinRead sends parts with a pause between them, keeps the pipe open and
// reads it.
func openStdinRead(t *testing.T, capBytes int, parts ...string) (*HookInput, time.Duration) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i, p := range parts {
			if i > 0 {
				time.Sleep(40 * time.Millisecond)
			}
			_, _ = w.WriteString(p)
		}
	}()
	start := time.Now()
	in := ReadHookInput(r, capBytes, time.Second, 5*time.Second)
	took := time.Since(start)
	<-done
	_ = w.Close() // ends the read left waiting
	return in, took
}

func TestReadHookInputUsesACompleteMessageOnAnOpenPipe(t *testing.T) {
	big := `{"a":"` + strings.Repeat("x}", 100_000) + `"}`
	for name, parts := range map[string][]string{
		"one write":     {`{"session_id":"s","tool_input":{"a":"}"}}` + "\n"},
		"split":         {`{"session_id":"s","tool_input":{"a":1}`, `,"b":2}`},
		"many buffers":  {big},
		"empty object":  {`{}`},
		"late newlines": {`{"a":1}`, "\r\n"},
	} {
		in, took := openStdinRead(t, 1<<20, parts...)
		whole := strings.Join(parts, "")
		if !in.Eof || strings.TrimSpace(string(in.Buf)) != strings.TrimSpace(whole) {
			t.Errorf("%s: complete=%v with %d of %d bytes", name, in.Eof, len(in.Buf), len(whole))
		}
		if took > 700*time.Millisecond {
			t.Errorf("%s: took %v, the whole silence", name, took)
		}
	}
}

func TestReadHookInputNeverTakesACutMessageAsComplete(t *testing.T) {
	for name, text := range map[string]string{
		"cut after an inner brace": `{"tool_input":{"a":1}`,
		"cut inside a string":      `{"tool_input":"a}`,
		"malformed":                `{"a":1}}`,
		"not an object":            `[1]`,
		"nothing":                  ``,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // each waits for the whole silence
			in, took := openStdinRead(t, 1<<20, text)
			if in.Eof {
				t.Error("taken as complete")
			}
			if took < 900*time.Millisecond {
				t.Errorf("gave up after %v, before the silence was over", took)
			}
		})
	}
	if in, _ := openStdinRead(t, 10, `{"a":"0123456789"}`); in.Eof {
		t.Error("a message over the size limit was taken as complete")
	}
}

package platform

// hookio.go: a hook process's I/O: reading the payload on stdin (with the
// silence and total caps), parsing it, Python-style text stdout (CRLF), the
// runner deadline, the rehearsal trace and the panic guard of one attempt.

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptTextWriter mirrors Python's text-mode stdout on Windows, which writes
// every "\n" as "\r\n".
type ptTextWriter struct{ w io.Writer }

func (t ptTextWriter) Write(b []byte) (int, error) {
	if _, err := t.w.Write(bytes.ReplaceAll(b, []byte("\n"), []byte("\r\n"))); err != nil {
		return 0, err
	}
	return len(b), nil
}

func TextStdout(w io.Writer) io.Writer { return ptTextWriter{w} }

// HookTrace is a test hook (tokopt/rehearsal.ps1): it records
// which path was taken.
func HookTrace(kind string) {
	if trace := os.Getenv("TOKOPT_HOOK_TRACE"); trace != "" {
		_ = os.WriteFile(trace, []byte(kind+"\n"), 0o600)
	}
}

// hook_io._STDIN_TIMEOUT and _STDIN_TOTAL_CAP: no EOF by then, skip.
const HookStdinSilence = 500 * time.Millisecond

const HookStdinTotal = 5 * time.Second

// hookStdinQuiet is the pause after which a stream that did not end is checked
// for a complete message, so a host that keeps stdin open costs this and not
// the whole silence.
const hookStdinQuiet = 5 * time.Millisecond

// HookInput is what was read of stdin.
type HookInput struct {
	Buf []byte
	Eof bool // Buf is the whole message: the stream ended, or one complete JSON object arrived
}

// wholeJSONObject says whether b is one complete JSON object. A cut-off
// message never is: its braces are not closed.
func wholeJSONObject(b []byte) bool {
	t := bytes.Trim(b, " \t\r\n")
	return len(t) > 1 && t[0] == '{' && t[len(t)-1] == '}' && json.Valid(t)
}

// ReadHookInput reads f until EOF, a complete JSON object followed by a short
// pause, more than capBytes, silence or total.
func ReadHookInput(f *os.File, capBytes int, silence, total time.Duration) *HookInput {
	ch := make(chan []byte, 8)
	var readErr error
	go func() {
		defer close(ch)
		for {
			b := make([]byte, 64<<10)
			n, err := f.Read(b)
			if n > 0 {
				ch <- b[:n]
			}
			if err != nil {
				readErr = err
				return
			}
		}
	}()
	in := &HookInput{}
	deadline := time.Now().Add(total)
	timer := time.NewTimer(silence)
	defer timer.Stop()
	var quietEnd time.Time // when the silence after the last bytes is over
	checked := true        // the bytes read so far were checked for a whole object
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				in.Eof = StdinEOF(readErr) // read after close: no race
				return in
			}
			in.Buf = append(in.Buf, c...)
			wait := time.Until(deadline)
			if len(in.Buf) > capBytes || wait <= 0 {
				return in
			}
			wait = min(wait, silence)
			quietEnd, checked = time.Now().Add(wait), false
			timer.Reset(min(wait, hookStdinQuiet)) // Go 1.23+ timers: no stale tick
		case <-timer.C:
			if checked {
				return in
			}
			if in.Eof = wholeJSONObject(in.Buf); in.Eof {
				return in
			}
			checked = true
			timer.Reset(max(0, time.Until(quietEnd)))
		}
	}
}

// RgSafe runs one attempt; a panic (a shape this port did not expect) skips
// the call instead of failing the hook.
func RgSafe(attempt func() bool) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			HandOff("panic")
			ok = false
		}
	}()
	return attempt()
}

// RgNativeStdin reads the hook's stdin like hook_io.read_stdin_hook_input for
// a payload of at most capBytes. in == nil when this process has no stdin.
func RgNativeStdin(capBytes int) *HookInput {
	stdin := HookStdin()
	if stdin == nil {
		return nil
	}
	return ReadHookInput(stdin, capBytes, HookStdinSilence, HookStdinTotal)
}

// ParseHookPayload is hook_io.read_stdin_hook_input's parse, for payloads
// this port reads exactly as json.loads would: ok=false otherwise (and for a
// non-object, where Python warns on stderr).
func ParseHookPayload(data []byte) (map[string]json.RawMessage, bool) {
	if len(data) == 0 {
		return map[string]json.RawMessage{}, true // `if not data: return {}`
	}
	if !utf8.Valid(data) {
		return nil, false
	}
	if t := bytes.TrimLeft(data, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// ParsePayload decodes a hook payload read to EOF (hook_io semantics:
// empty -> {}, non-object -> {} with a stderr line, which this port leaves to
// Python).
func ParsePayload(data []byte) (map[string]any, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, len(data) == 0
	}
	if _, ok := ParseHookPayload(data); !ok {
		return nil, false
	}
	if !pyx.SurrogatesPaired(data) || pyx.Depth(data) > pyx.MaxDepth {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

// ParsePayloadFrom is ParsePayload(data) for a payload ParseHookPayload has
// already accepted as members (nil: not parsed yet, ParsePayload runs). It
// decodes each member's bytes instead of the whole document again, so a large
// payload is scanned once more instead of twice; the result is the same map
// (the last of duplicate keys wins either way).
func ParsePayloadFrom(data []byte, members map[string]json.RawMessage) (map[string]any, bool) {
	if members == nil || len(bytes.TrimSpace(data)) == 0 {
		return ParsePayload(data)
	}
	if !pyx.SurrogatesPaired(data) || pyx.Depth(data) > pyx.MaxDepth {
		return nil, false
	}
	m := make(map[string]any, len(members))
	for k, raw := range members {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) != nil {
			return ParsePayload(data) // not expected: the members were valid JSON
		}
		m[k] = v
	}
	return m, true
}

// Deadline is the runner's HookDeadline: at expiry the process writes the
// notice, gives the late answer (startPtAnswerDeadline) and exits 0.
type Deadline struct {
	Start time.Time
	Total float64
	Timer *time.Timer
}

func (d *Deadline) Remaining() float64 {
	return min(d.Total, max(0, d.Total-time.Since(d.Start).Seconds()))
}

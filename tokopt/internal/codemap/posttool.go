package codemap

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// hook_io._STDIN_TIMEOUT and _STDIN_TOTAL_CAP: no EOF by then, skip.
const HookStdinSilence = 500 * time.Millisecond

const HookStdinTotal = 5 * time.Second

// HookInput is what was read of stdin.
type HookInput struct {
	Buf []byte
	Eof bool // buf is the whole stream
}

// ReadHookInput reads f until EOF, more than capBytes, silence or total.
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
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				in.Eof = platform.StdinEOF(readErr) // read after close: no race
				return in
			}
			in.Buf = append(in.Buf, c...)
			wait := time.Until(deadline)
			if len(in.Buf) > capBytes || wait <= 0 {
				return in
			}
			timer.Reset(min(wait, silence)) // Go 1.23+ timers: no stale tick
		case <-timer.C:
			return in
		}
	}
}

package checkpoint

// pt_answer.go: one answer per hook process, on time or at the deadline, never
// both (upstream hook_late_output.OneAnswer, 905526eb), for the runners that
// buffer what their handlers print: PostToolUse (pt_run.go), SessionStart
// (ss_run.go) and UserPromptSubmit (ups_run.go).
//
// A runner prints its handlers' answer once, at the end. When a later handler
// eats the shared deadline, the deadline ends the process; before it does, it
// prints what the finished handlers said, so a compressed result, an MCP
// replacement or a restored checkpoint already worked out still reaches Claude
// Code.
//
// A saving is booked only for an answer that reached Claude Code: a handler's
// bookings (ptBook) are held while it runs. A handler that said nothing has
// them written as soon as it returns; one that said something has them written
// after the answer carrying its words was written in full. A handler the
// deadline cuts off books nothing, and a late answer that cannot be written in
// time books nothing.
//
// Bounds: the late answer waits at most ptLateWait for an on-time write in
// progress, and all its work ends within ptLateBudget, so a hook still exits
// well inside its hooks.json timeout (the runners' deadlines keep 2 s or more
// under it).

import (
	"io"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const (
	ptLateWait   = 500 * time.Millisecond
	PtLateBudget = 750 * time.Millisecond
)

// PtHeld is the answer the running handler's bookings wait for (nil: book at
// once). Hook runners are single-threaded; only the main goroutine touches it.
var PtHeld *settings.PtAnswer

// PtBook writes a booking now, or holds it for the running handler's answer.
func PtBook(f func()) {
	if a := PtHeld; a != nil {
		a.Pending = append(a.Pending, f)
		return
	}
	f()
}

func Unlock(a *settings.PtAnswer) { <-a.Sem }

func tryLock(a *settings.PtAnswer, wait time.Duration) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case a.Sem <- struct{}{}:
		return true
	case <-t.C:
		return false
	}
}

// Late is the deadline's answer, run on the timer goroutine just before the
// process exits: what the finished handlers said, written once, then their
// bookings, all within PtLateBudget.
func Late(a *settings.PtAnswer, w io.Writer) {
	end := time.Now().Add(PtLateBudget)
	if !tryLock(a, ptLateWait) {
		return // an on-time write is still in progress: it owns the answer
	}
	defer Unlock(a)
	if a.Done {
		return
	}
	a.Done = true
	text := a.Render(a.Parts)
	if text != "" && !PtWithin(time.Until(end), func() bool {
		_, err := io.WriteString(w, text)
		return err == nil
	}) {
		return // not written in time, or not at all: nothing is booked for it
	}
	// These bookings run on their own goroutine while the main goroutine may
	// still be inside the handler that overran. Shared state checked: a.parts
	// and a.after are only touched under the lock held here, a.pending and
	// PtHeld only by the main goroutine; the bookings themselves open their own
	// SQLite connections and reach process state only through sync guards
	// (redaction's sync.Once and rdCustomMemo mutex, sqlWALVolumes sync.Map).
	// A panic here is off every recover of the runner, so each booking
	// recovers its own: the hook still exits 0.
	after := a.After
	PtWithin(time.Until(end), func() bool {
		for _, f := range after {
			ptBookSafely(f)
		}
		return true
	})
}

// ptBookSafely runs one booking off the main goroutine; a panic drops it.
func ptBookSafely(f func()) {
	defer func() { _ = recover() }()
	f()
}

// PtWithin runs f on its own goroutine and waits at most d for it: false when
// f did not finish in time or returned false.
func PtWithin(d time.Duration, f func() bool) bool {
	if d <= 0 {
		return false
	}
	res := make(chan bool, 1)
	go func() {
		// A panic here would exit 2 (a blocking answer to an exec-form hook): false.
		defer func() {
			if recover() != nil {
				res <- false
			}
		}()
		res <- f()
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case ok := <-res:
		return ok
	case <-t.C:
		return false
	}
}

package posttool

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
// bookings (checkpoint.PtBook) are held while it runs. A handler that said nothing has
// them written as soon as it returns; one that said something has them written
// after the answer carrying its words was written in full. A handler the
// deadline cuts off books nothing, and a late answer that cannot be written in
// time books nothing.
//
// Bounds: the late answer waits at most ptLateWait for an on-time write in
// progress, and all its work ends within checkpoint.PtLateBudget, so a hook still exits
// well inside its hooks.json timeout (the runners' deadlines keep 2 s or more
// under it).

import (
	"io"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

func NewPtAnswer(render func([]string) string) *settings.PtAnswer {
	return &settings.PtAnswer{Sem: make(chan struct{}, 1), Render: render}
}

func lock(a *settings.PtAnswer) { a.Sem <- struct{}{} }

// Start begins one handler: its bookings are held from here.
func Start(a *settings.PtAnswer) {
	a.Pending = nil
	checkpoint.PtHeld = a
}

// Mark and drop let a runner discard the bookings of a step whose output it
// threw away (SessionStart's isolate).
func Mark(a *settings.PtAnswer) int { return len(a.Pending) }

func Drop(a *settings.PtAnswer, mark int) {
	if mark < len(a.Pending) {
		a.Pending = a.Pending[:mark]
	}
}

// finish ends the running handler with what it said ("" = nothing). Its
// bookings are written now when it said nothing, or wait for the answer that
// carries its words.
func PtAnswerFinish(a *settings.PtAnswer, out string) {
	held := a.Pending
	a.Pending, checkpoint.PtHeld = nil, nil
	if out == "" {
		for _, f := range held {
			f()
		}
		return
	}
	lock(a)
	a.Parts = append(a.Parts, out)
	a.After = append(a.After, held...)
	checkpoint.Unlock(a)
}

// Deliver is the on-time answer: written once (unless the deadline already
// did), then its bookings, when the write succeeded.
func Deliver(a *settings.PtAnswer, w io.Writer) {
	lock(a)
	if a.Done {
		checkpoint.Unlock(a)
		return
	}
	a.Done = true
	text := a.Render(a.Parts)
	var err error
	if text != "" {
		_, err = io.WriteString(w, text)
	}
	after := a.After
	a.After = nil
	checkpoint.Unlock(a)
	if err != nil {
		return // the answer did not reach the host: nothing is booked for it
	}
	for _, f := range after {
		f()
	}
}

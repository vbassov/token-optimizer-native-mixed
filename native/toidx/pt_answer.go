package main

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
)

const (
	ptLateWait   = 500 * time.Millisecond
	ptLateBudget = 750 * time.Millisecond
)

// ptAnswer is the buffered answer of one runner.
type ptAnswer struct {
	sem     chan struct{}         // held while the answer is written (a lock the deadline can wait on with a timeout)
	done    bool                  // the answer was written, or given up on
	parts   []string              // what the finished handlers said, in dispatch order
	render  func([]string) string // the stdout text of parts ("" = nothing to print)
	after   []func()              // bookings that wait for parts to be written
	pending []func()              // bookings of the running handler (main goroutine only)
}

// ptHeld is the answer the running handler's bookings wait for (nil: book at
// once). Hook runners are single-threaded; only the main goroutine touches it.
var ptHeld *ptAnswer

func newPtAnswer(render func([]string) string) *ptAnswer {
	return &ptAnswer{sem: make(chan struct{}, 1), render: render}
}

// ptBook writes a booking now, or holds it for the running handler's answer.
func ptBook(f func()) {
	if a := ptHeld; a != nil {
		a.pending = append(a.pending, f)
		return
	}
	f()
}

func (a *ptAnswer) lock()   { a.sem <- struct{}{} }
func (a *ptAnswer) unlock() { <-a.sem }

func (a *ptAnswer) tryLock(wait time.Duration) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case a.sem <- struct{}{}:
		return true
	case <-t.C:
		return false
	}
}

// start begins one handler: its bookings are held from here.
func (a *ptAnswer) start() {
	a.pending = nil
	ptHeld = a
}

// mark and drop let a runner discard the bookings of a step whose output it
// threw away (SessionStart's isolate).
func (a *ptAnswer) mark() int { return len(a.pending) }

func (a *ptAnswer) drop(mark int) {
	if mark < len(a.pending) {
		a.pending = a.pending[:mark]
	}
}

// finish ends the running handler with what it said ("" = nothing). Its
// bookings are written now when it said nothing, or wait for the answer that
// carries its words.
func (a *ptAnswer) finish(out string) {
	held := a.pending
	a.pending, ptHeld = nil, nil
	if out == "" {
		for _, f := range held {
			f()
		}
		return
	}
	a.lock()
	a.parts = append(a.parts, out)
	a.after = append(a.after, held...)
	a.unlock()
}

// deliver is the on-time answer: written once (unless the deadline already
// did), then its bookings, when the write succeeded.
func (a *ptAnswer) deliver(w io.Writer) {
	a.lock()
	if a.done {
		a.unlock()
		return
	}
	a.done = true
	text := a.render(a.parts)
	var err error
	if text != "" {
		_, err = io.WriteString(w, text)
	}
	after := a.after
	a.after = nil
	a.unlock()
	if err != nil {
		return // the answer did not reach the host: nothing is booked for it
	}
	for _, f := range after {
		f()
	}
}

// late is the deadline's answer, run on the timer goroutine just before the
// process exits: what the finished handlers said, written once, then their
// bookings, all within ptLateBudget.
func (a *ptAnswer) late(w io.Writer) {
	end := time.Now().Add(ptLateBudget)
	if !a.tryLock(ptLateWait) {
		return // an on-time write is still in progress: it owns the answer
	}
	defer a.unlock()
	if a.done {
		return
	}
	a.done = true
	text := a.render(a.parts)
	if text != "" && !ptWithin(time.Until(end), func() bool {
		_, err := io.WriteString(w, text)
		return err == nil
	}) {
		return // not written in time, or not at all: nothing is booked for it
	}
	// These bookings run on their own goroutine while the main goroutine may
	// still be inside the handler that overran. Shared state checked: a.parts
	// and a.after are only touched under the lock held here, a.pending and
	// ptHeld only by the main goroutine; the bookings themselves open their own
	// SQLite connections and reach process state only through sync guards
	// (redaction's sync.Once and rdCustomMemo mutex, sqlWALVolumes sync.Map).
	// A panic here is off every recover of the runner, so each booking
	// recovers its own: the hook still exits 0.
	after := a.after
	ptWithin(time.Until(end), func() bool {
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

// ptWithin runs f on its own goroutine and waits at most d for it: false when
// f did not finish in time or returned false.
func ptWithin(d time.Duration, f func() bool) bool {
	if d <= 0 {
		return false
	}
	res := make(chan bool, 1)
	go func() { res <- f() }()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case ok := <-res:
		return ok
	case <-t.C:
		return false
	}
}

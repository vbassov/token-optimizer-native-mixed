package posttool

// One answer per hook process (pt_answer.go, upstream 905526eb): what finished
// handlers said reaches the host when a later handler eats the deadline, it is
// printed once, and a saving is booked only for an answer that was written.

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func paJoin(parts []string) string { return strings.Join(parts, "|") }

// paLedger records bookings; safe across the deadline's goroutine.
type paLedger struct {
	mu   sync.Mutex
	rows []string
}

func (l *paLedger) book(row string) func() {
	return func() { l.mu.Lock(); l.rows = append(l.rows, row); l.mu.Unlock() }
}

func (l *paLedger) got() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.rows, ",")
}

// paHandler runs one handler: it books, then says out.
func paHandler(a *settings.PtAnswer, l *paLedger, row, out string) {
	Start(a)
	checkpoint.PtBook(l.book(row))
	PtAnswerFinish(a, out)
}

func TestAnswerOnTimeBooksAfterTheWrite(t *testing.T) {
	defer func() { checkpoint.PtHeld = nil }()
	l := &paLedger{}
	a := NewPtAnswer(paJoin)
	paHandler(a, l, "compress", "A")
	if l.got() != "" {
		t.Fatalf("booked %q before the answer was written", l.got())
	}
	paHandler(a, l, "quiet", "")
	if l.got() != "quiet" {
		t.Fatalf("a handler that said nothing books at once; got %q", l.got())
	}
	var out strings.Builder
	Deliver(a, &out)
	if out.String() != "A" || l.got() != "quiet,compress" {
		t.Errorf("answer %q, bookings %q", out.String(), l.got())
	}
	checkpoint.Late(a, &out) // the deadline after the answer: silent
	Deliver(a, &out)
	if out.String() != "A" {
		t.Errorf("answer printed twice: %q", out.String())
	}
}

func TestAnswerAtTheDeadlineKeepsWhatFinishedHandlersSaid(t *testing.T) {
	defer func() { checkpoint.PtHeld = nil }()
	l := &paLedger{}
	a := NewPtAnswer(paJoin)
	paHandler(a, l, "archive", "MCP")
	// The next handler books, then runs past the deadline: it never finishes.
	Start(a)
	checkpoint.PtBook(l.book("cut-off"))

	var out strings.Builder
	checkpoint.Late(a, &out)
	if out.String() != "MCP" {
		t.Errorf("late answer %q, want the finished handler's", out.String())
	}
	if l.got() != "archive" {
		t.Errorf("bookings %q: the finished handler's only", l.got())
	}
	PtAnswerFinish(a, "late words") // the cut-off handler returns as the process ends
	Deliver(a, &out)
	if out.String() != "MCP" || l.got() != "archive" {
		t.Errorf("after the deadline: answer %q, bookings %q", out.String(), l.got())
	}
}

type paFailWriter struct{}

func (paFailWriter) Write([]byte) (int, error) { return 0, errors.New("pipe closed") }

type paStuckWriter struct{ release chan struct{} }

func (w paStuckWriter) Write(b []byte) (int, error) { <-w.release; return len(b), nil }

func TestAnswerThatIsNotWrittenBooksNothing(t *testing.T) {
	defer func() { checkpoint.PtHeld = nil }()
	l := &paLedger{}
	a := NewPtAnswer(paJoin)
	paHandler(a, l, "compress", "A")
	Deliver(a, paFailWriter{})
	if l.got() != "" {
		t.Errorf("booked %q for an answer the host never got", l.got())
	}

	// A late answer that cannot be written in time books nothing, and the
	// deadline still ends within its budget.
	l2 := &paLedger{}
	b := NewPtAnswer(paJoin)
	paHandler(b, l2, "archive", "MCP")
	stuck := paStuckWriter{make(chan struct{})}
	defer close(stuck.release)
	start := time.Now()
	checkpoint.Late(b, stuck)
	if took := time.Since(start); took > checkpoint.PtLateBudget+200*time.Millisecond {
		t.Errorf("late answer took %v, budget %v", took, checkpoint.PtLateBudget)
	}
	if l2.got() != "" {
		t.Errorf("booked %q for a late answer that was not written", l2.got())
	}
}

// The late answer's bookings run on their own goroutine, beside the handler
// that overran: a booking that panics there must not end the process (exit 2),
// and the bookings after it still run.
func TestAnswerLateBookingPanicIsContained(t *testing.T) {
	defer func() { checkpoint.PtHeld = nil }()
	l := &paLedger{}
	a := NewPtAnswer(paJoin)
	Start(a)
	checkpoint.PtBook(func() { pyx.PtQFail("booking refused") })
	checkpoint.PtBook(l.book("after-panic"))
	PtAnswerFinish(a, "A")
	// The overrunning handler keeps working on the main goroutine meanwhile.
	Start(a)
	checkpoint.PtBook(l.book("cut-off"))
	var out strings.Builder
	checkpoint.Late(a, &out)
	PtAnswerFinish(a, "")
	if out.String() != "A" || !strings.Contains(l.got(), "after-panic") {
		t.Errorf("answer %q, bookings %q", out.String(), l.got())
	}
}

func TestAnswerDropsTheBookingsOfAStepWhoseOutputWasThrownAway(t *testing.T) {
	defer func() { checkpoint.PtHeld = nil }()
	l := &paLedger{}
	a := NewPtAnswer(paJoin)
	Start(a)
	checkpoint.PtBook(l.book("kept"))
	m := Mark(a)
	checkpoint.PtBook(l.book("dropped"))
	Drop(a, m)
	PtAnswerFinish(a, "text")
	var out strings.Builder
	Deliver(a, &out)
	if l.got() != "kept" {
		t.Errorf("bookings %q", l.got())
	}
}

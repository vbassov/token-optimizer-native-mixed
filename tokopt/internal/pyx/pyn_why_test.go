package pyx

import "testing"

// A hand-off inside Quiet keeps its reason in the panic value and leaves the
// process-wide one alone, however deep the stack; another goroutine still
// sets the reason while a Quiet call runs.
func TestQuietKeepsTheReasonLocal(t *testing.T) {
	saved := Why()
	defer SetWhy(saved)
	SetWhy("before")
	var got any
	Quiet(func() {
		defer func() { got = recover() }()
		var deep func(n int)
		deep = func(n int) {
			if n == 0 {
				Fail("inside")
			}
			deep(n - 1)
		}
		deep(200) // past one runtime.Callers buffer
	})
	if u, ok := got.(Unsure); !ok || u.Why != "inside" {
		t.Fatalf("panic value %v", got)
	}
	if Why() != "before" {
		t.Fatalf("Quiet published %q", Why())
	}

	in, out := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		Quiet(func() { close(in); <-out })
	}()
	<-in
	SetWhy("outside")
	close(out)
	<-done
	if Why() != "outside" {
		t.Fatalf("a goroutine outside Quiet did not set the reason: %q", Why())
	}
}

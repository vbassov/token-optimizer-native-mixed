package platform

// Async runs fn in its own goroutine and returns the wait for its result. A
// panic in fn is re-raised by wait, in the waiting goroutine, so the recover
// (or the hand-off) that would have caught a synchronous call still does, and
// the process never dies of it. Call wait once.
func Async[T any](fn func() T) (wait func() T) {
	type result struct {
		v        T
		p        any
		panicked bool
	}
	ch := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			if p := recover(); p != nil {
				r.p, r.panicked = p, true
			}
			ch <- r
		}()
		r.v = fn()
	}()
	return func() T {
		r := <-ch
		if r.panicked {
			panic(r.p)
		}
		return r.v
	}
}

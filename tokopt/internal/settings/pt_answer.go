package settings

// PtAnswer is the buffered answer of one runner.
type PtAnswer struct {
	Sem     chan struct{}         // held while the answer is written (a lock the deadline can wait on with a timeout)
	Done    bool                  // the answer was written, or given up on
	Parts   []string              // what the finished handlers said, in dispatch order
	Render  func([]string) string // the stdout text of parts ("" = nothing to print)
	After   []func()              // bookings that wait for parts to be written
	Pending []func()              // bookings of the running handler (main goroutine only)
}

package store

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// skip.go: a hand-off as a value. Deep in the ported code a case this port
// cannot judge calls pyx.PtQFail(why), which panics with pyx.PtQUnsure. The boundary
// of a unit (a scorer, a planner, one hook step) turns that back into an
// ordinary error with platform.CatchSkip / platform.SkipValue, so the code around it handles a
// skip with `if err != nil` instead of its own recover. Any other panic is a
// bug and goes on to the one recover at the edge of the hook or command.

// CatchHandoff is platform.CatchSkip that also takes a ColFail (ColHandoff) of the
// reused collect code: either comes back as a platform.SkipError.
func CatchHandoff(fn func()) error {
	var err error
	if h, caught := platform.CatchAs[ColHandoff](func() { err = platform.CatchSkip(fn) }); caught {
		return platform.SkipError{Why: h.Why}
	}
	return err
}

// ColAsSkip is deferred where reused collect code runs inside a pyx.PtQFail unit:
// a ColFail (ColHandoff) becomes pyx.PtQFail(prefix + why). It must be the
// deferred call itself (recover only works there).
func ColAsSkip(prefix string) {
	r := recover()
	if r == nil {
		return
	}
	if h, ok := r.(ColHandoff); ok {
		pyx.PtQFail(prefix + h.Why)
	}
	panic(r)
}

// CatchSQL runs fn as `try: fn() except sqlite3.Error as e:`. A ColDBFail
// (ColDBError) or a panic with an error ColDBErr recognizes comes back as
// (that error, true); hand-offs and every other panic go on.
func CatchSQL(fn func()) (err error, caught bool) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		switch x := r.(type) {
		case ColDBError:
			err, caught = x.Err, true
			return
		case error:
			if pe := ColDBErr(x); pe != nil {
				err, caught = pe, true
				return
			}
		}
		panic(r)
	}()
	fn()
	return nil, false
}

package platform

// skip.go: a hand-off as a value. Deep in the ported code a case this port
// cannot judge calls ptQFail(why), which panics with ptQUnsure. The boundary
// of a unit (a scorer, a planner, one hook step) turns that back into an
// ordinary error with catchSkip / skipValue, so the code around it handles a
// skip with `if err != nil` instead of its own recover. Any other panic is a
// bug and goes on to the one recover at the edge of the hook or command.

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// SkipError is a pyx.PtQFail caught at a unit's boundary; why is its reason.
type SkipError struct{ Why string }

func (e SkipError) Error() string { return e.Why }

// SkipWhy is the reason of a skip error ("" for nil or another error).
func SkipWhy(err error) string {
	if s, ok := err.(SkipError); ok {
		return s.Why
	}
	return ""
}

// CatchSkip runs fn and returns its pyx.PtQFail as a SkipError.
func CatchSkip(fn func()) error {
	if u, caught := CatchAs[pyx.PtQUnsure](fn); caught {
		return SkipError{u.Why}
	}
	return nil
}

// CatchAs runs fn; a panic whose payload is an E (a hand-off, or an emulated
// Python exception such as ssStructRaise) comes back as (payload, true): the
// port's `try: ... except E:`. Any other panic goes on. This is the one
// recover behind every such clause.
func CatchAs[E any](fn func()) (exc E, caught bool) {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(E)
			if !ok {
				panic(r)
			}
			exc, caught = e, true
		}
	}()
	fn()
	return exc, false
}

// CatchWhere is CatchAs for an except clause over several payload types:
// a panic whose payload match accepts comes back as (payload, true); any other
// panic goes on.
func CatchWhere(fn func(), match func(p any) bool) (exc any, caught bool) {
	defer func() {
		if r := recover(); r != nil {
			if !match(r) {
				panic(r)
			}
			exc, caught = r, true
		}
	}()
	fn()
	return nil, false
}

// SwallowAs is deferred for a function body under `except E: pass`: a panic
// with an E payload ends the function quietly (its named results as they
// stand); any other panic goes on. It must be the deferred call itself.
func SwallowAs[E any]() {
	if r := recover(); r != nil {
		if _, ok := r.(E); !ok {
			panic(r)
		}
	}
}

// SkipValue is CatchSkip for a function with a result (the zero value on a skip).
func SkipValue[T any](fn func() T) (v T, err error) {
	err = CatchSkip(func() { v = fn() })
	if err != nil {
		var zero T
		v = zero
	}
	return v, err
}

// SkipOr is fn's result, or def where fn skipped: the port's
// `try: ... except Exception: return def` around a case this port cannot
// judge. The skip is fully absorbed (its reason is not left in pyx.AvWhy).
func SkipOr[T any](def T, fn func() T) T {
	v, err := SkipValue(fn)
	if err != nil {
		pyx.AvWhy = ""
		return def
	}
	return v
}

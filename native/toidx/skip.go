package main

// skip.go: a hand-off as a value. Deep in the ported code a case this port
// cannot judge calls ptQFail(why), which panics with ptQUnsure. The boundary
// of a unit (a scorer, a planner, one hook step) turns that back into an
// ordinary error with catchSkip / skipValue, so the code around it handles a
// skip with `if err != nil` instead of its own recover. Any other panic is a
// bug and goes on to the one recover at the edge of the hook or command.

// skipError is a ptQFail caught at a unit's boundary; why is its reason.
type skipError struct{ why string }

func (e skipError) Error() string { return e.why }

// skipWhy is the reason of a skip error ("" for nil or another error).
func skipWhy(err error) string {
	if s, ok := err.(skipError); ok {
		return s.why
	}
	return ""
}

// catchSkip runs fn and returns its ptQFail as a skipError.
func catchSkip(fn func()) error {
	if u, caught := catchAs[ptQUnsure](fn); caught {
		return skipError{u.why}
	}
	return nil
}

// catchAs runs fn; a panic whose payload is an E (a hand-off, or an emulated
// Python exception such as ssStructRaise) comes back as (payload, true): the
// port's `try: ... except E:`. Any other panic goes on. This is the one
// recover behind every such clause.
func catchAs[E any](fn func()) (exc E, caught bool) {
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

// catchWhere is catchAs for an except clause over several payload types:
// a panic whose payload match accepts comes back as (payload, true); any other
// panic goes on.
func catchWhere(fn func(), match func(p any) bool) (exc any, caught bool) {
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

// catchHandoff is catchSkip that also takes a colFail (colHandoff) of the
// reused collect code: either comes back as a skipError.
func catchHandoff(fn func()) error {
	var err error
	if h, caught := catchAs[colHandoff](func() { err = catchSkip(fn) }); caught {
		return skipError{h.why}
	}
	return err
}

// colAsSkip is deferred where reused collect code runs inside a ptQFail unit:
// a colFail (colHandoff) becomes ptQFail(prefix + why). It must be the
// deferred call itself (recover only works there).
func colAsSkip(prefix string) {
	r := recover()
	if r == nil {
		return
	}
	if h, ok := r.(colHandoff); ok {
		ptQFail(prefix + h.why)
	}
	panic(r)
}

// catchSQL runs fn as `try: fn() except sqlite3.Error as e:`. A colDBFail
// (colDBError) or a panic with an error colDBErr recognizes comes back as
// (that error, true); hand-offs and every other panic go on.
func catchSQL(fn func()) (err error, caught bool) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		switch x := r.(type) {
		case colDBError:
			err, caught = x.err, true
			return
		case error:
			if pe := colDBErr(x); pe != nil {
				err, caught = pe, true
				return
			}
		}
		panic(r)
	}()
	fn()
	return nil, false
}

// swallowAs is deferred for a function body under `except E: pass`: a panic
// with an E payload ends the function quietly (its named results as they
// stand); any other panic goes on. It must be the deferred call itself.
func swallowAs[E any]() {
	if r := recover(); r != nil {
		if _, ok := r.(E); !ok {
			panic(r)
		}
	}
}

// skipValue is catchSkip for a function with a result (the zero value on a skip).
func skipValue[T any](fn func() T) (v T, err error) {
	err = catchSkip(func() { v = fn() })
	if err != nil {
		var zero T
		v = zero
	}
	return v, err
}

// skipOr is fn's result, or def where fn skipped: the port's
// `try: ... except Exception: return def` around a case this port cannot
// judge. The skip is fully absorbed (its reason is not left in avWhy).
func skipOr[T any](def T, fn func() T) T {
	v, err := skipValue(fn)
	if err != nil {
		avWhy = ""
		return def
	}
	return v
}

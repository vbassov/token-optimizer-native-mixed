//go:build windows

package dbcore

// DbPlanRaise is a Python exception on its way to an `except Exception`.
type DbPlanRaise struct{ What string }

//go:build windows

package dbcore

// DbRunwayExc is a Python exception on its way to runway_snapshot's (or an inner) except clause.
type DbRunwayExc struct{ What string }

//go:build windows

package dbcore

// SsStructRaise is a Python exception that escapes to a swallowing except.
type SsStructRaise struct{ What string }

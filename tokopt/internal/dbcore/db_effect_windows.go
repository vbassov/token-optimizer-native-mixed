//go:build windows

package dbcore

// DbEffectRaise is a Python exception of the named class on its way to attach's except.
type DbEffectRaise struct{ Class string }

//go:build windows

package dbcore

// DkModExc is a Python exception (its class name) raised inside record().
type DkModExc struct{ Class string }

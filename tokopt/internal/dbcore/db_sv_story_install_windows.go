//go:build windows

package dbcore

// DbSvStoryExc is a Python exception on its way to one of since_install's except clauses.
type DbSvStoryExc struct{ What string }

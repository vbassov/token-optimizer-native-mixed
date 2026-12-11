//go:build windows

package dbcore

// DbSvCoreRaise is a Python exception (sqlite3.Error and the like) on its way to an except clause.
type DbSvCoreRaise struct{ What string }

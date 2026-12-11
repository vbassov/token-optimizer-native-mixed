package dbcore

// db_raise_windows.go: the panic types of the features above dbcore that the
// unit guard (db_guard.go, guardSpec.why) has to tell apart. They are plain
// values; the features that raise them live in analytics, keepwarm,
// settings, ledger and collect.

import (
	"strings"
)

func (DbRunwayExc) AvClass() string { return "Exception" }

func (DbSvStoryExc) AvClass() string { return "Exception" }

func (e SsStructRaise) AvClass() string { return AvExcClass(e.What) }

// AvExcClass is the class name a "Class: detail" message starts with.
func AvExcClass(what string) string {
	if i := strings.IndexByte(what, ':'); i > 0 && !strings.ContainsAny(what[:i], " ") {
		return what[:i]
	}
	return "Exception"
}

// ColCtdAbort is an exception that ends the pass inside Python's
// `except Exception: pass`.
type ColCtdAbort struct{}

// DbCacheRaise is an exception Python raises (and a caller up the stack catches).
type DbCacheRaise struct{ Why string }

// DbEffectRaise is a Python exception of the named class on its way to attach's except.
type DbEffectRaise struct{ Class string }

// DbPlanRaise is a Python exception on its way to an `except Exception`.
type DbPlanRaise struct{ What string }

// DbRunwayExc is a Python exception on its way to runway_snapshot's (or an inner) except clause.
type DbRunwayExc struct{ What string }

// DbSvCoreRaise is a Python exception (sqlite3.Error and the like) on its way to an except clause.
type DbSvCoreRaise struct{ What string }

// DbSvRouteRaise is a Python exception on its way to an except clause; kind is its class
// ("sqlite", "os", "value", "type", "key", "attribute", "zerodiv", "overflow").
type DbSvRouteRaise struct{ Kind string }

// DbSvStoryExc is a Python exception on its way to one of since_install's except clauses.
type DbSvStoryExc struct{ What string }

// DbTrendsRaise is a Python exception of the named class on its way to an except clause.
type DbTrendsRaise struct{ Class string }

// DkModExc is a Python exception (its class name) raised inside record().
type DkModExc struct{ Class string }

// SsMiscAbort is raised where a Python exception escapes the helper into the
// block's own `except Exception: pass` (the block just stops).
type SsMiscAbort struct{}

// SsStructRaise is a Python exception that escapes to a swallowing except.
type SsStructRaise struct{ What string }

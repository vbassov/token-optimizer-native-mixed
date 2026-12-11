//go:build windows

package dbcore

// DbSvRouteRaise is a Python exception on its way to an except clause; kind is its class
// ("sqlite", "os", "value", "type", "key", "attribute", "zerodiv", "overflow").
type DbSvRouteRaise struct{ Kind string }

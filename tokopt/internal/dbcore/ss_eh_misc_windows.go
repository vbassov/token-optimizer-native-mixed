//go:build windows

package dbcore

// SsMiscAbort is raised where a Python exception escapes the helper into the
// block's own `except Exception: pass` (the block just stops).
type SsMiscAbort struct{}

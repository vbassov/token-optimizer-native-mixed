package main

// scan_versions.go: the logical version of every cached transcript scan.
//
// A cache entry (compute-cache.db results, dashboard-cache.db entries) is
// served only to the same scan version. The versions are set by hand instead
// of from the binary, so a release that leaves a scan alone keeps its cached
// entries (hashing the 32 MB exe also cost every process a full read of it).
//
// Bump a scan's version whenever what it returns for the same transcript
// changes. scan_versions_test.go runs every scan over a fixture transcript and
// fails, naming the scan, until the version and its recorded digest are
// updated together.

const (
	scanVerSession = 1 // computeSession: compute kind "session" (_parse_session_jsonl)
	scanVerTurns   = 1 // computeTurns: compute kind "turns"
	scanVerProduct = 1 // computeProduct: compute kind "product"
	scanVerCounted = 1 // computeCounted: compute kind "counted" and the dashboard's counted / counted-sidechain entries
	scanVerGapLean = 1 // dbGapLeanScanCompactions: the dashboard's gap-lean-compactions entries
)

// scanVersion is the version of a compute kind; 0 for an unknown kind (never
// cached: computeOne answers it with a fallback).
func scanVersion(kind string) int64 {
	switch kind {
	case "session":
		return scanVerSession
	case "turns":
		return scanVerTurns
	case "product":
		return scanVerProduct
	case "counted":
		return scanVerCounted
	}
	return 0
}

package main

// pt_logrotate.go: the one size cap of tokopt's append-only logs and jsonl
// diagnostics (audit D8). A log at or past its cap is renamed to <name>.1,
// replacing the older .1, so a log takes at most about twice its cap on disk.
//
// The rename is atomic (the POSIX-semantics rename of pt_atomic_windows.go):
// a reader sees the whole old file or the new one, never a file cut in the
// middle of a line, and a writer that still has the old file open finishes
// its line in <name>.1, so no line is lost (ptAppendLog's own handles share
// delete, so they never block a rotation either). The caps used to rewrite the
// file's tail in place, which a concurrent append could interleave with.
// When the file cannot be renamed now (another process holds it open without
// sharing delete) it stays as it is and the next append tries again.

import "os"

// Caps of the logs that rotate.
const (
	ptLogCapFunnel     = 8 << 20   // diagnostics/structure_funnel.jsonl: one line per Read hook call
	ptLogCapPeriphery  = 4 << 20   // diagnostics/periphery_exposures.jsonl
	ptLogCapDiagnostic = 1 << 20   // the other diagnostics jsonl files
	ptLogCapRunner     = 256 << 10 // the hook runners' diagnostics logs
)

// ptAppendLog appends data to the log at path (created with perm), rotating
// it first when it has reached maxBytes (0 or less: never).
func ptAppendLog(path string, data []byte, perm os.FileMode, maxBytes int64) error {
	ptRotateLog(path, maxBytes)
	f, err := ptOpenAppend(path, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

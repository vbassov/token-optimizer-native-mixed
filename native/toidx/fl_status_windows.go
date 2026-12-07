//go:build windows

package main

// fl_status_windows.go: lifecycle._record_hook_status(key, result) for the
// worker's "stop_flush" and "stop_capture" lines: read-modify-write of
// <claude home>/token-optimizer/hook-status.json (json.dumps(indent=2),
// text-mode temp file, os.replace). A file whose JSON this port cannot judge
// is written by Python instead (the "status" step).

import (
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"
)

// status records key = {"at": now, "result": result}. budget: the record is
// made inside the worker's budget (Python's stop_capture line) rather than
// after it (stop_flush).
func (c *flCtx) status(key, result string, budget bool) {
	if flWriteStatus(c.home, key, result, time.Now()) {
		return
	}
	flLog("status " + key + ": hook-status.json")
	opts := []string{"--status-key", key, "--status-result", result}
	if budget {
		_, _ = c.pyNow("status", opts, nil)
		return
	}
	c.py([]string{"status"}, false, opts)
}

// flWriteStatus is _record_hook_status; false when Python must do it
// (nothing was written).
func flWriteStatus(home, key, result string, now time.Time) bool {
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	data := pyObj{}
	if raw, err := os.ReadFile(path); err == nil && utf8.Valid(raw) {
		v, err := pyJSONLoads(flUniversalNewlines(string(raw)))
		switch {
		case err == errPyJSONUnsure:
			return false
		case err == nil:
			if o, isObj := v.(pyObj); isObj {
				data = o
			}
		}
	}
	data = pyObjSet(data, key, pyObj{{"at", rdPyISOUTC(now.Truncate(time.Second))}, {"result", result}})
	stWriteStatus(path, pyDumpsIndent(data, true))
	return true
}

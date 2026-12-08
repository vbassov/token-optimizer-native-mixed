//go:build windows

package main

// fl_status_windows.go: lifecycle._record_hook_status(key, result) for the
// worker's "stop_flush" and "stop_capture" lines: read-modify-write of
// <claude home>/token-optimizer/hook-status.json (json.dumps(indent=2),
// text-mode temp file, os.replace). A file whose JSON this port cannot read is
// treated as damaged: logged and started over.

import (
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"
)

// status records key = {"at": now, "result": result}.
func (c *flCtx) status(key, result string) {
	flWriteStatus(c.home, key, result, time.Now())
}

// flWriteStatus is _record_hook_status.
func flWriteStatus(home, key, result string, now time.Time) {
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	data := pyObj{}
	if raw, err := os.ReadFile(path); err == nil && utf8.Valid(raw) {
		v, err := pyJSONLoads(flUniversalNewlines(string(raw)))
		switch {
		case err == errPyJSONUnsure:
			flLog("status " + key + ": hook-status.json cannot be read, starting over")
		case err == nil:
			if o, isObj := v.(pyObj); isObj {
				data = o
			}
		}
	}
	data = pyObjSet(data, key, pyObj{{"at", rdPyISOUTC(now.Truncate(time.Second))}, {"result", result}})
	stWriteStatus(path, pyDumpsIndent(data, true))
}

//go:build windows

package main

// fl_status_windows.go: lifecycle._record_hook_status(key, result) for the
// worker's "stop_flush" and "stop_capture" lines: read-modify-write of
// <claude home>/token-optimizer/hook-status.json (json.dumps(indent=2),
// text-mode temp file, os.replace). A file whose JSON this port cannot read is
// treated as damaged: logged and started over.

import (
	"path/filepath"
	"time"
)

// status records key = {"at": now, "result": result}.
func (c *flCtx) status(key, result string) {
	flWriteStatus(c.home, key, result, time.Now())
}

// flWriteStatus is _record_hook_status, under the hook-status lock
// (st_status.go) so a concurrent Stop hook's key is not lost.
func flWriteStatus(home, key, result string, now time.Time) {
	path := filepath.Join(home, "token-optimizer", "hook-status.json")
	entry := jsonObj{{"at", rdPyISOUTC(now.Truncate(time.Second))}, {"result", result}}
	stStatusUpdate(path, key, entry, func() (jsonObj, bool) {
		flLog("status " + key + ": hook-status.json cannot be read, starting over")
		return jsonObj{}, true
	})
}

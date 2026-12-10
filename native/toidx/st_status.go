package main

// st_status.go: the read-modify-write of hook-status.json. The Stop hook and
// the flush worker both set their own keys in it and run concurrently across
// sessions, so the update runs under a short OS lock (hook-status.json.lock,
// ptOSLockTake): each writer reads the file as the previous one left it. The
// lock is fail-open: past stStatusLockWait the update runs without it.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// stStatusLockWait: one update holds the lock for a few ms (read, temp
// write, rename), so this covers a queue of a few writers.
var stStatusLockWait = 100 * time.Millisecond

// stStatusParse is the current hook-status.json as an object: {} when it is
// missing, unreadable, not UTF-8 or not an object; unsure when this port
// cannot judge its JSON.
func stStatusParse(raw []byte, err error) (data jsonObj, unsure bool) {
	if err != nil || !utf8.Valid(raw) {
		return jsonObj{}, false
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	v, err := jsonLoads(text)
	switch {
	case err == errPyJSONUnsure:
		return nil, true
	case err == nil:
		if o, isObj := v.(jsonObj); isObj {
			return o, false
		}
	}
	return jsonObj{}, false
}

// stStatusUpdate sets key = entry in hook-status.json under the lock.
// onUnsure gives the object to start from when the current file cannot be
// judged (ok=false writes nothing).
func stStatusUpdate(path, key string, entry jsonObj, onUnsure func() (jsonObj, bool)) {
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return
	}
	l, _ := ptOSLockTake(path+".lock", stStatusLockWait)
	defer l.release()
	data, unsure := stStatusParse(readFileShared(path))
	if unsure {
		var ok bool
		if data, ok = onUnsure(); !ok {
			return
		}
	}
	data = jsonObjSet(data, key, entry)
	stWriteStatus(path, jsonDumpsIndent(data, true))
}

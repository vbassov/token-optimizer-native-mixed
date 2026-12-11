package hookmisc

// st_status.go: the read-modify-write of hook-status.json. The Stop hook and
// the flush worker both set their own keys in it and run concurrently across
// sessions, so the update runs under a short OS lock (hook-status.json.lock,
// platform.PtOSLockTake): each writer reads the file as the previous one left it. The
// lock is fail-open: past stStatusLockWait the update runs without it.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// stStatusLockWait: one update holds the lock for a few ms (read, temp
// write, rename), so this covers a queue of a few writers.
var stStatusLockWait = 100 * time.Millisecond

// stStatusParse is the current hook-status.json as an object: {} when it is
// missing, unreadable, not UTF-8 or not an object; unsure when this port
// cannot judge its JSON.
func stStatusParse(raw []byte, err error) (data pyx.JsonObj, unsure bool) {
	if err != nil || !utf8.Valid(raw) {
		return pyx.JsonObj{}, false
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	v, err := pyx.JsonLoads(text)
	switch {
	case err == pyx.ErrPyJSONUnsure:
		return nil, true
	case err == nil:
		if o, isObj := v.(pyx.JsonObj); isObj {
			return o, false
		}
	}
	return pyx.JsonObj{}, false
}

// stStatusUpdate sets key = entry in hook-status.json under the lock.
// onUnsure gives the object to start from when the current file cannot be
// judged (ok=false writes nothing).
func stStatusUpdate(path, key string, entry pyx.JsonObj, onUnsure func() (pyx.JsonObj, bool)) {
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return
	}
	l, _ := platform.PtOSLockTake(path+".lock", stStatusLockWait)
	defer l.Release()
	data, unsure := stStatusParse(platform.ReadFileShared(path))
	if unsure {
		var ok bool
		if data, ok = onUnsure(); !ok {
			return
		}
	}
	data = quality.JsonObjSet(data, key, entry)
	stWriteStatus(path, quality.JsonDumpsIndent(data, true))
}

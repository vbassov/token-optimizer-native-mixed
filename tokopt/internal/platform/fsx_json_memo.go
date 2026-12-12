package platform

// fsx_json_memo.go: ReadJSONFile's per-process memo. A hook tick reads the
// same settings.json and config.json 20-40 times; each read decoded the file
// again. The memo keeps the decode of each file (and the bytes it came from):
//
//   - The bytes are still read on every call, and a decode is reused only for
//     the very same bytes. That is exact whoever wrote the file, and when.
//   - The read itself is skipped only when the file's size and mtime are what
//     they were, the mtime was at least jsonMemoSettled older than the read
//     (a write in the same timestamp tick would leave both alike), and the
//     read is younger than jsonMemoTTL. That bounds what a long-running process
//     (the dashboard daemon) could miss: a rewrite that keeps size and mtime.
//   - An atomic write of this process (ReplaceFileIf) drops its target's entry.
//
// Values are shared with the memo: ReadJSONFile hands out deep copies.

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	jsonMemoSettled = 2 * time.Second
	jsonMemoTTL     = 5 * time.Second
	jsonMemoMax     = 32       // files kept; the least recently used one goes
	jsonMemoMaxFile = 4 << 20  // a larger file is not kept
	jsonMemoMaxRaw  = 16 << 20 // bytes kept in all (the decodes take a few times more)
)

type jsonMemoEntry struct {
	size    int64
	mtime   int64     // ModTime().UnixNano() at the read
	readAt  time.Time // when the bytes were read
	settled bool      // the mtime was jsonMemoSettled older than readAt
	used    time.Time
	raw     []byte
	f       jsonFile // the decode of raw (V and Raw shared)
}

var jsonMemo struct {
	mu  sync.Mutex
	m   map[string]*jsonMemoEntry
	off bool // tests and benchmarks: no memo
}

// jsonMemoKey: one entry per path and BOM rule (the decode depends on both).
func jsonMemoKey(path string, stripBOM bool) string {
	k := filepath.Clean(path)
	if stripBOM {
		return k + "\x00sig"
	}
	return k
}

// jsonMemoStat is a hit without a read: the file is as it was at a settled,
// recent read.
func jsonMemoStat(key string, st os.FileInfo) (jsonFile, bool) {
	jsonMemo.mu.Lock()
	defer jsonMemo.mu.Unlock()
	e := jsonMemo.m[key]
	if jsonMemo.off || e == nil || !e.settled || e.size != st.Size() || e.mtime != st.ModTime().UnixNano() {
		return jsonFile{}, false
	}
	now := time.Now()
	if now.Sub(e.readAt) >= jsonMemoTTL || now.Before(e.readAt) {
		return jsonFile{}, false
	}
	e.used = now
	return e.f, true
}

// jsonMemoBytes is a hit for bytes just read: the same bytes as the entry's.
func jsonMemoBytes(key string, st os.FileInfo, data []byte, readAt time.Time) (jsonFile, bool) {
	jsonMemo.mu.Lock()
	defer jsonMemo.mu.Unlock()
	e := jsonMemo.m[key]
	if jsonMemo.off || e == nil || !bytes.Equal(e.raw, data) {
		return jsonFile{}, false
	}
	e.size, e.mtime, e.readAt, e.used = st.Size(), st.ModTime().UnixNano(), readAt, readAt
	e.settled = readAt.Sub(st.ModTime()) >= jsonMemoSettled
	return e.f, true
}

// jsonMemoPut keeps a decode. A read error is never kept (it is not a decode).
func jsonMemoPut(key string, st os.FileInfo, data []byte, readAt time.Time, f jsonFile) {
	jsonMemo.mu.Lock()
	defer jsonMemo.mu.Unlock()
	if jsonMemo.off {
		return
	}
	delete(jsonMemo.m, key)
	if len(data) > jsonMemoMaxFile {
		return
	}
	if jsonMemo.m == nil {
		jsonMemo.m = map[string]*jsonMemoEntry{}
	}
	total := len(data)
	for _, e := range jsonMemo.m {
		total += len(e.raw)
	}
	for len(jsonMemo.m) > 0 && (len(jsonMemo.m) >= jsonMemoMax || total > jsonMemoMaxRaw) {
		var oldest string
		var at time.Time
		for k, e := range jsonMemo.m {
			if oldest == "" || e.used.Before(at) {
				oldest, at = k, e.used
			}
		}
		total -= len(jsonMemo.m[oldest].raw)
		delete(jsonMemo.m, oldest)
	}
	jsonMemo.m[key] = &jsonMemoEntry{
		size: st.Size(), mtime: st.ModTime().UnixNano(), readAt: readAt, used: readAt,
		settled: readAt.Sub(st.ModTime()) >= jsonMemoSettled,
		raw:     data, f: f,
	}
}

// jsonMemoForget drops path's entries: this process is replacing the file.
func jsonMemoForget(path string) {
	k := jsonMemoKey(path, false)
	jsonMemo.mu.Lock()
	delete(jsonMemo.m, k)
	delete(jsonMemo.m, k+"\x00sig")
	jsonMemo.mu.Unlock()
}

// jsonDeepCopy copies the containers of a pyx.Loads value (Dict, []any); its
// leaves (nil, bool, string, json.Number, float64) are immutable.
func jsonDeepCopy(v any) any {
	switch x := v.(type) {
	case pyx.Dict:
		if x == nil {
			return x
		}
		out := make(pyx.Dict, len(x))
		for i, kv := range x {
			out[i] = pyx.DictItem{K: kv.K, V: jsonDeepCopy(kv.V)}
		}
		return out
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsonDeepCopy(e)
		}
		return out
	}
	return v
}

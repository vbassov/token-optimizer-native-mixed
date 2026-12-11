package quality

// pt_quality_sidecar.go: a checkpoint's JSON sidecar as the relevance scorers
// read it (audit E9). A sidecar is up to 1.5 MB, and almost all of it is the
// "quality" result; UserPromptSubmit and SessionStart score every recent
// checkpoint, reading each sidecar up to three times. ReadCheckpointSidecarSlim
// is ReadCheckpointSidecar without the "quality" key: the document is still
// parsed and checked whole, but "quality" is never turned into Go values, and
// the result is kept for the process (keyed on the file's size and mtime). A
// reader that needs "quality" reads the full sidecar.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/valyala/fastjson"
)

type ptQSidecarSlimEntry struct {
	size, mtime int64
	v           pyx.JsonObj
}

var ptQSidecarSlimMemo struct {
	sync.Mutex
	m map[string]ptQSidecarSlimEntry
}

// ReadCheckpointSidecarSlim is ReadCheckpointSidecar(path) minus its "quality"
// key. The returned value is shared: callers must not change it.
func ReadCheckpointSidecarSlim(e *platform.Env, path string) pyx.JsonObj {
	side := strings.TrimSuffix(path, filepath.Ext(path)) + ".json"
	st, err := os.Stat(side)
	if err != nil || !st.Mode().IsRegular() || st.Size() > platform.JsonFileMax {
		return ptQDropKey(ReadCheckpointSidecar(e, path), "quality") // the full reader decides these cases
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()
	ptQSidecarSlimMemo.Lock()
	hit, ok := ptQSidecarSlimMemo.m[side]
	ptQSidecarSlimMemo.Unlock()
	if ok && hit.size == size && hit.mtime == mtime {
		return hit.v
	}
	v, fast := ptQSidecarSlimFast(side)
	if !fast {
		v = ptQDropKey(ReadCheckpointSidecar(e, path), "quality")
	}
	ptQSidecarSlimMemo.Lock()
	if ptQSidecarSlimMemo.m == nil {
		ptQSidecarSlimMemo.m = map[string]ptQSidecarSlimEntry{}
	}
	ptQSidecarSlimMemo.m[side] = ptQSidecarSlimEntry{size, mtime, v}
	ptQSidecarSlimMemo.Unlock()
	return v
}

// ptQSidecarSlimFast reads side through the fast JSON path, converting every
// top-level value but "quality"; fast=false hands the file to the full reader
// (anything the fast path does not take, read errors included).
func ptQSidecarSlimFast(side string) (pyx.JsonObj, bool) {
	data, err := platform.ReadFileShared(side)
	if err != nil || len(data) == 0 {
		return nil, false
	}
	s := string(data)
	if !pyx.JsonFastSafe(s) {
		return nil, false
	}
	p := pyx.JsonFastParsers.Get().(*fastjson.Parser)
	defer pyx.JsonFastParsers.Put(p)
	v, err := p.Parse(s)
	if err != nil {
		return nil, false
	}
	if v.Type() != fastjson.TypeObject {
		return nil, true // a sidecar that is not a dict reads as None
	}
	o, _ := v.Object()
	out := make(pyx.JsonObj, 0, o.Len())
	var pos map[string]int
	ok := true
	o.Visit(func(k []byte, item *fastjson.Value) {
		if !ok {
			return
		}
		key := string(k)
		if key == "quality" {
			return
		}
		x, good := pyx.JsonFromFast(item, 1)
		if !good {
			ok = false
			return
		}
		if pos == nil {
			pos = make(map[string]int, o.Len())
		}
		if at, dup := pos[key]; dup {
			out[at].V = x // duplicate keys: first position, last value (json.loads)
			return
		}
		pos[key] = len(out)
		out = append(out, pyx.JsonKV{K: key, V: x})
	})
	if !ok {
		return nil, false
	}
	return out, true
}

// ptQDropKey is o without key (o itself when key is absent).
func ptQDropKey(o pyx.JsonObj, key string) pyx.JsonObj {
	if o == nil {
		return nil
	}
	if _, has := pyx.JsonObjGet(o, key); !has {
		return o
	}
	out := make(pyx.JsonObj, 0, len(o)-1)
	for _, kv := range o {
		if kv.K != key {
			out = append(out, kv)
		}
	}
	return out
}
